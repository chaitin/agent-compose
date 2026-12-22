package app

import (
	"context"
	"fmt"

	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/agentcompose/adapters"
	"github.com/chaitin/agent-compose/pkg/apierror"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	sessionstream "github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
	"github.com/chaitin/agent-compose/pkg/volumes"
)

func NewProjectController(di do.Injector) (*projects.Controller, error) {
	imageBackends := do.MustInvoke[*adapters.ImageBackends](di)
	sessionStore := do.MustInvoke[*sandboxstore.Store](di)
	sandboxDriver := do.MustInvoke[*adapters.SandboxDriver](di)
	streams := do.MustInvoke[*sessionstream.StreamBroker](di)
	config := do.MustInvoke[*appconfig.Config](di)
	return projects.NewController(projects.ControllerDependencies{
		Config:     config,
		Admit:      networkPolicyAdmission(do.MustInvoke[*adapters.SandboxEgressProxy](di), config),
		Store:      do.MustInvoke[*configstore.ConfigStore](di),
		Sandboxes:  sessionStore,
		Images:     imageBackends.Auto,
		Schedulers: do.MustInvoke[*schedulers.Controller](di),
		Volumes:    do.MustInvoke[*volumes.Manager](di),
		Gateway:    do.MustInvoke[*configstore.ConfigStore](di),
		StopSandbox: func(ctx context.Context, session *domain.Sandbox) error {
			return stopProjectSandbox(ctx, stopProjectSandboxDeps{
				SandboxRoot:   do.MustInvoke[*appconfig.Config](di).SandboxRoot,
				Locks:         do.MustInvoke[*sessionstream.LifecycleLocks](di),
				Store:         sessionStore,
				Driver:        sandboxDriver,
				Streams:       streams,
				AccessRevoker: do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
			}, session)
		},
	}), nil
}

type projectSandboxStreams interface {
	PublishSandboxUpdated(*domain.SandboxSummary)
	PublishEventAdded(string, domain.SandboxEvent)
}

// stopProjectSandboxDeps bundles the lifecycle dependencies stopProjectSandbox
// needs, as opposed to session, the sandbox actually being stopped.
type stopProjectSandboxDeps struct {
	OnlyIfIdle    bool
	DetachedRuns  sessionstream.DetachedRunReader
	SandboxRoot   string
	Locks         *sessionstream.LifecycleLocks
	Store         sessionstream.LifecycleStore
	Driver        sessionstream.SandboxDriver
	Streams       projectSandboxStreams
	AccessRevoker sessionstream.SandboxAccessRevoker
}

func stopProjectSandbox(ctx context.Context, deps stopProjectSandboxDeps, session *domain.Sandbox) error {
	if session == nil {
		return nil
	}
	if deps.Store == nil {
		return fmt.Errorf("sandbox store is required")
	}
	lifecycle := sessionstream.Lifecycle{
		Config:        &appconfig.Config{SandboxRoot: deps.SandboxRoot},
		Store:         deps.Store,
		Driver:        deps.Driver,
		AccessRevoker: deps.AccessRevoker,
		Notifier: projectSandboxLifecycleNotifier{
			streams: deps.Streams,
		},
		Locks: deps.Locks, DetachedRuns: deps.DetachedRuns,
	}
	if deps.OnlyIfIdle {
		_, err := lifecycle.StopIfIdle(ctx, session)
		return err
	}
	_, err := lifecycle.StopLoaded(ctx, session)
	return err
}

type projectSandboxLifecycleNotifier struct {
	streams projectSandboxStreams
}

func (n projectSandboxLifecycleNotifier) PublishSandboxUpdated(summary *domain.SandboxSummary) {
	if n.streams != nil {
		n.streams.PublishSandboxUpdated(summary)
	}
}

func (n projectSandboxLifecycleNotifier) PublishEventAdded(sandboxID string, event domain.SandboxEvent) {
	if n.streams != nil {
		n.streams.PublishEventAdded(sandboxID, event)
	}
}

func (projectSandboxLifecycleNotifier) NotifyDashboard(string) {
}

type projectControllerDelegate struct {
	controller *projects.Controller
	// mediation answers whether the engine's own forward proxy will be in a
	// sandbox's traffic path, so the admission report names the mechanism the
	// creation seam would actually install. A nil value reports the driver's own
	// mechanism, which is what a composition without a proxy has.
	mediation sandboxEgressMediation
	config    *appconfig.Config
}

func (d projectControllerDelegate) ValidateProject(ctx context.Context, normalized projects.NormalizedProject, issues []projects.ValidationIssue) (projects.ValidateResult, []driverpkg.AgentNetworkPolicyReport, error) {
	result, err := d.controller.ValidateProject(ctx, normalized, issues)
	if err != nil {
		return projects.ValidateResult{}, nil, err
	}
	reports, err := agentNetworkPolicyReports(normalized.Spec, d.mediation, d.config)
	if err != nil {
		return projects.ValidateResult{}, nil, apierror.NewFailure(apierror.ReasonNetworkPolicyRejected, err)
	}
	return result, reports, nil
}

func (d projectControllerDelegate) ApplyProject(ctx context.Context, req projects.ApplyRequest) (projects.ApplyResult, []driverpkg.AgentNetworkPolicyReport, error) {
	result, err := d.controller.ApplyProject(ctx, req)
	if err != nil {
		return projects.ApplyResult{}, nil, err
	}
	return d.withApplyReports(result)
}

func (d projectControllerDelegate) PatchProject(ctx context.Context, req projects.PatchRequest) (projects.ApplyResult, []driverpkg.AgentNetworkPolicyReport, error) {
	result, err := d.controller.PatchProject(ctx, req)
	if err != nil {
		return projects.ApplyResult{}, nil, err
	}
	return d.withApplyReports(result)
}

func (d projectControllerDelegate) RemoveProject(ctx context.Context, req projects.RemoveRequest) (projects.RemoveResult, error) {
	return d.controller.RemoveProject(ctx, req)
}

// withApplyReports accounts for the declared network policies of the project
// the daemon just accepted. The reports come from the normalized spec the
// revision persisted, so the report describes the project as stored rather than
// the request as submitted.
func (d projectControllerDelegate) withApplyReports(result projects.ApplyResult) (projects.ApplyResult, []driverpkg.AgentNetworkPolicyReport, error) {
	reports, err := agentNetworkPolicyReports(result.RevisionSpec, d.mediation, d.config)
	if err != nil {
		effect := result.Effect
		if effect == apierror.EffectUnspecified {
			effect = apierror.EffectUnknown
		}
		return projects.ApplyResult{}, nil, &apierror.Failure{
			Reason: apierror.ReasonNetworkPolicyRejected,
			Effect: effect,
			Err:    err,
		}
	}
	return result, reports, nil
}
