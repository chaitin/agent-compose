package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"io"
	"log/slog"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	dockertypes "github.com/docker/docker/api/types"
	containerapi "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	mountapi "github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
	"github.com/google/uuid"

	"github.com/chaitin/agent-compose/pkg/sandboxinit"
)

const (
	dockerSandboxLabelPrefix = "agent-compose"
	dockerSandboxLabelID     = dockerSandboxLabelPrefix + ".sandbox_id"
	dockerSandboxLabelDriver = dockerSandboxLabelPrefix + ".driver"

	dockerStopAPIMargin             = 5 * time.Second
	dockerStopFallbackActionTimeout = 5 * time.Second
	dockerJupyterPortBindingWait    = 5 * time.Second
	dockerJupyterPortBindingPoll    = 50 * time.Millisecond
)

var errDockerJupyterPortBindingPending = errors.New("docker jupyter port binding pending")

type dockerJupyterPortBindingPendingError struct {
	cause error
}

func (e dockerJupyterPortBindingPendingError) Error() string {
	return e.cause.Error()
}

func (e dockerJupyterPortBindingPendingError) Unwrap() error {
	return errDockerJupyterPortBindingPending
}

func dockerJupyterPortBindingPendingErrorf(format string, args ...any) error {
	return dockerJupyterPortBindingPendingError{cause: fmt.Errorf(format, args...)}
}

type dockerRuntime struct {
	config *appconfig.Config
	// workspaceProcess is fixed at construction when supplied; nil probes this process.
	workspaceProcess func() (dockerWorkspaceProcess, error)
	// supervisors owns the independent supervisor processes this daemon
	// process started. Untracked supervisors are discovered by pinging the
	// per-sandbox socket.
	supervisors *dockerSupervisorManager
}

type dockerContainerRemover interface {
	ContainerRemove(context.Context, string, containerapi.RemoveOptions) error
}

type dockerContainerFailureCleaner interface {
	ContainerRemove(context.Context, string, containerapi.RemoveOptions) error
	ContainerStop(context.Context, string, containerapi.StopOptions) error
}

type dockerContainerInspector func(context.Context, string) (containerapi.InspectResponse, error)

// dockerExecCollector accumulates one exec call's stdout/stderr. Docker's
// own caller (stdcopy.StdCopy demultiplexing a single stream) only ever
// touches it from one goroutine at a time, so it originally carried no
// lock. The k8s driver reuses it for remotecommand.StreamWithContext,
// whose SPDY executor copies stdout and stderr concurrently in two
// goroutines (see k8s.io/client-go/tools/remotecommand/v2.go
// copyStdout/copyStderr) - without mu, that's a data race on stdout/
// stderr/output below (and on filter's internal state), caught by
// TestK8sExecConcurrentStdoutStderrRace under -race.
type dockerExecCollector struct {
	mu               sync.Mutex
	stream           ExecStreamWriter
	securityObserver *securityFactsObserver
	stdoutDecoder    utf8StreamDecoder
	stderrDecoder    utf8StreamDecoder
	stdout           bytes.Buffer
	stderr           bytes.Buffer
	output           bytes.Buffer
}

type dockerExecWriter struct {
	collector *dockerExecCollector
	stream    StdioStream
}

type dockerCommandInteraction struct {
	ctx          context.Context
	cancel       context.CancelFunc
	docker       *dockerRuntime
	dockerClient *client.Client
	attachResp   dockertypes.HijackedResponse
	execID       string
	containerID  string
	execMarker   string
	operationID  string
	tty          bool
	attachStdin  bool
	startedAt    time.Time

	output chan RuntimeOutputFrame
	done   chan struct{}

	writeMu       sync.Mutex
	closeSendOnce sync.Once
	result        RuntimeResult
	err           error
	// securityFacts accumulates the lower-layer isolation failures observed on
	// this exec's stderr. It is written and read on the interaction's own
	// goroutine (copyOutput then run), never concurrently.
	securityFacts ExecSecurityFacts
}

type dockerInteractionWriter struct {
	interaction      *dockerCommandInteraction
	stream           StdioStream
	securityObserver *securityFactsObserver
	decoder          utf8StreamDecoder
}

func newDockerRuntime(config *appconfig.Config) (SandboxRuntime, error) {
	return &dockerRuntime{config: config, supervisors: newDockerSupervisorManager()}, nil
}

func (c *dockerExecCollector) writeChunk(chunk ExecChunk) {
	if chunk.Text == "" {
		return
	}
	c.appendChunk(chunk)
	c.securityObserver.Observe(chunk)
}

func (c *dockerExecCollector) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeChunk(ExecChunk{Text: c.stdoutDecoder.Finish(), Stream: StdioStdout})
	c.writeChunk(ExecChunk{Text: c.stderrDecoder.Finish(), Stream: StdioStderr})
	c.securityObserver.Finish()
}

func (c *dockerExecCollector) writeBytes(data []byte, stream StdioStream) {
	c.mu.Lock()
	defer c.mu.Unlock()
	decoder := &c.stdoutDecoder
	if NormalizeStdioStream(stream) == StdioStderr {
		decoder = &c.stderrDecoder
	}
	c.writeChunk(ExecChunk{Text: decoder.Write(data), Stream: stream})
}

func (c *dockerExecCollector) appendChunk(chunk ExecChunk) {
	c.output.WriteString(chunk.Text)
	if c.stream != nil {
		c.stream(chunk)
	}
	if NormalizeStdioStream(chunk.Stream) == StdioStderr {
		c.stderr.WriteString(chunk.Text)
		return
	}
	c.stdout.WriteString(chunk.Text)
}

func (w *dockerExecWriter) Write(p []byte) (int, error) {
	if w == nil || w.collector == nil {
		return len(p), nil
	}
	w.collector.writeBytes(p, w.stream)
	return len(p), nil
}

