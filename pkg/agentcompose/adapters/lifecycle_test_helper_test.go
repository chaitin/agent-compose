package adapters

import (
	"context"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

type testSchedulerRunnerDeps struct {
	Bridge           *SandboxRPCBridge
	Config           *appconfig.Config
	Store            *sandboxstore.Store
	ConfigDB         *configstore.ConfigStore
	WorkspaceEnsurer workspaces.WorkspaceEnsurer
	Driver           sandboxes.SandboxDriver
	Cap              capabilities.Provider
	VolumeResolver   SchedulerVolumeResolver
	Streams          *sandboxes.StreamBroker
	Publisher        schedulers.ControllerPublisher
	CapTokens        *CapabilitySandboxResolver
	AgentExecutor    *AgentExecutor
	Locks            *sandboxes.LifecycleLocks
}

// newTestSchedulerSandboxRunner constructs a SchedulerSandboxRunner with an
// explicitly wired *sandboxes.Lifecycle so tests exercise the same DI boundary
// as production without fallback builders.
func newTestSchedulerSandboxRunner(deps testSchedulerRunnerDeps) *SchedulerSandboxRunner {
	cfg := deps.Config
	store := deps.Store
	configDB := deps.ConfigDB
	streams := deps.Streams
	ensurer := deps.WorkspaceEnsurer
	driver := deps.Driver
	capProvider := deps.Cap
	agentExec := deps.AgentExecutor
	locks := deps.Locks
	if deps.Bridge != nil {
		if cfg == nil {
			cfg = deps.Bridge.config
		}
		if store == nil {
			store = deps.Bridge.store
		}
		if configDB == nil {
			configDB = deps.Bridge.configDB
		}
		if streams == nil {
			streams = deps.Bridge.streams
		}
		if deps.Bridge.lifecycle != nil {
			if ensurer == nil {
				ensurer = deps.Bridge.lifecycle.WorkspaceEnsurer
			}
			if driver == nil {
				driver = deps.Bridge.lifecycle.Driver
			}
			if agentExec == nil {
				if exec, ok := deps.Bridge.lifecycle.AgentPreparer.(*AgentExecutor); ok {
					agentExec = exec
				}
			}
			if locks == nil {
				locks = deps.Bridge.lifecycle.Locks
			}
		}
	}
	if locks == nil {
		locks = sandboxes.NewLifecycleLocks()
	}
	var detached sandboxes.DetachedRunReader
	if configDB != nil {
		detached = configDB
	}
	lifecycle := &sandboxes.Lifecycle{
		Config:           cfg,
		Store:            store,
		WorkspaceEnsurer: ensurer,
		Driver:           driver,
		AccessRevoker:    deps.CapTokens,
		AccessIndexer:    deps.CapTokens,
		Notifier:         NewSandboxLifecycleNotifier(streams, nil),
		GuideWriter: func(ctx context.Context, session *domain.Sandbox, capsetIDs []string) {
			if len(capsetIDs) == 0 {
				capsetIDs = capabilities.SandboxCapsets(session)
			}
			runs.WriteCapabilityGuide(domain.NewContextWithRequestMetadata(ctx, domain.RequestMetadata{}), runs.CapabilityGuideDeps{
				Provider:       capProvider,
				Store:          store,
				Streams:        streams,
				Config:         cfg,
				WriteGuestFile: agentExec.GuestFileWriterFor(session),
			}, session, capsetIDs)
		},
		AgentPreparer: agentExec,
		Locks:         locks,
		DetachedRuns:  detached,
	}
	return NewSchedulerSandboxRunner(SchedulerSandboxRunnerDeps{
		Config:         cfg,
		Store:          store,
		ConfigDB:       configDB,
		Cap:            capProvider,
		VolumeResolver: deps.VolumeResolver,
		Streams:        streams,
		Publisher:      deps.Publisher,
		Lifecycle:      lifecycle,
	}, locks)
}
