package adapters

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/egress"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/sandboxinit"
	"github.com/chaitin/agent-compose/pkg/telemetry"
)

type SandboxRuntime interface {
	EnsureSandbox(context.Context, *domain.Sandbox, domain.VMState, domain.ProxyState) (domain.SandboxVMInfo, error)
	StopSandbox(context.Context, *domain.Sandbox, domain.VMState) (bool, error)
	RemoveSandbox(context.Context, *domain.Sandbox, domain.VMState) error
	Exec(context.Context, *domain.Sandbox, domain.VMState, domain.ExecSpec) (domain.ExecResult, error)
	ExecStream(context.Context, *domain.Sandbox, domain.VMState, domain.ExecSpec, domain.ExecStreamWriter) (domain.ExecResult, error)
}

type SandboxStatsRuntime interface {
	Stats(context.Context, *domain.Sandbox, domain.VMState) (domain.SandboxStats, error)
}

type SandboxGracefulStopRuntime interface {
	PrepareSandboxStop(context.Context, *domain.Sandbox, domain.VMState, time.Duration) (sandboxes.StopPreparationResult, error)
}

// SandboxRuntimePreflight is implemented by a driver whose runtime can prove it
// is usable before the start path creates any runtime state. StartSandboxVM asks
// the capability before EnsureSandbox, so a runtime that already knows it cannot
// start fails the sandbox with a classified reason instead of leaving partially
// created runtime state behind. Runtimes without it have nothing to check and
// are started directly.
type SandboxRuntimePreflight interface {
	PreflightSandboxRuntime(context.Context, *domain.Sandbox, domain.VMState) error
}

// GuestFileReader and GuestDirReader are implemented only by drivers with no
// shared filesystem between the daemon and the sandbox (currently just k8s).
// Drivers with a
// real mount (docker/boxlite/microsandbox) have no need for them; callers
// that want a driver-agnostic path should type-assert and fall back to
// reading the sandbox's local mounted path directly when unsupported.
type GuestFileReader interface {
	ReadGuestFile(context.Context, *domain.Sandbox, domain.VMState, string) ([]byte, error)
}

type GuestDirReader interface {
	ReadGuestDir(context.Context, *domain.Sandbox, domain.VMState, string, string) error
}

// GuestFileWriter and GuestDirWriter are the push-side counterparts to
// GuestFileReader/GuestDirReader, for the daemon-writes/guest-reads
// direction (prompts, skills, generated config) - see design doc §2.1/§6.
// Same driver support and fallback expectations as the reader interfaces.
type GuestFileWriter interface {
	WriteGuestFile(context.Context, *domain.Sandbox, domain.VMState, string, []byte) error
}

type GuestDirWriter interface {
	WriteGuestDir(context.Context, *domain.Sandbox, domain.VMState, string, string) error
}

type RuntimeProvider interface {
	// ForDriver returns the runtime for an already resolved driver. The driver
	// must be allowed by the daemon's deployment mode: Docker deployments never
	// allow k8s, and a Kubernetes deployment allows only k8s.
	ForDriver(string) (SandboxRuntime, error)
	// ForSession returns the runtime for a sandbox's recorded driver. A record
	// whose driver is not allowed in the current deployment is rejected rather
	// than routed to another runtime.
	ForSession(*domain.Sandbox) (SandboxRuntime, error)
}

type runtimeProvider struct {
	config   *appconfig.Config
	recorder *telemetry.Recorder
	runtimes map[string]SandboxRuntime
	// sandboxHost owns the daemon's connection to the sandbox-host process and
	// is closed on shutdown so the gRPC transport has a shutdown owner rather
	// than leaking until process exit.
	sandboxHost *driverpkg.SandboxHostConnector
	// egressProxy mediates a declaring sandbox's egress through the engine's
	// forward proxy. Its zero value is inert: no credential store, no sandbox
	// loader, no mediation, and the unenforced-declaration gate still applies.
	egressProxy SandboxEgressProxy
	// resourceLimits is shared by every driver adapter; options fill in its
	// resolver before the adapters are built.
	resourceLimits driverSandboxResourceLimits
	// capabilityGateway supplies the stored platform resource origin used as an
	// engine-owned egress endpoint. Nil leaves the platform endpoint absent.
	capabilityGateway CapabilityGatewayStore
}

