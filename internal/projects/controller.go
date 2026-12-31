package projects

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/capability"
	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/images"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

var (
	ErrInvalidRequest = errors.New("invalid project request")
	// ErrRevisionConflict reports a stale apply: a concurrent apply committed a
	// newer revision, or the expected spec hash no longer matches. Nothing from
	// the stale apply is visible, so the caller should reload and retry.
	ErrRevisionConflict = errors.New("project revision conflict")
	ErrUnavailable      = errors.New("project dependency unavailable")
	ErrUnimplemented    = errors.New("project operation unimplemented")
	// ErrVolumeNotFound reports an external volume the caller declared but
	// that does not exist. ErrVolumeUnavailable reports a volume operation the
	// backend could not complete.
	ErrVolumeNotFound    = errors.New("project volume not found")
	ErrVolumeUnavailable = errors.New("project volume unavailable")
)

type ValidationIssue struct {
	Severity ValidationSeverity
	Path     string
	Message  string
	// Reason is the stable machine-readable category. It is required for
	// error-severity issues and may stay UNSPECIFIED for warnings.
	Reason apierror.Reason
}

type ValidationSeverity string

const (
	ValidationSeverityError   ValidationSeverity = "error"
	ValidationSeverityWarning ValidationSeverity = "warning"
)

func HasValidationErrors(issues []ValidationIssue) bool {
	for _, issue := range issues {
		if issue.Severity != ValidationSeverityWarning {
			return true
		}
	}
	return false
}

type CapabilityGatewaySource interface {
	GetCapabilityGateway(context.Context) (domain.CapabilityGatewaySettings, error)
}

type NormalizedProject struct {
	Spec       *compose.NormalizedProjectSpec
	SpecHash   string
	SourcePath string
}

type ControllerStore interface {
	GetProject(context.Context, string) (domain.ProjectRecord, error)
	GetProjectIfExists(context.Context, string, bool) (domain.ProjectRecord, bool, error)
	ListProjects(context.Context, domain.ProjectListOptions) (domain.ProjectListResult, error)
	UpsertProject(context.Context, domain.ProjectRecord) (domain.ProjectRecord, error)
	MarkProjectRemoved(context.Context, string) (domain.ProjectRecord, error)
	AppendProjectRevision(context.Context, domain.ProjectRevisionRecord) (domain.ProjectRevisionRecord, bool, error)
	CommitProjectApply(context.Context, ProjectApplyCommit) (ProjectApplyResult, error)
	GetProjectRevision(context.Context, string, int64) (domain.ProjectRevisionRecord, error)
	GetProjectAgent(context.Context, string, string) (domain.ProjectAgentRecord, error)
	ListProjectAgents(context.Context, string) ([]domain.ProjectAgentRecord, error)
	ListProjectSchedulers(context.Context, string) ([]domain.ProjectSchedulerRecord, error)
	ReconcileSchedulerStore
	DownStore
}

type SandboxStore interface {
	DownSandboxStore
}

type SchedulerValidator interface {
	Validate(ctx context.Context, runtime, script string) (schedulers.SchedulerValidationResult, error)
	Refresh(ctx context.Context) error
}

type VolumeManager interface {
	Lookup(ctx context.Context, nameOrID string) (domain.VolumeRecord, bool, error)
	Ensure(ctx context.Context, item domain.VolumeRecord) (domain.VolumeRecord, bool, error)
	Inspect(ctx context.Context, nameOrID string) (domain.VolumeRecord, error)
	ListProjectVolumes(ctx context.Context, projectID string) (map[string]domain.VolumeRecord, error)
	RemoveProjectVolumes(ctx context.Context, projectID string) error
}

type Controller struct {
	config     *appconfig.Config
	store      ControllerStore
	sandboxes  SandboxStore
	images     images.Backend
	schedulers SchedulerValidator
	volumes    VolumeManager
	gateway    CapabilityGatewaySource
	stop       func(context.Context, *domain.Sandbox) error
	admit      func(context.Context, *compose.NormalizedProjectSpec) error
	lifecycle  projectLifecycleGates
}

type ControllerDependencies struct {
	Config      *appconfig.Config
	Store       ControllerStore
	Sandboxes   SandboxStore
	Images      images.Backend
	Schedulers  SchedulerValidator
	Volumes     VolumeManager
	Gateway     CapabilityGatewaySource
	StopSandbox func(context.Context, *domain.Sandbox) error
	// Admit checks a normalized candidate before applyProject writes any state.
	// The application layer composes it for policy that the compose domain does
	// not own; a returned error aborts the apply before a project or revision is
	// persisted.
	Admit func(context.Context, *compose.NormalizedProjectSpec) error
}

func NewController(deps ControllerDependencies) *Controller {
	return &Controller{
		config:     deps.Config,
		store:      deps.Store,
		sandboxes:  deps.Sandboxes,
		images:     deps.Images,
		schedulers: deps.Schedulers,
		volumes:    deps.Volumes,
		gateway:    deps.Gateway,
		stop:       deps.StopSandbox,
		admit:      deps.Admit,
	}
}

type ValidateResult struct {
	Valid    bool
	Issues   []ValidationIssue
	SpecHash string
}