func (r *dockerRuntime) EnsureSandbox(ctx context.Context, sandbox *Sandbox, vmState VMState, proxyState ProxyState) (info SandboxVMInfo, err error) {
	supervisorMode := SandboxSupervisorEnabled(r.config)
	supervisorOwned := false
	defer func() {
		// A newly created container that never became functional must not leave
		// its supervisor and token behind. A reused container keeps both: the
		// next ensure can restart the supervisor with the persisted token.
		if err != nil && supervisorOwned {
			r.removeSandboxSupervisorRuntime(sandbox)
		}
	}()
	if err := RequireSandboxNetworkEnforcementOnPath(RuntimeDriverDocker, sandbox.Summary.ID, sandbox.NetworkPolicy,
		sandboxInitUDPEnforcement(r.config, vmState), r.config.EgressUnenforceablePolicy); err != nil {
		return SandboxVMInfo{}, err
	}
	if _, err := workspaceRuntimeMountSpec(r.config, sandbox, RuntimeDriverDocker); err != nil {
		return SandboxVMInfo{}, err
	}
	if supervisorMode && proxyState.Enabled {
		return SandboxVMInfo{}, fmt.Errorf("sandbox supervisor mode cannot expose the Jupyter port: the workload has no external interface and Docker cannot publish a port on network mode %q; disable Jupyter for this sandbox", "none")
	}
	dockerClient, err := r.newClient()
	if err != nil {
		return SandboxVMInfo{}, err
	}
	defer func() { _ = dockerClient.Close() }()

	var topology dockerDaemonTopology
	if supervisorMode {
		if !SandboxInitEnabledFor(r.config, vmState) {
			return SandboxVMInfo{}, fmt.Errorf("SANDBOX_SUPERVISOR=enforce requires sandbox init for sandbox %s", sandbox.Summary.ID)
		}
		// no-network workload: loopback remains for the init DNS stub and the
		// loopback relay; the supervisor socket is the only egress path.
		topology = dockerDaemonTopology{networkMode: containerapi.NetworkMode("none")}
	} else {
		topology, err = r.dockerDaemonTopology(ctx, dockerClient)
		if err != nil {
			return SandboxVMInfo{}, err
		}
	}
	// The topology's own network mode is used verbatim: an unmediated
	// restricting policy never reaches this point, because
	// RequireSandboxNetworkEnforcement above refuses it before any container
	// exists. A policy the forward proxy mediates does reach here with the
	// proxy environment on the sandbox.
	containerInfo, created, supervisorLaunch, err := r.getOrCreateContainer(ctx, dockerClient, dockerContainerCreateRequest{
		Sandbox: sandbox, VMState: vmState, ProxyState: proxyState, NetworkMode: topology.networkMode,
	})
	if err != nil {
		return SandboxVMInfo{}, err
	}
	// A container created with the supervisor keeps using it even after the
	// deployment switch is turned off. Otherwise a daemon restart would leave a
	// running no-network sandbox with no way to reach the proxy.
	supervisorActive := supervisorMode || dockerSandboxUsesSupervisor(containerInfo)
	if supervisorActive {
		supervisorOwned = created
		if ensureErr := r.ensureSandboxSupervisor(ctx, sandbox, supervisorLaunch); ensureErr != nil {
			return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created}, ensureErr)
		}
	}
	// A strict-profile sandbox must be attached only to the internal network.
	// A newly created container always is; a reused container that predates
	// strict mode is not, and starting it would keep the wider egress path the
	// profile exists to remove. Fail closed before the start and leave the
	// existing container untouched so the operator can remove it deliberately.
	if topology.strict && !dockerSandboxUsesSupervisor(containerInfo) {
		if err := validateDockerSandboxStrictNetwork(containerInfo, string(topology.networkMode)); err != nil {
			return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created}, err)
		}
	}
	started := false
	if containerInfo.State == nil || !containerInfo.State.Running {
		if err := dockerClient.ContainerStart(ctx, containerInfo.ID, containerapi.StartOptions{}); err != nil {
			return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, fmt.Errorf("start docker container %s: %w", containerInfo.ID, err))
		}
		started = true
	}
	// Attach a containerized sandbox to the daemon's own network so it can
	// reach the engine's LLM facade and telemetry endpoints. This is skipped
	// when an explicit sandbox network is configured: a newly-created container
	// is already on that network, and an existing container is reused unchanged,
	// so enabling DOCKER_SANDBOX_NETWORK never migrates already-created
	// sandboxes.
	if !dockerSandboxUsesSupervisor(containerInfo) && dockerSandboxNetworkAttachEnabled(topology.containerized, r.config.DockerSandboxNetwork) {
		if err := ensureDockerContainerNetwork(ctx, dockerClient, containerInfo, string(topology.networkMode)); err != nil {
			return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, err)
		}
	}
	containerInfo, err = dockerClient.ContainerInspect(ctx, containerInfo.ID)
	if err != nil {
		return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, fmt.Errorf("inspect started docker container %s: %w", containerInfo.ID, err))
	}
	initState := SandboxInitStateDisabled
	if dockerSandboxUsesInit(containerInfo) {
		initState = SandboxInitStateEnabled
		supervisorToken := ""
		if supervisorActive {
			value, tokenErr := r.sandboxSupervisorToken(sandbox)
			if tokenErr != nil {
				return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, tokenErr)
			}
			supervisorToken = value
		}
		if err := r.waitForSandboxInit(ctx, dockerClient, containerInfo.ID, sandbox, supervisorToken); err != nil {
			return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, err)
		}
	}
	containerInfo, proxyState, err = r.waitForDockerJupyterProxyState(
		ctx,
		dockerClient.ContainerInspect,
		dockerProxyStateRequest{
			Sandbox:             sandbox,
			VMState:             vmState,
			ProxyState:          proxyState,
			ContainerInfo:       containerInfo,
			ContainerizedDaemon: topology.containerized,
			WaitTimeout:         dockerJupyterPortBindingWait,
			PollInterval:        dockerJupyterPortBindingPoll,
		},
	)
	if err != nil {
		return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, err)
	}
	if !jupyterEnabled(proxyState) {
		return SandboxVMInfo{BoxID: containerInfo.ID, RuntimeCreated: created, ProxyState: &proxyState, SandboxInitState: initState}, nil
	}

	readyCtx, cancel := context.WithTimeout(ctx, r.config.JupyterReadyTimeout)
	readyErr := waitForJupyterProxy(readyCtx, proxyState)
	cancel()
	if readyErr != nil {
		if logText := readSandboxJupyterLog(sandbox); jupyterLogIndicatesReady(logText) {
			return SandboxVMInfo{BoxID: containerInfo.ID, RuntimeCreated: created, JupyterURL: jupyterDirectURL(proxyState), ProxyState: &proxyState, SandboxInitState: initState}, nil
		}
		if logText := readSandboxJupyterLog(sandbox); logText != "" {
			return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, fmt.Errorf("%w\nGuest log:\n%s", readyErr, logText))
		}
		if logText, err := r.readContainerLogs(ctx, dockerClient, containerInfo.ID); err == nil && strings.TrimSpace(logText) != "" {
			return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, fmt.Errorf("%w\nContainer log:\n%s", readyErr, strings.TrimSpace(logText)))
		}
		return SandboxVMInfo{}, r.cleanupDockerContainerAfterEnsureFailure(ctx, dockerClient, dockerEnsureAttemptState{ContainerID: containerInfo.ID, Created: created, Started: started}, readyErr)
	}

	return SandboxVMInfo{BoxID: containerInfo.ID, RuntimeCreated: created, JupyterURL: jupyterDirectURL(proxyState), ProxyState: &proxyState, SandboxInitState: initState}, nil
}

func (r *dockerRuntime) IsSandboxAlive(ctx context.Context, sandbox *Sandbox, vmState VMState) (bool, error) {
	dockerClient, err := r.newClient()
	if err != nil {
		return false, err
	}
	defer func() { _ = dockerClient.Close() }()

	containerInfo, ok, err := r.findContainer(ctx, dockerClient, sandbox, vmState)
	if err != nil || !ok {
		return false, err
	}
	expectedMounts, err := r.dockerRuntimeMountsForLiveSandbox(ctx, dockerClient, sandbox)
	if err != nil {
		return false, err
	}
	if dockerSandboxUsesInit(containerInfo) {
		initMount, mountErr := r.prepareSandboxInitMount(ctx, dockerClient, sandbox)
		if mountErr != nil {
			return false, mountErr
		}
		expectedMounts = append(expectedMounts, initMount)
	}
	if !r.dockerSandboxMountsMatch(containerInfo, expectedMounts, sandbox) {
		slog.Warn("docker sandbox mounts no longer match the active data root; retiring stale runtime for safe recreation", "sandbox_id", sandbox.Summary.ID, "container_id", containerInfo.ID)
		if err := removeDockerContainerWithStaleMounts(ctx, dockerClient, containerInfo.ID); err != nil {
			return false, err
		}
		r.cleanupSandboxInitRuntime(sandbox)
		r.removeSandboxSupervisorRuntime(sandbox)
		return false, nil
	}
	return containerInfo.State != nil && containerInfo.State.Running, nil
}

func removeDockerContainerWithStaleMounts(ctx context.Context, remover dockerContainerRemover, containerID string) error {
	if err := remover.ContainerRemove(ctx, containerID, containerapi.RemoveOptions{Force: true}); err != nil && !isDockerNotFound(err) {
		return fmt.Errorf("remove docker container with stale mounts %s: %w", containerID, err)
	}
	return nil
}

// dockerEnsureAttemptState describes how far a failed container-ensure attempt progressed.
type dockerEnsureAttemptState struct {
	ContainerID string
	Created     bool
	Started     bool
}

func (r *dockerRuntime) cleanupDockerContainerAfterEnsureFailure(
	ctx context.Context,
	cleaner dockerContainerFailureCleaner,
	attempt dockerEnsureAttemptState,
	cause error,
) error {
	if (!attempt.Created && !attempt.Started) || strings.TrimSpace(attempt.ContainerID) == "" || cause == nil {
		return cause
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dockerStopFallbackActionTimeout)
	defer cancel()
	containerID := attempt.ContainerID
	if attempt.Created {
		if err := cleaner.ContainerRemove(cleanupCtx, containerID, containerapi.RemoveOptions{Force: true}); err != nil && !isDockerNotFound(err) {
			return fmt.Errorf("%w; cleanup newly created docker container %s: %w", cause, containerID, err)
		}
		return cause
	}
	if err := cleaner.ContainerStop(cleanupCtx, containerID, containerapi.StopOptions{}); err != nil && !isDockerNotFound(err) {
		return fmt.Errorf("%w; stop docker container %s after failed ensure: %w", cause, containerID, err)
	}
	return cause
}

