package api

import (
	"fmt"
	"strings"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// ProjectValidationResult bundles the domain validation result with the
// effective network policy reports computed by the app layer.
type ProjectValidationResult struct {
	Result          projects.ValidateResult
	NetworkPolicies []driverpkg.AgentNetworkPolicyReport
}

// ProjectApplyResult bundles the domain apply/patch result with the effective
// network policy reports computed from the persisted revision spec.
type ProjectApplyResult struct {
	Result          projects.ApplyResult
	NetworkPolicies []driverpkg.AgentNetworkPolicyReport
}

func normalizeProjectRequest(spec *agentcomposev2.ProjectSpec, source *agentcomposev2.ProjectSource, submittedHash string) (projects.NormalizedProject, []projects.ValidationIssue, error) {
	parsed, issues, err := parseProjectRequest(spec)
	if err != nil || len(issues) > 0 {
		return projects.NormalizedProject{}, issues, err
	}
	sourcePath := ProjectServiceSourcePath(source)
	projectDir := ""
	if source != nil {
		projectDir = strings.TrimSpace(source.GetProjectDir())
	}
	normalized, err := compose.Normalize(parsed, compose.NormalizeOptions{
		ComposePath:       sourcePath,
		ProjectDir:        projectDir,
		SourceCredentials: compose.SourceCredentialsResolved,
	})
	if err != nil {
		return projects.NormalizedProject{}, []projects.ValidationIssue{validationIssueFromProto(IssueFromComposeError(err))}, nil
	}
	hash, err := normalized.Hash()
	if err != nil {
		return projects.NormalizedProject{}, nil, fmt.Errorf("hash project spec: %w", err)
	}
	result := projects.NormalizedProject{
		Spec:       normalized,
		SpecHash:   hash,
		SourcePath: sourcePath,
	}
	submittedHash = strings.TrimSpace(submittedHash)
	if submittedHash != "" && submittedHash != hash {
		return result, []projects.ValidationIssue{{
			Path:    "submitted_spec_hash",
			Message: fmt.Sprintf("submitted spec hash %s does not match normalized spec hash %s", submittedHash, hash),
			Reason:  apierror.ReasonProjectSpecInvalid,
		}}, nil
	}
	return result, nil, nil
}

func parseProjectRequest(spec *agentcomposev2.ProjectSpec) (*compose.ProjectSpec, []projects.ValidationIssue, error) {
	if spec == nil {
		return nil, []projects.ValidationIssue{{Path: "spec", Message: "project spec is required", Reason: apierror.ReasonProjectSpecInvalid}}, nil
	}
	parsed, protoIssues := ProjectSpecFromProto(spec)
	protoIssues = append(protoIssues, LegacyNetworkProtocolIssues(spec.GetAgents())...)
	if len(protoIssues) > 0 {
		return nil, validationIssuesFromProto(protoIssues), nil
	}
	return parsed, nil, nil
}

func applyProjectResponse(applied ProjectApplyResult) *agentcomposev2.ApplyProjectResponse {
	result := applied.Result
	spec := normalizedSpecToProto(result.RevisionSpec)
	resp := &agentcomposev2.ApplyProjectResponse{
		Changes:         projectChangesToProto(result.Changes),
		Issues:          validationIssuesToProto(result.Issues),
		Applied:         result.Applied,
		Unchanged:       result.Unchanged,
		Effect:          EffectToProto(result.Effect),
		NetworkPolicies: NetworkPolicyReportsToProto(applied.NetworkPolicies),
	}
	if strings.TrimSpace(result.Project.ID) != "" {
		resp.Project = ProjectToProto(result.Project, spec, result.Agents, result.Schedulers)
	}
	if strings.TrimSpace(result.Revision.ProjectID) != "" {
		resp.Revision = ProjectRevisionToProto(result.Revision, spec)
	}
	return resp
}

func normalizedSpecToProto(spec *compose.NormalizedProjectSpec) *agentcomposev2.ProjectSpec {
	if spec == nil {
		return nil
	}
	return ProjectSpecToProtoRedacted(spec)
}

func validationIssuesFromProto(items []*agentcomposev2.ProjectValidationIssue) []projects.ValidationIssue {
	issues := make([]projects.ValidationIssue, 0, len(items))
	for _, item := range items {
		issues = append(issues, validationIssueFromProto(item))
	}
	return issues
}

func validationIssueFromProto(item *agentcomposev2.ProjectValidationIssue) projects.ValidationIssue {
	if item == nil {
		return projects.ValidationIssue{}
	}
	severity := projects.ValidationSeverityError
	if item.GetSeverity() == agentcomposev2.ProjectValidationSeverity_PROJECT_VALIDATION_SEVERITY_WARNING {
		severity = projects.ValidationSeverityWarning
	}
	reason := ReasonFromProto(item.GetReason())
	if reason == apierror.ReasonUnspecified && severity == projects.ValidationSeverityError {
		reason = apierror.ReasonProjectSpecInvalid
	}
	return projects.ValidationIssue{Severity: severity, Path: item.GetPath(), Message: item.GetMessage(), Reason: reason}
}

func validationIssuesToProto(items []projects.ValidationIssue) []*agentcomposev2.ProjectValidationIssue {
	issues := make([]*agentcomposev2.ProjectValidationIssue, 0, len(items))
	for _, item := range items {
		issue := ProjectValidationIssue(item.Path, item.Message)
		if item.Severity == projects.ValidationSeverityWarning {
			issue.Severity = agentcomposev2.ProjectValidationSeverity_PROJECT_VALIDATION_SEVERITY_WARNING
		}
		reason := item.Reason
		if reason == apierror.ReasonUnspecified && item.Severity != projects.ValidationSeverityWarning {
			// The proto contract requires a reason on error-severity issues;
			// an unspecified reason is the spec-invalid default.
			reason = apierror.ReasonProjectSpecInvalid
		}
		issue.Reason = ReasonToProto(reason)
		issues = append(issues, issue)
	}
	return issues
}

func projectChangesToProto(changes []projects.Change) []*agentcomposev2.ProjectChange {
	items := make([]*agentcomposev2.ProjectChange, 0, len(changes))
	for _, change := range changes {
		items = append(items, &agentcomposev2.ProjectChange{
			Action:       projectChangeActionToProto(change.Action),
			ResourceType: change.ResourceType,
			ResourceId:   change.ResourceID,
			Name:         change.Name,
			Message:      change.Message,
		})
	}
	return items
}

func projectChangeActionToProto(action string) agentcomposev2.ProjectChangeAction {
	switch action {
	case projects.ChangeActionCreated:
		return agentcomposev2.ProjectChangeAction_PROJECT_CHANGE_ACTION_CREATED
	case projects.ChangeActionUpdated:
		return agentcomposev2.ProjectChangeAction_PROJECT_CHANGE_ACTION_UPDATED
	case projects.ChangeActionRemoved:
		return agentcomposev2.ProjectChangeAction_PROJECT_CHANGE_ACTION_REMOVED
	case projects.ChangeActionUnchanged:
		return agentcomposev2.ProjectChangeAction_PROJECT_CHANGE_ACTION_UNCHANGED
	default:
		return agentcomposev2.ProjectChangeAction_PROJECT_CHANGE_ACTION_UNSPECIFIED
	}
}