type driverRuntimeAdapter struct {
	runtime    driverpkg.SandboxRuntime
	executions *sandboxExecutions
	recorder   *telemetry.Recorder
	// networkPolicies derives the driver-boundary egress policy from the
	// sandbox's declared compose network policy. Its zero value is inert: an
	// adapter built without a resolver resolves no declaration and leaves
	// NetworkPolicy nil (D3).
	networkPolicies driverSandboxNetworkPolicy
	// resourceLimits derives the declared CPU and memory ceiling and refuses a
	// declaration the deployment or driver cannot honor. Its zero value is
	// inert, leaving ResourceLimits nil.
	resourceLimits driverSandboxResourceLimits
	// egressProxy, when available, routes a declaring sandbox's HTTP traffic
	// through the engine's own forward proxy and marks the driver-boundary
	// policy as mediated, so the driver reports enforcement instead of warning
	// that the declaration is unenforced.
	egressProxy SandboxEgressProxy
	// sandboxInitEgress carries the daemon's egress mode into the create-time
	// environment. VM drivers run in the sandbox-host, whose own configuration
	// can differ from the daemon's; the daemon must remain the authority for
	// the mode it reports as enforced.
	sandboxInitEgress string
	// sandboxInitAuditLog is the guest path of the opt-in init-side JSONL audit
	// sink. Empty keeps the sink disabled, so a deployment that already captures
	// init stderr does not gain a second copy.
	sandboxInitAuditLog string
}

// guestFileRuntimeAdapter adds the no-shared-filesystem capabilities only to
// runtimes that actually implement them. Keeping these methods off
// driverRuntimeAdapter is important: otherwise every wrapped runtime satisfies
// GuestFileReader/GuestDirWriter and callers discover the unsupported
// capability only after starting an operation.
type guestFileRuntimeAdapter struct {
	driverRuntimeAdapter
}

// ProxyStateGetter is the read side of sandboxstore.Store's persisted
// ProxyState, narrowed to just what the k8s driver needs to resolve whether
// a sandbox's Pod should launch jupyter (see driverpkg.ProxyStateReader).
// *sandboxstore.Store satisfies this directly.
type ProxyStateGetter interface {
	GetProxyState(sandboxID string) (domain.ProxyState, error)
}

// RuntimeProviderOption customizes how the provider decorates the driver
// runtimes it hands out.
type RuntimeProviderOption func(*runtimeProvider)

// WithRuntimeRecorder attaches the daemon recorder to every driver runtime, so
// driver operations export as child spans and metrics of the run that requested
// them. A nil recorder leaves the runtimes untraced.
func WithRuntimeRecorder(recorder *telemetry.Recorder) RuntimeProviderOption {
	return func(provider *runtimeProvider) { provider.recorder = recorder }
}

// WithSandboxEgressProxy attaches the engine-side egress proxy mediation: a
// sandbox that declares deny semantics is handed the proxy as its egress path
// and the driver-boundary policy records that the engine, not the driver,
// decides its connections. Without it, a sandbox whose driver cannot apply the
// declaration stays on the unenforced-declaration path.
func WithSandboxEgressProxy(mediation SandboxEgressProxy) RuntimeProviderOption {
	return func(provider *runtimeProvider) {
		mediation.config = provider.config
		provider.egressProxy = mediation
		if provider.capabilityGateway == nil {
			provider.capabilityGateway = mediation.networkPolicies.gateway
		}
	}
}

// WithCapabilityGatewayStore attaches the store that supplies the platform
// runtime-resource origin. It is the same stored capability gateway address the
// daemon reads for capability and resource configuration.
func WithCapabilityGatewayStore(gateway CapabilityGatewayStore) RuntimeProviderOption {
	return func(provider *runtimeProvider) {
		provider.capabilityGateway = gateway
	}
}