func (r *dockerRuntime) StopSandbox(ctx context.Context, sandbox *Sandbox, vmState VMState) (bool, error) {
	dockerClient, err := r.newClient()
	if err != nil {
		return false, err
	}
	defer func() { _ = dockerClient.Close() }()

	containerInfo, ok, err := r.findContainer(ctx, dockerClient, sandbox, vmState)
	if err != nil {
		return false, err
	}
	if !ok {
		r.stopSandboxSupervisor(sandbox)
		return true, nil
	}
	if containerInfo.State != nil && containerInfo.State.Running {
		timeoutSeconds := int(math.Ceil(r.config.SandboxStopTimeout.Seconds()))
		if timeoutSeconds < 0 {
			timeoutSeconds = 0
		}
		if err := dockerClient.ContainerStop(ctx, containerInfo.ID, containerapi.StopOptions{Timeout: &timeoutSeconds}); err != nil {
			if isDockerNotFound(err) {
				return true, nil
			}
			if stopped, inspectErr := r.containerStoppedAfterStopError(containerInfo.ID); inspectErr != nil {
				return false, fmt.Errorf("stop docker container %s: %w; inspect after stop failure: %w", containerInfo.ID, err, inspectErr)
			} else if !stopped {
				return false, fmt.Errorf("stop docker container %s: %w", containerInfo.ID, err)
			}
		}
	}
	r.stopSandboxSupervisor(sandbox)
	return false, nil
}

func (r *dockerRuntime) RemoveSandbox(ctx context.Context, sandbox *Sandbox, vmState VMState) error {
	dockerClient, err := r.newClient()
	if err != nil {
		return err
	}
	defer func() { _ = dockerClient.Close() }()

	containerInfo, ok, err := r.findContainer(ctx, dockerClient, sandbox, vmState)
	if err != nil {
		return err
	}
	if !ok {
		r.cleanupSandboxInitRuntime(sandbox)
		r.removeSandboxSupervisorRuntime(sandbox)
		return nil
	}
	removeCtx, cancel := dockerFallbackContextIfDone(ctx)
	defer cancel()
	if err := dockerClient.ContainerRemove(removeCtx, containerInfo.ID, containerapi.RemoveOptions{Force: true}); err != nil && !isDockerNotFound(err) {
		return fmt.Errorf("remove docker container %s: %w", containerInfo.ID, err)
	}
	r.cleanupSandboxInitRuntime(sandbox)
	r.removeSandboxSupervisorRuntime(sandbox)
	return nil
}

func (r *dockerRuntime) Exec(ctx context.Context, sandbox *Sandbox, vmState VMState, spec ExecSpec) (ExecResult, error) {
	return r.execWithStream(ctx, dockerExecRequest{Sandbox: sandbox, VMState: vmState, Spec: spec}, nil)
}

func (r *dockerRuntime) ExecStream(ctx context.Context, sandbox *Sandbox, vmState VMState, spec ExecSpec, stream ExecStreamWriter) (ExecResult, error) {
	return r.execWithStream(ctx, dockerExecRequest{Sandbox: sandbox, VMState: vmState, Spec: spec}, stream)
}

func (r *dockerRuntime) InteractionCapabilities() RuntimeInteractionCapabilities {
	return RuntimeInteractionCapabilities{
		NativeExec: true,
		Stdin:      true,
		StdinEOF:   true,
		TTY:        true,
		Resize:     true,
		Signal:     false,
		Artifacts:  false,
	}
}

func (r *dockerRuntime) OpenInteraction(ctx context.Context, sandbox *Sandbox, vmState VMState, spec RuntimeStartSpec) (RuntimeInteraction, error) {
	if err := r.InteractionCapabilities().ValidateStartSpec(RuntimeDriverDocker, spec); err != nil {
		return nil, err
	}
	if normalizeRuntimeOperationKind(spec.Kind) != RuntimeOperationCommand {
		return nil, NewRuntimeInteractionUnsupportedError(RuntimeDriverDocker, spec, RuntimeCapabilityNativeExec, "docker native attach only supports command interactions")
	}
	command := RuntimeCommandSpec{}
	if spec.Command != nil {
		command = *spec.Command
	}
	if strings.TrimSpace(command.Command) == "" {
		return nil, fmt.Errorf("docker interaction command is required")
	}

	childCtx, cancel := context.WithCancel(ctx)
	if spec.TimeoutMs > 0 {
		childCtx, cancel = context.WithTimeout(ctx, time.Duration(spec.TimeoutMs)*time.Millisecond)
	}
	dockerClient, err := r.newClient()
	if err != nil {
		cancel()
		return nil, err
	}
	closeClient := true
	defer func() {
		if closeClient {
			_ = dockerClient.Close()
		}
	}()

	containerInfo, ok, err := r.findContainer(childCtx, dockerClient, sandbox, vmState)
	if err != nil {
		cancel()
		return nil, err
	}
	if !ok || containerInfo.State == nil || !containerInfo.State.Running {
		cancel()
		return nil, fmt.Errorf("docker container for sandbox %s is not running", sandbox.Summary.ID)
	}
	if dockerSandboxUsesInit(containerInfo) {
		cancel()
		return r.initOpenInteraction(ctx, sandbox, spec)
	}

	execOptions, err := dockerCommandExecOptions(spec, r.config.GuestWorkspacePath)
	if err != nil {
		cancel()
		return nil, err
	}
	execMarker := newDockerExecMarker()
	execOptions.Env = dockerExecEnvWithMarker(execOptions.Env, execMarker)
	execResp, err := dockerClient.ContainerExecCreate(childCtx, containerInfo.ID, execOptions)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("create docker exec for sandbox %s: %w", sandbox.Summary.ID, err)
	}
	attachResp, err := dockerClient.ContainerExecAttach(childCtx, execResp.ID, containerapi.ExecAttachOptions{
		Tty:         spec.TTY,
		ConsoleSize: dockerConsoleSize(spec.Rows, spec.Cols),
	})
	if err != nil {
		terminationErr := r.terminateDockerExec(childCtx, dockerClient, dockerExecTarget{ContainerID: containerInfo.ID, ExecID: execResp.ID, Marker: execMarker})
		cancel()
		attachErr := fmt.Errorf("attach docker exec for sandbox %s: %w", sandbox.Summary.ID, err)
		return nil, execTerminationResultError(RuntimeDriverDocker, execResp.ID, attachErr, terminationErr)
	}

	closeClient = false
	interaction := &dockerCommandInteraction{
		ctx:          childCtx,
		cancel:       cancel,
		docker:       r,
		dockerClient: dockerClient,
		attachResp:   attachResp,
		execID:       execResp.ID,
		containerID:  containerInfo.ID,
		execMarker:   execMarker,
		operationID:  spec.OperationID,
		tty:          spec.TTY,
		attachStdin:  spec.AttachStdin,
		startedAt:    time.Now(),
		output:       make(chan RuntimeOutputFrame, 64),
		done:         make(chan struct{}),
	}
	interaction.emit(RuntimeOutputFrame{Type: RuntimeOutputStarted, StartedAt: interaction.startedAt})
	go interaction.run()
	go interaction.closeOnContextDone()
	return interaction, nil
}

func (r *dockerRuntime) Stats(ctx context.Context, sandbox *Sandbox, vmState VMState) (SandboxStats, error) {
	dockerClient, err := r.newClient()
	if err != nil {
		return SandboxStats{}, err
	}
	defer func() { _ = dockerClient.Close() }()

	containerInfo, ok, err := r.findContainer(ctx, dockerClient, sandbox, vmState)
	if err != nil {
		return SandboxStats{}, err
	}
	if !ok || containerInfo.State == nil || !containerInfo.State.Running {
		return SandboxStats{}, fmt.Errorf("docker container for sandbox %s is not running", sandbox.Summary.ID)
	}
	reader, err := dockerClient.ContainerStatsOneShot(ctx, containerInfo.ID)
	if err != nil {
		return SandboxStats{}, fmt.Errorf("read docker stats for sandbox %s: %w", sandbox.Summary.ID, err)
	}
	defer func() { _ = reader.Body.Close() }()
	var response containerapi.StatsResponse
	if err := json.NewDecoder(reader.Body).Decode(&response); err != nil {
		return SandboxStats{}, fmt.Errorf("decode docker stats for sandbox %s: %w", sandbox.Summary.ID, err)
	}
	return dockerStatsFromResponse(sandbox, vmState, containerInfo, response), nil
}

// dockerExecRequest bundles the target and command for one docker exec/execWithStream call.
type dockerExecRequest struct {
	Sandbox *Sandbox
	VMState VMState
	Spec    ExecSpec
}

