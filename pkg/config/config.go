package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/pkg/deployment"
	"github.com/chaitin/agent-compose/pkg/egress"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxinit"
)

const DefaultWorkspaceUploadLimitBytes int64 = 1 << 30

// Default agent input limits. They are daemon-wide and overridable through
// AGENT_INPUT_* environment variables.
const (
	DefaultAgentInputFileLimitBytes int64 = 10 << 20
	DefaultAgentInputTurnLimitBytes int64 = 32 << 20
	DefaultAgentInputFileLimit      int   = 20

	// Upload-sourced files (UploadRunInput) have their own, larger budget so a
	// large attachment never consumes the inline request budget. The TTL must
	// cover sandbox preparation (the default SANDBOX_START_TIMEOUT is 30m and
	// the image pull runs inside it): a run whose reference expires before
	// materialization fails before the agent starts.
	DefaultAgentInputUploadFileLimitBytes  int64         = 100 << 20
	DefaultAgentInputUploadTurnLimitBytes  int64         = 200 << 20
	DefaultAgentInputUploadStoreLimitBytes int64         = 8 << 30
	DefaultAgentInputUploadTTL             time.Duration = time.Hour
)
const DefaultAgentComposeSocketPath = "/var/run/agent-compose.sock"
const DefaultAgentTimeout = 10 * time.Hour

// DefaultLLMProbeTimeout bounds one upstream LLM probe when LLM_PROBE_TIMEOUT is
// unset. It is the single source of truth for that budget: pkg/llms uses it both
// as the fallback for a configuration that carries no timeout and as the timeout
// of a probe HTTP client built without one, so the two cannot drift apart.
const DefaultLLMProbeTimeout = 15 * time.Second

const defaultGuestHomePath = "/root"

const (
	DefaultSandboxCPUs       uint8  = 4
	DefaultSandboxMemoryMiB  uint32 = 4096
	DefaultSandboxDiskSizeGB int32  = 6
)

const (
	RuntimeDriverBoxlite      = "boxlite"
	RuntimeDriverDocker       = "docker"
	RuntimeDriverMicrosandbox = "microsandbox"
	RuntimeDriverK8s          = "k8s"
)

const (
	ImageStoreModeAuto   = "auto"
	ImageStoreModeDocker = "docker"
	ImageStoreModeOCI    = "oci"
)

var BuildVersion = "0"

type Config struct {
	AgentTelemetry     AgentTelemetryConfig
	DbAddr             string
	DbName             string
	DbTimeout          time.Duration
	SQLiteMaxOpenConns int
	// DBDriver selects SQLite (default) or an external PostgreSQL backend.
	// DBURL is only read when DBDriver is postgres.
	DBDriver                   DatabaseDriver
	DBURL                      string
	DBMaxOpenConns             int
	DBMaxIdleConns             int
	DBConnMaxLifetime          time.Duration
	DBConnectTimeout           time.Duration
	DataRoot                   string
	SandboxRoot                string
	SandboxRootExplicit        bool
	HttpListen                 string
	RuntimeListenAddr          string
	DaemonAuthToken            string
	AgentComposeSocket         string
	AgentComposeHost           string
	SandboxHostSocket          string
	SandboxHostMode            string
	WebhookBodyLimitBytes      int64
	WebhookQueueRulesJSON      string
	WebhookQueueDefaultWorkers int
	WorkspaceUploadLimitBytes  int64
	AgentInputFileLimitBytes   int64
	AgentInputTurnLimitBytes   int64
	AgentInputFileLimit        int
	// AgentInputUpload* configure the UploadRunInput staging area.
	AgentInputUploadFileLimitBytes  int64
	AgentInputUploadTurnLimitBytes  int64
	AgentInputUploadStoreLimitBytes int64
	AgentInputUploadTTL             time.Duration
	LLMAPIEndpoint                  string
	LLMAPIProtocol                  string
	LLMAPIKey                       string
	LLMModel                        string
	LLMTimeout                      time.Duration
	LLMMaxOutputTokens              int
	LLMUpstreamProbe                bool
	LLMProbeTimeout                 time.Duration
	CodexRequestMaxRetries          uint64
	CodexStreamMaxRetries           uint64
	CodexStreamIdleTimeout          time.Duration
	RuntimeBaseURL                  string
	AgentTimeout                    time.Duration
	SchedulerRunTimeout             time.Duration
	// EventDeliveryScope bounds which Projects receive an event a Project
	// published. Project content cannot change it.
	EventDeliveryScope domain.EventDeliveryScope
	// EventStream bounds the opt-in daemon observation-event subscription.
	EventStream EventStreamConfig
	// EventRetry bounds how often a topic event is offered to the scheduler
	// bus before it is dead-lettered.
	EventRetry EventRetryConfig
	// EventMaxHopDepth bounds vertical event-trigger chaining depth before an
	// event is dead-lettered as max_hop_depth_exceeded.
	EventMaxHopDepth int
	// DeploymentMode selects the top-level deployment policy (Docker or
	// Kubernetes). Docker is the default and allows a selectable runtime driver;
	// Kubernetes fixes the runtime to k8s and forbids driver configuration.
	DeploymentMode deployment.Mode
	// RuntimeDriver is the effective default runtime driver for new sandboxes:
	// k8s in Kubernetes deployment mode, otherwise RUNTIME_DRIVER (default docker).
	RuntimeDriver string
	// EgressUnenforceablePolicy decides whether a declared network policy the
	// selected driver cannot apply warns and runs or refuses the sandbox.
	EgressUnenforceablePolicy EgressUnenforceablePolicy
	// GlobalNetworkPolicy is the daemon-wide outer bound for every agent's
	// outbound network policy. It is nil when no global policy file is
	// configured, preserving the undeclared behavior.
	GlobalNetworkPolicy *egress.NetworkDeclaration
	// GlobalNetworkPolicyInfo identifies the file and digest the effective
	// daemon-wide policy was compiled from. It is zero when no policy is set.
	GlobalNetworkPolicyInfo GlobalNetworkPolicyInfo
	// EgressAuditLog is the append-only JSONL file the forward proxy writes
	// one decision record per line to. Empty disables persistent audit.
	EgressAuditLog string
	// EgressL7TLS is the opt-in TLS interception configuration. Its zero value
	// keeps the proxy on its L4 behavior.
	EgressL7TLS EgressL7TLSConfig
	// EgressUDP bounds the daemon's UDP tunnel resources: active tunnels per
	// sandbox and per-tunnel datagram/byte rates. loadEgressUDPConfig always
	// fills validated defaults.
	EgressUDP             EgressUDPConfig
	BoxliteHome           string
	BoxliteRuntimeDir     string
	DockerHome            string
	DockerHostSandboxRoot string
	DockerDefaultImage    string
	// DockerSandboxNetwork is the Docker network each newly-created Docker
	// sandbox container is attached to. Empty keeps the current behavior when
	// the daemon is on a single non-default network: the sandbox joins the
	// daemon's own network. A containerized daemon attached to multiple
	// non-default networks is ambiguous, so the driver fails closed instead of
	// guessing. Existing sandbox containers are reused as-is and keep their
	// current network until they are recreated.
	// When set, the network must be a user-defined network (the built-in
	// host/none/bridge/default networks are rejected) and must exist; the driver
	// fails closed if it does not. A containerized daemon must also be attached
	// to it, or the driver fails closed. The daemon must be reachable from the
	// network: the docker-compose.sandbox-network.yml overlay dual-homes the
	// daemon onto it and keeps the `container_name: agent-compose` alias, so the
	// default AGENT_COMPOSE_RUNTIME_BASE_URL (http://agent-compose:7410) keeps
	// resolving; only a hand-built separation that lacks that alias has to point
	// AGENT_COMPOSE_RUNTIME_BASE_URL at the daemon's address on the sandbox
	// network. The overlay sets this variable automatically, so operators
	// normally select the overlay instead of setting it by hand.
	// The driver injects the forward proxy whenever that URL is a non-loopback
	// address and does not verify it is reachable, so a network misconfiguration
	// silently drops enforcement rather than reporting the declaration
	// unenforced.
	DockerSandboxNetwork string
	// DockerSandboxNetworkStrict makes the configured Docker sandbox network
	// the outer default-deny boundary for an enforcing sandbox. It is only read
	// when SANDBOX_INIT_EGRESS=enforce; audit and off keep today's placement.
	// In strict mode DockerSandboxNetwork must name an existing user-defined
	// Docker network created with --internal (Internal=true), and the daemon
	// must be reachable from it at AGENT_COMPOSE_RUNTIME_BASE_URL. The driver
	// fails the sandbox start with a precise error instead of falling back to
	// the daemon or default network when any of that does not hold. A sandbox
	// created before strict mode was enabled keeps its network and is refused
	// on reuse until it is removed and created again.
	DockerSandboxNetworkStrict bool
	// SandboxInitEnabled makes newly created Docker sandboxes run the
	// agent-compose init process as PID 1 instead of docker-init plus a
	// keepalive shell. It only affects creation; an existing container keeps
	// the process model it was created with.
	SandboxInitEnabled bool
	// SandboxInitBinary is the guest path of the init binary. It is only used
	// when SandboxInitEnabled is true.
	SandboxInitBinary string
	// SandboxInitSocketDir is the host runtime directory containing one
	// <sandbox-id>/init.sock per init-enabled sandbox. It defaults to
	// $XDG_RUNTIME_DIR/agent-compose or /run/agent-compose.
	SandboxInitSocketDir string
	// SandboxInitEgress selects the init process's egress observer. "off" is
	// the default; "audit" reports workload connect calls without changing
	// them; "enforce" installs the seccomp mediation that redirects TCP connects
	// and UDP requests to the daemon forward proxy, while policy DNS stays on
	// the sandbox-local resolver.
	SandboxInitEgress string
	// SandboxEgressProfile selects the unified experimental egress profile.
	// "strict" turns on init, enforce, and the Docker supervisor so K8s CNI,
	// Micro SDK, and Docker no-NIC share one policy boundary. Unlike explicit
	// enforce mode, strict keeps an undeclared agent on an allow-all policy
	// that is still mediated through the proxy, so enabling the profile on an
	// existing deployment does not remove its egress.
	SandboxEgressProfile string
	// SandboxInitEgressAuditLog makes the daemon inject an init-side audit
	// JSONL path under GuestLogRoot. It is opt-in because Docker and Kubernetes
	// already capture init stderr.
	SandboxInitEgressAuditLog bool
	// SandboxSupervisorEnabled selects the independent Docker sandbox
	// supervisor: the workload container is created with NetworkMode=none and
	// reaches the daemon proxy only through a per-sandbox supervisor process
	// and a host-mounted Unix domain socket. It requires init and
	// SANDBOX_INIT_EGRESS=enforce; the old/default modes are untouched.
	SandboxSupervisorEnabled bool
	// SandboxSupervisorBinary is the host path of the ac-supervisor executable.
	// Empty discovers it next to the daemon binary and then falls back to
	// /app/ac-supervisor.
	SandboxSupervisorBinary string
	// SandboxSupervisorUID/GID optionally run ac-supervisor as a non-root host
	// identity. Zero (the default) keeps the supervisor as root.
	SandboxSupervisorUID int
	SandboxSupervisorGID int

	// SandboxInitLandlock selects the init process's filesystem confinement.
	// "off" is the default; "enforce" applies a Landlock ruleset to every
	// workload and requires a supporting guest kernel.
	SandboxInitLandlock string
	// SandboxInitLandlockFallback decides what init does when Landlock is
	// requested but unavailable: "fail" (the default) refuses to start
	// workloads unconfined; "warn" starts them and reports the degradation.
	SandboxInitLandlockFallback string
	// SandboxInitWorkloadUID/GID optionally run workload processes as a
	// non-root numeric identity. Zero keeps the historical root workload.
	SandboxInitWorkloadUID     int
	SandboxInitWorkloadGID     int
	MicrosandboxHome           string
	MicrosandboxMSBPath        string
	MicrosandboxLibPath        string
	MicrosandboxDefaultImage   string
	MicrosandboxInsecure       []string
	K8sHome                    string
	K8sKubeconfigPath          string
	K8sNamespace               string
	K8sDefaultImage            string
	K8sRuntimeBaseURL          string
	DefaultImage               string
	BoxRootfsPath              string
	ImageRegistry              string
	ImageStoreMode             string
	ImageCacheRoot             string
	ImageInsecureRegistries    []string
	SandboxCPUs                uint8
	SandboxMemoryMiB           uint32
	SandboxDiskSizeGB          int32
	CacheTTL                   time.Duration
	CleanupInterval            time.Duration
	WorkspaceCleanupTTL        time.Duration
	SandboxRetentionTTL        time.Duration
	SandboxArchiveRoot         string
	RunLogRetentionTTL         time.Duration
	RunLogArchiveRoot          string
	ImageCacheCleanupTTL       time.Duration
	ImagePullTimeout           time.Duration
	GuestWorkspacePath         string
	GuestHomePath              string
	GuestStateRoot             string
	GuestRuntimeRoot           string
	GuestLogRoot               string
	GuestAbiManifestPath       string
	JupyterGuestPort           int
	SandboxStartTimeout        time.Duration
	SandboxStopTimeout         time.Duration
	SandboxGracefulStopTimeout time.Duration
	JupyterReadyTimeout        time.Duration
	JupyterProxyBasePath       string
	CapGRPCListen              string
	CapGRPCTarget              string
	Version                    string

	// MicrosandboxDNSRebindProtection keeps the in-VM DNS proxy from returning
	// answers that point at private addresses. It defaults to true; deployments
	// that must resolve internal names turn it off explicitly.
	MicrosandboxDNSRebindProtection bool
}