func (c *Controller) ValidateProject(ctx context.Context, normalized NormalizedProject, issues []ValidationIssue) (ValidateResult, error) {
	if HasValidationErrors(issues) {
		return ValidateResult{Valid: false, Issues: issues, SpecHash: normalized.SpecHash}, nil
	}
	if normalized.Spec == nil {
		return ValidateResult{Valid: false, Issues: []ValidationIssue{{Path: "spec", Message: "project spec is required"}}}, nil
	}
	deploymentIssues := c.validateDeploymentPolicy(normalized)
	deploymentIssues = append(deploymentIssues, c.validateProjectAgentDefinitions(normalized)...)
	if HasValidationErrors(deploymentIssues) {
		return ValidateResult{Valid: false, Issues: appendValidationIssues(issues, deploymentIssues...), SpecHash: normalized.SpecHash}, nil
	}
	volumeIssues, err := c.validateProjectVolumes(ctx, normalized)
	if err != nil {
		return ValidateResult{}, err
	}
	if HasValidationErrors(volumeIssues) {
		return ValidateResult{Valid: false, Issues: appendValidationIssues(issues, append(deploymentIssues, volumeIssues...)...), SpecHash: normalized.SpecHash}, nil
	}
	schedulerIssues := c.validateSchedulers(ctx, normalized)
	if HasValidationErrors(schedulerIssues) {
		return ValidateResult{Valid: false, Issues: appendValidationIssues(issues, append(deploymentIssues, schedulerIssues...)...), SpecHash: normalized.SpecHash}, nil
	}
	warnings, err := c.capabilityGatewayWarnings(ctx, normalized.Spec)
	if err != nil {
		return ValidateResult{}, err
	}
	warnings = append(warnings, llmCredentialWarnings(normalized.Spec)...)
	allIssues := appendValidationIssues(issues, deploymentIssues...)
	allIssues = append(allIssues, warnings...)
	return ValidateResult{Valid: true, Issues: allIssues, SpecHash: normalized.SpecHash}, nil
}

// appendValidationIssues returns a new slice so callers never mutate the
// caller-owned issues slice or another result's issue list.
func appendValidationIssues(issues []ValidationIssue, more ...ValidationIssue) []ValidationIssue {
	combined := make([]ValidationIssue, 0, len(issues)+len(more))
	combined = append(combined, issues...)
	return append(combined, more...)
}

type ApplyRequest struct {
	Normalized NormalizedProject
	Issues     []ValidationIssue
	DryRun     bool
}

type ApplyResult struct {
	Project      domain.ProjectRecord
	Revision     domain.ProjectRevisionRecord
	Agents       []domain.ProjectAgentRecord
	Schedulers   []domain.ProjectSchedulerRecord
	Changes      []Change
	Issues       []ValidationIssue
	Applied      bool
	Unchanged    bool
	RevisionSpec *compose.NormalizedProjectSpec
	// Effect describes what the response channel can promise when Applied is
	// false. UNSPECIFIED means the daemon did not classify it; clients must
	// treat that as UNKNOWN.
	Effect apierror.Effect
}

func (c *Controller) ApplyProject(ctx context.Context, req ApplyRequest) (ApplyResult, error) {
	return c.applyProject(ctx, req, false)
}

type PatchRequest struct {
	Project                 ProjectRef
	ExpectedCurrentSpecHash string
	Spec                    *compose.ProjectSpec
	Issues                  []ValidationIssue
	DryRun                  bool
}

func (c *Controller) PatchProject(ctx context.Context, req PatchRequest) (ApplyResult, error) {
	if HasValidationErrors(req.Issues) {
		return ApplyResult{Issues: req.Issues, Effect: apierror.EffectNotApplied}, nil
	}
	if c.store == nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("patch project: config store is required"))
	}
	expectedHash := strings.TrimSpace(req.ExpectedCurrentSpecHash)
	if expectedHash == "" {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("%w: expected current spec hash is required", ErrInvalidRequest))
	}
	project, err := c.resolveProjectRef(ctx, req.Project, false)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(err)
	}
	release, err := c.lifecycle.acquire(ctx, project.Name)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("patch project %s: wait for lifecycle operation: %w", project.Name, err))
	}
	defer release()
	project, err = c.resolveProjectRef(ctx, ProjectRefByID(project.ID), false)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(err)
	}
	if project.CurrentRevision <= 0 {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("%w: project %s has no current revision", ErrInvalidRequest, project.Name))
	}
	revision, err := c.store.GetProjectRevision(ctx, project.ID, project.CurrentRevision)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("patch project %s: load current revision: %w", project.Name, err))
	}
	if expectedHash != revision.SpecHash {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("%w: expected spec hash %s does not match current spec hash %s", ErrRevisionConflict, expectedHash, revision.SpecHash))
	}
	current, err := compose.ParseCanonicalJSON([]byte(revision.SpecJSON))
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("patch project %s: parse current revision: %w", project.Name, err))
	}
	if req.Spec == nil {
		return ApplyResult{Issues: []ValidationIssue{{Path: "spec", Message: "project spec is required", Reason: apierror.ReasonProjectSpecInvalid}}, RevisionSpec: current, Effect: apierror.EffectNotApplied}, nil
	}
	if strings.TrimSpace(req.Spec.Name) != project.Name {
		return ApplyResult{Issues: []ValidationIssue{{Path: "spec.name", Message: "project name cannot be changed by PatchProject", Reason: apierror.ReasonProjectSpecInvalid}}, RevisionSpec: current, Effect: apierror.EffectNotApplied}, nil
	}
	restored, restoreIssues, err := RestoreProjectSecrets(current, req.Spec)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("patch project %s: restore secrets: %w", project.Name, err))
	}
	if HasValidationErrors(restoreIssues) {
		return ApplyResult{Issues: restoreIssues, RevisionSpec: current, Effect: apierror.EffectNotApplied}, nil
	}
	normalizedSpec, err := compose.Normalize(restored, compose.NormalizeOptions{
		ComposePath:       project.SourcePath,
		SourceCredentials: compose.SourceCredentialsResolved,
	})
	if err != nil {
		var validationErr *compose.ValidationError
		if errors.As(err, &validationErr) {
			return ApplyResult{Issues: []ValidationIssue{{Path: validationErr.Path, Message: validationErr.Message, Reason: apierror.ReasonProjectSpecInvalid}}, RevisionSpec: current, Effect: apierror.EffectNotApplied}, nil
		}
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("patch project %s: normalize candidate: %w", project.Name, err))
	}
	specHash, err := normalizedSpec.Hash()
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("patch project %s: hash candidate: %w", project.Name, err))
	}
	return c.applyProject(ctx, ApplyRequest{
		Normalized: NormalizedProject{Spec: normalizedSpec, SpecHash: specHash, SourcePath: project.SourcePath},
		Issues:     req.Issues,
		DryRun:     req.DryRun,
	}, true)
}