func NewRuntimeProvider(config *appconfig.Config, proxyStateGetter ProxyStateGetter, networkDeclarations SandboxNetworkDeclarationResolver, opts ...RuntimeProviderOption) (RuntimeProvider, error) {
	if config == nil {
		return nil, fmt.Errorf("runtime provider config is required")
	}
	if err := config.RuntimeDriverAllowed(config.RuntimeDriver); err != nil {
		return nil, err
	}
	if err := driverpkg.ValidateCompiledRuntimeDriver(config.RuntimeDriver); err != nil {
		return nil, classifyRuntimeProviderError(err)
	}
	provider := &runtimeProvider{config: config}
	for _, option := range opts {
		option(provider)
	}
	if config.SandboxInitEnabled {
		driver := driverpkg.ResolveRuntimeDriver(config.RuntimeDriver)
		if !driverpkg.SandboxInitSupported(driver) {
			slog.Warn("sandbox init is enabled but this runtime driver keeps the legacy process model",
				"driver", driver,
				"capability", driverpkg.SandboxInitCapabilityFor(driver))
		}
	}

	var proxyStateReader driverpkg.ProxyStateReader
	if proxyStateGetter != nil {
		proxyStateReader = proxyStateGetter.GetProxyState
	}
	executions := newSandboxExecutions()
	networkPolicies := driverSandboxNetworkPolicy{config: config, declarations: networkDeclarations, gateway: provider.capabilityGateway}
	resourceLimits := provider.resourceLimits
	// The mediation decides with the same resolved declaration and engine
	// endpoints as the driver-boundary policy, so both read one seam.
	provider.egressProxy.networkPolicies = networkPolicies
	auditLog, _ := driverpkg.SandboxInitEgressAuditLogPath(config)
	provider.runtimes = make(map[string]SandboxRuntime)
	// Only the runtime families the deployment mode allows are assembled: a
	// Kubernetes deployment fixes the runtime to the k8s driver and never
	// builds local VM drivers, while a Docker deployment never builds the k8s
	// driver. ForDriver/ForSession still enforce the same boundary for any
	// recorded driver that does not match the deployment.
	if config.IsKubernetesDeployment() {
		k8sRuntime, err := driverpkg.NewK8sRuntime(config, proxyStateReader)
		if err != nil {
			return nil, err
		}
		provider.runtimes[driverpkg.RuntimeDriverK8s] = guestFileRuntimeAdapter{driverRuntimeAdapter{
			runtime: k8sRuntime, executions: executions, recorder: provider.recorder, networkPolicies: networkPolicies, resourceLimits: resourceLimits.forDriver(driverpkg.RuntimeDriverK8s), egressProxy: provider.egressProxy,
			sandboxInitEgress: config.SandboxInitEgress, sandboxInitAuditLog: auditLog,
		}}
		return provider, nil
	}

	// VM drivers are held by the sandbox-host process, not the daemon: the
	// daemon drives them through the remoteSandboxRuntime over the shared unix
	// socket.
	sandboxHost := driverpkg.NewSandboxHostConnector(config.SandboxHostSocket, config.DataRoot, driverpkg.SandboxHostMode(config.SandboxHostMode))
	provider.sandboxHost = sandboxHost
	boxliteRuntime := driverpkg.NewRemoteSandboxRuntime(driverpkg.RuntimeDriverBoxlite, sandboxHost)
	microsandboxRuntime := driverpkg.NewRemoteSandboxRuntime(driverpkg.RuntimeDriverMicrosandbox, sandboxHost)
	dockerRuntime, err := driverpkg.NewDockerRuntime(config)
	if err != nil {
		return nil, err
	}
	provider.runtimes[driverpkg.RuntimeDriverBoxlite] = driverRuntimeAdapter{runtime: boxliteRuntime, executions: executions, recorder: provider.recorder, networkPolicies: networkPolicies, resourceLimits: resourceLimits.forDriver(driverpkg.RuntimeDriverBoxlite), egressProxy: provider.egressProxy, sandboxInitEgress: config.SandboxInitEgress, sandboxInitAuditLog: auditLog}
	provider.runtimes[driverpkg.RuntimeDriverDocker] = driverRuntimeAdapter{runtime: dockerRuntime, executions: executions, recorder: provider.recorder, networkPolicies: networkPolicies, resourceLimits: resourceLimits.forDriver(driverpkg.RuntimeDriverDocker), egressProxy: provider.egressProxy, sandboxInitEgress: config.SandboxInitEgress, sandboxInitAuditLog: auditLog}
	provider.runtimes[driverpkg.RuntimeDriverMicrosandbox] = driverRuntimeAdapter{runtime: microsandboxRuntime, executions: executions, recorder: provider.recorder, networkPolicies: networkPolicies, resourceLimits: resourceLimits.forDriver(driverpkg.RuntimeDriverMicrosandbox), egressProxy: provider.egressProxy, sandboxInitEgress: config.SandboxInitEgress, sandboxInitAuditLog: auditLog}
	return provider, nil
}

