package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/apierror"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/errdetail"
)

type projectDelegateStub struct {
	validateErr error
	applyErr    error
	patchErr    error
}

func (s *projectDelegateStub) ValidateProject(context.Context, projects.NormalizedProject, []projects.ValidationIssue) (projects.ValidateResult, []driverpkg.AgentNetworkPolicyReport, error) {
	return projects.ValidateResult{}, nil, s.validateErr
}

func (s *projectDelegateStub) ApplyProject(context.Context, projects.ApplyRequest) (projects.ApplyResult, []driverpkg.AgentNetworkPolicyReport, error) {
	return projects.ApplyResult{}, nil, s.applyErr
}

func (s *projectDelegateStub) PatchProject(context.Context, projects.PatchRequest) (projects.ApplyResult, []driverpkg.AgentNetworkPolicyReport, error) {
	return projects.ApplyResult{}, nil, s.patchErr
}

func (s *projectDelegateStub) RemoveProject(context.Context, projects.RemoveRequest) (projects.RemoveResult, error) {
	return projects.RemoveResult{}, nil
}

func TestProjectHandlerNilDelegateAndWatch(t *testing.T) {
	handler := NewProjectHandler(nil, nil, nil)
	ctx := context.Background()
	validRef := &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: "project-1"}}

	if _, err := handler.ValidateProject(ctx, connect.NewRequest(&agentcomposev2.ValidateProjectRequest{})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("ValidateProject() nil delegate code = %v, want internal (err: %v)", connect.CodeOf(err), err)
	}
	if _, err := handler.ApplyProject(ctx, connect.NewRequest(&agentcomposev2.ApplyProjectRequest{})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("ApplyProject() nil delegate code = %v, want internal (err: %v)", connect.CodeOf(err), err)
	}
	if _, err := handler.PatchProject(ctx, connect.NewRequest(&agentcomposev2.PatchProjectRequest{Project: validRef})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("PatchProject() nil delegate code = %v, want internal (err: %v)", connect.CodeOf(err), err)
	}
	if _, err := handler.RemoveProject(ctx, connect.NewRequest(&agentcomposev2.RemoveProjectRequest{Project: validRef})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("RemoveProject() nil delegate code = %v, want internal (err: %v)", connect.CodeOf(err), err)
	}
	if err := handler.WatchProject(ctx, connect.NewRequest(&agentcomposev2.WatchProjectRequest{}), nil); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("WatchProject() code = %v, want unimplemented (err: %v)", connect.CodeOf(err), err)
	}
}

func TestProjectHandlerValidateClassifiesNetworkPolicyFailure(t *testing.T) {
	const causeText = `agent "worker": allowance api.example.com:443 is outside the daemon-wide policy`
	stub := &projectDelegateStub{
		validateErr: apierror.NewFailure(apierror.ReasonNetworkPolicyRejected, errors.New(causeText)),
	}
	handler := NewProjectHandler(stub, nil, nil)
	_, err := handler.ValidateProject(context.Background(), connect.NewRequest(&agentcomposev2.ValidateProjectRequest{
		Spec: &agentcomposev2.ProjectSpec{Name: "net-test"},
	}))
	translated := translateError(agentcomposev2connect.ProjectServiceValidateProjectProcedure, err)
	if got := connect.CodeOf(translated); got != connect.CodeInvalidArgument {
		t.Fatalf("ValidateProject() code = %s, want invalid_argument (err: %v)", got, translated)
	}
	connectErr, ok := errors.AsType[*connect.Error](translated)
	if !ok {
		t.Fatalf("ValidateProject() error = %T, want *connect.Error", translated)
	}
	if got := connectErr.Message(); got != causeText || strings.HasPrefix(got, "invalid_argument:") {
		t.Fatalf("ValidateProject() message = %q, want %q without duplicated code prefix", got, causeText)
	}
	detail, ok := errdetail.From(translated)
	if !ok {
		t.Fatal("ValidateProject() error carries no detail")
	}
	if ReasonFromProto(detail.Reason) != apierror.ReasonNetworkPolicyRejected {
		t.Fatalf("reason = %d, want network_policy_rejected", ReasonFromProto(detail.Reason))
	}
	if EffectFromProto(detail.Effect) != apierror.EffectUnspecified {
		t.Fatalf("effect = %d, want unspecified", EffectFromProto(detail.Effect))
	}
}