//nolint:funlen // orchestrates project/agent/workspace/volume reconciliation with heavily shared mutable state and many partial-result early returns; a forced split would move state between functions rather than reduce complexity.
func (c *Controller) applyProject(ctx context.Context, req ApplyRequest, lifecycleHeld bool) (ApplyResult, error) {
	normalized := req.Normalized
	if HasValidationErrors(req.Issues) {
		return ApplyResult{Issues: req.Issues, RevisionSpec: normalized.Spec, Effect: apierror.EffectNotApplied}, nil
	}
	if c.store == nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("apply project: config store is required"))
	}
	project, err := NewRecordFromSpec(normalized.Spec, normalized.SourcePath)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("%w: apply project: %w", ErrInvalidRequest, err))
	}
	deploymentIssues := c.validateDeploymentPolicy(normalized)
	deploymentIssues = append(deploymentIssues, c.validateProjectAgentDefinitions(normalized)...)
	if HasValidationErrors(deploymentIssues) {
		return ApplyResult{Issues: appendValidationIssues(req.Issues, deploymentIssues...), RevisionSpec: normalized.Spec, Effect: apierror.EffectNotApplied}, nil
	}
	baseIssues := appendValidationIssues(req.Issues, deploymentIssues...)
	// Admit before any write: a candidate the daemon-wide policy refuses must
	// not leave a project or revision behind.
	if c.admit != nil {
		if err := c.admit(ctx, normalized.Spec); err != nil {
			return ApplyResult{}, apierror.NotApplied(err)
		}
	}
	release := func() {}
	if !lifecycleHeld {
		release, err = c.lifecycle.acquire(ctx, project.Name)
		if err != nil {
			return ApplyResult{}, apierror.NotApplied(fmt.Errorf("apply project %s: wait for lifecycle operation: %w", normalized.Spec.Name, err))
		}
	}
	defer release()
	existingByName, nameFound, err := c.projectByNameIfExists(ctx, project.Name)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("apply project %s: resolve existing name: %w", normalized.Spec.Name, err))
	}
	if nameFound {
		project.ID = existingByName.ID
		project.ShortID = existingByName.ShortID
	}
	volumePlans, err := c.planProjectVolumes(ctx, project, normalized.Spec)
	if err != nil {
		if issue, ok := projectVolumeValidationIssue(err); ok {
			return ApplyResult{Issues: appendValidationIssues(baseIssues, issue), RevisionSpec: normalized.Spec, Effect: apierror.EffectNotApplied}, nil
		}
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("apply project %s: %w", normalized.Spec.Name, err))
	}
	if issues := c.validateSchedulers(ctx, normalized); len(issues) > 0 {
		return ApplyResult{Issues: appendValidationIssues(baseIssues, issues...), RevisionSpec: normalized.Spec, Effect: apierror.EffectNotApplied}, nil
	}
	warnings, err := c.capabilityGatewayWarnings(ctx, normalized.Spec)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(err)
	}
	warnings = append(warnings, llmCredentialWarnings(normalized.Spec)...)
	agentRecords, agentDefinitions, schedulerRecords, _, err := c.projectArtifacts(ctx, project, 0, normalized)
	if err != nil {
		return ApplyResult{}, apierror.NotApplied(fmt.Errorf("%w: apply project %s: %w", ErrInvalidRequest, normalized.Spec.Name, err))
	}
	if req.DryRun {
		return ApplyResult{
			Project:      project,
			Revision:     domain.ProjectRevisionRecord{ProjectID: project.ID, SpecHash: normalized.SpecHash},
			Agents:       agentRecords,
			Schedulers:   schedulerRecords,
			Changes:      dryRunChanges(project, agentRecords, agentDefinitions, schedulerRecords),
			Applied:      false,
			Issues:       append(appendValidationIssues(baseIssues), warnings...),
			RevisionSpec: normalized.Spec,
			Effect:       apierror.EffectNotApplied,
		}, nil
	}
	if err := images.EnsureProjectAgentImages(ctx, c.config, c.images, images.ProjectAgentImagesRequest{
		ProjectName: normalized.Spec.Name,
		Agents:      agentRecords,
	}); err != nil {
		// Image ensure happens before the first write. A not-found or invalid
		// reference proves nothing was pulled — but only when it is the first
		// agent to fail: once an earlier agent was ensured successfully, that
		// ensure may already have pulled its image into the local cache, so the
		// failure can no longer prove NOT_APPLIED. A pull may also have been
		// interrupted mid-transfer (leaving partial layers). Those stay
		// UNKNOWN, matching the image service's write mapper.
		applyErr := fmt.Errorf("%w: apply project %s: %w", ErrUnavailable, normalized.Spec.Name, err)
		if !errors.Is(err, images.ErrImageEnsurePartial) &&
			(errors.Is(err, images.ErrImageNotFound) || errors.Is(err, images.ErrInvalidReference)) {
			applyErr = apierror.NotApplied(applyErr)
		}
		return ApplyResult{}, applyErr
	}
	volumeLinks, err := c.prepareProjectVolumes(ctx, project.ID, volumePlans)
	if err != nil {
		// A volume may already have been created before the failure, so this
		// is not proof that nothing happened: no NotApplied marker.
		return ApplyResult{}, fmt.Errorf("apply project %s: %w", normalized.Spec.Name, err)
	}

	existingProject, projectFound, err := c.store.GetProjectIfExists(ctx, project.ID, true)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("apply project %s: load existing project: %w", normalized.Spec.Name, err)
	}
	specJSON, err := normalized.Spec.MarshalCanonicalJSON(false)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("apply project %s: marshal project spec: %w", normalized.Spec.Name, err)
	}
	// project_revision references project, so the row must exist before the
	// revision is reserved. Leave spec_hash empty here: the commit advances the
	// hash together with the pointer, so a failed apply cannot report a hash
	// that belongs to no visible revision.
	if _, err := c.store.UpsertProject(ctx, domain.ProjectRecord{
		ID:         project.ID,
		Name:       project.Name,
		SourcePath: project.SourcePath,
		SourceJSON: project.SourceJSON,
	}); err != nil {
		return ApplyResult{}, fmt.Errorf("apply project %s: ensure project row: %w", normalized.Spec.Name, err)
	}
	// Reserve the revision first. Its pointer stays on the previous revision
	// until CommitProjectApply writes every child and the pointer in one
	// transaction, so a crash can never expose a revision whose agents or
	// schedulers were only partly written. A revision that never reaches that
	// commit stays invisible: every read joins the project row on
	// current_revision.
	revision, revisionCreated, err := c.store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID,
		SpecHash:  normalized.SpecHash,
		SpecJSON:  string(specJSON),
	})
	if err != nil {
		return ApplyResult{}, fmt.Errorf("apply project %s: save revision: %w", normalized.Spec.Name, err)
	}
	// Reflect the revision the commit will persist so the change report compares
	// like for like with the stored project.
	project.CurrentRevision = revision.Revision

	agentRecords, agentDefinitions, schedulerRecords, schedulerDefinitions, err := c.projectArtifacts(ctx, project, revision.Revision, normalized)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("%w: apply project %s: %w", ErrInvalidRequest, normalized.Spec.Name, err)
	}
	changes := applyChanges(applyChangesInput{
		Project:         project,
		Existing:        existingProject,
		Found:           projectFound,
		Revision:        revision,
		RevisionCreated: revisionCreated,
	})
	agentsUnchanged := true
	agentActions := make(map[string]string, len(agentRecords))
	for _, agent := range agentRecords {
		existingAgent, found, err := c.getProjectAgentIfExists(ctx, project.ID, agent.AgentName)
		if err != nil {
			return ApplyResult{}, fmt.Errorf("apply project %s: load agent %s: %w", normalized.Spec.Name, agent.AgentName, err)
		}
		action := ProjectAgentChangeAction(existingAgent, found, agent)
		agentActions[agent.ID] = action
		if action != ChangeActionUnchanged {
			agentsUnchanged = false
		}
		changes = append(changes, Change{
			Action:       action,
			ResourceType: "project_agent",
			ResourceID:   agent.ID,
			Name:         agent.AgentName,
		})
	}
	// Keep the historical change-report shape while project_agent and the
	// immutable revision now own identity and runtime configuration.
	for _, definition := range agentDefinitions {
		action := agentActions[definition.ID]
		if action == "" {
			action = ChangeActionUnchanged
		}
		changes = append(changes, Change{
			Action:       action,
			ResourceType: "agent_definition",
			ResourceID:   definition.ID,
			Name:         definition.Name,
		})
	}
	// Plan the scheduler writes without touching the store: the commit below
	// applies them in the same transaction as the revision pointer, so a crash
	// can never leave a scheduler disabled while the spec asked for it enabled.
	plan, err := PlanSchedulerReconcile(ctx, c.store, ReconcileSchedulersRequest{
		Project:     project,
		Schedulers:  schedulerRecords,
		Definitions: schedulerDefinitions,
	})
	changes = append(changes, plan.Changes...)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("apply project %s: plan schedulers: %w", normalized.Spec.Name, err)
	}
	if !plan.Unchanged {
		agentsUnchanged = false
	}

	committed, err := c.store.CommitProjectApply(ctx, ProjectApplyCommit{
		Project:      project,
		Revision:     revision.Revision,
		Agents:       agentRecords,
		VolumeLinks:  volumeLinks,
		Schedulers:   plan.Writes,
		SchedulerIDs: schedulerRecordIDs(schedulerRecords),
	})
	if err != nil {
		if errors.Is(err, ErrRevisionConflict) {
			// A concurrent apply committed a newer revision, so this commit
			// rolled back and changed none of the project state. Report a
			// retryable conflict instead of a silent success: the caller must
			// reload the project and apply again.
			return ApplyResult{}, apierror.NotApplied(fmt.Errorf("apply project %s: %w", normalized.Spec.Name, err))
		}
		return ApplyResult{}, fmt.Errorf("apply project %s: commit apply: %w", normalized.Spec.Name, err)
	}
	if err := c.refreshSchedulers(ctx); err != nil {
		// The project, revision, agents, and schedulers are durable; only the
		// in-memory scheduler controller is stale. Report UNKNOWN so the caller
		// knows the apply landed but the runtime view may lag until the next
		// refresh.
		return ApplyResult{
			Project:      committed.Project,
			Revision:     revision,
			Agents:       committed.Agents,
			Schedulers:   committed.Schedulers,
			Changes:      changes,
			Issues:       append(append(appendValidationIssues(baseIssues), warnings...), ValidationIssue{Path: "reconcile.schedulers", Message: fmt.Sprintf("apply project %s: %v", normalized.Spec.Name, err), Reason: apierror.ReasonSchedulerReconcileFailed}),
			Applied:      true,
			Unchanged:    false,
			RevisionSpec: normalized.Spec,
			Effect:       apierror.EffectUnknown,
		}, nil
	}
	return ApplyResult{
		Project:      committed.Project,
		Revision:     revision,
		Agents:       committed.Agents,
		Schedulers:   committed.Schedulers,
		Changes:      changes,
		Issues:       append(appendValidationIssues(baseIssues), warnings...),
		Applied:      true,
		Unchanged:    projectFound && !revisionCreated && ProjectRecordUnchanged(existingProject, committed.Project) && agentsUnchanged,
		RevisionSpec: normalized.Spec,
	}, nil
}