func (r *dockerRuntime) execWithStream(ctx context.Context, request dockerExecRequest, stream ExecStreamWriter) (ExecResult, error) {
	sandbox, vmState, spec := request.Sandbox, request.VMState, request.Spec
	command := strings.TrimSpace(spec.Command)
	if command == "" {
		return ExecResult{}, fmt.Errorf("docker exec command is required")
	}

	dockerClient, err := r.newClient()
	if err != nil {
		return ExecResult{}, err
	}
	defer func() { _ = dockerClient.Close() }()

	containerInfo, ok, err := r.findContainer(ctx, dockerClient, sandbox, vmState)
	if err != nil {
		return ExecResult{}, err
	}
	if !ok || containerInfo.State == nil || !containerInfo.State.Running {
		return ExecResult{}, fmt.Errorf("docker container for sandbox %s is not running", sandbox.Summary.ID)
	}
	if dockerSandboxUsesInit(containerInfo) {
		return r.initExecWithStream(ctx, sandbox, spec, stream)
	}

	execMarker := spec.Marker
	if execMarker == "" {
		execMarker = newDockerExecMarker()
	}
	execResp, err := dockerClient.ContainerExecCreate(ctx, containerInfo.ID, containerapi.ExecOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          append([]string{command}, spec.Args...),
		Env:          dockerExecEnvWithMarker(dockerEnvList(spec.Env), execMarker),
		WorkingDir:   firstNonEmpty(spec.Cwd, r.config.GuestWorkspacePath),
	})
	if err != nil {
		return ExecResult{}, fmt.Errorf("create docker exec for sandbox %s: %w", sandbox.Summary.ID, err)
	}
	attachResp, err := dockerClient.ContainerExecAttach(ctx, execResp.ID, containerapi.ExecAttachOptions{})
	if err != nil {
		terminationErr := r.terminateDockerExecOnFailure(ctx, dockerClient, spec, dockerExecTarget{ContainerID: containerInfo.ID, ExecID: execResp.ID, Marker: execMarker})
		attachErr := fmt.Errorf("attach docker exec for sandbox %s: %w", sandbox.Summary.ID, err)
		if ctx.Err() != nil {
			attachErr = ctx.Err()
		}
		return ExecResult{}, execTerminationResultError(RuntimeDriverDocker, execResp.ID, attachErr, terminationErr)
	}
	defer attachResp.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			attachResp.Close()
		case <-done:
		}
	}()

	collector := &dockerExecCollector{stream: stream, securityObserver: newSecurityFactsObserver()}
	_, copyErr := stdcopy.StdCopy(&dockerExecWriter{collector: collector, stream: StdioStdout}, &dockerExecWriter{collector: collector, stream: StdioStderr}, attachResp.Reader)
	collector.finish()
	if ctx.Err() != nil {
		attachResp.Close()
		terminationErr := r.terminateDockerExecOnFailure(ctx, dockerClient, spec, dockerExecTarget{ContainerID: containerInfo.ID, ExecID: execResp.ID, Marker: execMarker})
		return ExecResult{}, execTerminationResultError(RuntimeDriverDocker, execResp.ID, ctx.Err(), terminationErr)
	}
	if copyErr != nil && !isDockerStreamClosed(copyErr) {
		attachResp.Close()
		terminationErr := r.terminateDockerExecOnFailure(ctx, dockerClient, spec, dockerExecTarget{ContainerID: containerInfo.ID, ExecID: execResp.ID, Marker: execMarker})
		return ExecResult{}, execTerminationResultError(RuntimeDriverDocker, execResp.ID, copyErr, terminationErr)
	}

	execInfo, err := r.waitForExecExit(ctx, dockerClient, execResp.ID)
	if err != nil {
		attachResp.Close()
		terminationErr := r.terminateDockerExecOnFailure(ctx, dockerClient, spec, dockerExecTarget{ContainerID: containerInfo.ID, ExecID: execResp.ID, Marker: execMarker})
		return ExecResult{}, execTerminationResultError(RuntimeDriverDocker, execResp.ID, err, terminationErr)
	}
	result := ExecResult{
		ExitCode:      execInfo.ExitCode,
		Stdout:        collector.stdout.String(),
		Stderr:        collector.stderr.String(),
		Output:        collector.output.String(),
		SecurityFacts: collector.securityObserver.SecurityFacts(),
	}
	result.Success = result.ExitCode == 0
	return result, nil
}

// TerminateProcessTree ends every guest process tagged with marker, without
// holding an exec handle. It implements ProcessTreeTerminator.
func (r *dockerRuntime) TerminateProcessTree(ctx context.Context, sandbox *Sandbox, vmState VMState, marker string) error {
	if strings.TrimSpace(marker) == "" {
		return fmt.Errorf("process tree marker is required")
	}
	dockerClient, err := r.newClient()
	if err != nil {
		return err
	}
	defer func() { _ = dockerClient.Close() }()
	containerInfo, ok, err := r.findContainer(ctx, dockerClient, sandbox, vmState)
	if err != nil {
		return err
	}
	if !ok || containerInfo.State == nil || !containerInfo.State.Running {
		return fmt.Errorf("docker container for sandbox %s is not running", sandbox.Summary.ID)
	}
	if dockerSandboxUsesInit(containerInfo) {
		killCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return r.sandboxInitClient(sandbox).KillTree(killCtx, marker)
	}
	return r.terminateDockerProcessTree(ctx, dockerClient, containerInfo.ID, marker)
}

func (i *dockerCommandInteraction) Send(frame RuntimeInputFrame) error {
	switch frame.Type {
	case RuntimeInputStdin:
		if !i.attachStdin {
			return ErrRuntimeInteractionUnsupported
		}
		if len(frame.Data) == 0 {
			return nil
		}
		i.writeMu.Lock()
		defer i.writeMu.Unlock()
		if i.ctx.Err() != nil {
			return i.ctx.Err()
		}
		_, err := i.attachResp.Conn.Write(frame.Data)
		return err
	case RuntimeInputStdinEOF:
		return i.CloseSend()
	case RuntimeInputResize:
		return i.resize(frame.Rows, frame.Cols)
	case RuntimeInputCancel:
		i.cancel()
		i.attachResp.Close()
		return nil
	case RuntimeInputSignal:
		return ErrRuntimeInteractionUnsupported
	default:
		return ErrRuntimeInteractionUnsupported
	}
}

func (i *dockerCommandInteraction) CloseSend() error {
	var err error
	i.closeSendOnce.Do(func() {
		i.writeMu.Lock()
		defer i.writeMu.Unlock()
		err = i.attachResp.CloseWrite()
	})
	return err
}

func (i *dockerCommandInteraction) Recv() (RuntimeOutputFrame, error) {
	frame, ok := <-i.output
	if !ok {
		return RuntimeOutputFrame{}, io.EOF
	}
	return frame, nil
}

func (i *dockerCommandInteraction) Wait() (RuntimeResult, error) {
	<-i.done
	return i.result, i.err
}

func (i *dockerCommandInteraction) resize(rows, cols uint32) error {
	if rows == 0 && cols == 0 {
		return nil
	}
	return i.dockerClient.ContainerExecResize(i.ctx, i.execID, containerapi.ResizeOptions{
		Height: uint(rows),
		Width:  uint(cols),
	})
}

func (i *dockerCommandInteraction) closeOnContextDone() {
	<-i.ctx.Done()
	i.attachResp.Close()
}

func (i *dockerCommandInteraction) run() {
	defer close(i.done)
	defer close(i.output)
	defer i.cancel()
	defer func() { _ = i.dockerClient.Close() }()
	defer i.attachResp.Close()

	copyErr := i.copyOutput()
	var runErr error
	if copyErr != nil && i.ctx.Err() != nil {
		runErr = i.ctx.Err()
	} else if copyErr != nil && !isDockerStreamClosed(copyErr) {
		runErr = copyErr
	}

	exitCode := -1
	if runErr == nil {
		execInfo, err := i.docker.waitForExecExit(i.ctx, i.dockerClient, i.execID)
		if err != nil {
			runErr = err
		} else {
			exitCode = execInfo.ExitCode
		}
	}
	if runErr != nil {
		i.attachResp.Close()
		terminationErr := i.docker.terminateDockerExec(i.ctx, i.dockerClient, dockerExecTarget{ContainerID: i.containerID, ExecID: i.execID, Marker: i.execMarker})
		runErr = execTerminationResultError(RuntimeDriverDocker, i.execID, runErr, terminationErr)
	}

	completedAt := time.Now()
	i.result = RuntimeResult{
		OperationID:   i.operationID,
		ExitCode:      exitCode,
		Success:       runErr == nil && exitCode == 0,
		StartedAt:     i.startedAt,
		CompletedAt:   completedAt,
		SecurityFacts: i.securityFacts.Pointer(),
	}
	if runErr != nil {
		i.err = runErr
		i.result.Error = runErr.Error()
		i.emit(RuntimeOutputFrame{Type: RuntimeOutputError, Error: &RuntimeError{Message: runErr.Error()}})
	}
	i.emit(RuntimeOutputFrame{Type: RuntimeOutputResult, Result: &i.result})
}