func NewConfig(di do.Injector) (*Config, error) {
	logger := do.MustInvoke[*slog.Logger](di)

	dataRoot := os.Getenv("DATA_ROOT")
	if dataRoot == "" {
		dataRoot = defaultDataRoot()
	}

	sources, err := loadConfigSources(logger, dataRoot)
	if err != nil {
		return nil, err
	}
	if err := validateDeploymentRuntimeBaseURL(sources.Drivers.DeploymentMode, sources.DaemonHTTP); err != nil {
		return nil, err
	}
	warnPublicHTTPListen(logger, sources.DaemonHTTP.HttpListen)

	normalized, err := normalizeConfigPaths(configPathsToNormalize{
		DataRoot:              dataRoot,
		SandboxRoot:           sources.Sandbox.Root,
		SandboxArchiveRoot:    sources.Cleanup.SandboxArchiveRoot,
		RunLogArchiveRoot:     sources.Cleanup.RunLogArchiveRoot,
		BoxliteHome:           sources.Drivers.BoxliteHome,
		BoxliteRuntimeDir:     sources.Drivers.BoxliteRuntimeDir,
		DockerHome:            sources.Drivers.DockerHome,
		DockerHostSandboxRoot: sources.Drivers.DockerHostSandboxRoot,
		MicrosandboxHome:      sources.Drivers.MicrosandboxHome,
		MicrosandboxMSBPath:   sources.Drivers.MicrosandboxMSBPath,
		MicrosandboxLibPath:   sources.Drivers.MicrosandboxLibPath,
		K8sHome:               sources.Drivers.K8sHome,
		ImageCacheRoot:        sources.Images.ImageCacheRoot,
		BoxRootfsPath:         sources.Images.BoxRootfsPath,
	})
	if err != nil {
		return nil, err
	}
	if err := ensureConfigDirsExist(normalized); err != nil {
		return nil, err
	}

	return buildConfig(sources, normalized), nil
}

// configSources bundles every environment-derived config group NewConfig
// assembles into the final *Config.
type configSources struct {
	AgentTelemetry   AgentTelemetryConfig
	Database         databaseConfig
	Sandbox          sandboxRootConfigValues
	DaemonHTTP       daemonHTTPConfig
	LLM              llmEnvConfig
	Timeouts         runtimeTimeoutsConfig
	Drivers          driverHomesConfig
	SandboxInit      sandboxInitConfig
	Images           imageEnvConfig
	Resources        sandboxResourceConfig
	Cleanup          cleanupConfigValues
	GuestPaths       *Config
	GuestABI         string
	SandboxTimeouts  sandboxTimeoutsConfig
	HTTPLimits       httpLimitsConfig
	EventDelivery    domain.EventDeliveryScope
	EventStream      EventStreamConfig
	EventRetry       EventRetryConfig
	EventMaxHopDepth int
	EgressEnforce    EgressUnenforceablePolicy
	GlobalPolicy     *egress.NetworkDeclaration
	GlobalPolicyInfo GlobalNetworkPolicyInfo
	EgressAuditLog   string
	EgressL7TLS      EgressL7TLSConfig
	EgressUDP        EgressUDPConfig
}

func loadConfigSources(logger *slog.Logger, dataRoot string) (configSources, error) {
	telemetry, err := loadAgentTelemetryConfig()
	if err != nil {
		return configSources{}, err
	}
	database, err := loadDatabaseConfig(logger, dataRoot)
	if err != nil {
		return configSources{}, err
	}
	sandbox, err := loadSandboxRootConfig(logger, dataRoot)
	if err != nil {
		return configSources{}, err
	}
	daemonHTTP, err := loadDaemonHTTPConfig()
	if err != nil {
		return configSources{}, err
	}
	drivers, err := loadDriverHomesConfig(logger, dataRoot)
	if err != nil {
		return configSources{}, err
	}
	sandboxInit, err := loadSandboxInitConfig()
	if err != nil {
		return configSources{}, err
	}
	images, err := loadImageEnvConfig(dataRoot)
	if err != nil {
		return configSources{}, err
	}
	resources, err := loadSandboxResourceConfig(logger)
	if err != nil {
		return configSources{}, err
	}
	cleanup, err := loadCleanupConfig(dataRoot)
	if err != nil {
		return configSources{}, err
	}
	guestPaths := &Config{
		GuestWorkspacePath: os.Getenv("GUEST_WORKSPACE"),
		GuestStateRoot:     os.Getenv("GUEST_STATE_ROOT"),
		GuestRuntimeRoot:   os.Getenv("GUEST_RUNTIME_ROOT"),
		GuestLogRoot:       os.Getenv("GUEST_LOG_ROOT"),
	}
	ApplyDefaultGuestPaths(guestPaths)
	sandboxTimeouts, err := loadSandboxTimeoutsConfig(logger)
	if err != nil {
		return configSources{}, err
	}
	eventDelivery, err := loadEventDeliveryScope()
	if err != nil {
		return configSources{}, err
	}
	eventStream, err := loadEventStreamConfig()
	if err != nil {
		return configSources{}, err
	}
	eventRetry, err := loadEventRetryConfig()
	if err != nil {
		return configSources{}, err
	}
	eventMaxHopDepth, err := loadEventMaxHopDepth()
	if err != nil {
		return configSources{}, err
	}
	egressEnforce, err := loadEgressUnenforceablePolicy()
	if err != nil {
		return configSources{}, err
	}
	globalPolicy, globalPolicyInfo, err := loadGlobalNetworkPolicy()
	if err != nil {
		return configSources{}, err
	}
	egressAuditLog, err := loadEgressAuditLogPath()
	if err != nil {
		return configSources{}, err
	}
	egressL7TLS, err := loadEgressL7TLSConfig()
	if err != nil {
		return configSources{}, err
	}
	egressUDP := loadEgressUDPConfig(logger)
	if egressL7TLS.MITM && !egressL7TLS.ConfiguredCA() {
		logger.Warn("egress L7 TLS interception is enabled without a configured CA; an ephemeral CA will be generated, so a sandbox cannot trust it across a daemon restart")
	}
	if globalPolicyInfo.Path != "" {
		// Name the exact bytes in the startup log as well as the admission
		// report, so a daemon restart is auditable even before a project is
		// applied. The path and digest are not secrets; the rules themselves stay
		// out of the log.
		logger.Info("daemon-wide network policy loaded", "source", globalPolicyInfo.Path, "sha256", globalPolicyInfo.SHA256)
	}
	return configSources{
		AgentTelemetry:   telemetry,
		Database:         database,
		Sandbox:          sandbox,
		DaemonHTTP:       daemonHTTP,
		LLM:              loadLLMEnvConfig(logger),
		Timeouts:         loadRuntimeTimeoutsConfig(logger),
		Drivers:          drivers,
		SandboxInit:      sandboxInit,
		Images:           images,
		Resources:        resources,
		Cleanup:          cleanup,
		GuestPaths:       guestPaths,
		GuestABI:         loadGuestABIManifestPath(),
		SandboxTimeouts:  sandboxTimeouts,
		HTTPLimits:       loadHTTPLimitsConfig(logger),
		EventDelivery:    eventDelivery,
		EventStream:      eventStream,
		EventRetry:       eventRetry,
		EventMaxHopDepth: eventMaxHopDepth,
		EgressEnforce:    egressEnforce,
		GlobalPolicy:     globalPolicy,
		GlobalPolicyInfo: globalPolicyInfo,
		EgressAuditLog:   egressAuditLog,
		EgressL7TLS:      egressL7TLS,
		EgressUDP:        egressUDP,
	}, nil
}

func ensureConfigDirsExist(normalized configPathsToNormalize) error {
	dirs := map[string]string{
		"DATA_ROOT":         normalized.DataRoot,
		"SANDBOX_ROOT":      normalized.SandboxRoot,
		"BOXLITE_HOME":      normalized.BoxliteHome,
		"DOCKER_HOME":       normalized.DockerHome,
		"IMAGE_CACHE_ROOT":  normalized.ImageCacheRoot,
		"MICROSANDBOX_HOME": normalized.MicrosandboxHome,
		"K8S_HOME":          normalized.K8sHome,
	}
	for name, dir := range dirs {
		if err := ensureDirExists(dir); err != nil {
			return fmt.Errorf("ensure %s exists: %w", name, err)
		}
	}
	return nil
}

