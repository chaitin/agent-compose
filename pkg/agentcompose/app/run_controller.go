package app

import (
	"context"
	"log/slog"

	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/pkg/agentcompose/adapters"
	"github.com/chaitin/agent-compose/pkg/capabilities"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/dashboard"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runinputs"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
	"github.com/chaitin/agent-compose/pkg/telemetry"
	"github.com/chaitin/agent-compose/pkg/volumes"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

func NewRunController(di do.Injector) (*runs.Controller, error) {
	var dashboardHub runs.DashboardNotifier
	if hub, err := do.Invoke[*dashboard.Hub](di); err == nil {
		dashboardHub = hub
	}
	imageBackends := do.MustInvoke[*adapters.ImageBackends](di)
	runtimeProvider := do.MustInvoke[adapters.RuntimeProvider](di)
	return runs.NewController(runs.ControllerDependencies{
		Config:           do.MustInvoke[*appconfig.Config](di),
		Store:            do.MustInvoke[*sandboxstore.Store](di),
		ConfigDB:         do.MustInvoke[*configstore.ConfigStore](di),
		WorkspaceEnsurer: do.MustInvoke[workspaces.WorkspaceEnsurer](di),
		Driver:           do.MustInvoke[*adapters.SandboxDriver](di),
		Executor:         do.MustInvoke[*adapters.AgentExecutor](di),
		Runtime: func(session *domain.Sandbox) (runs.Runtime, error) {
			return runtimeProvider.ForSession(session)
		},
		Images:          imageBackends.Auto,
		SchedulerEngine: do.MustInvoke[schedulers.SchedulerEngine](di),
		Cap:             do.MustInvoke[capabilities.Provider](di),
		Volumes:         do.MustInvoke[*volumes.Manager](di),
		Streams:         do.MustInvoke[*sandboxes.StreamBroker](di),
		Bus:             do.MustInvoke[*schedulers.Bus](di),
		Dashboard:       dashboardHub,
		Observer:        do.MustInvoke[*eventStreamBridge](di),
		CapTokens:       do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
		RunLogs:         do.MustInvoke[*runs.RunLogHub](di),
		LifecycleLocks:  do.MustInvoke[*sandboxes.LifecycleLocks](di),
		Removal:         do.MustInvoke[*sandboxes.RemovalCoordinator](di),
		Completion:      do.MustInvoke[*runs.CompletionManager](di),
		Recorder:        do.MustInvoke[*telemetry.Recorder](di),
		Uploads:         runUploadResolver(do.MustInvoke[runInputStore](di).Store),
	}), nil
}

// runUploadResolver keeps a nil store a nil interface, so admission reports
// the upload source as unavailable instead of calling a nil store.
func runUploadResolver(store *runinputs.Store) runs.UploadResolver {
	if store == nil {
		return nil
	}
	return store
}

type runCompletionStopper struct {
	detached  sandboxes.DetachedRunReader
	config    *appconfig.Config
	store     *sandboxstore.Store
	driver    *adapters.SandboxDriver
	streams   *sandboxes.StreamBroker
	locks     *sandboxes.LifecycleLocks
	capTokens *adapters.CapabilitySandboxResolver
}

func (s runCompletionStopper) Stop(ctx context.Context, sandbox *domain.Sandbox) error {
	return stopProjectSandbox(ctx, stopProjectSandboxDeps{
		OnlyIfIdle:    true,
		DetachedRuns:  s.detached,
		SandboxRoot:   s.config.SandboxRoot,
		Locks:         s.locks,
		Store:         s.store,
		Driver:        s.driver,
		Streams:       s.streams,
		AccessRevoker: s.capTokens,
	}, sandbox)
}

func NewRunCompletionManager(di do.Injector) (*runs.CompletionManager, error) {
	stopper := runCompletionStopper{
		detached: do.MustInvoke[*configstore.ConfigStore](di),
		config:   do.MustInvoke[*appconfig.Config](di), store: do.MustInvoke[*sandboxstore.Store](di),
		driver: do.MustInvoke[*adapters.SandboxDriver](di), streams: do.MustInvoke[*sandboxes.StreamBroker](di),
		locks: do.MustInvoke[*sandboxes.LifecycleLocks](di), capTokens: do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
	}
	return runs.NewCompletionManager(runs.CompletionManagerDeps{
		Store:     do.MustInvoke[*configstore.ConfigStore](di),
		Sandboxes: do.MustInvoke[*sandboxstore.Store](di),
		Lifecycle: stopper,
		Removal:   do.MustInvoke[*sandboxes.RemovalCoordinator](di),
		Logger:    do.MustInvoke[*slog.Logger](di),
		Observer:  do.MustInvoke[*eventStreamBridge](di),
	}), nil
}