func (i *dockerCommandInteraction) copyOutput() error {
	if i.tty {
		writer := &dockerInteractionWriter{interaction: i, stream: StdioStdout}
		_, err := io.Copy(writer, i.attachResp.Reader)
		writer.finish()
		return err
	}
	stdoutWriter := &dockerInteractionWriter{interaction: i, stream: StdioStdout}
	stderrWriter := &dockerInteractionWriter{
		interaction:      i,
		stream:           StdioStderr,
		securityObserver: newSecurityFactsObserver(),
	}
	_, err := stdcopy.StdCopy(
		stdoutWriter,
		stderrWriter,
		i.attachResp.Reader,
	)
	stdoutWriter.finish()
	stderrWriter.finish()
	i.securityFacts = i.securityFacts.Merge(stderrWriter.securityObserver.SecurityFacts())
	return err
}

func (i *dockerCommandInteraction) emit(frame RuntimeOutputFrame) {
	select {
	case i.output <- frame:
	case <-i.ctx.Done():
	}
}

func (w *dockerInteractionWriter) Write(p []byte) (int, error) {
	if len(p) == 0 || w == nil || w.interaction == nil {
		return len(p), nil
	}
	w.writeText(w.decoder.Write(p))
	return len(p), nil
}

func (w *dockerInteractionWriter) writeText(text string) {
	if text == "" {
		return
	}
	chunk := ExecChunk{Text: text, Stream: w.stream}
	w.emitChunk(chunk)
	w.securityObserver.Observe(chunk)
}

func (w *dockerInteractionWriter) finish() {
	if w == nil {
		return
	}
	w.writeText(w.decoder.Finish())
	w.securityObserver.Finish()
}

func (w *dockerInteractionWriter) emitChunk(chunk ExecChunk) {
	frameType := RuntimeOutputStdout
	if NormalizeStdioStream(chunk.Stream) == StdioStderr {
		frameType = RuntimeOutputStderr
	}
	w.interaction.emit(RuntimeOutputFrame{Type: frameType, Data: []byte(chunk.Text)})
}

func dockerCommandExecOptions(spec RuntimeStartSpec, defaultCwd string) (containerapi.ExecOptions, error) {
	command := RuntimeCommandSpec{}
	if spec.Command != nil {
		command = *spec.Command
	}
	commandName := strings.TrimSpace(command.Command)
	if commandName == "" {
		return containerapi.ExecOptions{}, fmt.Errorf("docker interaction command is required")
	}
	env := command.Env
	if len(spec.Env) > 0 {
		env = mergeStringMaps(spec.Env, command.Env)
	}
	return containerapi.ExecOptions{
		AttachStdin:  spec.AttachStdin,
		AttachStdout: true,
		AttachStderr: !spec.TTY,
		Tty:          spec.TTY,
		ConsoleSize:  dockerConsoleSize(spec.Rows, spec.Cols),
		Cmd:          append([]string{commandName}, command.Args...),
		Env:          dockerEnvList(env),
		WorkingDir:   firstNonEmpty(command.Cwd, spec.Cwd, defaultCwd),
	}, nil
}

func dockerConsoleSize(rows, cols uint32) *[2]uint {
	if rows == 0 && cols == 0 {
		return nil
	}
	return &[2]uint{uint(rows), uint(cols)}
}

func (r *dockerRuntime) newClient() (*client.Client, error) {
	dockerClient, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("connect docker daemon: verify docker.sock is accessible: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := dockerClient.Ping(ctx); err != nil {
		_ = dockerClient.Close()
		return nil, fmt.Errorf("docker daemon is unavailable: verify docker.sock is accessible: %w", err)
	}
	return dockerClient, nil
}

// dockerContainerCreateRequest bundles the sandbox target and network context for getOrCreateContainer.
type dockerContainerCreateRequest struct {
	Sandbox     *Sandbox
	VMState     VMState
	ProxyState  ProxyState
	NetworkMode containerapi.NetworkMode
}