func buildConfig(sources configSources, normalized configPathsToNormalize) *Config {
	database, sandbox, daemonHTTP := sources.Database, sources.Sandbox, sources.DaemonHTTP
	llm, timeouts, drivers := sources.LLM, sources.Timeouts, sources.Drivers
	images, resources, cleanup := sources.Images, sources.Resources, sources.Cleanup
	guestPaths, sandboxTimeouts, httpLimits := sources.GuestPaths, sources.SandboxTimeouts, sources.HTTPLimits
	return &Config{

		AgentTelemetry:                  sources.AgentTelemetry,
		DbAddr:                          database.DbAddr,
		DbName:                          database.DbName,
		DbTimeout:                       database.DbTimeout,
		SQLiteMaxOpenConns:              database.SQLiteMaxOpenConns,
		DBDriver:                        database.Driver,
		DBURL:                           database.DatabaseURL,
		DBMaxOpenConns:                  database.MaxOpenConns,
		DBMaxIdleConns:                  database.MaxIdleConns,
		DBConnMaxLifetime:               database.ConnMaxLifetime,
		DBConnectTimeout:                database.ConnectTimeout,
		DataRoot:                        normalized.DataRoot,
		SandboxRoot:                     normalized.SandboxRoot,
		SandboxRootExplicit:             sandbox.Explicit,
		HttpListen:                      daemonHTTP.HttpListen,
		RuntimeListenAddr:               daemonHTTP.RuntimeListenAddr,
		DaemonAuthToken:                 daemonHTTP.DaemonAuthToken,
		AgentComposeSocket:              daemonHTTP.AgentComposeSocket,
		AgentComposeHost:                daemonHTTP.AgentComposeHost,
		SandboxHostSocket:               daemonHTTP.SandboxHostSocket,
		SandboxHostMode:                 daemonHTTP.SandboxHostMode,
		WebhookBodyLimitBytes:           httpLimits.WebhookBodyLimitBytes,
		WebhookQueueRulesJSON:           httpLimits.WebhookQueueRulesJSON,
		WebhookQueueDefaultWorkers:      httpLimits.WebhookQueueDefaultWorkers,
		WorkspaceUploadLimitBytes:       httpLimits.WorkspaceUploadLimitBytes,
		AgentInputFileLimitBytes:        httpLimits.AgentInputFileLimitBytes,
		AgentInputTurnLimitBytes:        httpLimits.AgentInputTurnLimitBytes,
		AgentInputFileLimit:             httpLimits.AgentInputFileLimit,
		AgentInputUploadFileLimitBytes:  httpLimits.AgentInputUploadFileLimitBytes,
		AgentInputUploadTurnLimitBytes:  httpLimits.AgentInputUploadTurnLimitBytes,
		AgentInputUploadStoreLimitBytes: httpLimits.AgentInputUploadStoreLimitBytes,
		AgentInputUploadTTL:             httpLimits.AgentInputUploadTTL,
		LLMAPIEndpoint:                  llm.LLMAPIEndpoint,
		LLMAPIProtocol:                  llm.LLMAPIProtocol,
		LLMAPIKey:                       llm.LLMAPIKey,
		LLMModel:                        llm.LLMModel,
		LLMTimeout:                      llm.LLMTimeout,
		LLMMaxOutputTokens:              llm.LLMMaxOutputTokens,
		LLMUpstreamProbe:                llm.LLMUpstreamProbe,
		LLMProbeTimeout:                 llm.LLMProbeTimeout,
		CodexRequestMaxRetries:          llm.CodexRequestMaxRetries,
		CodexStreamMaxRetries:           llm.CodexStreamMaxRetries,
		CodexStreamIdleTimeout:          llm.CodexStreamIdleTimeout,
		RuntimeBaseURL:                  daemonHTTP.RuntimeBaseURL,
		AgentTimeout:                    timeouts.AgentTimeout,
		SchedulerRunTimeout:             timeouts.SchedulerRunTimeout,
		EventDeliveryScope:              sources.EventDelivery,
		EventStream:                     sources.EventStream,
		EventRetry:                      sources.EventRetry,
		EventMaxHopDepth:                sources.EventMaxHopDepth,
		DeploymentMode:                  drivers.DeploymentMode,
		RuntimeDriver:                   drivers.RuntimeDriver,
		EgressUnenforceablePolicy:       sources.EgressEnforce,
		GlobalNetworkPolicy:             sources.GlobalPolicy,
		GlobalNetworkPolicyInfo:         sources.GlobalPolicyInfo,
		EgressAuditLog:                  sources.EgressAuditLog,
		EgressL7TLS:                     sources.EgressL7TLS,
		EgressUDP:                       sources.EgressUDP,
		BoxliteHome:                     normalized.BoxliteHome,
		BoxliteRuntimeDir:               normalized.BoxliteRuntimeDir,
		DockerHome:                      normalized.DockerHome,
		DockerHostSandboxRoot:           normalized.DockerHostSandboxRoot,
		DockerSandboxNetwork:            drivers.DockerSandboxNetwork,
		DockerSandboxNetworkStrict:      drivers.DockerSandboxNetworkStrict,
		SandboxInitEnabled:              sources.SandboxInit.Enabled,
		SandboxInitBinary:               sources.SandboxInit.Binary,
		SandboxInitSocketDir:            sources.SandboxInit.SocketDir,
		SandboxInitEgress:               string(sources.SandboxInit.Egress),
		SandboxEgressProfile:            string(sources.SandboxInit.EgressProfile),
		SandboxInitEgressAuditLog:       sources.SandboxInit.EgressAuditLog,
		SandboxSupervisorEnabled:        sources.SandboxInit.Supervisor,
		SandboxSupervisorBinary:         sources.SandboxInit.SupervisorBinary,
		SandboxSupervisorUID:            sources.SandboxInit.SupervisorUID,
		SandboxSupervisorGID:            sources.SandboxInit.SupervisorGID,
		SandboxInitLandlock:             string(sources.SandboxInit.Landlock),
		SandboxInitLandlockFallback:     string(sources.SandboxInit.LandlockFallback),
		SandboxInitWorkloadUID:          sources.SandboxInit.WorkloadUID,
		SandboxInitWorkloadGID:          sources.SandboxInit.WorkloadGID,
		DockerDefaultImage:              images.DockerDefaultImage,
		MicrosandboxHome:                normalized.MicrosandboxHome,
		MicrosandboxMSBPath:             normalized.MicrosandboxMSBPath,
		MicrosandboxLibPath:             normalized.MicrosandboxLibPath,
		MicrosandboxDefaultImage:        images.MicrosandboxDefaultImage,
		MicrosandboxInsecure:            images.MicrosandboxInsecure,
		K8sHome:                         normalized.K8sHome,
		K8sKubeconfigPath:               drivers.K8sKubeconfigPath,
		K8sNamespace:                    drivers.K8sNamespace,
		K8sDefaultImage:                 images.K8sDefaultImage,
		K8sRuntimeBaseURL:               daemonHTTP.K8sRuntimeBaseURL,
		DefaultImage:                    images.DefaultImage,
		BoxRootfsPath:                   normalized.BoxRootfsPath,
		ImageRegistry:                   images.ImageRegistry,
		ImageStoreMode:                  images.ImageStoreMode,
		ImageCacheRoot:                  normalized.ImageCacheRoot,
		ImageInsecureRegistries:         images.ImageInsecureRegistries,
		SandboxCPUs:                     resources.SandboxCPUs,
		SandboxMemoryMiB:                resources.SandboxMemoryMiB,
		SandboxDiskSizeGB:               resources.SandboxDiskSizeGB,
		CacheTTL:                        resources.CacheTTL,
		CleanupInterval:                 cleanup.CleanupInterval,
		WorkspaceCleanupTTL:             cleanup.WorkspaceCleanupTTL,
		SandboxRetentionTTL:             cleanup.SandboxRetentionTTL,
		SandboxArchiveRoot:              normalized.SandboxArchiveRoot,
		RunLogRetentionTTL:              cleanup.RunLogRetentionTTL,
		RunLogArchiveRoot:               normalized.RunLogArchiveRoot,
		ImageCacheCleanupTTL:            cleanup.ImageCacheCleanupTTL,
		ImagePullTimeout:                timeouts.ImagePullTimeout,
		GuestWorkspacePath:              guestPaths.GuestWorkspacePath,
		GuestHomePath:                   guestPaths.GuestHomePath,
		GuestStateRoot:                  guestPaths.GuestStateRoot,
		GuestRuntimeRoot:                guestPaths.GuestRuntimeRoot,
		GuestLogRoot:                    guestPaths.GuestLogRoot,
		GuestAbiManifestPath:            sources.GuestABI,
		JupyterGuestPort:                sandboxTimeouts.JupyterGuestPort,
		SandboxStartTimeout:             sandboxTimeouts.StartTimeout,
		SandboxStopTimeout:              sandboxTimeouts.StopTimeout,
		SandboxGracefulStopTimeout:      sandboxTimeouts.GracefulStopTimeout,
		JupyterReadyTimeout:             sandboxTimeouts.JupyterReadyTimeout,
		JupyterProxyBasePath:            sandboxTimeouts.JupyterProxyBase,
		CapGRPCListen:                   strings.TrimSpace(os.Getenv("CAP_GRPC_LISTEN")),
		CapGRPCTarget:                   strings.TrimSpace(os.Getenv("CAP_GRPC_TARGET")),
		Version:                         BuildVersion,

		MicrosandboxDNSRebindProtection: drivers.MicrosandboxDNSRebindProtection,
	}
}

// databaseConfig holds the database settings NewConfig derives from the
// environment. SQLite fields are always populated; PostgreSQL fields are only
// meaningful when Driver is postgres.
type databaseConfig struct {
	Driver             DatabaseDriver
	DbAddr             string
	DbName             string
	DbTimeout          time.Duration
	SQLiteMaxOpenConns int

	DatabaseURL     string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnectTimeout  time.Duration
}

func loadDatabaseConfig(logger *slog.Logger, dataRoot string) (databaseConfig, error) {
	dbTimeout := 16 * time.Second
	if raw := os.Getenv("DB_TIMEOUT"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse database timeout duration", "dbTimeoutStr", raw)
		} else if parsed > time.Millisecond {
			dbTimeout = parsed
			logger.Info("dbTimeout updated", "dbTimeout", dbTimeout)
		}
	}
	sqliteMaxOpenConns, err := sqliteMaxOpenConnsFromEnvironment()
	if err != nil {
		return databaseConfig{}, err
	}
	driver, err := loadDatabaseDriver()
	if err != nil {
		return databaseConfig{}, err
	}
	databaseURL, err := loadDatabaseURL(driver, logger)
	if err != nil {
		return databaseConfig{}, err
	}
	pool, err := loadDatabasePoolSettings(driver)
	if err != nil {
		return databaseConfig{}, err
	}
	return databaseConfig{
		Driver:             driver,
		DbAddr:             filepath.Join(dataRoot, "data.db"),
		DbName:             "agent_compose",
		DbTimeout:          dbTimeout,
		SQLiteMaxOpenConns: sqliteMaxOpenConns,
		DatabaseURL:        databaseURL,
		MaxOpenConns:       pool.maxOpenConns,
		MaxIdleConns:       pool.maxIdleConns,
		ConnMaxLifetime:    pool.connMaxLifetime,
		ConnectTimeout:     pool.connectTimeout,
	}, nil
}