func (c *Controller) projectByNameIfExists(ctx context.Context, name string) (domain.ProjectRecord, bool, error) {
	project, err := c.resolveProjectRef(ctx, ProjectRefByName(name), true)
	if err == nil {
		return project, true, nil
	}
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ProjectRecord{}, false, nil
	}
	return domain.ProjectRecord{}, false, err
}

func (c *Controller) capabilityGatewayWarnings(ctx context.Context, spec *compose.NormalizedProjectSpec) ([]ValidationIssue, error) {
	if c.gateway == nil || !usesGlobalCapabilityGateway(spec) {
		return nil, nil
	}
	settings, err := c.gateway.GetCapabilityGateway(ctx)
	if err != nil {
		return nil, fmt.Errorf("check global OctoBus configuration: %w", err)
	}
	if strings.TrimSpace(settings.Addr) != "" {
		return nil, nil
	}
	return []ValidationIssue{{
		Severity: ValidationSeverityWarning,
		Path:     "agents.capset_ids",
		Message:  "unqualified capset IDs require the daemon global OctoBus, but it is not configured",
	}}, nil
}

func usesGlobalCapabilityGateway(spec *compose.NormalizedProjectSpec) bool {
	if spec == nil {
		return false
	}
	for _, agent := range spec.Agents {
		for _, declaration := range agent.CapsetIDs {
			parsed, err := capability.ParseCapsetDeclaration(declaration)
			if err == nil && !parsed.Qualified() {
				return true
			}
		}
	}
	return false
}