func (r *dockerRuntime) getOrCreateContainer(ctx context.Context, dockerClient *client.Client, request dockerContainerCreateRequest) (containerapi.InspectResponse, bool, *dockerSupervisorLaunch, error) {
	sandbox, vmState, proxyState, networkMode := request.Sandbox, request.VMState, request.ProxyState, request.NetworkMode
	supervisorMode := SandboxSupervisorEnabled(r.config)
	if supervisorMode && string(networkMode) != "none" {
		return containerapi.InspectResponse{}, false, nil, fmt.Errorf("sandbox supervisor requires Docker network mode %q, got %q", "none", networkMode)
	}
	initEnabled := SandboxInitEnabledFor(r.config, vmState)
	if supervisorMode && !initEnabled {
		return containerapi.InspectResponse{}, false, nil, fmt.Errorf("SANDBOX_SUPERVISOR=enforce requires sandbox init for sandbox %s", sandbox.Summary.ID)
	}
	appconfig.ApplyDefaultGuestPaths(r.config)
	mounts, err := r.dockerRuntimeMounts(ctx, dockerClient, sandbox)
	if err != nil {
		return containerapi.InspectResponse{}, false, nil, err
	}
	replacingStaleMounts := false
	if containerInfo, ok, err := r.findContainer(ctx, dockerClient, sandbox, vmState); err != nil {
		return containerapi.InspectResponse{}, false, nil, err
	} else if ok {
		mountsForMatch := mounts
		if dockerSandboxUsesInit(containerInfo) {
			initMount, mountErr := r.prepareSandboxInitMount(ctx, dockerClient, sandbox)
			if mountErr != nil {
				return containerapi.InspectResponse{}, false, nil, mountErr
			}
			// Compare against the init mount without adding it to the slice used
			// for creation: a stale container is deleted below and the creation
			// path appends the init mount based on the current desired model. If
			// the slice were reused, a rebuilt init container would carry two
			// mounts for the same target.
			mountsForMatch = append(append([]mountapi.Mount{}, mounts...), initMount)
		}
		if r.dockerSandboxMountsMatch(containerInfo, mountsForMatch, sandbox) {
			if err := validateReusedDockerContainer(containerInfo, sandbox, supervisorMode); err != nil {
				return containerapi.InspectResponse{}, false, nil, err
			}
			return containerInfo, false, nil, nil
		}
		slog.Warn("recreating docker sandbox whose bind mounts reference an earlier data root", "sandbox_id", sandbox.Summary.ID, "container_id", containerInfo.ID)
		if err := removeDockerContainerWithStaleMounts(ctx, dockerClient, containerInfo.ID); err != nil {
			return containerapi.InspectResponse{}, false, nil, err
		}
		r.removeSandboxSupervisorRuntime(sandbox)
		replacingStaleMounts = true
	}
	// Missing stopped runtimes retain the existing conservative UUID-only
	// recovery rule. A container removed above is different: its ownership was
	// just resolved from this sandbox and only its stale bind sources changed.
	if !vmState.StoppedAt.IsZero() && !replacingStaleMounts {
		if err := r.validateLegacyDockerRecreate(sandbox, vmState); err != nil {
			return containerapi.InspectResponse{}, false, nil, fmt.Errorf("docker runtime state for stopped sandbox %s is missing; refusing to recreate it during resume: %w", sandbox.Summary.ID, err)
		}
		slog.Warn("recreating missing legacy docker runtime from persisted mounts; container writable layer is not recoverable", "sandbox_id", sandbox.Summary.ID, "image", firstNonEmpty(vmState.Image, sandbox.Summary.GuestImage))
	}

	if initEnabled {
		initMount, err := r.prepareSandboxInitMount(ctx, dockerClient, sandbox)
		if err != nil {
			return containerapi.InspectResponse{}, false, nil, err
		}
		mounts = append(mounts, initMount)
	}
	name := r.containerName(sandbox, vmState)
	var exposedPorts nat.PortSet
	var portBindings nat.PortMap
	cmdText := ""
	if jupyterEnabled(proxyState) {
		exposedPorts, portBindings = dockerJupyterPortConfig(proxyState.GuestPort)
		cmdText = jupyterLaunchCommand(r.config, proxyState, false)
	} else if !initEnabled {
		// The legacy path still needs a keepalive process. With init enabled,
		// PID 1 itself is the keepalive and commands are real children.
		cmdText = "tail -f /dev/null"
	}
	// The supervisor needs the daemon proxy credential and the engine-owned
	// endpoints. Resolve them once here; the workload environment deliberately
	// does not receive the proxy variables, because with no external interface
	// they cannot work and their credential would be exposed for no benefit.
	var supervisorLaunch *dockerSupervisorLaunch
	envSource := sandbox
	if supervisorMode {
		token, tokenErr := r.sandboxSupervisorToken(sandbox)
		if tokenErr != nil {
			return containerapi.InspectResponse{}, false, nil, tokenErr
		}
		proxyItems, proxyErr := sandboxProxyEnvItems(ctx, sandbox)
		if proxyErr != nil {
			return containerapi.InspectResponse{}, false, nil, proxyErr
		}
		proxyURL := sandboxSupervisorProxyURL(proxyItems)
		if proxyURL == "" {
			return containerapi.InspectResponse{}, false, nil, fmt.Errorf("sandbox supervisor for sandbox %s has no daemon proxy credential; the workload has no external network and cannot reach any destination", sandbox.Summary.ID)
		}
		direct, endpointErr := buildSandboxSupervisorEndpoints(proxyURL, r.config.AgentTelemetry.Endpoint, nil)
		if endpointErr != nil {
			return containerapi.InspectResponse{}, false, nil, endpointErr
		}
		supervisorLaunch = &dockerSupervisorLaunch{
			Token:           token,
			ProxyURL:        proxyURL,
			DirectEndpoints: direct,
		}
		clone := *sandbox
		clone.ProxyEnv = nil
		envSource = &clone
	}
	env, err := r.containerEnv(ctx, envSource, proxyState)
	if err != nil {
		return containerapi.InspectResponse{}, false, nil, err
	}
	labels := map[string]string{
		dockerSandboxLabelID:     sandbox.Summary.ID,
		dockerSandboxLabelDriver: RuntimeDriverDocker,
	}
	if supervisorMode {
		env = append(env, sandboxSupervisorInitEnv()...)
		labels[dockerSandboxSupervisorLabel] = "true"
	}
	entrypoint := []string{"sh", "-lc"}
	command := []string{cmdText}
	if initEnabled {
		entrypoint = []string{r.sandboxInitBinary()}
		command = []string{"--control-socket", sandboxInitGuestSocket}
		if cmdText != "" {
			command = append(command, "--main-shell", cmdText)
		}
		labels[dockerSandboxInitLabel] = "true"
	}
	containerConfig := &containerapi.Config{
		Image:        resolveSandboxGuestImage(vmState.Image, sandbox.Summary.GuestImage, defaultGuestImageForDriver(r.config, RuntimeDriverDocker)),
		WorkingDir:   r.config.GuestWorkspacePath,
		Env:          env,
		Entrypoint:   entrypoint,
		Cmd:          command,
		ExposedPorts: exposedPorts,
		Labels:       labels,
	}
	hostConfig := dockerSandboxHostConfig(mounts, portBindings, networkMode)
	hostConfig.DNSOptions = append(hostConfig.DNSOptions, dockerSandboxDNSOptions(r.config, initEnabled, supervisorMode)...)
	applyDockerResourceLimits(hostConfig, sandbox.ResourceLimits)
	if initEnabled {
		applyDockerSandboxInitHostConfig(hostConfig, r.config)
	}
	createResp, err := dockerClient.ContainerCreate(ctx, containerConfig, hostConfig, nil, nil, name)
	if err != nil {
		return containerapi.InspectResponse{}, false, nil, fmt.Errorf("create docker container for sandbox %s: %w", sandbox.Summary.ID, err)
	}
	containerInfo, err := r.inspectCreatedDockerContainer(ctx, dockerClient, sandbox, createResp, mounts)
	if err != nil {
		return containerapi.InspectResponse{}, false, nil, err
	}
	return containerInfo, true, supervisorLaunch, nil
}

// inspectCreatedDockerContainer reads back what the Docker daemon actually
// stored for a just-created container and checks it against the request: the
// workspace mounts and the declared resource limits. A failed check removes
// the container.
func (r *dockerRuntime) inspectCreatedDockerContainer(ctx context.Context, dockerClient *client.Client, sandbox *Sandbox, createResp containerapi.CreateResponse, mounts []mountapi.Mount) (containerapi.InspectResponse, error) {
	containerInfo, err := dockerClient.ContainerInspect(ctx, createResp.ID)
	if err != nil {
		return containerapi.InspectResponse{}, fmt.Errorf("inspect docker container %s: %w", createResp.ID, err)
	}
	if err := r.validateCreatedDockerWorkspaceMounts(ctx, dockerClient, sandbox, containerInfo, mounts); err != nil {
		return containerapi.InspectResponse{}, err
	}
	if err := validateCreatedDockerResourceLimits(ctx, dockerClient, sandbox, containerInfo, createResp.Warnings); err != nil {
		return containerapi.InspectResponse{}, err
	}
	return containerInfo, nil
}

// validateReusedDockerContainer checks an existing container that is about to
// be reused against what this start requires and that cannot change on a live
// container: the supervisor shape and the declared resource limits.
func validateReusedDockerContainer(containerInfo containerapi.InspectResponse, sandbox *Sandbox, supervisorMode bool) error {
	if supervisorMode {
		if !dockerSandboxUsesSupervisor(containerInfo) {
			return fmt.Errorf("docker sandbox container %s predates SANDBOX_SUPERVISOR=enforce and has an external network; remove the sandbox and create it again", containerInfo.ID)
		}
		if err := validateDockerSandboxSupervisorNetwork(containerInfo); err != nil {
			return err
		}
	}
	return requireReusedDockerResourceLimits(containerInfo, sandbox.ResourceLimits)
}

func (r *dockerRuntime) validateLegacyDockerRecreate(sandbox *Sandbox, vmState VMState) error {
	if sandbox == nil {
		return fmt.Errorf("sandbox is required")
	}
	appconfig.ApplyDefaultGuestPaths(r.config)
	id, err := uuid.Parse(strings.TrimSpace(sandbox.Summary.ID))
	if err != nil || id.String() != strings.ToLower(strings.TrimSpace(sandbox.Summary.ID)) {
		return fmt.Errorf("only canonical legacy UUID sandboxes may be reconstructed")
	}
	if resolveRuntimeDriver(firstNonEmpty(vmState.Driver, sandbox.Summary.Driver)) != RuntimeDriverDocker {
		return fmt.Errorf("legacy sandbox driver is not docker")
	}
	if strings.TrimSpace(firstNonEmpty(vmState.Image, sandbox.Summary.GuestImage)) == "" {
		return fmt.Errorf("legacy sandbox image is missing")
	}
	manifest, err := loadRuntimeMountManifest(sandbox, RuntimeDriverDocker)
	if err != nil {
		return err
	}
	required := map[string]bool{
		r.config.GuestWorkspacePath: false,
		r.config.GuestStateRoot:     false,
		r.config.GuestRuntimeRoot:   false,
		r.config.GuestLogRoot:       false,
	}
	for _, mount := range manifest.Mounts {
		if _, ok := required[mount.GuestPath]; ok {
			required[mount.GuestPath] = true
		}
	}
	for guestPath, present := range required {
		if !present {
			return fmt.Errorf("legacy runtime mount %s is missing", guestPath)
		}
	}
	return nil
}

func (r *dockerRuntime) containerStoppedAfterStopError(containerID string) (bool, error) {
	inspectCtx, cancel := context.WithTimeout(context.Background(), dockerStopFallbackActionTimeout)
	defer cancel()
	dockerClient, err := r.newClient()
	if err != nil {
		return false, err
	}
	defer func() { _ = dockerClient.Close() }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		containerInfo, err := dockerClient.ContainerInspect(inspectCtx, containerID)
		if isDockerNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if containerInfo.State == nil || !containerInfo.State.Running {
			return true, nil
		}
		select {
		case <-inspectCtx.Done():
			return false, nil
		case <-ticker.C:
		}
	}
}

func dockerFallbackContextIfDone(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), dockerStopFallbackActionTimeout)
}

