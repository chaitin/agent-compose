package api

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/apierror"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	agentcomposev2connect "github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

// projectDelegateRefSpy records the domain project reference PatchProject
// and RemoveProject were called with, so tests can assert the API boundary
// (ProjectHandler) is what validates and maps the transport ProjectRef,
// never the delegate.
type projectDelegateRefSpy struct {
	patchRef  projects.ProjectRef
	removeRef projects.ProjectRef
}

func (s *projectDelegateRefSpy) ValidateProject(context.Context, projects.NormalizedProject, []projects.ValidationIssue) (ProjectValidationResult, error) {
	return ProjectValidationResult{}, nil
}

func (s *projectDelegateRefSpy) ApplyProject(context.Context, projects.ApplyRequest) (ProjectApplyResult, error) {
	return ProjectApplyResult{}, nil
}

func (s *projectDelegateRefSpy) PatchProject(_ context.Context, req projects.PatchRequest) (ProjectApplyResult, error) {
	s.patchRef = req.Project
	return ProjectApplyResult{}, nil
}

func (s *projectDelegateRefSpy) RemoveProject(_ context.Context, req projects.RemoveRequest) (projects.RemoveResult, error) {
	s.removeRef = req.Project
	return projects.RemoveResult{}, nil
}

func TestProjectHandlerMapsProjectRefBeforeDelegating(t *testing.T) {
	for _, tc := range []struct {
		name string
		ref  *agentcomposev2.ProjectRef
		want projects.ProjectRef
	}{
		{name: "project ID", ref: &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: "project-1"}}, want: projects.ProjectRefByID("project-1")},
		{name: "name", ref: &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_Name{Name: "Project"}}, want: projects.ProjectRefByName("Project")},
		{name: "source path", ref: &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_SourcePath{SourcePath: "/repo/project.yml"}}, want: projects.ProjectRefBySourcePath("/repo/project.yml")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &projectDelegateRefSpy{}
			handler := NewProjectHandler(spy, nil, nil)
			ctx := context.Background()

			if _, err := handler.PatchProject(ctx, connect.NewRequest(&agentcomposev2.PatchProjectRequest{Project: tc.ref})); err != nil {
				t.Fatalf("PatchProject() error = %v", err)
			}
			if spy.patchRef != tc.want {
				t.Fatalf("delegate received PatchProject ref = %#v, want %#v", spy.patchRef, tc.want)
			}

			if _, err := handler.RemoveProject(ctx, connect.NewRequest(&agentcomposev2.RemoveProjectRequest{Project: tc.ref})); err != nil {
				t.Fatalf("RemoveProject() error = %v", err)
			}
			if spy.removeRef != tc.want {
				t.Fatalf("delegate received RemoveProject ref = %#v, want %#v", spy.removeRef, tc.want)
			}
		})
	}
}

// TestProjectHandlerRejectsMissingProjectSelectorBeforeDelegating asserts
// nil/unset selectors are rejected at the API boundary: the delegate is nil
// here, so if ProjectHandler forwarded the request instead of validating it
// first, these calls would panic rather than return InvalidArgument.
func TestProjectHandlerRejectsMissingProjectSelectorBeforeDelegating(t *testing.T) {
	handler := NewProjectHandler(nil, nil, nil)
	ctx := context.Background()

	if _, err := handler.PatchProject(ctx, connect.NewRequest(&agentcomposev2.PatchProjectRequest{})); connect.CodeOf(translateError(agentcomposev2connect.ProjectServicePatchProjectProcedure, err)) != connect.CodeInvalidArgument {
		t.Fatalf("PatchProject() code = %v, want %v (error: %v)", connect.CodeOf(translateError(agentcomposev2connect.ProjectServicePatchProjectProcedure, err)), connect.CodeInvalidArgument, err)
	}
	if _, err := handler.RemoveProject(ctx, connect.NewRequest(&agentcomposev2.RemoveProjectRequest{Project: &agentcomposev2.ProjectRef{}})); connect.CodeOf(translateError(agentcomposev2connect.ProjectServiceRemoveProjectProcedure, err)) != connect.CodeInvalidArgument {
		t.Fatalf("RemoveProject() code = %v, want %v (error: %v)", connect.CodeOf(translateError(agentcomposev2connect.ProjectServiceRemoveProjectProcedure, err)), connect.CodeInvalidArgument, err)
	}
}

func TestProjectDelegateHelperCoverage(t *testing.T) {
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
	if err != nil || len(issues) != 0 || normalized.SourcePath != "/repo/custom.yml" || normalizedSpecToProto(normalized.Spec).GetName() != "app-project" {
		t.Fatalf("normalizeProjectRequest valid normalized=%#v issues=%#v err=%v", normalized, issues, err)
	}
	if normalizedSpecToProto(nil) != nil {
		t.Fatalf("normalizedSpecToProto nil returned non-nil")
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
	if resp := applyProjectResponse(ProjectApplyResult{Result: projects.ApplyResult{Effect: apierror.EffectNotApplied}}); resp.GetEffect() != EffectToProto(apierror.EffectNotApplied) {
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