// sandboxRootConfigValues is the resolved sandbox storage root, along with
// whether it was set explicitly (vs. defaulted or migrated from the legacy
// sessions root).
type sandboxRootConfigValues struct {
	Explicit bool
	Root     string
}

func loadSandboxRootConfig(logger *slog.Logger, dataRoot string) (sandboxRootConfigValues, error) {
	sandboxRootExplicit := strings.TrimSpace(os.Getenv("SANDBOX_ROOT")) != "" || strings.TrimSpace(os.Getenv("SESSION_ROOT")) != ""
	sandboxRoot, err := envWithLegacy(logger, "SANDBOX_ROOT", "SESSION_ROOT")
	if err != nil {
		return sandboxRootConfigValues{}, err
	}
	sandboxRoot = strings.TrimSpace(sandboxRoot)
	if sandboxRoot == "" {
		legacyRoot := filepath.Join(dataRoot, "sessions")
		if nonEmpty, inspectErr := pathHasEntries(legacyRoot); inspectErr != nil {
			return sandboxRootConfigValues{}, fmt.Errorf("inspect legacy sessions root %s: %w", legacyRoot, inspectErr)
		} else if nonEmpty {
			sandboxRoot = legacyRoot
			logger.Warn("using deprecated sessions storage root", "path", legacyRoot, "replacement", filepath.Join(dataRoot, "sandboxes"))
		} else {
			sandboxRoot = filepath.Join(dataRoot, "sandboxes")
		}
	}
	return sandboxRootConfigValues{Explicit: sandboxRootExplicit, Root: sandboxRoot}, nil
}

// daemonHTTPConfig holds the daemon's own listen/auth settings, as opposed to
// the LLM or scheduler HTTP endpoints it talks to.
type daemonHTTPConfig struct {
	HttpListen         string
	RuntimeListenAddr  string
	RuntimeBaseURL     string
	K8sRuntimeBaseURL  string
	DaemonAuthToken    string
	AgentComposeSocket string
	AgentComposeHost   string
	SandboxHostSocket  string
	SandboxHostMode    string
}

func loadDaemonHTTPConfig() (daemonHTTPConfig, error) {
	httpListen := strings.TrimSpace(os.Getenv("HTTP_LISTEN"))
	if httpListen != "" {
		if err := validateTCPListenAddress("HTTP_LISTEN", httpListen); err != nil {
			return daemonHTTPConfig{}, err
		}
	}
	daemonAuthToken := strings.TrimSpace(os.Getenv("AGENT_COMPOSE_AUTH_TOKEN"))
	agentComposeSocket, err := resolveAgentComposeSocket(os.Getenv("AGENT_COMPOSE_SOCKET"))
	if err != nil {
		return daemonHTTPConfig{}, err
	}
	agentComposeHost := strings.TrimSpace(os.Getenv("AGENT_COMPOSE_HOST"))
	if agentComposeHost != "" {
		if err := validateAgentComposeHost(agentComposeHost); err != nil {
			return daemonHTTPConfig{}, err
		}
	}
	sandboxHostSocket, err := resolveSandboxHostSocket(os.Getenv("AGENT_COMPOSE_SANDBOX_HOST_SOCKET"))
	if err != nil {
		return daemonHTTPConfig{}, err
	}
	sandboxHostMode, err := resolveSandboxHostMode(os.Getenv("AGENT_COMPOSE_SANDBOX_HOST_MODE"))
	if err != nil {
		return daemonHTTPConfig{}, err
	}
	settings := daemonHTTPConfig{
		HttpListen:         httpListen,
		RuntimeListenAddr:  strings.TrimSpace(os.Getenv(RuntimeListenAddrEnvName)),
		RuntimeBaseURL:     strings.TrimRight(strings.TrimSpace(os.Getenv("AGENT_COMPOSE_RUNTIME_BASE_URL")), "/"),
		K8sRuntimeBaseURL:  strings.TrimRight(strings.TrimSpace(os.Getenv("K8S_RUNTIME_BASE_URL")), "/"),
		DaemonAuthToken:    daemonAuthToken,
		AgentComposeSocket: agentComposeSocket,
		AgentComposeHost:   agentComposeHost,
		SandboxHostSocket:  sandboxHostSocket,
		SandboxHostMode:    sandboxHostMode,
	}
	if settings.RuntimeListenAddr != "" {
		if err := settings.resolveSplitRuntimeURLs(); err != nil {
			return daemonHTTPConfig{}, err
		}
	}
	return settings, nil
}

// llmEnvConfig holds the LLM endpoint/credentials and the Codex runtime
// retry/timeout settings derived from it.
type llmEnvConfig struct {
	LLMAPIEndpoint         string
	LLMAPIProtocol         string
	LLMAPIKey              string
	LLMModel               string
	LLMMaxOutputTokens     int
	LLMUpstreamProbe       bool
	LLMProbeTimeout        time.Duration
	LLMTimeout             time.Duration
	CodexRequestMaxRetries uint64
	CodexStreamMaxRetries  uint64
	CodexStreamIdleTimeout time.Duration
}

func loadLLMEnvConfig(logger *slog.Logger) llmEnvConfig {
	llmAPIEndpoint := os.Getenv("LLM_API_ENDPOINT")
	llmAPIProtocol := strings.ToLower(strings.TrimSpace(os.Getenv("LLM_API_PROTOCOL")))
	llmAPIKey := getenvFirst("LLM_API_KEY", "OPENAI_API_KEY")

	llmModel := os.Getenv("LLM_MODEL")
	llmMaxOutputTokens := envPositiveInt(logger, "LLM_MAX_OUTPUT_TOKENS")

	llmTimeout := 60 * time.Second
	if raw := strings.TrimSpace(os.Getenv("LLM_TIMEOUT")); raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse LLM_TIMEOUT", "value", raw, "error", err)
		} else {
			llmTimeout = parsed
		}
	}
	codexRuntime := loadCodexRuntimeConfig(logger, llmTimeout)
	// Upstream probing is a diagnostic: it verifies which protocols an endpoint
	// actually serves. It is on by default because a wrong protocol declaration
	// otherwise fails only at request time, and it can be turned off for
	// deployments that do not want probe traffic.
	llmUpstreamProbe := true
	if raw := strings.TrimSpace(os.Getenv("LLM_UPSTREAM_PROBE")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			logger.Warn("failed to parse LLM_UPSTREAM_PROBE", "value", raw, "error", err)
		} else {
			llmUpstreamProbe = parsed
		}
	}
	llmProbeTimeout := DefaultLLMProbeTimeout
	// The value is trimmed like the other environment switches: a value copied
	// into a .env file routinely carries the whitespace around it, and the probe
	// budget otherwise silently fell back to the default.
	if raw := strings.TrimSpace(os.Getenv("LLM_PROBE_TIMEOUT")); raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse LLM_PROBE_TIMEOUT", "value", raw, "error", err)
		} else if parsed <= 0 {
			logger.Warn("ignored non-positive LLM_PROBE_TIMEOUT", "value", raw)
		} else {
			llmProbeTimeout = parsed
		}
	}
	return llmEnvConfig{
		LLMAPIEndpoint:         llmAPIEndpoint,
		LLMAPIProtocol:         llmAPIProtocol,
		LLMAPIKey:              llmAPIKey,
		LLMModel:               llmModel,
		LLMMaxOutputTokens:     llmMaxOutputTokens,
		LLMUpstreamProbe:       llmUpstreamProbe,
		LLMProbeTimeout:        llmProbeTimeout,
		LLMTimeout:             llmTimeout,
		CodexRequestMaxRetries: codexRuntime.requestMaxRetries,
		CodexStreamMaxRetries:  codexRuntime.streamMaxRetries,
		CodexStreamIdleTimeout: codexRuntime.streamIdleTimeout,
	}
}

// runtimeTimeoutsConfig holds the agent/image-pull/scheduler-run timeouts
// that gate how long the daemon waits on runtime operations.
type runtimeTimeoutsConfig struct {
	AgentTimeout        time.Duration
	ImagePullTimeout    time.Duration
	SchedulerRunTimeout time.Duration
}

func loadRuntimeTimeoutsConfig(logger *slog.Logger) runtimeTimeoutsConfig {
	agentTimeout := DefaultAgentTimeout
	if raw := os.Getenv("AGENT_TIMEOUT"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse AGENT_TIMEOUT", "value", raw, "error", err)
		} else if parsed <= 0 {
			logger.Warn("ignored non-positive AGENT_TIMEOUT", "value", raw)
		} else {
			agentTimeout = parsed
		}
	}
	imagePullTimeout := 10 * time.Minute
	if raw := os.Getenv("IMAGE_PULL_TIMEOUT"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse IMAGE_PULL_TIMEOUT", "value", raw, "error", err)
		} else if parsed <= 0 {
			logger.Warn("ignored non-positive IMAGE_PULL_TIMEOUT", "value", raw)
		} else {
			imagePullTimeout = parsed
		}
	}
	schedulerRunTimeout := 20 * time.Minute
	schedulerRunTimeoutName := "SCHEDULER_RUN_TIMEOUT"
	rawSchedulerRunTimeout := os.Getenv(schedulerRunTimeoutName)
	if rawSchedulerRunTimeout == "" {
		schedulerRunTimeoutName = "LOADER_RUN_TIMEOUT"
		rawSchedulerRunTimeout = os.Getenv(schedulerRunTimeoutName)
		if rawSchedulerRunTimeout != "" {
			logger.Warn("LOADER_RUN_TIMEOUT is deprecated; use SCHEDULER_RUN_TIMEOUT")
		}
	}
	if raw := rawSchedulerRunTimeout; raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse "+schedulerRunTimeoutName, "value", raw, "error", err)
		} else if parsed <= 0 {
			logger.Warn("ignored non-positive "+schedulerRunTimeoutName, "value", raw)
		} else {
			schedulerRunTimeout = parsed
		}
	}
	return runtimeTimeoutsConfig{
		AgentTimeout:        agentTimeout,
		ImagePullTimeout:    imagePullTimeout,
		SchedulerRunTimeout: schedulerRunTimeout,
	}
}

// driverHomesConfig holds the selected runtime driver and each backend's
// home/lib paths before path normalization.
type driverHomesConfig struct {
	DeploymentMode             deployment.Mode
	RuntimeDriver              string
	BoxliteHome                string
	BoxliteRuntimeDir          string
	DockerHome                 string
	DockerHostSandboxRoot      string
	DockerSandboxNetwork       string
	DockerSandboxNetworkStrict bool
	MicrosandboxHome           string
	MicrosandboxMSBPath        string
	MicrosandboxLibPath        string
	K8sHome                    string
	K8sKubeconfigPath          string
	K8sNamespace               string

	// MicrosandboxDNSRebindProtection is the daemon-level default for the
	// in-VM DNS rebind protection.
	MicrosandboxDNSRebindProtection bool
}