// dockerSandboxDNSOptions keeps the policy DNS resolver authoritative for
// short names. A sandbox that joins no network (the supervisor/no-NIC path) or
// the default bridge inherits the host resolver's search list; without
// ndots:0, a single-label engine or policy name is search-expanded first, and
// the policy resolver's synthetic answer for that expanded name never maps
// back to the declared name. User-defined Docker networks already set ndots:0.
// initEnabled is the sandbox's effective init state, not the daemon default:
// a recreated legacy sandbox that does not start init has no policy resolver,
// so its resolution order must stay untouched.
func dockerSandboxDNSOptions(config *appconfig.Config, initEnabled, supervisorMode bool) []string {
	if supervisorMode || (initEnabled && config != nil && strings.TrimSpace(config.SandboxInitEgress) == string(sandboxinit.EgressModeEnforce)) {
		return []string{"ndots:0"}
	}
	return nil
}

func dockerSandboxHostConfig(mounts []mountapi.Mount, portBindings nat.PortMap, networkMode containerapi.NetworkMode) *containerapi.HostConfig {
	useInit := true
	return &containerapi.HostConfig{
		Mounts:       mounts,
		PortBindings: portBindings,
		AutoRemove:   false,
		NetworkMode:  networkMode,
		Init:         &useInit,
		// A sandbox is untrusted code. NET_RAW is what lets it open raw
		// sockets, ARP-spoof a shared bridge and capture traffic between the
		// control plane and the engine; the agent runtime never needs it, so
		// it is dropped from Docker's default capability set.
		CapDrop: []string{"NET_RAW"},
	}
}

func applyDockerSandboxInitHostConfig(hostConfig *containerapi.HostConfig, config *appconfig.Config) {
	if hostConfig == nil {
		return
	}
	useInit := false
	hostConfig.Init = &useInit
	if sandboxInitEgressRequiresPtrace(config) {
		// init duplicates the workload's socket with pidfd_getfd; Docker's
		// default seccomp profile allows that syscall only with
		// CAP_SYS_PTRACE. The trampoline drops it from the workload's
		// bounding set before exec.
		hostConfig.CapAdd = append(hostConfig.CapAdd, "SYS_PTRACE")
		// The policy DNS stub answers every A query with a synthetic
		// 198.18.0.0/15 address rather than NXDOMAIN, so glibc never falls
		// back past a host-inherited search domain (such as "search local"
		// from systemd-resolved). Clearing the search list ensures
		// single-label engine service names (like "agent-compose") are
		// queried verbatim instead of as "agent-compose.local".
		hostConfig.DNSSearch = []string{"."}
	}
}

func dockerJupyterPortConfig(guestPort int) (nat.PortSet, nat.PortMap) {
	port := nat.Port(strconv.Itoa(guestPort) + "/tcp")
	return nat.PortSet{port: struct{}{}}, nat.PortMap{
		port: []nat.PortBinding{{HostIP: "127.0.0.1", HostPort: ""}},
	}
}

func SandboxStopContextTimeout(driver string, stopTimeout time.Duration) time.Duration {
	if driver != RuntimeDriverDocker || stopTimeout <= 0 {
		return stopTimeout
	}
	return stopTimeout + dockerStopAPIMargin
}

func (r *dockerRuntime) findContainer(ctx context.Context, dockerClient *client.Client, sandbox *Sandbox, vmState VMState) (containerapi.InspectResponse, bool, error) {
	for _, lookup := range []string{strings.TrimSpace(vmState.BoxID), r.containerName(sandbox, vmState)} {
		if lookup == "" {
			continue
		}
		containerInfo, err := dockerClient.ContainerInspect(ctx, lookup)
		if err == nil {
			return containerInfo, true, nil
		}
		if !isDockerNotFound(err) {
			return containerapi.InspectResponse{}, false, fmt.Errorf("inspect docker container %s: %w", lookup, err)
		}
	}

	args := filters.NewArgs()
	args.Add("label", dockerSandboxLabelID+"="+sandbox.Summary.ID)
	args.Add("label", dockerSandboxLabelDriver+"="+RuntimeDriverDocker)
	containers, err := dockerClient.ContainerList(ctx, containerapi.ListOptions{All: true, Filters: args})
	if err != nil {
		return containerapi.InspectResponse{}, false, fmt.Errorf("list docker containers for sandbox %s: %w", sandbox.Summary.ID, err)
	}
	if len(containers) == 0 {
		return containerapi.InspectResponse{}, false, nil
	}
	containerInfo, err := dockerClient.ContainerInspect(ctx, containers[0].ID)
	if err != nil {
		if isDockerNotFound(err) {
			return containerapi.InspectResponse{}, false, nil
		}
		return containerapi.InspectResponse{}, false, fmt.Errorf("inspect docker container %s: %w", containers[0].ID, err)
	}
	return containerInfo, true, nil
}

// dockerProxyStateRequest bundles the sandbox/container context needed to resolve or
// wait for a docker sandbox's Jupyter proxy state.
type dockerProxyStateRequest struct {
	Sandbox             *Sandbox
	VMState             VMState
	ProxyState          ProxyState
	ContainerInfo       containerapi.InspectResponse
	ContainerizedDaemon bool
	WaitTimeout         time.Duration
	PollInterval        time.Duration
}

func (r *dockerRuntime) dockerSandboxProxyState(request dockerProxyStateRequest) (ProxyState, error) {
	sandbox, vmState, proxyState, containerInfo, containerizedDaemon :=
		request.Sandbox, request.VMState, request.ProxyState, request.ContainerInfo, request.ContainerizedDaemon
	if !proxyState.Enabled {
		proxyState.GuestHost = ""
		proxyState.GuestPort = 0
		return proxyState, nil
	}
	hostPort, err := dockerJupyterHostPort(containerInfo, proxyState.GuestPort)
	if err != nil {
		return ProxyState{}, err
	}
	proxyState.HostPort = hostPort
	if !containerizedDaemon {
		proxyState.GuestHost = "127.0.0.1"
		return proxyState, nil
	}
	proxyState.GuestHost = strings.TrimPrefix(strings.TrimSpace(containerInfo.Name), "/")
	if proxyState.GuestHost == "" {
		proxyState.GuestHost = r.containerName(sandbox, vmState)
	}
	return proxyState, nil
}

func (r *dockerRuntime) waitForDockerJupyterProxyState(
	ctx context.Context,
	inspect dockerContainerInspector,
	request dockerProxyStateRequest,
) (containerapi.InspectResponse, ProxyState, error) {
	sandbox, vmState, proxyState, containerInfo, containerizedDaemon, waitTimeout, pollInterval :=
		request.Sandbox, request.VMState, request.ProxyState, request.ContainerInfo, request.ContainerizedDaemon, request.WaitTimeout, request.PollInterval
	currentState, err := r.dockerSandboxProxyState(request)
	if err == nil || !proxyState.Enabled || waitTimeout <= 0 || pollInterval <= 0 {
		return containerInfo, currentState, err
	}
	if !errors.Is(err, errDockerJupyterPortBindingPending) {
		return containerInfo, ProxyState{}, err
	}

	waitCtx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	lastErr := err
	for {
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return containerInfo, ProxyState{}, ctx.Err()
			}
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
				return containerInfo, ProxyState{}, lastErr
			}
			return containerInfo, ProxyState{}, waitCtx.Err()
		case <-ticker.C:
			refreshed, inspectErr := inspect(waitCtx, containerInfo.ID)
			if inspectErr != nil {
				return containerInfo, ProxyState{}, fmt.Errorf("inspect started docker container %s: %w", containerInfo.ID, inspectErr)
			}
			currentState, err = r.dockerSandboxProxyState(dockerProxyStateRequest{
				Sandbox: sandbox, VMState: vmState, ProxyState: proxyState,
				ContainerInfo: refreshed, ContainerizedDaemon: containerizedDaemon,
			})
			if err == nil {
				return refreshed, currentState, nil
			}
			if !errors.Is(err, errDockerJupyterPortBindingPending) {
				return refreshed, ProxyState{}, err
			}
			containerInfo = refreshed
			lastErr = err
		}
	}
}