// allowedDriver enforces the deployment's driver boundary for an already
// resolved driver name. Kubernetes mode only allows the Kubernetes runtime;
// Docker mode rejects it.
func (p *runtimeProvider) allowedDriver(driver string) error {
	if err := p.config.RuntimeDriverAllowed(driver); err != nil {
		return domain.ClassifyError(domain.ErrFailedPrecondition, "", err)
	}
	return nil
}

func (p *runtimeProvider) ForDriver(driver string) (SandboxRuntime, error) {
	driver = driverpkg.ResolveRuntimeDriver(driver)
	if err := driverpkg.ValidateRuntimeDriver(driver); err != nil {
		return nil, err
	}
	if err := p.allowedDriver(driver); err != nil {
		return nil, err
	}
	if err := driverpkg.ValidateCompiledRuntimeDriver(driver); err != nil {
		return nil, classifyRuntimeProviderError(err)
	}
	runtime, ok := p.runtimes[driver]
	if !ok {
		return nil, fmt.Errorf("agent-compose runtime %q is not configured", driver)
	}
	return runtime, nil
}

// Close closes the daemon's connection to the sandbox-host process. It gives
// the gRPC transport a shutdown owner; the daemon calls it during shutdown.
func (p *runtimeProvider) Close() error {
	if p.sandboxHost == nil {
		return nil
	}
	return p.sandboxHost.Close()
}

func classifyRuntimeProviderError(err error) error {
	if errors.Is(err, driverpkg.ErrRuntimeDriverNotCompiled) {
		return domain.ClassifyError(domain.ErrUnsupported, "", err)
	}
	return err
}

func (p *runtimeProvider) ForSession(session *domain.Sandbox) (SandboxRuntime, error) {
	if session == nil {
		return nil, fmt.Errorf("session is required")
	}
	driver, err := driverpkg.ResolveSandboxRuntimeDriver(session.Summary.Driver, p.config.RuntimeDriver)
	if err != nil {
		return nil, err
	}
	if err := p.allowedDriver(driver); err != nil {
		return nil, fmt.Errorf("sandbox %s uses runtime driver %q: %w", session.Summary.ID, driver, err)
	}
	return p.ForDriver(driver)
}