func loadDriverHomesConfig(logger *slog.Logger, dataRoot string) (driverHomesConfig, error) {
	deploymentMode, err := deployment.ResolveMode(os.Getenv(deployment.ModeEnv))
	if err != nil {
		return driverHomesConfig{}, err
	}
	rawRuntimeDriver := strings.TrimSpace(os.Getenv("RUNTIME_DRIVER"))
	var runtimeDriver string
	if deploymentMode.IsKubernetes() {
		if rawRuntimeDriver != "" {
			return driverHomesConfig{}, fmt.Errorf("%s is not supported in k8s deployment mode; remove %s (the sandbox runtime is fixed to Kubernetes)", "RUNTIME_DRIVER", "RUNTIME_DRIVER")
		}
		runtimeDriver = RuntimeDriverK8s
	} else {
		if rawRuntimeDriver == "" {
			rawRuntimeDriver = RuntimeDriverDocker
		}
		selected, err := SelectableRuntimeDriver(rawRuntimeDriver)
		if err != nil {
			if ResolveRuntimeDriver(rawRuntimeDriver) == RuntimeDriverK8s {
				return driverHomesConfig{}, fmt.Errorf("RUNTIME_DRIVER=%s is not supported: k8s is a deployment mode, not a runtime driver; set %s=k8s and remove RUNTIME_DRIVER", strings.TrimSpace(rawRuntimeDriver), deployment.ModeEnv)
			}
			return driverHomesConfig{}, err
		}
		runtimeDriver = selected
	}
	if err := ValidateRuntimeDriver(runtimeDriver); err != nil {
		return driverHomesConfig{}, err
	}

	boxliteHome := os.Getenv("BOXLITE_HOME")
	if boxliteHome == "" {
		boxliteHome = filepath.Join(dataRoot, "boxlite")
	}

	boxliteRuntimeDir := os.Getenv("BOXLITE_RUNTIME_DIR")
	if boxliteRuntimeDir == "" {
		boxliteRuntimeDir = filepath.Join(".", "build", "boxlite", "runtime")
	}

	dockerHome := os.Getenv("DOCKER_HOME")
	if dockerHome == "" {
		dockerHome = filepath.Join(dataRoot, "docker")
	}
	dockerHostSandboxRoot, err := envWithLegacy(logger, "DOCKER_HOST_SANDBOX_ROOT", "DOCKER_HOST_SESSION_ROOT")
	if err != nil {
		return driverHomesConfig{}, err
	}
	// DOCKER_SANDBOX_NETWORK is left empty by default so a Docker sandbox keeps
	// joining the daemon's own network. It is trimmed, not normalized: the value
	// is a Docker network name, not a path. The sandbox-network overlay injects
	// it, so operators normally leave it unset and only select the overlay.
	dockerSandboxNetwork := strings.TrimSpace(os.Getenv(DockerSandboxNetworkEnvName))
	dockerSandboxNetworkStrict, err := loadDockerSandboxNetworkStrict()
	if err != nil {
		return driverHomesConfig{}, err
	}

	microsandboxHome := getenvFirst("MICROSANDBOX_HOME", "MSB_HOME")
	if microsandboxHome == "" {
		microsandboxHome = filepath.Join(dataRoot, "microsandbox")
	}

	microsandboxMSBPath := getenvFirst("MICROSANDBOX_MSB_PATH", "MSB_PATH")
	if microsandboxMSBPath == "" {
		microsandboxMSBPath = filepath.Join(".", "build", "microsandbox", "bin", "msb")
	}
	microsandboxLibPath := os.Getenv("MICROSANDBOX_LIB_PATH")
	if microsandboxLibPath == "" {
		microsandboxLibPath = filepath.Join(".", "build", "microsandbox", "lib", "libmicrosandbox_go_ffi.so")
	}
	// The in-VM DNS proxy refuses answers that point at private addresses,
	// which is what stops DNS rebinding. It stays on by default because guests
	// run untrusted agent-generated code; a deployment that must resolve
	// internal names (for example an intranet GitLab on a 10/8 address) turns
	// it off explicitly and takes on that SSRF surface.
	microsandboxDNSRebindProtection := loadMicrosandboxDNSRebindProtection(logger)

	k8sHome := os.Getenv("K8S_HOME")
	if k8sHome == "" {
		k8sHome = filepath.Join(dataRoot, "k8s")
	}
	// K8sKubeconfigPath is left empty unless K8S_KUBECONFIG is set, so the k8s
	// driver falls back to client-go's own default loading rules (KUBECONFIG
	// env, then ~/.kube/config), the same resolution kubectl uses. KUBECONFIG
	// itself is deliberately not read here: it becomes clientcmd's
	// ExplicitPath below (k8sRuntime.client), which only accepts a single
	// file, while KUBECONFIG's own documented form is a PATH-list-separator-
	// delimited list of files to merge - the default loading rules already
	// handle that correctly, so reading it into ExplicitPath here would only
	// break the multi-file case.
	k8sKubeconfigPath := strings.TrimSpace(os.Getenv("K8S_KUBECONFIG"))
	k8sNamespace := strings.TrimSpace(os.Getenv("K8S_NAMESPACE"))
	if k8sNamespace == "" {
		k8sNamespace = "default"
	}
	return driverHomesConfig{
		DeploymentMode:             deploymentMode,
		RuntimeDriver:              runtimeDriver,
		BoxliteHome:                boxliteHome,
		BoxliteRuntimeDir:          boxliteRuntimeDir,
		DockerHome:                 dockerHome,
		DockerHostSandboxRoot:      dockerHostSandboxRoot,
		DockerSandboxNetwork:       dockerSandboxNetwork,
		DockerSandboxNetworkStrict: dockerSandboxNetworkStrict,
		MicrosandboxHome:           microsandboxHome,
		MicrosandboxMSBPath:        microsandboxMSBPath,
		MicrosandboxLibPath:        microsandboxLibPath,
		K8sHome:                    k8sHome,
		K8sKubeconfigPath:          k8sKubeconfigPath,
		K8sNamespace:               k8sNamespace,

		MicrosandboxDNSRebindProtection: microsandboxDNSRebindProtection,
	}, nil
}

// loadMicrosandboxDNSRebindProtection reads MICROSANDBOX_DNS_REBIND_PROTECTION.
// An unset or unparseable value keeps the protection on: a deployment that
// needs internal names must opt out explicitly, and a typo must not silently
// weaken every sandbox. The parse failure is still logged.
func loadMicrosandboxDNSRebindProtection(logger *slog.Logger) bool {
	rebindProtection := true
	raw := strings.TrimSpace(os.Getenv("MICROSANDBOX_DNS_REBIND_PROTECTION"))
	if raw == "" {
		return rebindProtection
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		logger.Warn("failed to parse MICROSANDBOX_DNS_REBIND_PROTECTION", "value", raw, "error", err)
		return rebindProtection
	}
	return parsed
}

// imageEnvConfig holds the default guest images and image cache/registry
// settings.
type imageEnvConfig struct {
	DefaultImage             string
	MicrosandboxDefaultImage string
	DockerDefaultImage       string
	K8sDefaultImage          string
	MicrosandboxInsecure     []string
	BoxRootfsPath            string
	ImageRegistry            string
	ImageStoreMode           string
	ImageCacheRoot           string
	ImageInsecureRegistries  []string
}

// sandboxInitConfig holds the experimental sandbox init switch.
type sandboxInitConfig struct {
	Enabled       bool
	Binary        string
	SocketDir     string
	Egress        sandboxinit.EgressMode
	EgressProfile string
	// EgressAuditLog makes the daemon inject the guest path of an init-side
	// JSONL audit sink. It is opt-in because Docker and Kubernetes already
	// capture init stderr; the file is an additional, queryable copy.
	EgressAuditLog   bool
	Landlock         sandboxinit.LandlockMode
	LandlockFallback sandboxinit.LandlockFallback
	WorkloadUID      int
	WorkloadGID      int
	Supervisor       bool
	SupervisorBinary string
	SupervisorUID    int
	SupervisorGID    int
}

// DefaultSandboxInitBinary is the guest path shipped by the guest image. A
// deployment that mounts the binary elsewhere sets SANDBOX_INIT_BINARY.
const DefaultSandboxInitBinary = "/.agent-compose/ac-init"

// MaxSandboxInitSocketPathLength is the longest Linux sun_path this project
// accepts for a control socket (sun_path itself is 108 bytes including the
// trailing NUL; 100 leaves room for a future hash/alias suffix).
const MaxSandboxInitSocketPathLength = 100

// sandboxIDHexLength is the length of the SHA-256 hex sandbox IDs the daemon
// generates. Startup validation uses it to reject a runtime root that cannot
// hold the longest possible socket before any sandbox is created.
const sandboxIDHexLength = 64

