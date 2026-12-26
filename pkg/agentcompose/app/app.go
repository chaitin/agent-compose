package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/agentcompose/adapters"
	"github.com/chaitin/agent-compose/pkg/agentcompose/api"
	"github.com/chaitin/agent-compose/pkg/agentcompose/proxy"
	"github.com/chaitin/agent-compose/pkg/cache"
	"github.com/chaitin/agent-compose/pkg/capabilities"
	"github.com/chaitin/agent-compose/pkg/capmatrix"
	"github.com/chaitin/agent-compose/pkg/capproxy"
	"github.com/chaitin/agent-compose/pkg/cleanup"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/dashboard"
	"github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/events"
	"github.com/chaitin/agent-compose/pkg/events/webhooks"
	"github.com/chaitin/agent-compose/pkg/eventstream"
	"github.com/chaitin/agent-compose/pkg/imagecache"
	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/resources"
	"github.com/chaitin/agent-compose/pkg/runhistory"
	"github.com/chaitin/agent-compose/pkg/runinputs"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	storagedb "github.com/chaitin/agent-compose/pkg/storage/database"
	"github.com/chaitin/agent-compose/pkg/storage/postgres"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
	"github.com/chaitin/agent-compose/pkg/telemetry"
	"github.com/chaitin/agent-compose/pkg/volumes"
	"github.com/chaitin/agent-compose/pkg/workspaces"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

func Setup(di do.Injector) {
	if err := Register(di); err != nil {
		slog.Error("failed to open agent-compose storage", "error", err)
		return
	}
	if err := StartBackground(di); err != nil {
		slog.Error("failed to start agent-compose background managers", "error", err)
	}
}

func Register(di do.Injector) error {
	RegisterDependencies(di)
	// Resolve the database before routes: a rejected connection, migration, or
	// instance lease must surface as a startup error instead of a MustInvoke
	// panic. Routes then reuse the resolved provider.
	if _, err := do.Invoke[*storagedb.Database](di); err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	RegisterRoutes(di)
	return nil
}

func RegisterDependencies(di do.Injector) {
	do.Provide(di, func(do.Injector) (*sandboxes.LifecycleLocks, error) { return sandboxes.NewLifecycleLocks(), nil })
	do.Provide(di, NewDatabase)
	do.Provide(di, NewConfigStore)
	do.Provide(di, NewSandboxStore)
	do.Provide(di, NewWorkspaceProvisioner)
	do.MustAs[*workspaces.Provisioner, workspaces.WorkspaceEnsurer](di)
	do.Provide(di, NewTelemetryProvider)
	do.Provide(di, NewTelemetryRecorder)
	do.Provide(di, NewRuntimeProvider)
	do.Provide(di, NewEgressProxy)
	do.Provide(di, NewSandboxEgressMediation)
	do.Provide(di, NewLLMClient)
	do.Provide(di, NewLLMUpstreamProber)
	do.Provide(di, NewProjectOctoBusTargetResolver)
	do.Provide(di, NewCapabilityProvider)
	do.Provide(di, NewEngineCapabilitySnapshot)
	do.Provide(di, NewCapabilitySandboxResolver)
	do.Provide(di, NewImageBackends)
	do.Provide(di, NewCacheController)
	do.Provide(di, NewResourceLocator)
	do.Provide(di, NewVolumeManager)
	do.Provide(di, NewCapProxyServer)
	do.Provide(di, schedulers.NewBus)
	do.Provide(di, NewSandboxStreamBroker)
	do.Provide(di, NewEventStreamBroker)
	do.Provide(di, NewEventStreamBridge)
	do.Provide(di, NewRunLogHub)
	do.Provide(di, NewEventDispatcher)
	do.Provide(di, NewDashboardOverviewAggregator)
	do.Provide(di, NewDashboardOverviewHub)
	do.Provide(di, schedulers.NewSchedulerEngine)
	do.Provide(di, NewSandboxDriver)
	do.Provide(di, NewAgentRunner)
	do.Provide(di, NewAgentExecutor)
	do.Provide(di, NewSandboxLifecycle)
	do.Provide(di, NewSchedulerCommandExecutor)
	do.Provide(di, NewSchedulerSandboxRunner)
	do.Provide(di, NewSandboxRPCBridge)
	do.Provide(di, NewSchedulerController)
	do.Provide(di, NewRunInputStore)
	do.Provide(di, NewRunController)
	do.Provide(di, NewSandboxRunTargetResolver)
	do.Provide(di, NewSandboxRemovalCoordinator)
	do.Provide(di, NewRunCompletionManager)
	do.Provide(di, NewDeletionRecovery)
	do.Provide(di, NewCleanupRunner)
	do.Provide(di, NewRunSupervisor)
	do.Provide(di, NewProjectController)
}