// driverSandbox maps a domain sandbox to the driver-boundary value and attaches
// the network policy its project declared.
//
// The derived policy is not optional for any path that can reach a driver's
// EnsureSandbox: the guest-file paths materialize the runtime implicitly, so a
// sandbox handed to the driver without the policy would create a Pod or
// container before the enforcement gate ever saw the declaration. Every such
// call site must use this helper rather than driverpkg.SandboxFromModel directly.
func (r driverRuntimeAdapter) driverSandbox(ctx context.Context, session *domain.Sandbox) (*driverpkg.Sandbox, domain.SandboxEgressPolicy, error) {
	driverSandbox := driverpkg.SandboxFromModel(session)
	if driverSandbox != nil {
		// The daemon owns the egress mode it reports as enforced. VM drivers
		// execute in the sandbox-host, whose own configuration can be older or
		// different; carry the mode in the create-time environment so the host
		// cannot silently run a different mode than the daemon's admission
		// report describes.
		mode := strings.TrimSpace(r.sandboxInitEgress)
		if mode == "" {
			mode = string(sandboxinit.EgressModeOff)
		}
		driverSandbox.RuntimeEnvItems = append(driverSandbox.RuntimeEnvItems, driverpkg.SandboxEnvVar{
			Name:  sandboxinit.EgressModeEnvVar,
			Value: mode,
		})
	}
	// The driver-boundary policy is derived from the project's normalized
	// declaration, not from the domain session, and only a declared policy sets
	// it. An undeclared sandbox keeps a nil policy and today's behavior (D3).
	// The effective policy is compiled from the same read, so the generation
	// recorded below always belongs to the declaration the driver was given.
	policy, effective, err := r.networkPolicies.resolve(ctx, session)
	if err != nil {
		return nil, domain.SandboxEgressPolicy{}, err
	}
	// The declared resource limit rides the same seam as the network policy,
	// so every path that can make a driver create a runtime carries it, and a
	// declaration the deployment cannot honor refuses the start here.
	if driverSandbox != nil {
		limits, limitsErr := r.resourceLimits.resolve(ctx, session)
		if limitsErr != nil {
			return nil, domain.SandboxEgressPolicy{}, limitsErr
		}
		driverSandbox.ResourceLimits = limits
	}
	// The unified strict profile mediates every sandbox, including one that
	// declared no policy, because the Docker workload has no interface and the
	// other drivers rely on init to send its traffic through the proxy. An
	// undeclared sandbox keeps the allow-all policy, so enabling the profile
	// does not cut an existing deployment off.
	strictProfile := r.strictEgressProfile()
	proxyAvailable := r.egressProxy.available(session)
	if strictProfile && !proxyAvailable {
		return nil, domain.SandboxEgressPolicy{}, fmt.Errorf("sandbox egress profile strict requires the engine forward proxy, but it is unavailable for sandbox %s", session.Summary.ID)
	}
	mediated := false
	if driverSandbox != nil {
		if auditLog := strings.TrimSpace(r.sandboxInitAuditLog); auditLog != "" {
			driverSandbox.RuntimeEnvItems = append(driverSandbox.RuntimeEnvItems,
				driverpkg.SandboxEnvVar{Name: sandboxinit.EgressAuditLogEnvVar, Value: auditLog},
				driverpkg.SandboxEnvVar{Name: sandboxinit.EgressGenerationEnvVar, Value: strconv.FormatUint(uint64(effective.Generation()), 10)},
			)
		}
		driverSandbox.NetworkPolicy = policy
		// A declaration that restricts egress is only really enforced where the
		// engine is in the traffic path. Routing the guest through the forward
		// proxy is what puts it there, and the same step records the mediation
		// on the policy so no driver can believe in one the engine did not wire.
		//
		// The credential and the environment that carries it are resolved by the
		// driver, and only when it creates a runtime: a guest reads its
		// environment once, so issuing here on every ensure would mint live
		// credentials no guest could ever present. Whether the engine can mediate
		// at all is a pure fact about the deployment and this sandbox, so the
		// report below still knows it before the driver runs.
		needsMediation := strictProfile || (policy != nil && policy.Restricts())
		if needsMediation && proxyAvailable {
			driverSandbox.ProxyEnv = r.egressProxy.proxyEnvProvider(session)
			if policy != nil {
				policy.MediatedByForwardProxy = true
			}
			mediated = true
		}
	}
	// Record what this creation is about to install. The record is the only way
	// a later start can tell which policy the runtime that is running was built
	// for, because a declaration read at creation cannot be recovered from the
	// declaration that is in force then.
	record := r.egressRuntimePolicy(session, policy, effective, mediated)
	return driverSandbox, record, nil
}