func TestProjectDelegateMappingHelpers(t *testing.T) {
	if normalized, issues, err := normalizeProjectRequest(nil, nil, ""); err != nil || normalized.Spec != nil || len(issues) != 1 || issues[0].Reason != apierror.ReasonProjectSpecInvalid {
		t.Fatalf("normalizeProjectRequest nil normalized=%#v issues=%#v err=%v", normalized, issues, err)
	}
	dupSpec := &agentcomposev2.ProjectSpec{Variables: []*agentcomposev2.EnvVarSpec{{Name: "A"}, {Name: " A "}}}
	if _, issues, err := normalizeProjectRequest(dupSpec, nil, ""); err != nil || len(issues) != 1 || issues[0].Path == "" {
		t.Fatalf("normalizeProjectRequest duplicate issues=%#v err=%v", issues, err)
	}
	validSpec := &agentcomposev2.ProjectSpec{
		Name: "app-project",
		Workspaces: []*agentcomposev2.NamedWorkspaceSpec{{
			Name:      "default",
			Workspace: &agentcomposev2.WorkspaceSpec{Provider: "file", Path: "."},
		}},
		Agents: []*agentcomposev2.AgentSpec{{
			Name:     "worker",
			Provider: "codex",
			Model:    "gpt",
		}},
	}
	normalized, issues, err := normalizeProjectRequest(validSpec, &agentcomposev2.ProjectSource{ProjectDir: "/repo"}, "mismatch")
	if err != nil || normalized.Spec == nil || len(issues) != 1 || issues[0].Path != "submitted_spec_hash" {
		t.Fatalf("normalizeProjectRequest mismatch normalized=%#v issues=%#v err=%v", normalized, issues, err)
	}
	normalized, issues, err = normalizeProjectRequest(validSpec, &agentcomposev2.ProjectSource{ComposePath: "/repo/custom.yml"}, "")
	if err != nil || len(issues) != 0 || normalized.SourcePath != "/repo/custom.yml" || ProjectSpecToProtoRedacted(normalized.Spec).GetName() != "app-project" {
		t.Fatalf("normalizeProjectRequest valid normalized=%#v issues=%#v err=%v", normalized, issues, err)
	}
	if ProjectSpecToProtoRedacted(nil) != nil {
		t.Fatalf("ProjectSpecToProtoRedacted nil returned non-nil")
	}
	protoIssues := validationIssuesToProto([]projects.ValidationIssue{{Path: "path", Message: "bad"}})
	if got := validationIssuesFromProto(append(protoIssues, nil)); len(got) != 2 || got[0].Path != "path" {
		t.Fatalf("validationIssues round trip = %#v", got)
	}
	warnings := validationIssuesToProto([]projects.ValidationIssue{{Severity: projects.ValidationSeverityWarning, Path: "agents.capset_ids", Message: "warning"}})
	if len(warnings) != 1 || warnings[0].GetSeverity() != agentcomposev2.ProjectValidationSeverity_PROJECT_VALIDATION_SEVERITY_WARNING {
		t.Fatalf("warning severity = %#v", warnings)
	}
	if got := validationIssuesFromProto(warnings); len(got) != 1 || got[0].Severity != projects.ValidationSeverityWarning {
		t.Fatalf("warning round trip = %#v", got)
	}
	reasonIssues := validationIssuesToProto([]projects.ValidationIssue{{Path: "agents.worker.scheduler.script", Message: "bad", Reason: apierror.ReasonSchedulerScriptInvalid}})
	if len(reasonIssues) != 1 || reasonIssues[0].GetReason() != ReasonToProto(apierror.ReasonSchedulerScriptInvalid) {
		t.Fatalf("reason issue = %#v", reasonIssues)
	}
	if got := validationIssuesFromProto(reasonIssues); len(got) != 1 || got[0].Reason != apierror.ReasonSchedulerScriptInvalid {
		t.Fatalf("reason round trip = %#v", got)
	}
	if resp := applyProjectResponse(projects.ApplyResult{Effect: apierror.EffectNotApplied}, nil); resp.GetEffect() != EffectToProto(apierror.EffectNotApplied) {
		t.Fatalf("apply response effect = %s, want not_applied", resp.GetEffect())
	}
	changes := projectChangesToProto([]projects.Change{
		{Action: projects.ChangeActionCreated, ResourceType: "project", ResourceID: "created"},
		{Action: projects.ChangeActionUpdated, ResourceType: "project", ResourceID: "updated"},
		{Action: projects.ChangeActionRemoved, ResourceType: "project", ResourceID: "removed"},
		{Action: projects.ChangeActionUnchanged, ResourceType: "project", ResourceID: "same"},
		{Action: "other", ResourceType: "project", ResourceID: "other"},
	})
	if len(changes) != 5 || changes[0].GetAction() != agentcomposev2.ProjectChangeAction_PROJECT_CHANGE_ACTION_CREATED || changes[4].GetAction() != agentcomposev2.ProjectChangeAction_PROJECT_CHANGE_ACTION_UNSPECIFIED {
		t.Fatalf("projectChangesToProto = %#v", changes)
	}
}

func TestValidationIssuesToProtoDefaultsErrorReason(t *testing.T) {
	protoIssues := validationIssuesToProto([]projects.ValidationIssue{{Path: "path", Message: "bad"}})
	if len(protoIssues) != 1 {
		t.Fatalf("issues = %#v", protoIssues)
	}
	if got := protoIssues[0].GetReason(); got != ReasonToProto(apierror.ReasonProjectSpecInvalid) {
		t.Fatalf("error issue reason = %s, want project_spec_invalid", got)
	}
	warnings := validationIssuesToProto([]projects.ValidationIssue{{Severity: projects.ValidationSeverityWarning, Path: "p", Message: "w"}})
	if len(warnings) != 1 || warnings[0].GetReason() != ReasonToProto(apierror.ReasonUnspecified) {
		t.Fatalf("warning reason = %#v, want unspecified", warnings)
	}
}