func RegisterRoutes(di do.Injector) {
	app := do.MustInvoke[*echo.Echo](di)
	schedulerController := do.MustInvoke[*schedulers.Controller](di)

	projectHandler := api.NewProjectHandlerWithAgentModels(api.ProjectHandlerDeps{
		Delegate: projectControllerDelegate{
			controller: do.MustInvoke[*projects.Controller](di),
			mediation:  do.MustInvoke[*adapters.SandboxEgressProxy](di),
			config:     do.MustInvoke[*appconfig.Config](di),
		},
		Store:            do.MustInvoke[*configstore.ConfigStore](di),
		SchedulerRuntime: schedulerController,
		SchedulerRuns:    schedulerController.SchedulerRuns(),
		AgentModels:      newProjectAgentModelResolver(do.MustInvoke[*configstore.ConfigStore](di)),
		SandboxDirs:      do.MustInvoke[*sandboxstore.Store](di),
		RunHistory: &runhistory.Remover{
			Store:      do.MustInvoke[*configstore.ConfigStore](di),
			Schedulers: schedulerController,
			Artifacts: runhistory.FSArtifacts{
				DataRoot:           do.MustInvoke[*appconfig.Config](di).DataRoot,
				SandboxRoot:        do.MustInvoke[*appconfig.Config](di).SandboxRoot,
				SandboxArchiveRoot: do.MustInvoke[*appconfig.Config](di).SandboxArchiveRoot,
				RunLogArchiveRoot:  do.MustInvoke[*appconfig.Config](di).RunLogArchiveRoot,
				SandboxDirs:        do.MustInvoke[*sandboxstore.Store](di),
			},
		},
	})
	handlerOptions := api.ErrorContractHandlerOptions()
	path, handler := agentcomposev2connect.NewProjectServiceHandler(projectHandler, handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	runDelegate := runControllerDelegate{
		controller: do.MustInvoke[*runs.Controller](di),
		supervisor: do.MustInvoke[*RunSupervisor](di),
	}
	runHandler := api.NewRunHandlerWithRunLogHub(runDelegate, do.MustInvoke[*configstore.ConfigStore](di), do.MustInvoke[*runs.RunLogHub](di), do.MustInvoke[*RunSupervisor](di)).
		WithSchedulerCellLogs(do.MustInvoke[*appconfig.Config](di).DataRoot, do.MustInvoke[*configstore.ConfigStore](di))
	if uploads := do.MustInvoke[runInputStore](di).Store; uploads != nil {
		runHandler.WithRunInputUploads(uploads)
	}
	path, handler = agentcomposev2connect.NewRunServiceHandler(runHandler, handlerOptions...)
	// UploadRunInput decodes each frame before the handler can enforce its
	// 256 KiB chunk limit. Serve that one procedure from a handler instance
	// with a per-message read limit; Connect otherwise allows any message size.
	routeHandlers := handler
	_, uploadHandler := agentcomposev2connect.NewRunServiceHandler(runHandler, api.UploadRunInputHandlerOptions(handlerOptions...)...)
	runServiceHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == agentcomposev2connect.RunServiceUploadRunInputProcedure {
			uploadHandler.ServeHTTP(w, r)
			return
		}
		routeHandlers.ServeHTTP(w, r)
	})
	app.Any(path+"*", echo.WrapHandler(runServiceHandler))
	execHandler := api.NewExecHandler(api.ExecHandlerDeps{
		Config:   do.MustInvoke[*appconfig.Config](di),
		Store:    do.MustInvoke[*sandboxstore.Store](di),
		Projects: do.MustInvoke[*configstore.ConfigStore](di),
		Runtime: func(session *domain.Sandbox) (api.ExecRuntime, error) {
			return do.MustInvoke[adapters.RuntimeProvider](di).ForSession(session)
		},
	}, runDelegate).WithLifecycleLocks(do.MustInvoke[*sandboxes.LifecycleLocks](di))
	path, handler = agentcomposev2connect.NewExecServiceHandler(execHandler, handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	imageHandler := api.NewImageHandler(do.MustInvoke[*adapters.ImageBackends](di))
	path, handler = agentcomposev2connect.NewImageServiceHandler(imageHandler, handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	cacheHandler := api.NewCacheHandler(do.MustInvoke[*cache.Controller](di))
	path, handler = agentcomposev2connect.NewCacheServiceHandler(cacheHandler, handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	volumeHandler := api.NewVolumeHandler(do.MustInvoke[*volumes.Manager](di))
	path, handler = agentcomposev2connect.NewVolumeServiceHandler(volumeHandler, handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	sandboxHandler := api.NewSandboxHandler(api.SandboxHandlerDeps{
		Delegate:  do.MustInvoke[*adapters.SandboxRPCBridge](di),
		Store:     do.MustInvoke[*sandboxstore.Store](di),
		Remover:   do.MustInvoke[*adapters.SandboxDriver](di),
		Dashboard: do.MustInvoke[*dashboard.Hub](di),
	},
		func(session *domain.Sandbox) (api.SandboxStatsRuntime, error) {
			runtime, err := do.MustInvoke[adapters.RuntimeProvider](di).ForSession(session)
			if err != nil {
				return nil, err
			}
			statsRuntime, ok := runtime.(api.SandboxStatsRuntime)
			if !ok {
				return nil, domain.ClassifyError(domain.ErrUnsupported, "sandbox stats are unsupported by this runtime driver", nil)
			}
			return statsRuntime, nil
		},
	).WithRunTargetResolver(do.MustInvoke[*runs.SandboxRunTargetResolver](di)).
		WithRemovalCoordinator(do.MustInvoke[*sandboxes.RemovalCoordinator](di)).
		WithWorkspaceFiles(adapters.NewWorkspaceFiles(do.MustInvoke[*appconfig.Config](di))).
		WithEgressPolicyObserver(do.MustInvoke[*adapters.SandboxEgressProxy](di))
	path, handler = agentcomposev2connect.NewSandboxServiceHandler(sandboxHandler, handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	path, handler = agentcomposev2connect.NewSettingsServiceHandler(api.NewSettingsV2Handler(do.MustInvoke[*appconfig.Config](di), do.MustInvoke[*configstore.ConfigStore](di)), handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	path, handler = agentcomposev2connect.NewDashboardServiceHandler(api.NewDashboardV2Handler(do.MustInvoke[*dashboard.Hub](di)), handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	path, handler = agentcomposev2connect.NewEventServiceHandler(api.NewEventStreamHandler(do.MustInvoke[*eventstream.Broker](di)), handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	path, handler = agentcomposev2connect.NewCapabilityServiceHandler(api.NewCapabilityV2Handler(do.MustInvoke[capabilities.Provider](di), capabilityRuntimeConfig{config: do.MustInvoke[*appconfig.Config](di)}), handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	path, handler = agentcomposev2connect.NewEngineServiceHandler(api.NewEngineCapabilitiesV2Handler(do.MustInvoke[capmatrix.Snapshot](di), do.MustInvoke[*appconfig.Config](di)), handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	path, handler = agentcomposev2connect.NewLLMServiceHandler(api.NewLLMHandler(do.MustInvoke[*adapters.LLMClient](di), do.MustInvoke[*configstore.ConfigStore](di)).WithUpstreamProbe(do.MustInvoke[*adapters.LLMUpstreamProber](di)), handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))
	resourceHandler := api.NewResourceHandler(do.MustInvoke[*resources.Locator](di))
	path, handler = agentcomposev2connect.NewResourceServiceHandler(resourceHandler, handlerOptions...)
	app.Any(path+"*", echo.WrapHandler(handler))

	registerProxyRoutes(app, di)
	registerWorkspaceRoutes(app, di)
	registerRuntimeLLMFacadeRoutes(app, di)
	registerWebhookRoutes(app, di)
}

func NewSandboxRunTargetResolver(di do.Injector) (*runs.SandboxRunTargetResolver, error) {
	return runs.NewSandboxRunTargetResolver(do.MustInvoke[*configstore.ConfigStore](di))
}

type sandboxRemovalTargetResolver struct {
	resolver *runs.SandboxRunTargetResolver
}

func (r sandboxRemovalTargetResolver) ResolveSandboxTargets(ctx context.Context, items []*domain.Sandbox) (map[string]sandboxes.SandboxOwnershipTarget, error) {
	resolved, err := r.resolver.ResolveBatch(ctx, items)
	if err != nil {
		return nil, err
	}
	out := make(map[string]sandboxes.SandboxOwnershipTarget, len(resolved))
	for id, target := range resolved {
		out[id] = sandboxes.SandboxOwnershipTarget{ProjectID: target.ProjectID, AgentName: target.AgentName}
	}
	return out, nil
}

func NewSandboxRemovalCoordinator(di do.Injector) (*sandboxes.RemovalCoordinator, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	return &sandboxes.RemovalCoordinator{
		SandboxRoot: config.SandboxRoot,
		Store:       do.MustInvoke[*sandboxstore.Store](di),
		Runtime:     do.MustInvoke[*adapters.SandboxDriver](di),
		Targets: sandboxRemovalTargetResolver{
			resolver: do.MustInvoke[*runs.SandboxRunTargetResolver](di),
		},
		Accessories:   workspaces.SnapshotAccessoryReleaser{Config: config, Store: do.MustInvoke[*sandboxstore.Store](di)},
		AccessRevoker: do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
		Residues:      adapters.NewRuntimeResidueManager(config, do.MustInvoke[*adapters.SandboxDriver](di)),
		ActiveRuns:    do.MustInvoke[*configstore.ConfigStore](di),
		Locks:         do.MustInvoke[*sandboxes.LifecycleLocks](di),
		StatusObserver: func(summary *domain.SandboxSummary) {
			do.MustInvoke[*sandboxes.StreamBroker](di).PublishSandboxUpdated(summary)
		},
		RemovedObserver: func(summary *domain.SandboxSummary) {
			do.MustInvoke[*sandboxes.StreamBroker](di).PublishSandboxRemoved(summary)
		},
	}, nil
}

func NewDeletionRecovery(di do.Injector) (*sandboxes.DeletionRecovery, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	return sandboxes.NewDeletionRecoveryWithArchiveRoot(
		do.MustInvoke[*sandboxes.RemovalCoordinator](di),
		config.SandboxArchiveRoot,
		do.MustInvoke[*slog.Logger](di),
	), nil
}

func NewCleanupRunner(di do.Injector) (*cleanup.Runner, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	store := do.MustInvoke[*sandboxstore.Store](di)
	imageCache, err := imagecache.New(imagecache.Config{
		Root: config.ImageCacheRoot, DefaultRegistry: config.ImageRegistry,
		InsecureRegistries: config.ImageInsecureRegistries,
	})
	if err != nil {
		return nil, err
	}
	store.SetCacheDependencyLocker(imageCache)
	snapshots := &workspaces.TransientSnapshotCleaner{Config: config, Store: store}
	if _, err := snapshots.Clean(do.MustInvoke[context.Context](di), time.Time{}); err != nil {
		slog.Warn("failed to recover transient workspace snapshots", "error", err)
	}

	policies := []cleanup.Policy{
		{TTL: time.Nanosecond, Cleaner: snapshots},
		{TTL: config.WorkspaceCleanupTTL, Cleaner: &sandboxes.WorkspaceCleaner{
			Store: store, Locks: do.MustInvoke[*sandboxes.LifecycleLocks](di),
		}},
		{TTL: config.SandboxRetentionTTL, Cleaner: &sandboxes.SandboxRetentionCleaner{
			Store: store, Locks: do.MustInvoke[*sandboxes.LifecycleLocks](di), ArchiveRoot: config.SandboxArchiveRoot,
			Removal: do.MustInvoke[*sandboxes.RemovalCoordinator](di), SandboxRoot: config.SandboxRoot,
			ActiveRuns: do.MustInvoke[*configstore.ConfigStore](di),
		}},
		{TTL: config.RunLogRetentionTTL, Cleaner: &runhistory.LogArchiver{
			DataRoot: config.DataRoot, ArchiveRoot: config.RunLogArchiveRoot,
			Store: do.MustInvoke[*configstore.ConfigStore](di),
		}},
		// The same retention covers scheduler step logs, which also no longer
		// leave with their sandbox.
		{TTL: config.RunLogRetentionTTL, Cleaner: &runhistory.SchedulerLogArchiver{
			DataRoot: config.DataRoot, ArchiveRoot: config.RunLogArchiveRoot,
			Store: do.MustInvoke[*configstore.ConfigStore](di),
		}},
		{TTL: config.ImageCacheCleanupTTL, Cleaner: &adapters.ImageCacheCleaner{Cache: imageCache, Sandboxes: store, SandboxRoot: config.SandboxRoot}},
	}
	// Sticky retirement has no age threshold; it can finish as soon as the
	// superseded sandbox is idle.
	policies = append(policies, cleanup.Policy{TTL: time.Nanosecond, Cleaner: do.MustInvoke[*adapters.SandboxRPCBridge](di).StickyRetirementCleaner()})
	if uploads := do.MustInvoke[runInputStore](di).Store; uploads != nil {
		// The store applies its own TTL; the policy TTL only enables it.
		policies = append(policies, cleanup.Policy{TTL: time.Nanosecond, Cleaner: runinputs.Cleaner{Store: uploads}})
	}
	return &cleanup.Runner{Interval: config.CleanupInterval, Policies: policies}, nil
}

func StartBackground(di do.Injector) error {
	// Constructing the cleanup runner installs the cache-dependency lock on the
	// sandbox store. Do this before resolving or starting any component that can
	// create a sandbox, so the initial cleanup pass cannot race registration.
	runner := do.MustInvoke[*cleanup.Runner](di)
	ctx := do.MustInvoke[context.Context](di)
	if err := loadLLMConfig(ctx, do.MustInvoke[*appconfig.Config](di), do.MustInvoke[*configstore.ConfigStore](di)); err != nil {
		return fmt.Errorf("load llm configuration: %w", err)
	}
	// The sweep runs in the background and shares one LLM_PROBE_TIMEOUT budget
	// (15s by default). Probing only produces diagnostic log lines, so recovery
	// and the managers below must not wait for a slow or unreachable upstream;
	// StopBackground waits for the sweep so it cannot outlive the store it reads.
	do.MustInvoke[*adapters.LLMUpstreamProber](di).StartProbeConfigured(ctx, do.MustInvoke[*configstore.ConfigStore](di))
	lifecycle := do.MustInvoke[*sandboxes.Lifecycle](di)
	for _, warning := range lifecycle.RecoverStoppedRuntimeReleases(ctx) {
		slog.Warn("failed to recover stopped runtime release", "warning", warning)
	}
	if err := startBackgroundManagers(ctx, backgroundManagersDeps{
		Sandboxes:   do.MustInvoke[*sandboxstore.Store](di),
		ConfigDB:    do.MustInvoke[*configstore.ConfigStore](di),
		Lifecycle:   lifecycle,
		Bridge:      do.MustInvoke[*adapters.SandboxRPCBridge](di),
		Schedulers:  do.MustInvoke[*schedulers.Controller](di),
		Events:      do.MustInvoke[*events.Dispatcher](di),
		CapProxy:    do.MustInvoke[*capproxy.Server](di),
		CapTokens:   do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
		Completions: do.MustInvoke[*runs.CompletionManager](di),
		Reattacher:  do.MustInvoke[*RunSupervisor](di),
	}); err != nil {
		return err
	}
	if err := do.MustInvoke[*sandboxes.DeletionRecovery](di).Start(ctx); err != nil {
		return fmt.Errorf("start sandbox deletion recovery: %w", err)
	}
	runner.Start(ctx)
	return nil
}

func StopBackground(ctx context.Context, di do.Injector) error {
	components := make([]backgroundComponent, 0, 2)
	var setupErrors []error
	if supervisor, err := do.Invoke[*RunSupervisor](di); err != nil {
		setupErrors = append(setupErrors, fmt.Errorf("resolve run supervisor: %w", err))
	} else if err := supervisor.Shutdown(ctx); err != nil {
		setupErrors = append(setupErrors, fmt.Errorf("stop run supervisor: %w", err))
	}
	completion, completionErr := do.Invoke[*runs.CompletionManager](di)
	if completionErr != nil {
		setupErrors = append(setupErrors, fmt.Errorf("resolve project run completion manager: %w", completionErr))
	} else {
		components = append(components, backgroundComponent{name: "project run completion manager", shutdown: completion.Shutdown})
	}

	recovery, recoveryErr := do.Invoke[*sandboxes.DeletionRecovery](di)
	if recoveryErr != nil {
		setupErrors = append(setupErrors, fmt.Errorf("resolve sandbox deletion recovery: %w", recoveryErr))
	} else {
		components = append(components, backgroundComponent{name: "sandbox deletion recovery", shutdown: recovery.Shutdown})
	}
	runner, runnerErr := do.Invoke[*cleanup.Runner](di)
	if runnerErr != nil {
		setupErrors = append(setupErrors, fmt.Errorf("resolve cleanup runner: %w", runnerErr))
	} else {
		components = append(components, backgroundComponent{name: "cleanup runner", shutdown: runner.Shutdown})
	}
	// The startup probe sweep reads the catalog store, so it must finish before
	// shutdown proceeds past the stores. Cancelling the sweep is not something the
	// callback can rely on the caller for: only the signal shutdown path has
	// already cancelled the startup context, while a server error or a failed
	// StartBackground leaves it live and the sweep would probe until its own
	// budget ran out. The wait therefore ends the sweep itself and honors the
	// shutdown deadline.
	if prober, proberErr := do.Invoke[*adapters.LLMUpstreamProber](di); proberErr != nil {
		setupErrors = append(setupErrors, fmt.Errorf("resolve llm upstream prober: %w", proberErr))
	} else {
		components = append(components, backgroundComponent{name: "llm upstream probe", shutdown: func(ctx context.Context) error {
			return prober.WaitProbeConfigured(ctx)
		}})
	}
	return stopBackgroundComponents(ctx, components, setupErrors...)
}

func NewCapProxyServer(di do.Injector) (*capproxy.Server, error) {
	return adapters.NewCapProxyServer(
		do.MustInvoke[*appconfig.Config](di),
		do.MustInvoke[*configstore.ConfigStore](di),
		do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
		do.MustInvoke[*adapters.ProjectOctoBusTargetResolver](di),
	), nil
}

func NewImageBackends(di do.Injector) (*adapters.ImageBackends, error) {
	return adapters.NewImageBackends(do.MustInvoke[*appconfig.Config](di))
}

func NewCacheController(di do.Injector) (*cache.Controller, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	_ = do.MustInvoke[*sandboxstore.Store](di)
	_ = do.MustInvoke[*configstore.ConfigStore](di)

	imageCacheRoot := strings.TrimSpace(config.ImageCacheRoot)
	if imageCacheRoot == "" {
		imageCacheRoot = filepath.Join(config.DataRoot, "images")
		config.ImageCacheRoot = imageCacheRoot
	}
	ociCache, err := imagecache.New(imagecache.Config{
		Root:               imageCacheRoot,
		DefaultRegistry:    config.ImageRegistry,
		InsecureRegistries: config.ImageInsecureRegistries,
	})
	if err != nil {
		return nil, err
	}
	config.ImageCacheRoot = ociCache.Root()

	materializedDependencies := cache.CombinedMaterializedDependencies{
		ownershipMaterializedDependencies{sandboxRoot: config.SandboxRoot},
		cache.MicrosandboxRootfsDependencies{Home: config.MicrosandboxHome, BaseRoot: ociCache.MaterializationRoot()},
	}
	sources := []cache.Source{
		cache.OCISource{Cache: ociCache},
		cache.MaterializedSource{
			Scanner: cache.MaterializedScanner{Cache: ociCache, Dependencies: materializedDependencies},
			Remover: cache.MaterializedRemover{Cache: ociCache, Dependencies: materializedDependencies},
		},
		cache.SkillSource{Root: filepath.Join(config.DataRoot, "skills")},
	}
	sources = append(sources, driver.NewRuntimeCacheSources(config)...)
	return &cache.Controller{Sources: sources, TTL: config.CacheTTL}, nil
}

type ownershipMaterializedDependencies struct {
	sandboxRoot string
}

func (p ownershipMaterializedDependencies) MaterializedDependencies(_ context.Context) ([]cache.MaterializedDependency, []string, error) {
	records, warnings := sandboxes.ListOwnershipRecords(p.sandboxRoot)
	var dependencies []cache.MaterializedDependency
	for _, record := range records {
		for _, dependency := range record.CacheDependencies {
			if dependency.Domain != "runtime-image" || strings.TrimSpace(dependency.Identity) == "" {
				continue
			}
			dependencies = append(dependencies, cache.MaterializedDependency{SandboxID: record.SandboxID, Identity: dependency.Identity, Status: record.LifecycleState})
		}
	}
	return dependencies, warnings, nil
}

func NewResourceLocator(di do.Injector) (*resources.Locator, error) {
	backends := do.MustInvoke[*adapters.ImageBackends](di)
	return resources.NewLocator(
		do.MustInvoke[*configstore.ConfigStore](di),
		do.MustInvoke[*sandboxstore.Store](di),
		backends.Auto,
		do.MustInvoke[*cache.Controller](di),
	), nil
}

func NewVolumeManager(di do.Injector) (*volumes.Manager, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	store := do.MustInvoke[*configstore.ConfigStore](di)
	manager := volumes.NewManager(store, volumes.NewLocalDriver(config), volumes.NewK8sDriver(config))
	manager.Sandboxes = do.MustInvoke[*sandboxstore.Store](di)
	return manager, nil
}

func NewRuntimeProvider(di do.Injector) (adapters.RuntimeProvider, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	sandboxStore := do.MustInvoke[*sandboxstore.Store](di)
	targets := do.MustInvoke[*runs.SandboxRunTargetResolver](di)
	return adapters.NewRuntimeProvider(
		config,
		sandboxStore,
		targets,
		adapters.WithRuntimeRecorder(do.MustInvoke[*telemetry.Recorder](di)),
		adapters.WithSandboxEgressProxy(*do.MustInvoke[*adapters.SandboxEgressProxy](di)),
		adapters.WithSandboxResourceLimits(targets),
		adapters.WithCapabilityGatewayStore(do.MustInvoke[*configstore.ConfigStore](di)),
	)
}

// NewEgressProxy builds the daemon's forward proxy: the enforcement point that
// makes a declared sandbox network policy real on a driver that has no
// enforcement surface of its own. The mediation is both its authorizer (which
// sandbox does this credential belong to) and its policy source (what does that
// sandbox's project declare now).
func NewEgressProxy(di do.Injector) (*proxy.EgressProxy, error) {
	mediationPointer := do.MustInvoke[*adapters.SandboxEgressProxy](di)
	mediation := *mediationPointer
	config := do.MustInvoke[*appconfig.Config](di)
	options := proxy.EgressProxyOptions{
		Authorizer:              mediation,
		Policies:                mediation,
		SessionPolicies:         mediationPointer,
		Logger:                  do.MustInvoke[*slog.Logger](di),
		UDPMaxTunnelsPerSandbox: config.EgressUDP.MaxTunnelsPerSandbox,
		UDPDatagramRate:         config.EgressUDP.DatagramRate,
		UDPDatagramBurst:        config.EgressUDP.DatagramBurst,
		UDPByteRate:             config.EgressUDP.ByteRate,
		UDPByteBurst:            config.EgressUDP.ByteBurst,
	}
	if path := strings.TrimSpace(config.EgressAuditLog); path != "" {
		audit, err := adapters.NewEgressAuditLog(path, options.Logger)
		if err != nil {
			return nil, err
		}
		options.Recorder = audit
	}
	if config.EgressL7TLS.MITM {
		certPEM, keyPEM, err := loadEgressL7CA(config)
		if err != nil {
			return nil, err
		}
		options.TLSMITM = true
		options.CACertificatePEM = certPEM
		options.CAKeyPEM = keyPEM
	}
	return proxy.NewEgressProxy(options)
}

// NewSandboxEgressMediation builds the one mediation value the daemon shares:
// the proxy uses it as its authorizer and policy source, the creation seam uses
// it to decide whether a sandbox is given the proxy, and the admission report
// uses it to name the mechanism that will apply a declaration. One value means
// the three cannot disagree about whether the engine mediates.
func NewSandboxEgressMediation(di do.Injector) (*adapters.SandboxEgressProxy, error) {
	mediation := adapters.NewSandboxEgressProxy(
		do.MustInvoke[*appconfig.Config](di),
		do.MustInvoke[*configstore.ConfigStore](di),
		do.MustInvoke[*sandboxstore.Store](di),
		do.MustInvoke[*runs.SandboxRunTargetResolver](di),
		do.MustInvoke[*configstore.ConfigStore](di),
	)
	return &mediation, nil
}

func NewLLMClient(di do.Injector) (*adapters.LLMClient, error) {
	return adapters.NewLLMClient(do.MustInvoke[*appconfig.Config](di), do.MustInvoke[*configstore.ConfigStore](di)), nil
}

// NewLLMUpstreamProber builds the shared upstream protocol prober used by the
// startup sweep and by the LLM service after a provider write.
func NewLLMUpstreamProber(di do.Injector) (*adapters.LLMUpstreamProber, error) {
	return adapters.NewLLMUpstreamProber(do.MustInvoke[*appconfig.Config](di), do.MustInvoke[*slog.Logger](di)), nil
}

func NewSandboxDriver(di do.Injector) (*adapters.SandboxDriver, error) {
	return adapters.NewSandboxDriver(
		adapters.SandboxDriverDeps{
			Config:       do.MustInvoke[*appconfig.Config](di),
			Store:        do.MustInvoke[*sandboxstore.Store](di),
			ConfigDB:     do.MustInvoke[*configstore.ConfigStore](di),
			Runtimes:     do.MustInvoke[adapters.RuntimeProvider](di),
			Capabilities: do.MustInvoke[capmatrix.Snapshot](di),
		},
		adapters.WithSandboxDriverRecorder(do.MustInvoke[*telemetry.Recorder](di)),
	), nil
}

func NewAgentRunner(di do.Injector) (*adapters.AgentRunner, error) {
	return adapters.NewAgentRunner(adapters.AgentRunnerDeps{
		Config:   do.MustInvoke[*appconfig.Config](di),
		Store:    do.MustInvoke[*sandboxstore.Store](di),
		ConfigDB: do.MustInvoke[*configstore.ConfigStore](di),
		Agents:   do.MustInvoke[*configstore.ConfigStore](di),
		Runtimes: do.MustInvoke[adapters.RuntimeProvider](di),
	}), nil
}

func NewAgentExecutor(di do.Injector) (*adapters.AgentExecutor, error) {
	return adapters.NewAgentExecutor(
		do.MustInvoke[*appconfig.Config](di),
		do.MustInvoke[*sandboxstore.Store](di),
		do.MustInvoke[*sandboxes.StreamBroker](di),
		do.MustInvoke[*adapters.AgentRunner](di),
	), nil
}

// NewSandboxLifecycle builds the daemon-wide singleton sandbox lifecycle state
// machine shared by runs, schedulers, RPC bridge, proxy readiness, and project
// stop helpers.
func NewSandboxLifecycle(di do.Injector) (*sandboxes.Lifecycle, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	store := do.MustInvoke[*sandboxstore.Store](di)
	streams := do.MustInvoke[*sandboxes.StreamBroker](di)
	dashboardHub, _ := do.Invoke[*dashboard.Hub](di)
	agentExecutor := do.MustInvoke[*adapters.AgentExecutor](di)
	capProvider := do.MustInvoke[capabilities.Provider](di)
	capTokens := do.MustInvoke[*adapters.CapabilitySandboxResolver](di)
	runtimes := do.MustInvoke[adapters.RuntimeProvider](di)
	return &sandboxes.Lifecycle{
		Config:           config,
		Store:            store,
		WorkspaceEnsurer: do.MustInvoke[workspaces.WorkspaceEnsurer](di),
		Driver:           do.MustInvoke[*adapters.SandboxDriver](di),
		Liveness:         adapters.NewSandboxRuntimeLiveness(runtimes),
		TokenRevoker:     do.MustInvoke[*configstore.ConfigStore](di),
		AccessRevoker:    capTokens,
		AccessIndexer:    capTokens,
		Notifier:         adapters.NewSandboxLifecycleNotifier(streams, dashboardHub),
		GuideWriter: func(ctx context.Context, session *domain.Sandbox, capsetIDs []string) {
			runs.WriteCapabilityGuide(domain.NewContextWithRequestMetadata(ctx, domain.RequestMetadata{}), runs.CapabilityGuideDeps{
				Provider:       capProvider,
				Store:          store,
				Streams:        streams,
				Config:         config,
				WriteGuestFile: agentExecutor.GuestFileWriterFor(session),
			}, session, capsetIDs)
		},
		AgentPreparer: agentExecutor,
		Locks:         do.MustInvoke[*sandboxes.LifecycleLocks](di),
		DetachedRuns:  do.MustInvoke[*configstore.ConfigStore](di),
	}, nil
}

func NewSchedulerCommandExecutor(di do.Injector) (*adapters.SchedulerCommandExecutor, error) {
	return adapters.NewSchedulerCommandExecutor(adapters.SchedulerCommandExecutorDeps{
		Cap:       do.MustInvoke[capabilities.Provider](di),
		CapTokens: do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
		Config:    do.MustInvoke[*appconfig.Config](di),
		Store:     do.MustInvoke[*sandboxstore.Store](di),
		ConfigDB:  do.MustInvoke[*configstore.ConfigStore](di),
		Runtimes:  do.MustInvoke[adapters.RuntimeProvider](di),
		Streams:   do.MustInvoke[*sandboxes.StreamBroker](di),
	}), nil
}

func NewSchedulerSandboxRunner(di do.Injector) (*adapters.SchedulerSandboxRunner, error) {
	return adapters.NewSchedulerSandboxRunner(adapters.SchedulerSandboxRunnerDeps{
		Config:           do.MustInvoke[*appconfig.Config](di),
		Store:            do.MustInvoke[*sandboxstore.Store](di),
		ConfigDB:         do.MustInvoke[*configstore.ConfigStore](di),
		WorkspaceEnsurer: do.MustInvoke[workspaces.WorkspaceEnsurer](di),
		Driver:           do.MustInvoke[*adapters.SandboxDriver](di),
		Cap:              do.MustInvoke[capabilities.Provider](di),
		VolumeResolver:   do.MustInvoke[*volumes.Manager](di),
		Streams:          do.MustInvoke[*sandboxes.StreamBroker](di),
		Publisher:        do.MustInvoke[*schedulers.Bus](di),
		CapTokens:        do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
		AgentExecutor:    do.MustInvoke[*adapters.AgentExecutor](di),
		Lifecycle:        do.MustInvoke[*sandboxes.Lifecycle](di),
	}, do.MustInvoke[*sandboxes.LifecycleLocks](di)), nil
}

func NewSandboxRPCBridge(di do.Injector) (*adapters.SandboxRPCBridge, error) {
	dashboard, _ := do.Invoke[*dashboard.Hub](di)
	return adapters.NewSandboxRPCBridge(adapters.SandboxRPCBridgeDeps{
		Config:           do.MustInvoke[*appconfig.Config](di),
		Store:            do.MustInvoke[*sandboxstore.Store](di),
		ConfigDB:         do.MustInvoke[*configstore.ConfigStore](di),
		WorkspaceEnsurer: do.MustInvoke[workspaces.WorkspaceEnsurer](di),
		Driver:           do.MustInvoke[*adapters.SandboxDriver](di),
		Runtimes:         do.MustInvoke[adapters.RuntimeProvider](di),
		Bus:              do.MustInvoke[*schedulers.Bus](di),
		Streams:          do.MustInvoke[*sandboxes.StreamBroker](di),
		Cap:              do.MustInvoke[capabilities.Provider](di),
		CapTokens:        do.MustInvoke[*adapters.CapabilitySandboxResolver](di),
		Dashboard:        dashboard,
		AgentExecutor:    do.MustInvoke[*adapters.AgentExecutor](di),
		Lifecycle:        do.MustInvoke[*sandboxes.Lifecycle](di),
	}, do.MustInvoke[*sandboxes.LifecycleLocks](di)), nil
}

func NewDatabase(di do.Injector) (*storagedb.Database, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	if err := os.MkdirAll(config.DataRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create agent-compose data root: %w", err)
	}
	ctx := context.Background()
	if provided, err := do.Invoke[context.Context](di); err == nil && provided != nil {
		ctx = provided
	}
	return storagedb.Open(ctx, storagedb.Config{
		Driver:             storagedb.Driver(config.DBDriver),
		SQLitePath:         config.DbAddr,
		SQLiteBusyTimeout:  config.DbTimeout,
		SQLiteMaxOpenConns: config.EffectiveSQLiteMaxOpenConns(),
		Postgres: postgres.Config{
			URL:             config.DBURL,
			MaxOpenConns:    config.DBMaxOpenConns,
			MaxIdleConns:    config.DBMaxIdleConns,
			ConnMaxLifetime: config.DBConnMaxLifetime,
			ConnectTimeout:  config.DBConnectTimeout,
		},
		AcquirePostgresLock: true,
	})
}

func NewConfigStore(di do.Injector) (*configstore.ConfigStore, error) {
	database := do.MustInvoke[*storagedb.Database](di)
	store := configstore.FromDBWithDialect(database.DB(), database.Dialect())
	if cfg, err := do.Invoke[*appconfig.Config](di); err == nil {
		store.SetEventRetryPolicy(cfg.EventRetry)
		if cfg.EventStream.Enabled {
			if bridge, bridgeErr := do.Invoke[*eventStreamBridge](di); bridgeErr == nil && bridge != nil {
				store.SetRunEventObserver(bridge.RunEventsAppended)
			}
		}
	}
	return store, nil
}

func NewSandboxStore(di do.Injector) (*sandboxstore.Store, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	database := do.MustInvoke[*storagedb.Database](di)
	resolver := sandboxProjectProjectionResolver{resolver: do.MustInvoke[*runs.SandboxRunTargetResolver](di)}
	return sandboxstore.NewWithDatabaseWithDialect(config, database.DB(), database.Dialect(), resolver)
}

type sandboxProjectProjectionResolver struct {
	resolver *runs.SandboxRunTargetResolver
}

func (r sandboxProjectProjectionResolver) ResolveSandboxProjectIDs(ctx context.Context, sandboxes []*domain.Sandbox) (map[string]string, error) {
	resolved, err := r.resolver.ResolveBatch(ctx, sandboxes)
	if err != nil {
		return nil, err
	}
	projectIDs := make(map[string]string, len(resolved))
	for sandboxID, target := range resolved {
		projectIDs[sandboxID] = target.ProjectID
	}
	return projectIDs, nil
}

func NewWorkspaceProvisioner(di do.Injector) (*workspaces.Provisioner, error) {
	return workspaces.NewProvisioner(
		do.MustInvoke[*appconfig.Config](di),
		do.MustInvoke[*configstore.ConfigStore](di),
		do.MustInvoke[*sandboxstore.Store](di),
	), nil
}

func NewCapabilityProvider(di do.Injector) (capabilities.Provider, error) {
	conf := do.MustInvoke[*appconfig.Config](di)
	return adapters.NewCapabilityProvider(
		do.MustInvoke[*configstore.ConfigStore](di),
		do.MustInvoke[*adapters.ProjectOctoBusTargetResolver](di),
		conf.CapGRPCTarget,
	), nil
}

// NewEngineCapabilitySnapshot freezes the engine capability matrix once, when
// the daemon composes its routes. It reads static driver declarations and the
// provider facts selected from configuration, so it never probes a runtime.
func NewEngineCapabilitySnapshot(di do.Injector) (capmatrix.Snapshot, error) {
	conf := do.MustInvoke[*appconfig.Config](di)
	logger := do.MustInvoke[*slog.Logger](di)
	facts, err := driver.CompiledRuntimeCapabilities()
	if err != nil {
		return capmatrix.Snapshot{}, fmt.Errorf("collect runtime capability declarations: %w", err)
	}
	providers, err := engineProviderCapabilities(conf.GuestAbiManifestPath, logger)
	if err != nil {
		return capmatrix.Snapshot{}, fmt.Errorf("derive provider capability facts: %w", err)
	}
	snapshot, err := capmatrix.BuildSnapshotWithProviders(facts, providers, time.Now())
	if err != nil {
		return capmatrix.Snapshot{}, fmt.Errorf("build engine capability snapshot: %w", err)
	}
	return snapshot, nil
}

func NewProjectOctoBusTargetResolver(di do.Injector) (*adapters.ProjectOctoBusTargetResolver, error) {
	return adapters.NewProjectOctoBusTargetResolver(do.MustInvoke[*configstore.ConfigStore](di)), nil
}

func NewCapabilitySandboxResolver(di do.Injector) (*adapters.CapabilitySandboxResolver, error) {
	return adapters.NewCapabilitySandboxResolver(do.MustInvoke[*sandboxstore.Store](di), do.MustInvoke[*configstore.ConfigStore](di)), nil
}

func NewEventDispatcher(di do.Injector) (*events.Dispatcher, error) {
	return events.NewDispatcher(
		do.MustInvoke[context.Context](di),
		do.MustInvoke[*configstore.ConfigStore](di),
		do.MustInvoke[*schedulers.Bus](di),
	), nil
}

type capabilityRuntimeConfig struct {
	config *appconfig.Config
}

func (c capabilityRuntimeConfig) CapProxyListen() string {
	if c.config == nil {
		return ""
	}
	return c.config.CapGRPCListen
}

func NewDashboardOverviewAggregator(di do.Injector) (*dashboard.Aggregator, error) {
	return dashboard.NewAggregator(do.MustInvoke[*sandboxstore.Store](di), do.MustInvoke[*configstore.ConfigStore](di)), nil
}

func NewDashboardOverviewHub(di do.Injector) (*dashboard.Hub, error) {
	return dashboard.NewHub(do.MustInvoke[context.Context](di), do.MustInvoke[*dashboard.Aggregator](di), 250*time.Millisecond), nil
}

func NewSandboxStreamBroker(di do.Injector) (*sandboxes.StreamBroker, error) {
	broker, err := sandboxes.NewStreamBroker(di)
	if err != nil {
		return nil, err
	}
	if cfg, cfgErr := do.Invoke[*appconfig.Config](di); cfgErr == nil && cfg.EventStream.Enabled {
		if bridge, bridgeErr := do.Invoke[*eventStreamBridge](di); bridgeErr == nil && bridge != nil {
			broker.SetObserver(bridge.PublishSandboxWatch)
		}
	}
	return broker, nil
}

func NewRunLogHub(di do.Injector) (*runs.RunLogHub, error) {
	hub := runs.NewRunLogHub()
	if cfg, cfgErr := do.Invoke[*appconfig.Config](di); cfgErr == nil && cfg.EventStream.Enabled {
		if bridge, err := do.Invoke[*eventStreamBridge](di); err == nil && bridge != nil {
			hub.SetObserver(bridge.PublishRunLog)
		}
	}
	return hub, nil
}

func registerProxyRoutes(app *echo.Echo, di do.Injector) {
	bridge := do.MustInvoke[*adapters.SandboxRPCBridge](di)
	proxy.RegisterJupyterRoutes(app, proxy.JupyterOptions{
		BasePath: do.MustInvoke[*appconfig.Config](di).JupyterProxyBasePath,
		Store:    do.MustInvoke[*sandboxstore.Store](di),
		Logger:   do.MustInvoke[*slog.Logger](di),
		EnsureReady: func(ctx context.Context, sandboxID string) (domain.ProxyState, error) {
			return bridge.EnsureSessionProxyReady(ctx, sandboxID)
		},
	})
}

func registerWorkspaceRoutes(app *echo.Echo, di do.Injector) {
	config := do.MustInvoke[*appconfig.Config](di)
	configDB := do.MustInvoke[*configstore.ConfigStore](di)
	proxy.RegisterWorkspaceRoutes(app, proxy.WorkspaceOptions{
		UploadLimitBytes: config.WorkspaceUploadLimitBytes,
		Load: func(ctx context.Context, workspaceID string) (domain.WorkspaceConfig, workspaces.FileWorkspaceContent, error) {
			workspace, err := configDB.GetWorkspaceConfig(ctx, workspaceID)
			if err != nil {
				return domain.WorkspaceConfig{}, workspaces.FileWorkspaceContent{}, err
			}
			if strings.ToLower(strings.TrimSpace(workspace.Type)) != "file" {
				return domain.WorkspaceConfig{}, workspaces.FileWorkspaceContent{}, domain.ClassifyError(domain.ErrInvalidArgument, fmt.Sprintf("workspace config %s is not a file workspace", workspace.ID), nil)
			}
			content, err := workspaces.OpenFileWorkspaceContent(config, workspace)
			if err != nil {
				return domain.WorkspaceConfig{}, workspaces.FileWorkspaceContent{}, err
			}
			return workspace, content, nil
		},
	})
}

func registerRuntimeLLMFacadeRoutes(app *echo.Echo, di do.Injector) {
	config := do.MustInvoke[*appconfig.Config](di)
	configDB := do.MustInvoke[*configstore.ConfigStore](di)
	proxy.RegisterRuntimeLLMFacadeRoutes(app, proxy.RuntimeLLMOptions{
		Tokens:    configDB,
		Sandboxes: do.MustInvoke[*sandboxstore.Store](di),
		// The token names the connection, so the proxy looks it up rather than
		// choosing one, and no protocol preference applies: the request already
		// belongs to that connection. The requested model is forwarded to it
		// verbatim, which is what makes the daemon a weak caller.
		Connections: func(ctx context.Context, connectionID, model string) (llms.ResolvedTarget, error) {
			catalog, err := llms.LoadCatalog(ctx, configDB)
			if err != nil {
				return llms.ResolvedTarget{}, err
			}
			return catalog.Resolve(connectionID, model, nil)
		},
		Client:          proxy.NewRuntimeLLMHTTPClient(config.LLMTimeout),
		MaxOutputTokens: config.LLMMaxOutputTokens,
		Logger:          do.MustInvoke[*slog.Logger](di),
	})
}

func registerWebhookRoutes(app *echo.Echo, di do.Injector) {
	configDB := do.MustInvoke[*configstore.ConfigStore](di)
	schedulerController := do.MustInvoke[*schedulers.Controller](di)
	webhooks.RegisterRoutes(app, webhooks.RouteOptions{
		Store:            configDB,
		QueryStore:       configDB,
		Sandboxes:        do.MustInvoke[*sandboxstore.Store](di),
		WebhookBodyLimit: do.MustInvoke[*appconfig.Config](di).WebhookBodyLimitBytes,
		RunStopper:       schedulerController.SchedulerRuns(),
	})
}