// strictEgressProfile reports whether the unified experimental profile is
// selected. The profile mediates every sandbox, including one that declared no
// policy, so the default remains allow rather than denying an upgrade.
func (r driverRuntimeAdapter) strictEgressProfile() bool {
	return r.networkPolicies.config != nil &&
		strings.TrimSpace(r.networkPolicies.config.SandboxEgressProfile) == "strict"
}

// egressRuntimePolicy describes the effective policy this creation installs for
// a sandbox: the generation the proxy will decide against, and how the policy
// reaches the runtime. The generation comes from the same compilation the proxy
// uses (policyForSession), so a decision the proxy records carries a generation
// that can be compared with this one.
func (r driverRuntimeAdapter) egressRuntimePolicy(session *domain.Sandbox, policy *driverpkg.SandboxNetworkPolicy, effective egress.Policy, mediated bool) domain.SandboxEgressPolicy {
	application := egress.ApplicationOpen
	switch {
	case mediated:
		application = egress.ApplicationMediated
	case policy != nil && policy.Restricts():
		// The declaration restricts egress and the engine is not in the traffic
		// path, so whatever the driver does with it is what the runtime gets. A
		// driver that applies nothing leaves the sandbox unrestricted.
		if driverpkg.SandboxNetworkEnforcementFor(session.Summary.Driver).Strength == driverpkg.SandboxEgressStrengthNone {
			application = egress.ApplicationUnenforced
		} else {
			application = egress.ApplicationDriverApplied
		}
	}
	return sandboxEgressPolicyRecord(
		egress.RuntimePolicy{Generation: effective.Generation(), Application: application},
		egress.PolicyHash(effective),
	)
}

func (r driverRuntimeAdapter) EnsureSandbox(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, proxyState domain.ProxyState) (domain.SandboxVMInfo, error) {
	ctx, endSpan := startRuntimeSpan(ctx, r.recorder, telemetry.SpanSandboxEnsure, session, vmState.Driver)
	startedAt := time.Now()
	driverSandbox, egressPolicy, err := r.driverSandbox(ctx, session)
	if err != nil {
		endSpan(err)
		return domain.SandboxVMInfo{}, err
	}
	info, err := r.runtime.EnsureSandbox(ctx, driverSandbox, vmState, proxyState)
	err = classifyResourceLimitsError(err)
	r.recorder.RecordSandboxCreate(ctx, runtimeDriverName(session, vmState.Driver), time.Since(startedAt), err)
	endSpan(err)
	if err != nil {
		return domain.SandboxVMInfo{}, err
	}
	info.EgressPolicy = egressPolicy
	return info, nil
}

// PreflightSandboxRuntime forwards the capability to the wrapped runtime and
// reports success for runtimes that do not implement it: a runtime with no way
// to judge its own usability must still be started rather than blocked. The
// driver receives the same driver-boundary projection EnsureSandbox gets, so a
// preflight cannot pass against a different view of the sandbox than the start
// it guards.
func (r driverRuntimeAdapter) PreflightSandboxRuntime(ctx context.Context, session *domain.Sandbox, vmState domain.VMState) error {
	preflight, ok := r.runtime.(interface {
		PreflightSandboxRuntime(context.Context, *driverpkg.Sandbox, driverpkg.VMState) error
	})
	if !ok {
		return nil
	}
	return preflight.PreflightSandboxRuntime(ctx, driverpkg.SandboxFromModel(session), vmState)
}

func (r driverRuntimeAdapter) StopSandbox(ctx context.Context, session *domain.Sandbox, vmState domain.VMState) (bool, error) {
	ctx, endSpan := startRuntimeSpan(ctx, r.recorder, telemetry.SpanSandboxStop, session, vmState.Driver)
	if r.executions != nil {
		r.executions.ensureBlocked(session.Summary.ID)
		// Preserve the runtime driver's complete stop deadline. The sandbox stop
		// is the final containment boundary for executions that have not yet
		// returned after cancellation.
		r.executions.cancel(session.Summary.ID)
	}
	missing, err := r.runtime.StopSandbox(ctx, driverpkg.SandboxFromModel(session), vmState)
	endSpan(err)
	return missing, err
}