func loadSandboxInitConfig() (sandboxInitConfig, error) {
	config := sandboxInitConfig{Binary: DefaultSandboxInitBinary}
	raw := strings.TrimSpace(os.Getenv("SANDBOX_INIT_ENABLED"))
	if raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_ENABLED must be true or false: %w", err)
		}
		config.Enabled = enabled
	}
	if binary := strings.TrimSpace(os.Getenv("SANDBOX_INIT_BINARY")); binary != "" {
		config.Binary = binary
	}
	profile := strings.ToLower(strings.TrimSpace(os.Getenv("SANDBOX_EGRESS_PROFILE")))
	switch profile {
	case "", "off":
		config.EgressProfile = ""
	case "strict":
		if raw := strings.TrimSpace(os.Getenv("SANDBOX_INIT_ENABLED")); raw != "" {
			if enabled, err := strconv.ParseBool(raw); err == nil && !enabled {
				return sandboxInitConfig{}, fmt.Errorf("SANDBOX_EGRESS_PROFILE=strict requires SANDBOX_INIT_ENABLED=true")
			}
		}
		config.Enabled = true
		config.EgressProfile = "strict"
	default:
		return sandboxInitConfig{}, fmt.Errorf("SANDBOX_EGRESS_PROFILE must be off or strict, got %q", profile)
	}
	egressMode, err := sandboxinit.ParseEgressMode(os.Getenv(sandboxinit.EgressModeEnvVar))
	if err != nil {
		return sandboxInitConfig{}, err
	}
	config.Egress = egressMode
	if config.EgressProfile == "strict" {
		if rawEgress := strings.TrimSpace(os.Getenv(sandboxinit.EgressModeEnvVar)); rawEgress != "" && egressMode != sandboxinit.EgressModeEnforce {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_EGRESS_PROFILE=strict requires %s=enforce, got %q", sandboxinit.EgressModeEnvVar, rawEgress)
		}
		config.Egress = sandboxinit.EgressModeEnforce
	}
	if raw := strings.TrimSpace(os.Getenv("SANDBOX_INIT_EGRESS_AUDIT_LOG")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_EGRESS_AUDIT_LOG must be true or false: %w", err)
		}
		config.EgressAuditLog = enabled
	}
	if config.EgressAuditLog && config.Egress == sandboxinit.EgressModeOff {
		return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_EGRESS_AUDIT_LOG requires %s=audit or enforce, got off", sandboxinit.EgressModeEnvVar)
	}

	landlockMode, err := sandboxinit.ParseLandlockMode(os.Getenv(sandboxinit.LandlockModeEnvVar))
	if err != nil {
		return sandboxInitConfig{}, err
	}
	config.Landlock = landlockMode
	landlockFallback, err := sandboxinit.ParseLandlockFallback(os.Getenv(sandboxinit.LandlockFallbackEnvVar))
	if err != nil {
		return sandboxInitConfig{}, err
	}
	config.LandlockFallback = landlockFallback
	if raw := strings.TrimSpace(os.Getenv("SANDBOX_INIT_WORKLOAD_UID")); raw != "" {
		uid, err := strconv.Atoi(raw)
		if err != nil || uid < 1 || uid > 65535 {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_WORKLOAD_UID must be a uid between 1 and 65535, got %q", raw)
		}
		config.WorkloadUID = uid
	}
	if raw := strings.TrimSpace(os.Getenv("SANDBOX_INIT_WORKLOAD_GID")); raw != "" {
		gid, err := strconv.Atoi(raw)
		if err != nil || gid < 1 || gid > 65535 {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_WORKLOAD_GID must be a gid between 1 and 65535, got %q", raw)
		}
		config.WorkloadGID = gid
	}
	if (config.WorkloadUID == 0) != (config.WorkloadGID == 0) {
		return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_WORKLOAD_UID and SANDBOX_INIT_WORKLOAD_GID must be set together")
	}

	socketDir := strings.TrimSpace(os.Getenv("SANDBOX_INIT_SOCKET_DIR"))
	if socketDir == "" {
		socketDir = defaultSandboxInitSocketDir()
	}
	if config.Enabled {
		if !filepath.IsAbs(config.Binary) {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_BINARY must be an absolute guest path, got %q", config.Binary)
		}
		if !filepath.IsAbs(socketDir) {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_SOCKET_DIR must be an absolute host path, got %q", socketDir)
		}
		worstCaseSocket := filepath.Join(socketDir, strings.Repeat("0", sandboxIDHexLength), "init.sock")
		if len(worstCaseSocket) > MaxSandboxInitSocketPathLength {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_SOCKET_DIR is too long: the longest sandbox socket %q is %d bytes (limit %d); set a shorter runtime directory", worstCaseSocket, len(worstCaseSocket), MaxSandboxInitSocketPathLength)
		}
	}
	config.SocketDir = socketDir
	if err := loadSandboxSupervisorConfig(&config, config.EgressProfile == "strict"); err != nil {
		return sandboxInitConfig{}, err
	}
	// The independent supervisor places its socket next to init.sock in the
	// same per-sandbox control directory. Its longer file name can exceed the
	// limit even when the init socket fits, so reject that root at startup
	// instead of failing every sandbox creation.
	if config.Enabled && config.Supervisor {
		worstSupervisorSocket := filepath.Join(socketDir, strings.Repeat("0", sandboxIDHexLength), "supervisor.sock")
		if len(worstSupervisorSocket) > MaxSandboxInitSocketPathLength {
			return sandboxInitConfig{}, fmt.Errorf("SANDBOX_INIT_SOCKET_DIR is too long for the sandbox supervisor: the longest supervisor socket %q is %d bytes (limit %d); set a shorter runtime directory", worstSupervisorSocket, len(worstSupervisorSocket), MaxSandboxInitSocketPathLength)
		}
	}
	return config, nil
}

// loadSandboxSupervisorConfig parses the independent-supervisor switch. The
// mode is only meaningful together with init and init-mediated egress: a
// workload with no external interface and no relay is not a sandbox, it is a
// broken one, so a partial configuration is rejected at startup instead of
// discovered when the first connection fails.
func loadSandboxSupervisorConfig(config *sandboxInitConfig, strictProfile bool) error {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("SANDBOX_SUPERVISOR")))
	switch raw {
	case "", "off", "false", "0":
		config.Supervisor = false
	case "enforce", "true", "1":
		config.Supervisor = true
	default:
		return fmt.Errorf("SANDBOX_SUPERVISOR must be off or enforce, got %q", raw)
	}
	if strictProfile {
		if raw == "off" || raw == "false" || raw == "0" {
			return fmt.Errorf("SANDBOX_EGRESS_PROFILE=strict conflicts with SANDBOX_SUPERVISOR=%s", raw)
		}
		config.Supervisor = true
	}
	config.SupervisorBinary = strings.TrimSpace(os.Getenv("SANDBOX_SUPERVISOR_BINARY"))
	if raw := strings.TrimSpace(os.Getenv("SANDBOX_SUPERVISOR_UID")); raw != "" {
		uid, err := strconv.Atoi(raw)
		if err != nil || uid < 1 || uid > 65535 {
			return fmt.Errorf("SANDBOX_SUPERVISOR_UID must be a uid between 1 and 65535, got %q", raw)
		}
		config.SupervisorUID = uid
	}
	if raw := strings.TrimSpace(os.Getenv("SANDBOX_SUPERVISOR_GID")); raw != "" {
		gid, err := strconv.Atoi(raw)
		if err != nil || gid < 1 || gid > 65535 {
			return fmt.Errorf("SANDBOX_SUPERVISOR_GID must be a gid between 1 and 65535, got %q", raw)
		}
		config.SupervisorGID = gid
	}
	if (config.SupervisorUID == 0) != (config.SupervisorGID == 0) {
		return fmt.Errorf("SANDBOX_SUPERVISOR_UID and SANDBOX_SUPERVISOR_GID must be set together")
	}
	if config.SupervisorBinary != "" && !filepath.IsAbs(config.SupervisorBinary) {
		return fmt.Errorf("SANDBOX_SUPERVISOR_BINARY must be an absolute host path, got %q", config.SupervisorBinary)
	}
	if !config.Supervisor {
		if config.SupervisorBinary != "" {
			return fmt.Errorf("SANDBOX_SUPERVISOR_BINARY requires SANDBOX_SUPERVISOR=enforce")
		}
		return nil
	}
	if !config.Enabled {
		return fmt.Errorf("SANDBOX_SUPERVISOR=enforce requires SANDBOX_INIT_ENABLED=true")
	}
	if config.Egress != sandboxinit.EgressModeEnforce {
		return fmt.Errorf("SANDBOX_SUPERVISOR=enforce requires %s=enforce, got %q", sandboxinit.EgressModeEnvVar, config.Egress)
	}
	return nil
}

// defaultSandboxInitSocketDir follows the Linux runtime-state convention:
// $XDG_RUNTIME_DIR when the daemon has a user session, /run otherwise. A
// containerized daemon overrides it with a path under DATA_ROOT because its own
// /run is not the Docker Engine host's /run.
func defaultSandboxInitSocketDir() string {
	if runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
		return filepath.Join(runtimeDir, "agent-compose")
	}
	return "/run/agent-compose"
}

func loadImageEnvConfig(dataRoot string) (imageEnvConfig, error) {
	defaultImage := os.Getenv("DEFAULT_IMAGE")
	if defaultImage == "" {
		defaultImage = "debian:bookworm-slim"
	}

	microsandboxDefaultImage := os.Getenv("MICROSANDBOX_DEFAULT_IMAGE")
	if microsandboxDefaultImage == "" {
		microsandboxDefaultImage = defaultImage
	}
	dockerDefaultImage := os.Getenv("DOCKER_DEFAULT_IMAGE")
	if dockerDefaultImage == "" {
		dockerDefaultImage = defaultImage
	}
	k8sDefaultImage := os.Getenv("K8S_DEFAULT_IMAGE")
	if k8sDefaultImage == "" {
		k8sDefaultImage = defaultImage
	}
	microsandboxInsecure := splitAndTrimEnv(os.Getenv("MICROSANDBOX_INSECURE_REGISTRIES"))

	boxRootfsPath := os.Getenv("BOX_ROOTFS_PATH")

	imageRegistry := os.Getenv("IMAGE_REGISTRY")
	if imageRegistry == "" {
		imageRegistry = "docker.io"
	}
	imageStoreMode := strings.ToLower(strings.TrimSpace(os.Getenv("IMAGE_STORE_MODE")))
	if imageStoreMode == "" {
		imageStoreMode = ImageStoreModeAuto
	}
	if err := validateImageStoreMode(imageStoreMode); err != nil {
		return imageEnvConfig{}, err
	}
	imageCacheRoot := os.Getenv("IMAGE_CACHE_ROOT")
	if imageCacheRoot == "" {
		imageCacheRoot = filepath.Join(dataRoot, "images")
	}
	imageInsecureRegistries := splitAndTrimEnv(os.Getenv("IMAGE_INSECURE_REGISTRIES"))

	return imageEnvConfig{
		DefaultImage:             defaultImage,
		MicrosandboxDefaultImage: microsandboxDefaultImage,
		DockerDefaultImage:       dockerDefaultImage,
		K8sDefaultImage:          k8sDefaultImage,
		MicrosandboxInsecure:     microsandboxInsecure,
		BoxRootfsPath:            boxRootfsPath,
		ImageRegistry:            imageRegistry,
		ImageStoreMode:           imageStoreMode,
		ImageCacheRoot:           imageCacheRoot,
		ImageInsecureRegistries:  imageInsecureRegistries,
	}, nil
}

// sandboxResourceConfig holds the default sandbox VM sizing and the image
// cache TTL.
type sandboxResourceConfig struct {
	SandboxCPUs       uint8
	SandboxMemoryMiB  uint32
	SandboxDiskSizeGB int32
	CacheTTL          time.Duration
}

func loadSandboxResourceConfig(logger *slog.Logger) (sandboxResourceConfig, error) {
	sandboxCPUs := positiveUint8Env(logger, "SANDBOX_CPUS", DefaultSandboxCPUs)
	sandboxMemoryMiB := positiveMemoryMiBEnv(logger, "SANDBOX_MEMORY_MIB", DefaultSandboxMemoryMiB)
	sandboxDiskSizeGB := positiveDiskSizeGBEnv(logger, "SANDBOX_DISK_SIZE_GB", DefaultSandboxDiskSizeGB)
	cacheTTL := 7 * 24 * time.Hour
	cacheTTLRaw, err := envWithLegacy(logger, "CACHE_TTL", "BOX_CACHE_TTL")
	if err != nil {
		return sandboxResourceConfig{}, err
	}
	if raw := strings.TrimSpace(cacheTTLRaw); raw != "" {
		parsed, parseErr := time.ParseDuration(raw)
		if parseErr != nil {
			return sandboxResourceConfig{}, fmt.Errorf("parse CACHE_TTL %q: %w", raw, parseErr)
		}
		if parsed < 0 {
			return sandboxResourceConfig{}, fmt.Errorf("CACHE_TTL must not be negative")
		}
		cacheTTL = parsed
	}
	return sandboxResourceConfig{
		SandboxCPUs:       sandboxCPUs,
		SandboxMemoryMiB:  sandboxMemoryMiB,
		SandboxDiskSizeGB: sandboxDiskSizeGB,
		CacheTTL:          cacheTTL,
	}, nil
}