type RemoveRequest struct {
	Project       ProjectRef
	RemoveHistory bool
}

type RemoveResult struct {
	Project    domain.ProjectRecord
	Agents     []domain.ProjectAgentRecord
	Schedulers []domain.ProjectSchedulerRecord
	Changes    []Change
	// Effect and Reason are set when a cleanup failure was tolerated: the
	// schedulers were disabled and some sandboxes may remain, but the project
	// record was not marked removed. They stay UNSPECIFIED when the project
	// was removed cleanly.
	Effect apierror.Effect
	Reason apierror.Reason
}

func (c *Controller) RemoveProject(ctx context.Context, req RemoveRequest) (RemoveResult, error) {
	if c.store == nil {
		return RemoveResult{}, apierror.NotApplied(fmt.Errorf("config store is required"))
	}
	if req.RemoveHistory {
		return RemoveResult{}, apierror.NotApplied(ErrUnimplemented)
	}
	project, err := c.resolveProjectRef(ctx, req.Project, true)
	if err != nil {
		return RemoveResult{}, apierror.NotApplied(err)
	}
	release, err := c.lifecycle.acquire(ctx, project.Name)
	if err != nil {
		return RemoveResult{}, apierror.NotApplied(fmt.Errorf("remove project %s: wait for lifecycle operation: %w", project.Name, err))
	}
	defer release()
	project, err = c.resolveProjectRef(ctx, ProjectRefByID(project.ID), true)
	if err != nil {
		return RemoveResult{}, apierror.NotApplied(err)
	}
	downChanges, err := DownProject(ctx, project, DownOptions{
		Store:             c.store,
		Sandboxes:         c.sandboxes,
		RefreshSchedulers: c.refreshSchedulers,
		StopSandbox:       c.stop,
	})
	changes := downChangesToChanges(downChanges)
	if err != nil {
		// Disabling schedulers or stopping sandboxes may already have
		// happened, so this is not proof that nothing changed.
		return RemoveResult{Project: project, Changes: changes}, err
	}
	if DownChangesHaveFailures(downChanges) {
		agents, listAgentsErr := c.store.ListProjectAgents(ctx, project.ID)
		if listAgentsErr != nil {
			return RemoveResult{Project: project, Changes: changes}, listAgentsErr
		}
		schedulers, listSchedulersErr := c.store.ListProjectSchedulers(ctx, project.ID)
		if listSchedulersErr != nil {
			return RemoveResult{Project: project, Agents: agents, Changes: changes}, listSchedulersErr
		}
		return RemoveResult{
			Project:    project,
			Agents:     agents,
			Schedulers: schedulers,
			Changes:    changes,
			Effect:     apierror.EffectUnknown,
			// DownChangesHaveFailures currently tolerates only a sandbox stop
			// failure (scheduler disable failures return a hard error above),
			// so ReasonSandboxStopFailed is exact. Revisit this reason if another
			// cleanup class is ever added to the tolerated branch.
			Reason: apierror.ReasonSandboxStopFailed,
		}, nil
	}
	if project.RemovedAt.IsZero() {
		removedProject, err := c.store.MarkProjectRemoved(ctx, project.ID)
		if err != nil {
			return RemoveResult{Project: project, Changes: changes}, err
		}
		project = removedProject
		changes = append(changes, Change{
			Action:       ChangeActionRemoved,
			ResourceType: "project",
			ResourceID:   project.ID,
			Name:         project.Name,
			Message:      "removed by project down",
		})
	}
	if c.volumes != nil {
		if err := c.volumes.RemoveProjectVolumes(ctx, project.ID); err != nil {
			return RemoveResult{Project: project, Changes: changes}, err
		}
	}
	agents, err := c.store.ListProjectAgents(ctx, project.ID)
	if err != nil {
		return RemoveResult{}, err
	}
	schedulers, err := c.store.ListProjectSchedulers(ctx, project.ID)
	if err != nil {
		return RemoveResult{}, err
	}
	return RemoveResult{Project: project, Agents: agents, Schedulers: schedulers, Changes: changes}, nil
}