func (r driverRuntimeAdapter) RemoveSandbox(ctx context.Context, session *domain.Sandbox, vmState domain.VMState) error {
	ctx, endSpan := startRuntimeSpan(ctx, r.recorder, telemetry.SpanSandboxRemove, session, vmState.Driver)
	err := r.runtime.RemoveSandbox(ctx, driverpkg.SandboxFromModel(session), vmState)
	endSpan(err)
	return err
}

func (r driverRuntimeAdapter) Exec(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, spec domain.ExecSpec) (domain.ExecResult, error) {
	ctx, endSpan := startRuntimeSpan(ctx, r.recorder, telemetry.SpanSandboxExec, session, vmState.Driver)
	execCtx, marked, finish, err := r.beginExecution(ctx, session, spec)
	if err != nil {
		endSpan(err)
		return domain.ExecResult{}, err
	}
	defer finish()
	result, err := r.runtime.Exec(execCtx, driverpkg.SandboxFromModel(session), vmState, marked)
	reportMeasuredLowerLayerIsolationFacts(session.Summary.ID, vmState.Driver, result.SecurityFacts)
	endSpan(err)
	return result.Domain(), classifyExecTerminationError(err)
}

func (r driverRuntimeAdapter) ExecStream(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, spec domain.ExecSpec, stream domain.ExecStreamWriter) (domain.ExecResult, error) {
	ctx, endSpan := startRuntimeSpan(ctx, r.recorder, telemetry.SpanSandboxExec, session, vmState.Driver)
	execCtx, marked, finish, err := r.beginExecution(ctx, session, spec)
	if err != nil {
		endSpan(err)
		return domain.ExecResult{}, err
	}
	defer finish()
	driverStream := func(chunk domain.ExecChunk) {
		if stream != nil {
			chunk.Stream = domain.NormalizeStdioStream(chunk.Stream)
			stream(chunk)
		}
	}
	result, err := r.runtime.ExecStream(execCtx, driverpkg.SandboxFromModel(session), vmState, marked, driverStream)
	reportMeasuredLowerLayerIsolationFacts(session.Summary.ID, vmState.Driver, result.SecurityFacts)
	endSpan(err)
	return result.Domain(), classifyExecTerminationError(err)
}

// TerminateProcessTree forwards a marker-based process-tree termination to the
// wrapped driver when it supports it, converting the domain sandbox/VM state to
// the driver boundary. It returns nil for drivers without the capability so the
// detached-execution fallback stays a best effort.
func (r driverRuntimeAdapter) TerminateProcessTree(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, marker string) error {
	terminator, ok := r.runtime.(driverpkg.ProcessTreeTerminator)
	if !ok {
		return nil
	}
	return terminator.TerminateProcessTree(ctx, driverpkg.SandboxFromModel(session), vmState, marker)
}

func classifyExecTerminationError(err error) error {
	if errors.Is(err, driverpkg.ErrExecTerminationUnconfirmed) {
		return domain.ClassifyError(domain.ErrExecTerminationUnconfirmed, "", err)
	}
	return err
}

func (r driverRuntimeAdapter) OpenInteraction(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, spec driverpkg.RuntimeStartSpec) (driverpkg.RuntimeInteraction, error) {
	interactor, ok := r.runtime.(driverpkg.RuntimeInteractor)
	if !ok {
		return driverpkg.UnsupportedRuntimeInteraction(vmState.Driver, driverpkg.RuntimeInteractionCapabilities{}, spec)
	}
	execCtx, marked, finish, err := r.beginInteraction(ctx, session, spec)
	if err != nil {
		return nil, err
	}
	execCtx, endSpan := startRuntimeSpan(execCtx, r.recorder, telemetry.SpanSandboxInteraction, session, vmState.Driver)
	interaction, err := interactor.OpenInteraction(execCtx, driverpkg.SandboxFromModel(session), vmState, marked)
	endSpan(err)
	if err != nil {
		finish()
		return nil, err
	}
	tracked := &trackedRuntimeInteraction{
		RuntimeInteraction: interaction,
		finish:             finish,
		done:               make(chan struct{}),
		sandboxID:          session.Summary.ID,
		driverName:         vmState.Driver,
	}
	go tracked.finishWhenContextEnds(execCtx)
	return tracked, nil
}