// cleanupConfigValues holds the automatic cleanup interval and each
// resource's retention TTL.
type cleanupConfigValues struct {
	CleanupInterval      time.Duration
	WorkspaceCleanupTTL  time.Duration
	SandboxRetentionTTL  time.Duration
	SandboxArchiveRoot   string
	RunLogRetentionTTL   time.Duration
	RunLogArchiveRoot    string
	ImageCacheCleanupTTL time.Duration
}

func loadCleanupConfig(dataRoot string) (cleanupConfigValues, error) {
	cleanupInterval, err := cleanupDurationEnv("CLEANUP_INTERVAL", time.Hour)
	if err != nil {
		return cleanupConfigValues{}, err
	}
	workspaceCleanupTTL, err := cleanupDurationEnv("WORKSPACE_CLEANUP_TTL", 0)
	if err != nil {
		return cleanupConfigValues{}, err
	}
	sandboxRetentionTTL, err := cleanupDurationEnv("SANDBOX_RETENTION_TTL", 0)
	if err != nil {
		return cleanupConfigValues{}, err
	}
	sandboxArchiveRoot := strings.TrimSpace(os.Getenv("SANDBOX_ARCHIVE_ROOT"))
	if sandboxArchiveRoot == "" {
		sandboxArchiveRoot = filepath.Join(dataRoot, "archives", "sandboxes")
	}
	runLogRetentionTTL, err := cleanupDurationEnv("RUN_LOG_RETENTION_TTL", 0)
	if err != nil {
		return cleanupConfigValues{}, err
	}
	runLogArchiveRoot := strings.TrimSpace(os.Getenv("RUN_LOG_ARCHIVE_ROOT"))
	if runLogArchiveRoot == "" {
		runLogArchiveRoot = filepath.Join(dataRoot, "archives", "logs")
	}
	imageCacheCleanupTTL, err := cleanupDurationEnv("IMAGE_CACHE_CLEANUP_TTL", 0)
	if err != nil {
		return cleanupConfigValues{}, err
	}
	if (workspaceCleanupTTL > 0 || sandboxRetentionTTL > 0 || runLogRetentionTTL > 0 || imageCacheCleanupTTL > 0) && cleanupInterval <= 0 {
		return cleanupConfigValues{}, fmt.Errorf("CLEANUP_INTERVAL must be positive when automatic cleanup is enabled")
	}
	return cleanupConfigValues{
		CleanupInterval:      cleanupInterval,
		WorkspaceCleanupTTL:  workspaceCleanupTTL,
		SandboxRetentionTTL:  sandboxRetentionTTL,
		SandboxArchiveRoot:   sandboxArchiveRoot,
		RunLogRetentionTTL:   runLogRetentionTTL,
		RunLogArchiveRoot:    runLogArchiveRoot,
		ImageCacheCleanupTTL: imageCacheCleanupTTL,
	}, nil
}

// sandboxTimeoutsConfig holds the sandbox lifecycle timeouts and the
// Jupyter guest port/proxy settings.
type sandboxTimeoutsConfig struct {
	StartTimeout        time.Duration
	StopTimeout         time.Duration
	GracefulStopTimeout time.Duration
	JupyterGuestPort    int
	JupyterReadyTimeout time.Duration
	JupyterProxyBase    string
}

func loadSandboxTimeoutsConfig(logger *slog.Logger) (sandboxTimeoutsConfig, error) {
	jupyterGuestPort := 8888
	if raw := os.Getenv("JUPYTER_GUEST_PORT"); raw != "" {
		var parsed int
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err != nil || parsed <= 0 {
			logger.Warn("failed to parse JUPYTER_GUEST_PORT", "value", raw, "error", err)
		} else {
			jupyterGuestPort = parsed
		}
	}

	startTimeout := 30 * time.Minute
	if raw, err := envWithLegacy(logger, "SANDBOX_START_TIMEOUT", "SESSION_START_TIMEOUT"); err != nil {
		return sandboxTimeoutsConfig{}, err
	} else if raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse SANDBOX_START_TIMEOUT", "value", raw, "error", err)
		} else {
			startTimeout = parsed
		}
	}

	stopTimeout := 30 * time.Second
	if raw, err := envWithLegacy(logger, "SANDBOX_STOP_TIMEOUT", "SESSION_STOP_TIMEOUT"); err != nil {
		return sandboxTimeoutsConfig{}, err
	} else if raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse SANDBOX_STOP_TIMEOUT", "value", raw, "error", err)
		} else {
			stopTimeout = parsed
		}
	}
	gracefulStopTimeout := 10 * time.Second
	if raw := os.Getenv("SANDBOX_GRACEFUL_STOP_TIMEOUT"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse SANDBOX_GRACEFUL_STOP_TIMEOUT", "value", raw, "error", err)
		} else if parsed <= 0 {
			logger.Warn("SANDBOX_GRACEFUL_STOP_TIMEOUT must be positive", "value", raw)
		} else {
			gracefulStopTimeout = parsed
		}
	}

	jupyterReadyTimeout := 120 * time.Second
	if raw := os.Getenv("JUPYTER_READY_TIMEOUT"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err != nil {
			logger.Warn("failed to parse JUPYTER_READY_TIMEOUT", "value", raw, "error", err)
		} else if parsed <= 0 {
			logger.Warn("ignoring non-positive JUPYTER_READY_TIMEOUT, using default", "value", raw, "default", jupyterReadyTimeout)
		} else {
			jupyterReadyTimeout = parsed
		}
	}

	jupyterProxyBase := strings.TrimSpace(os.Getenv("JUPYTER_PROXY_BASE"))
	if jupyterProxyBase == "" {
		jupyterProxyBase = "/jupyter"
	}
	if !strings.HasPrefix(jupyterProxyBase, "/") {
		jupyterProxyBase = "/" + jupyterProxyBase
	}
	jupyterProxyBase = strings.TrimRight(jupyterProxyBase, "/")
	if jupyterProxyBase == "" {
		jupyterProxyBase = "/jupyter"
	}

	return sandboxTimeoutsConfig{
		StartTimeout:        startTimeout,
		StopTimeout:         stopTimeout,
		GracefulStopTimeout: gracefulStopTimeout,
		JupyterGuestPort:    jupyterGuestPort,
		JupyterReadyTimeout: jupyterReadyTimeout,
		JupyterProxyBase:    jupyterProxyBase,
	}, nil
}

// httpLimitsConfig holds the webhook/workspace-upload body size and queue
// worker limits.
type httpLimitsConfig struct {
	WebhookBodyLimitBytes           int64
	WebhookQueueRulesJSON           string
	WebhookQueueDefaultWorkers      int
	WorkspaceUploadLimitBytes       int64
	AgentInputFileLimitBytes        int64
	AgentInputTurnLimitBytes        int64
	AgentInputFileLimit             int
	AgentInputUploadFileLimitBytes  int64
	AgentInputUploadTurnLimitBytes  int64
	AgentInputUploadStoreLimitBytes int64
	AgentInputUploadTTL             time.Duration
}

func loadHTTPLimitsConfig(logger *slog.Logger) httpLimitsConfig {
	webhookBodyLimitBytes := int64(1 << 20)
	if raw := os.Getenv("WEBHOOK_BODY_LIMIT_BYTES"); raw != "" {
		var parsed int64
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err != nil || parsed <= 0 {
			logger.Warn("failed to parse WEBHOOK_BODY_LIMIT_BYTES", "value", raw, "error", err)
		} else {
			webhookBodyLimitBytes = parsed
		}
	}
	webhookQueueRulesJSON := strings.TrimSpace(os.Getenv("WEBHOOK_QUEUE_RULES_JSON"))
	webhookQueueDefaultWorkers := 8
	if raw := os.Getenv("WEBHOOK_QUEUE_DEFAULT_WORKERS"); raw != "" {
		var parsed int
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err != nil || parsed < 0 {
			logger.Warn("failed to parse WEBHOOK_QUEUE_DEFAULT_WORKERS", "value", raw, "error", err)
		} else {
			webhookQueueDefaultWorkers = parsed
		}
	}
	workspaceUploadLimitBytes := DefaultWorkspaceUploadLimitBytes
	if raw := os.Getenv("WORKSPACE_UPLOAD_LIMIT_BYTES"); raw != "" {
		var parsed int64
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err != nil || parsed <= 0 {
			logger.Warn("failed to parse WORKSPACE_UPLOAD_LIMIT_BYTES", "value", raw, "error", err)
		} else {
			workspaceUploadLimitBytes = parsed
		}
	}
	return httpLimitsConfig{
		WebhookBodyLimitBytes:           webhookBodyLimitBytes,
		WebhookQueueRulesJSON:           webhookQueueRulesJSON,
		WebhookQueueDefaultWorkers:      webhookQueueDefaultWorkers,
		WorkspaceUploadLimitBytes:       workspaceUploadLimitBytes,
		AgentInputFileLimitBytes:        positiveInt64Env(logger, "AGENT_INPUT_FILE_LIMIT_BYTES", DefaultAgentInputFileLimitBytes),
		AgentInputTurnLimitBytes:        positiveInt64Env(logger, "AGENT_INPUT_TURN_LIMIT_BYTES", DefaultAgentInputTurnLimitBytes),
		AgentInputFileLimit:             positiveIntEnv(logger, "AGENT_INPUT_FILE_LIMIT", DefaultAgentInputFileLimit),
		AgentInputUploadFileLimitBytes:  positiveInt64Env(logger, "AGENT_INPUT_UPLOAD_FILE_LIMIT_BYTES", DefaultAgentInputUploadFileLimitBytes),
		AgentInputUploadTurnLimitBytes:  positiveInt64Env(logger, "AGENT_INPUT_UPLOAD_TURN_LIMIT_BYTES", DefaultAgentInputUploadTurnLimitBytes),
		AgentInputUploadStoreLimitBytes: positiveInt64Env(logger, "AGENT_INPUT_UPLOAD_STORE_LIMIT_BYTES", DefaultAgentInputUploadStoreLimitBytes),
		AgentInputUploadTTL:             positiveDurationEnv(logger, "AGENT_INPUT_UPLOAD_TTL", DefaultAgentInputUploadTTL),
	}
}

func positiveDurationEnv(logger *slog.Logger, name string, fallback time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		logger.Warn("failed to parse "+name, "value", raw, "error", err)
		return fallback
	}
	return parsed
}

func positiveInt64Env(logger *slog.Logger, name string, fallback int64) int64 {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	var parsed int64
	if _, err := fmt.Sscanf(raw, "%d", &parsed); err != nil || parsed <= 0 {
		logger.Warn("failed to parse "+name, "value", raw, "error", err)
		return fallback
	}
	return parsed
}