func (c *Controller) ResolveProjectRef(ctx context.Context, ref ProjectRef) (domain.ProjectRecord, error) {
	return c.resolveProjectRef(ctx, ref, false)
}

func (c *Controller) resolveProjectRef(ctx context.Context, ref ProjectRef, includeRemoved bool) (domain.ProjectRecord, error) {
	if c.store == nil {
		return domain.ProjectRecord{}, fmt.Errorf("config store is required")
	}
	if !includeRemoved {
		return ResolveProjectRef(ctx, c.store, ref)
	}
	value := strings.TrimSpace(ref.value)
	if value == "" {
		return domain.ProjectRecord{}, domain.ClassifyError(domain.ErrRequired, "project selector is required", nil)
	}
	if ref.kind == projectRefID {
		project, found, err := c.store.GetProjectIfExists(ctx, value, true)
		if err != nil {
			return domain.ProjectRecord{}, err
		}
		if found {
			return project, nil
		}
		return domain.ProjectRecord{}, domain.ResourceError(domain.ErrNotFound, "project", value, fmt.Sprintf("project %s not found", value), sql.ErrNoRows)
	}
	query := value
	projectValue := func(project domain.ProjectRecord) string { return project.Name }
	selectorName := "name"
	if ref.kind == projectRefSourcePath {
		query = NormalizeProjectSourcePath(value)
		projectValue = func(project domain.ProjectRecord) string {
			return NormalizeProjectSourcePath(project.SourcePath)
		}
		selectorName = "source path"
	} else if ref.kind != projectRefName {
		return domain.ProjectRecord{}, domain.ClassifyError(domain.ErrRequired, "project selector is required", nil)
	}
	return resolveProjectByExactMatch(ctx, c.store, exactMatchRequest{
		Value:          query,
		IncludeRemoved: true,
		SelectorName:   selectorName,
		FieldValue:     projectValue,
	})
}

func (c *Controller) projectArtifacts(ctx context.Context, project domain.ProjectRecord, revision int64, normalized NormalizedProject) ([]domain.ProjectAgentRecord, []domain.AgentDefinition, []domain.ProjectSchedulerRecord, []domain.Scheduler, error) {
	spec := normalized.Spec
	agentRecords, err := NewAgentRecordsFromSpec(project.ID, revision, spec)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	agentDefinitions, err := NewAgentDefinitionsFromSpec(project, revision, spec)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	schedulerRecords, schedulerDefinitions, err := c.projectSchedulersFromSpec(ctx, project, revision, spec)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	syncProjectAgentSchedulerState(agentRecords, schedulerRecords)
	return agentRecords, agentDefinitions, schedulerRecords, schedulerDefinitions, nil
}