func (r driverRuntimeAdapter) Stats(ctx context.Context, session *domain.Sandbox, vmState domain.VMState) (domain.SandboxStats, error) {
	statsRuntime, ok := r.runtime.(interface {
		Stats(context.Context, *driverpkg.Sandbox, driverpkg.VMState) (driverpkg.SandboxStats, error)
	})
	if !ok {
		return domain.SandboxStats{}, domain.ClassifyError(domain.ErrUnsupported, "sandbox stats are unsupported by this runtime driver", nil)
	}
	return statsRuntime.Stats(ctx, driverpkg.SandboxFromModel(session), vmState)
}

func (r driverRuntimeAdapter) IsSandboxAlive(ctx context.Context, session *domain.Sandbox, vmState domain.VMState) (bool, error) {
	aliveRuntime, ok := r.runtime.(interface {
		IsSandboxAlive(context.Context, *driverpkg.Sandbox, driverpkg.VMState) (bool, error)
	})
	if !ok {
		return false, domain.ClassifyError(domain.ErrUnsupported, "runtime does not support sandbox liveness checks", nil)
	}
	return aliveRuntime.IsSandboxAlive(ctx, driverpkg.SandboxFromModel(session), vmState)
}

func (r guestFileRuntimeAdapter) ReadGuestFile(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, guestPath string) ([]byte, error) {
	return guestRuntimeCall[driverGuestFileReader, []byte](r, ctx, guestRuntimeTarget{
		session: session, vmState: vmState,
		unsupported: "runtime does not support reading guest files directly",
	}, func(capability driverGuestFileReader, sandbox *driverpkg.Sandbox, state driverpkg.VMState) ([]byte, error) {
		return capability.ReadGuestFile(ctx, sandbox, state, guestPath)
	})
}

func (r guestFileRuntimeAdapter) ReadGuestDir(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, guestDir, hostDestDir string) error {
	return guestRuntimeCallErr[driverGuestDirReader](r, ctx, guestRuntimeTarget{
		session: session, vmState: vmState,
		unsupported: "runtime does not support reading guest directories directly",
	}, func(capability driverGuestDirReader, sandbox *driverpkg.Sandbox, state driverpkg.VMState) error {
		return capability.ReadGuestDir(ctx, sandbox, state, guestDir, hostDestDir)
	})
}

func (r guestFileRuntimeAdapter) WriteGuestFile(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, guestPath string, content []byte) error {
	return guestRuntimeCallErr[driverGuestFileWriter](r, ctx, guestRuntimeTarget{
		session: session, vmState: vmState,
		unsupported: "runtime does not support writing guest files directly",
	}, func(capability driverGuestFileWriter, sandbox *driverpkg.Sandbox, state driverpkg.VMState) error {
		return capability.WriteGuestFile(ctx, sandbox, state, guestPath, content)
	})
}

func (r guestFileRuntimeAdapter) WriteGuestDir(ctx context.Context, session *domain.Sandbox, vmState domain.VMState, hostSrcDir, guestDir string) error {
	return guestRuntimeCallErr[driverGuestDirWriter](r, ctx, guestRuntimeTarget{
		session: session, vmState: vmState,
		unsupported: "runtime does not support writing guest directories directly",
	}, func(capability driverGuestDirWriter, sandbox *driverpkg.Sandbox, state driverpkg.VMState) error {
		return capability.WriteGuestDir(ctx, sandbox, state, hostSrcDir, guestDir)
	})
}