func positiveIntEnv(logger *slog.Logger, name string, fallback int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	var parsed int
	if _, err := fmt.Sscanf(raw, "%d", &parsed); err != nil || parsed <= 0 {
		logger.Warn("failed to parse "+name, "value", raw, "error", err)
		return fallback
	}
	return parsed
}

// configPathsToNormalize bundles the filesystem paths NewConfig resolves to
// absolute form (and, for a couple of them, extra normalization) once every
// env-derived value is known.
type configPathsToNormalize struct {
	DataRoot              string
	SandboxRoot           string
	SandboxArchiveRoot    string
	RunLogArchiveRoot     string
	BoxliteHome           string
	BoxliteRuntimeDir     string
	DockerHome            string
	DockerHostSandboxRoot string
	MicrosandboxHome      string
	MicrosandboxMSBPath   string
	MicrosandboxLibPath   string
	K8sHome               string
	ImageCacheRoot        string
	BoxRootfsPath         string
}

func normalizeConfigPaths(paths configPathsToNormalize) (configPathsToNormalize, error) {
	paths.DataRoot = mustAbs(paths.DataRoot)
	paths.SandboxRoot = mustAbs(paths.SandboxRoot)
	paths.SandboxArchiveRoot = mustAbs(paths.SandboxArchiveRoot)
	if err := validateSandboxArchiveRoot(paths.SandboxRoot, paths.SandboxArchiveRoot); err != nil {
		return configPathsToNormalize{}, err
	}
	paths.RunLogArchiveRoot = mustAbs(paths.RunLogArchiveRoot)
	if err := validateRunLogArchiveRoot(paths.DataRoot, paths.RunLogArchiveRoot); err != nil {
		return configPathsToNormalize{}, err
	}
	paths.BoxliteHome = mustAbs(paths.BoxliteHome)
	paths.BoxliteRuntimeDir = mustAbs(paths.BoxliteRuntimeDir)
	paths.DockerHome = mustAbs(paths.DockerHome)
	dockerHostSandboxRoot, err := normalizeDockerHostSandboxRoot(paths.DockerHostSandboxRoot)
	if err != nil {
		return configPathsToNormalize{}, err
	}
	paths.DockerHostSandboxRoot = dockerHostSandboxRoot
	paths.MicrosandboxHome = mustAbs(paths.MicrosandboxHome)
	paths.MicrosandboxMSBPath = mustAbs(paths.MicrosandboxMSBPath)
	paths.MicrosandboxLibPath = mustAbs(paths.MicrosandboxLibPath)
	paths.K8sHome = mustAbs(paths.K8sHome)
	paths.ImageCacheRoot = mustAbs(paths.ImageCacheRoot)
	if paths.BoxRootfsPath != "" {
		paths.BoxRootfsPath = mustAbs(paths.BoxRootfsPath)
	}
	return paths, nil
}

func cleanupDurationEnv(name string, defaultValue time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return defaultValue, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("parse %s %q: %w", name, raw, err)
	}
	if parsed < 0 {
		return 0, fmt.Errorf("%s must not be negative", name)
	}
	return parsed, nil
}

func Setup(di do.Injector) {
	do.Provide(di, NewConfig)
}

func resolveAgentComposeSocket(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = defaultAgentComposeSocket()
	}
	if value == "" {
		return "", fmt.Errorf("AGENT_COMPOSE_SOCKET is empty")
	}
	if strings.IndexByte(value, 0) >= 0 {
		return "", fmt.Errorf("invalid AGENT_COMPOSE_SOCKET %q: path contains NUL byte", value)
	}
	return mustAbs(value), nil
}

func defaultAgentComposeSocket() string {
	return DefaultAgentComposeSocket()
}

func DefaultAgentComposeSocket() string {
	if runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
		return filepath.Join(runtimeDir, "agent-compose.sock")
	}
	return DefaultAgentComposeSocketPath
}

// defaultSandboxHostSocketDir is the compose-deployment mount point the daemon
// and sandbox-host share, and the fallback directory for a native deployment on Linux.
const defaultSandboxHostSocketDir = "/run/agent-compose"

func DefaultSandboxHostSocket() string {
	if runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
		return filepath.Join(runtimeDir, "agent-compose", "sandbox-host.sock")
	}
	return filepath.Join(defaultSandboxHostSocketDir, "sandbox-host.sock")
}

func resolveSandboxHostSocket(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = DefaultSandboxHostSocket()
	}
	if strings.IndexByte(value, 0) >= 0 {
		return "", fmt.Errorf("invalid AGENT_COMPOSE_SANDBOX_HOST_SOCKET %q: path contains NUL byte", value)
	}
	return mustAbs(value), nil
}

// resolveSandboxHostMode parses AGENT_COMPOSE_SANDBOX_HOST_MODE. It defaults to
// "external" (the daemon must only attach to an externally managed host, never
// spawn one), which is the safe default for a compose deployment; spawning an
// unprivileged host inside the daemon container would steal the data-root lock
// from the real host. "managed" opts back into spawn-on-first-use for local
// development and native deployments.
func resolveSandboxHostMode(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "external", nil
	}
	if value != "external" && value != "managed" {
		return "", fmt.Errorf("invalid AGENT_COMPOSE_SANDBOX_HOST_MODE %q: must be %q or %q", value, "external", "managed")
	}
	return value, nil
}

func validateTCPListenAddress(name, value string) error {
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return fmt.Errorf("invalid %s %q: expected host:port: %w", name, value, err)
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("invalid %s %q: port is required", name, value)
	}
	if _, err := net.LookupPort("tcp", port); err != nil {
		return fmt.Errorf("invalid %s %q: invalid port %q: %w", name, value, port, err)
	}
	if strings.Contains(host, "/") {
		return fmt.Errorf("invalid %s %q: host must not contain a path", name, value)
	}
	return nil
}

func validateAgentComposeHost(value string) error {
	parsed, err := url.Parse(value)
	if err != nil {
		return fmt.Errorf("invalid AGENT_COMPOSE_HOST %q: %w", value, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("invalid AGENT_COMPOSE_HOST %q: scheme must be http or https", value)
	}
	if parsed.Host == "" {
		return fmt.Errorf("invalid AGENT_COMPOSE_HOST %q: host is required", value)
	}
	return nil
}

func warnPublicHTTPListen(logger *slog.Logger, httpListen string) {
	if httpListen == "" || isLoopbackListenAddress(httpListen) {
		return
	}
	logger.Warn("HTTP_LISTEN exposes the daemon on a non-loopback address; expose it only on a trusted network or behind the agent-compose-ui server",
		"http_listen", httpListen,
	)
}

func isLoopbackListenAddress(value string) bool {
	host, _, err := net.SplitHostPort(value)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if host == "" {
		return false
	}
	ip := net.ParseIP(host)
	if ip != nil {
		return ip.IsLoopback()
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, resolved := range ips {
		if !resolved.IsLoopback() {
			return false
		}
	}
	return true
}

func ApplyDefaultGuestPaths(config *Config) {
	if config.GuestWorkspacePath == "" {
		config.GuestWorkspacePath = "/workspace"
	}
	config.GuestHomePath = defaultGuestHomePath
	if config.GuestStateRoot == "" {
		config.GuestStateRoot = "/data/state"
	}
	if config.GuestRuntimeRoot == "" {
		config.GuestRuntimeRoot = "/data/runtime"
	}
	if config.GuestLogRoot == "" {
		config.GuestLogRoot = "/data/logs"
	}
}

func validateImageStoreMode(value string) error {
	switch value {
	case ImageStoreModeAuto, ImageStoreModeDocker, ImageStoreModeOCI:
		return nil
	default:
		return fmt.Errorf("unsupported IMAGE_STORE_MODE %q: expected auto, docker, or oci", strings.TrimSpace(value))
	}
}

func defaultDataRoot() string {
	userDataHome := os.Getenv("XDG_DATA_HOME")
	if userDataHome == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			home = "."
		}
		userDataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(userDataHome, "agent-compose")
}

func getenvFirst(keys ...string) string {
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return ""
}

func envWithLegacy(logger *slog.Logger, newName, oldName string) (string, error) {
	newValue := os.Getenv(newName)
	oldValue := os.Getenv(oldName)
	if newValue != "" {
		if oldValue != "" {
			logger.Warn("deprecated environment variable ignored because replacement is set", "deprecated", oldName, "replacement", newName)
		}
		return newValue, nil
	}
	if oldValue != "" {
		logger.Warn("using deprecated environment variable", "deprecated", oldName, "replacement", newName)
		return oldValue, nil
	}
	return "", nil
}

func pathHasEntries(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	return len(entries) > 0, nil
}

func mustAbs(path string) string {
	if path == "" {
		return ""
	}
	resolved, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return resolved
}

func normalizeDockerHostSandboxRoot(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", nil
	}
	if isWindowsHostPath(trimmed) {
		if hasParentPathSegment(trimmed) {
			return "", fmt.Errorf("invalid DOCKER_HOST_SANDBOX_ROOT %q: parent path segments are not allowed", path)
		}
		return trimmed, nil
	}
	return mustAbs(trimmed), nil
}

func isWindowsHostPath(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	if len(path) < 3 {
		return false
	}
	drive := path[0]
	if (drive < 'A' || drive > 'Z') && (drive < 'a' || drive > 'z') {
		return false
	}
	return path[1] == ':' && (path[2] == '\\' || path[2] == '/')
}

func hasParentPathSegment(path string) bool {
	for _, part := range strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		if part == ".." {
			return true
		}
	}
	return false
}

func ensureDirExists(path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return nil
}

func splitAndTrimEnv(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n'
	})
	items := make([]string, 0, len(parts))
	for _, item := range parts {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		items = append(items, trimmed)
	}
	if len(items) == 0 {
		return nil
	}
	return items
}

func positiveUint8Env(logger *slog.Logger, name string, defaultValue uint8) uint8 {
	return uint8(positiveUintEnv(logger, name, uint64(defaultValue), 8))
}

func positiveMemoryMiBEnv(logger *slog.Logger, name string, defaultValue uint32) uint32 {
	// BoxLite accepts memory through a signed C int, so the shared value must
	// fit both that API and Microsandbox's uint32 option.
	return uint32(positiveUintEnv(logger, name, uint64(defaultValue), 31))
}

func positiveDiskSizeGBEnv(logger *slog.Logger, name string, defaultValue int32) int32 {
	// Microsandbox exposes the bind quota in MiB as uint32. Restrict the GiB
	// value so multiplying it by 1024 cannot wrap.
	return int32(positiveUintEnv(logger, name, uint64(defaultValue), 22))
}

func positiveUintEnv(logger *slog.Logger, name string, defaultValue uint64, bitSize int) uint64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return defaultValue
	}
	parsed, err := strconv.ParseUint(raw, 10, bitSize)
	if err != nil || parsed == 0 {
		logger.Warn("failed to parse positive integer environment variable", "name", name, "value", raw, "error", err)
		return defaultValue
	}
	return parsed
}