func dockerJupyterHostPort(containerInfo containerapi.InspectResponse, guestPort int) (int, error) {
	if guestPort <= 0 {
		return 0, fmt.Errorf("docker jupyter guest port must be positive, got %d", guestPort)
	}
	if containerInfo.NetworkSettings == nil {
		return 0, dockerJupyterPortBindingPendingErrorf("docker container %s has no network settings", containerInfo.ID)
	}
	port := nat.Port(strconv.Itoa(guestPort) + "/tcp")
	bindings, ok := containerInfo.NetworkSettings.Ports[port]
	if !ok || len(bindings) == 0 {
		return 0, dockerJupyterPortBindingPendingErrorf("docker container %s has no binding for jupyter port %s", containerInfo.ID, port)
	}
	for _, binding := range bindings {
		hostIP := net.ParseIP(strings.TrimSpace(binding.HostIP))
		if hostIP == nil || !hostIP.IsLoopback() {
			continue
		}
		hostPort, err := strconv.Atoi(strings.TrimSpace(binding.HostPort))
		if err != nil || hostPort <= 0 || hostPort > 65535 {
			continue
		}
		return hostPort, nil
	}
	return 0, fmt.Errorf("docker container %s has no valid loopback binding for jupyter port %s", containerInfo.ID, port)
}

func (r *dockerRuntime) containerName(sandbox *Sandbox, vmState VMState) string {
	return firstNonEmpty(strings.TrimSpace(vmState.BoxName), strings.TrimSpace(sandbox.Summary.RuntimeRef), "agent-compose-"+sanitizeDockerContainerName(sandbox.Summary.ID))
}

func (r *dockerRuntime) containerEnv(ctx context.Context, sandbox *Sandbox, proxyState ProxyState) ([]string, error) {
	appconfig.ApplyDefaultGuestPaths(r.config)
	env, err := sandboxEnvMapWithProxy(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	if env == nil {
		env = map[string]string{}
	}
	env["GOPATH"] = "/usr/local/go"
	env["PATH"] = "/root/.local/bin:/usr/local/go/bin:/root/.cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	env["SANDBOX_ID"] = sandbox.Summary.ID
	env["WORKSPACE"] = r.config.GuestWorkspacePath
	env["STATE_ROOT"] = r.config.GuestStateRoot
	env["RUNTIME_ROOT"] = r.config.GuestRuntimeRoot
	env["LOG_ROOT"] = r.config.GuestLogRoot
	env["JUPYTER_TOKEN"] = proxyState.Token
	for key, value := range sandboxInitIsolationEnv(r.config) {
		env[key] = value
	}
	return dockerEnvList(env), nil
}

func (r *dockerRuntime) waitForExecExit(ctx context.Context, dockerClient *client.Client, execID string) (containerapi.ExecInspect, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		execInfo, err := dockerClient.ContainerExecInspect(ctx, execID)
		if err != nil {
			return containerapi.ExecInspect{}, fmt.Errorf("inspect docker exec %s: %w", execID, err)
		}
		if !execInfo.Running {
			return execInfo, nil
		}
		select {
		case <-ctx.Done():
			return containerapi.ExecInspect{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *dockerRuntime) readContainerLogs(ctx context.Context, dockerClient *client.Client, containerID string) (string, error) {
	logs, err := dockerClient.ContainerLogs(ctx, containerID, containerapi.LogsOptions{ShowStdout: true, ShowStderr: true, Tail: "200"})
	if err != nil {
		return "", err
	}
	defer func() { _ = logs.Close() }()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, logs); err != nil {
		return "", err
	}
	return strings.TrimSpace(stdout.String() + stderr.String()), nil
}

func dockerStatsFromResponse(sandbox *Sandbox, vmState VMState, containerInfo containerapi.InspectResponse, response containerapi.StatsResponse) SandboxStats {
	sandboxID := ""
	driverName := RuntimeDriverDocker
	if sandbox != nil {
		sandboxID = sandbox.Summary.ID
		driverName = firstNonEmpty(sandbox.Summary.Driver, driverName)
	}
	sampledAt := response.Read
	if sampledAt.IsZero() {
		sampledAt = time.Now().UTC()
	}
	stats := SandboxStats{
		SandboxID:        sandboxID,
		Driver:           firstNonEmpty(driverName, vmState.Driver, RuntimeDriverDocker),
		SampledAt:        sampledAt.UTC(),
		CPUPercent:       metricOK(dockerCPUPercent(response), MetricUnitPercent),
		MemoryUsageBytes: metricOK(float64(response.MemoryStats.Usage), MetricUnitBytes),
		MemoryLimitBytes: metricOK(float64(response.MemoryStats.Limit), MetricUnitBytes),
		MemoryPercent:    metricUnknown(MetricUnitPercent, "memory limit is unknown"),
		NetworkRxBytes:   metricOK(float64(dockerNetworkRxBytes(response)), MetricUnitBytes),
		NetworkTxBytes:   metricOK(float64(dockerNetworkTxBytes(response)), MetricUnitBytes),
		BlockReadBytes:   metricOK(float64(dockerBlockReadBytes(response)), MetricUnitBytes),
		BlockWriteBytes:  metricOK(float64(dockerBlockWriteBytes(response)), MetricUnitBytes),
		UptimeSeconds:    metricUnknown(MetricUnitSeconds, "container start time is unknown"),
	}
	if response.MemoryStats.Limit > 0 {
		stats.MemoryPercent = metricOK(float64(response.MemoryStats.Usage)/float64(response.MemoryStats.Limit)*100, MetricUnitPercent)
	}
	if startedAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(containerInfo.State.StartedAt)); err == nil && !startedAt.IsZero() {
		uptime := sampledAt.Sub(startedAt)
		if uptime < 0 {
			uptime = 0
		}
		stats.UptimeSeconds = metricOK(uptime.Seconds(), MetricUnitSeconds)
	}
	return stats
}

func dockerCPUPercent(response containerapi.StatsResponse) float64 {
	cpuDelta := float64(response.CPUStats.CPUUsage.TotalUsage - response.PreCPUStats.CPUUsage.TotalUsage)
	systemDelta := float64(response.CPUStats.SystemUsage - response.PreCPUStats.SystemUsage)
	onlineCPUs := float64(response.CPUStats.OnlineCPUs)
	if onlineCPUs == 0 {
		onlineCPUs = float64(len(response.CPUStats.CPUUsage.PercpuUsage))
	}
	if cpuDelta <= 0 || systemDelta <= 0 || onlineCPUs <= 0 {
		return 0
	}
	return cpuDelta / systemDelta * onlineCPUs * 100
}

func dockerNetworkRxBytes(response containerapi.StatsResponse) uint64 {
	var total uint64
	for _, network := range response.Networks {
		total += network.RxBytes
	}
	return total
}

func dockerNetworkTxBytes(response containerapi.StatsResponse) uint64 {
	var total uint64
	for _, network := range response.Networks {
		total += network.TxBytes
	}
	return total
}

func dockerBlockReadBytes(response containerapi.StatsResponse) uint64 {
	var total uint64
	for _, entry := range response.BlkioStats.IoServiceBytesRecursive {
		if strings.EqualFold(entry.Op, "read") {
			total += entry.Value
		}
	}
	return total
}

func dockerBlockWriteBytes(response containerapi.StatsResponse) uint64 {
	var total uint64
	for _, entry := range response.BlkioStats.IoServiceBytesRecursive {
		if strings.EqualFold(entry.Op, "write") {
			total += entry.Value
		}
	}
	return total
}

func dockerEnvList(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	items := make([]string, 0, len(keys))
	for _, key := range keys {
		items = append(items, key+"="+env[key])
	}
	return items
}

func isDockerNotFound(err error) bool {
	if err == nil {
		return false
	}
	if cerrdefs.IsNotFound(err) {
		return true
	}
	lowered := strings.ToLower(err.Error())
	return strings.Contains(lowered, "no such container") || strings.Contains(lowered, "404")
}

func isDockerStreamClosed(err error) bool {
	if err == nil {
		return false
	}
	// The attach stream is a hijacked net.Conn, so closing it surfaces as a
	// *net.OpError wrapping net.ErrClosed rather than as a distinct error value.
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	// The identity checks above only reach net.ErrClosed while the docker client
	// hands the hijacked connection's error back with its chain intact. A client
	// that reformats it into a plain error would turn an ordinary stream close
	// into a reported exec failure, so the message stays as a backstop.
	return strings.Contains(strings.ToLower(err.Error()), "use of closed network connection")
}

func sanitizeDockerContainerName(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return "sandbox"
	}
	var b strings.Builder
	lastDash := false
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	result := strings.Trim(b.String(), "-")
	if result == "" {
		return "sandbox"
	}
	return result
}