func (c *Controller) projectSchedulersFromSpec(ctx context.Context, project domain.ProjectRecord, revision int64, spec *compose.NormalizedProjectSpec) ([]domain.ProjectSchedulerRecord, []domain.Scheduler, error) {
	builds, err := c.projectSchedulerBuildsFromSpec(ctx, project, revision, spec)
	if err != nil {
		return nil, nil, err
	}
	return SchedulerRecords(builds), SchedulerDefinitions(builds), nil
}

func (c *Controller) projectSchedulerBuildsFromSpec(ctx context.Context, project domain.ProjectRecord, revision int64, spec *compose.NormalizedProjectSpec) ([]SchedulerBuild, error) {
	builds, err := NewSchedulerBuildsFromSpec(project, revision, spec)
	if err != nil {
		return nil, err
	}
	inlineScripts := make(map[string]string, len(spec.Agents))
	for _, agent := range spec.Agents {
		if agent.Scheduler == nil {
			continue
		}
		if agent.Scheduler.HasScript() {
			inlineScripts[agent.Name] = agent.Scheduler.Script
		}
	}
	for i := range builds {
		script := inlineScripts[builds[i].Record.AgentName]
		if strings.TrimSpace(script) == "" {
			continue
		}
		validation, err := c.validateInlineSchedulerScript(ctx, builds[i].Record.AgentName, script)
		if err != nil {
			return nil, err
		}
		builds[i].ValidationTriggers = validation.Triggers
		builds[i].Definition.Triggers = validation.Triggers
		builds[i].Record.TriggerCount = len(validation.Triggers)
	}
	return builds, nil
}

func (c *Controller) validateSchedulers(ctx context.Context, normalized NormalizedProject) []ValidationIssue {
	project, err := NewRecordFromSpec(normalized.Spec, normalized.SourcePath)
	if err != nil {
		return []ValidationIssue{{Path: "spec", Message: err.Error(), Reason: apierror.ReasonProjectSpecInvalid}}
	}
	builds, err := c.projectSchedulerBuildsFromSpec(ctx, project, 0, normalized.Spec)
	if err != nil {
		return []ValidationIssue{projectSchedulerBuildIssue(err)}
	}
	schedulerRecords := SchedulerDefinitions(builds)
	for _, definition := range schedulerRecords {
		if _, err := schedulers.NormalizeScheduler(definition, false); err != nil {
			return []ValidationIssue{{Path: "schedulers." + definition.Summary.AgentName, Message: err.Error(), Reason: apierror.ReasonSchedulerInvalid}}
		}
		for _, trigger := range definition.Triggers {
			if _, err := schedulers.NormalizeSchedulerTrigger(definition.Summary.ID, trigger); err != nil {
				return []ValidationIssue{{Path: "schedulers." + definition.Summary.AgentName + ".triggers", Message: err.Error(), Reason: apierror.ReasonSchedulerInvalid}}
			}
		}
	}
	return nil
}

type projectSchedulerBuildError struct {
	path    string
	message string
	reason  apierror.Reason
}

func (e *projectSchedulerBuildError) Error() string {
	if e.path == "" {
		return e.message
	}
	return e.path + ": " + e.message
}

func (c *Controller) validateInlineSchedulerScript(ctx context.Context, agentName, script string) (schedulers.SchedulerValidationResult, error) {
	path := "agents." + agentName + ".scheduler.script"
	if c == nil || c.schedulers == nil {
		return schedulers.SchedulerValidationResult{}, &projectSchedulerBuildError{path: path, message: "scheduler controller is required to validate scheduler script", reason: apierror.ReasonSchedulerScriptInvalid}
	}
	validation, err := c.schedulers.Validate(ctx, domain.SchedulerRuntimeScheduler, script)
	if err != nil {
		return schedulers.SchedulerValidationResult{}, &projectSchedulerBuildError{path: path, message: err.Error(), reason: apierror.ReasonSchedulerScriptInvalid}
	}
	return validation, nil
}

func projectSchedulerBuildIssue(err error) ValidationIssue {
	var buildErr *projectSchedulerBuildError
	if errors.As(err, &buildErr) {
		reason := buildErr.reason
		if reason == apierror.ReasonUnspecified {
			reason = apierror.ReasonSchedulerInvalid
		}
		return ValidationIssue{Path: buildErr.path, Message: buildErr.message, Reason: reason}
	}
	return ValidationIssue{Path: "schedulers", Message: err.Error(), Reason: apierror.ReasonSchedulerInvalid}
}

func (c *Controller) validateProjectAgentDefinitions(normalized NormalizedProject) []ValidationIssue {
	project, err := NewRecordFromSpec(normalized.Spec, normalized.SourcePath)
	if err != nil {
		return []ValidationIssue{{Path: "spec", Message: err.Error(), Reason: apierror.ReasonProjectSpecInvalid}}
	}
	projectRefs := AgentDefinitionProjectRefs{
		MCPServers:     normalized.Spec.MCPServers,
		OctoBusServers: normalized.Spec.OctoBusServers,
	}
	var issues []ValidationIssue
	for _, agentSpec := range normalized.Spec.Agents {
		path := "agents." + agentSpec.Name
		agent, err := NewAgentDefinitionFromSpec(project, 0, agentSpec, projectRefs)
		if err != nil {
			issues = append(issues, ValidationIssue{Path: path, Message: err.Error(), Reason: apierror.ReasonAgentDefinitionInvalid})
			continue
		}
		if _, err := NormalizeAgentDefinition(agent, true); err != nil {
			issues = append(issues, ValidationIssue{Path: path, Message: err.Error(), Reason: apierror.ReasonAgentDefinitionInvalid})
			continue
		}
		requested := ""
		if agentSpec.Driver != nil {
			requested = agentSpec.Driver.Name
		}
		driver, err := c.config.SelectRuntimeDriver(requested)
		if err != nil {
			if c.deploymentMode().IsKubernetes() && requested != "" {
				// Kubernetes deployment policy reports an explicit driver
				// declaration once; still check the effective Kubernetes
				// runtime's constraints and compilation.
				driver = driverpkg.RuntimeDriverK8s
			} else {
				issues = append(issues, ValidationIssue{Path: path + ".driver", Message: err.Error(), Reason: apierror.ReasonAgentDefinitionInvalid})
				continue
			}
		}
		if invalid := agentSpec.ValidateRuntimeDriver(driver); invalid != nil {
			issues = append(issues, ValidationIssue{Path: invalid.Path, Message: invalid.Message, Reason: apierror.ReasonProjectSpecInvalid})
			continue
		}
		if err := driverpkg.ValidateCompiledRuntimeDriver(driver); err != nil {
			issues = append(issues, ValidationIssue{Path: path + ".driver", Message: err.Error(), Reason: apierror.ReasonAgentDefinitionInvalid})
		}
	}
	return issues
}

func (c *Controller) refreshSchedulers(ctx context.Context) error {
	if c == nil || c.schedulers == nil {
		return nil
	}
	return c.schedulers.Refresh(ctx)
}

func (c *Controller) getProjectAgentIfExists(ctx context.Context, projectID, agentName string) (domain.ProjectAgentRecord, bool, error) {
	agent, err := c.store.GetProjectAgent(ctx, projectID, agentName)
	if err == nil {
		return agent, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProjectAgentRecord{}, false, nil
	}
	return domain.ProjectAgentRecord{}, false, err
}

// applyChangesInput describes the before/after state of a project apply used
// to compute the resulting Change log.
type applyChangesInput struct {
	Project         domain.ProjectRecord
	Existing        domain.ProjectRecord
	Found           bool
	Revision        domain.ProjectRevisionRecord
	RevisionCreated bool
}

func applyChanges(in applyChangesInput) []Change {
	projectAction := ChangeActionCreated
	if in.Found {
		projectAction = ChangeActionUnchanged
		if !ProjectRecordUnchanged(in.Existing, in.Project) {
			projectAction = ChangeActionUpdated
		}
	}
	revisionAction := ChangeActionUnchanged
	if in.RevisionCreated {
		revisionAction = ChangeActionCreated
	}
	return []Change{
		{Action: projectAction, ResourceType: "project", ResourceID: in.Project.ID, Name: in.Project.Name},
		{Action: revisionAction, ResourceType: "project_revision", ResourceID: fmt.Sprintf("%s/%d", in.Revision.ProjectID, in.Revision.Revision), Name: in.Revision.SpecHash},
	}
}

func dryRunChanges(project domain.ProjectRecord, agents []domain.ProjectAgentRecord, agentDefinitions []domain.AgentDefinition, schedulers []domain.ProjectSchedulerRecord) []Change {
	changes := []Change{{Action: ChangeActionCreated, ResourceType: "project", ResourceID: project.ID, Name: project.Name}}
	for _, agent := range agents {
		changes = append(changes, Change{Action: ChangeActionCreated, ResourceType: "project_agent", ResourceID: agent.ID, Name: agent.AgentName})
	}
	for _, agent := range agentDefinitions {
		changes = append(changes, Change{Action: ChangeActionCreated, ResourceType: "agent_definition", ResourceID: agent.ID, Name: agent.Name})
	}
	for _, scheduler := range schedulers {
		changes = append(changes, Change{Action: ChangeActionCreated, ResourceType: "scheduler", ResourceID: scheduler.ID, Name: scheduler.AgentName})
	}
	return changes
}

// schedulerRecordIDs returns every scheduler ID the spec declares, changed or
// not. CommitProjectApply disables enabled schedulers outside this set.
func schedulerRecordIDs(schedulers []domain.ProjectSchedulerRecord) []string {
	ids := make([]string, 0, len(schedulers))
	for _, scheduler := range schedulers {
		ids = append(ids, scheduler.ID)
	}
	return ids
}

func downChangesToChanges(changes []DownChange) []Change {
	result := make([]Change, 0, len(changes))
	for _, change := range changes {
		action := ChangeActionUnchanged
		if change.Action == DownChangeUpdated {
			action = ChangeActionUpdated
		}
		result = append(result, Change{
			Action:       action,
			ResourceType: change.ResourceType,
			ResourceID:   change.ResourceID,
			Name:         change.Name,
			Message:      change.Message,
		})
	}
	return result
}
