//go:build linux && cgo && microsandboxcgo

package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/sandboxinit"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sync/singleflight"
)

type microsandboxRuntime struct {
	config *appconfig.Config

	initMu sync.Mutex
	ready  bool

	lifecycleMu      sync.Mutex
	lifecycleHandles map[string]*microsandbox.Sandbox
	createLocks      sandboxKeyedLocks
	baseBuilds       singleflight.Group

	// warnRebindDisabled keeps a deployment that turned DNS rebind protection
	// off from logging the same warning for every sandbox it starts.
	warnRebindDisabled sync.Once
}

type microsandboxExecCollector struct {
	stream           ExecStreamWriter
	securityObserver *securityFactsObserver
	stdoutDecoder    utf8StreamDecoder
	stderrDecoder    utf8StreamDecoder
	stdout           bytes.Buffer
	stderr           bytes.Buffer
	output           bytes.Buffer
}

const microsandboxExecExitIdleGracePeriod = 2 * time.Second

// microsandboxExecSilenceProbeInterval is how long a stream may produce nothing
// at all before the guest is asked whether the process is still there.
//
// The guest agent reports a process exit only after both of its output pipes
// reach EOF, and a pipe reaches EOF only once every process that inherited it
// has exited. A command that leaves a background helper running therefore ends
// without the stream ever saying so, and waiting on the next event is a wait
// that never returns. Silence alone proves nothing -- a build can be quiet for
// a long time -- so it only triggers the question, and the answer decides.
const microsandboxExecSilenceProbeInterval = 2 * time.Minute

// microsandboxExecLivenessProbeTimeout bounds the liveness question itself, so
// a guest agent that has stopped answering cannot turn the probe into a second
// place to hang.
const microsandboxExecLivenessProbeTimeout = 30 * time.Second

const (
	microsandboxManagedLabel   = "agent-compose.managed"
	microsandboxSandboxIDLabel = "agent-compose.sandbox_id"
)

type microsandboxExecEventReceiver func(context.Context) (*microsandbox.ExecEvent, error)
type microsandboxExecHandleCloser func() error
type microsandboxExecTerminator func(context.Context) error

type microsandboxExecTerminationHandle interface {
	Kill(context.Context) error
	Wait(context.Context) (int, error)
}

type microsandboxExecReceiveResult struct {
	event *microsandbox.ExecEvent
	err   error
}

// terminateMicrosandboxExec ends a guest exec. terminateTree, when set, runs
// first: Microsandbox kills the exec's process group, which misses descendants
// that started their own group, so the marked tree is terminated before the
// driver kill reaps the exec itself.
func terminateMicrosandboxExec(ctx context.Context, handle microsandboxExecTerminationHandle, terminateTree func(context.Context) error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), execTerminationTimeout)
	defer cancel()
	var treeErr error
	if terminateTree != nil {
		treeErr = terminateTree(cleanupCtx)
	}
	killErr := handle.Kill(cleanupCtx)
	_, waitErr := handle.Wait(cleanupCtx)
	if waitErr != nil {
		return errors.Join(treeErr, killErr, waitErr)
	}
	return treeErr
}

// microsandboxMarkedExecTerminator returns a termination step that ends every
// guest process tagged with marker through a separate control exec.
func microsandboxMarkedExecTerminator(sandbox *microsandbox.Sandbox, marker string) func(context.Context) error {
	return func(ctx context.Context) error {
		command := markedExecTerminationCommand(guestExecMarkerEnv, marker)
		output, err := sandbox.Exec(ctx, command[0], command[1:], microsandbox.WithExecCwd("/"))
		if err != nil {
			return fmt.Errorf("run microsandbox exec termination control: %w", err)
		}
		if output == nil {
			return fmt.Errorf("run microsandbox exec termination control: empty result")
		}
		if code := output.ExitCode(); code != 0 {
			return fmt.Errorf("microsandbox exec termination control exited with code %d", code)
		}
		return nil
	}
}

// microsandboxExecLivenessProbe reports whether the guest process is still
// present. A nil probe, or a probe that cannot answer, leaves the stream
// waiting: only a definite "the process is gone" is allowed to end it.
type microsandboxExecLivenessProbe func(ctx context.Context, pid uint32) (bool, error)

func consumeMicrosandboxExecStream(
	ctx context.Context,
	recv microsandboxExecEventReceiver,
	closeHandle microsandboxExecHandleCloser,
	terminate microsandboxExecTerminator,
	collector *microsandboxExecCollector,
	idleGrace time.Duration,
	probeAlive microsandboxExecLivenessProbe,
	silenceInterval time.Duration,
) (ExecResult, error) {
	exitCode := 0
	sawExit := false
	var pid uint32
	receiveCtx, cancelReceive := context.WithCancel(ctx)
	received := receiveMicrosandboxExecEvents(receiveCtx, recv)
	stopReceiving := func() {
		cancelReceive()
		for range received {
		}
	}
	defer stopReceiving()

	var waitTimer *time.Timer
	var wait <-chan time.Time
	stopWaitTimer := func() {
		if waitTimer == nil {
			return
		}
		if !waitTimer.Stop() {
			select {
			case <-waitTimer.C:
			default:
			}
		}
		wait = nil
	}
	defer stopWaitTimer()
	resetWaitTimer := func(duration time.Duration) {
		stopWaitTimer()
		if waitTimer == nil {
			waitTimer = time.NewTimer(duration)
		} else {
			waitTimer.Reset(duration)
		}
		wait = waitTimer.C
	}

	closeAfterDrainTimeout := func() {
		slog.Warn(
			"microsandbox exec stream timed out waiting for done after process exit; closing handle",
			"exit_code", exitCode,
			"drain_window", idleGrace,
		)
		if err := closeHandle(); err != nil {
			slog.Warn("failed to close microsandbox exec handle after drain timeout", "error", err)
		}
	}

	for {
		select {
		case <-ctx.Done():
			stopReceiving()
			var terminationErr error
			if terminate != nil {
				terminationErr = terminate(context.WithoutCancel(ctx))
			}
			collector.finish()
			return ExecResult{}, execTerminationResultError(RuntimeDriverMicrosandbox, strconv.FormatUint(uint64(pid), 10), ctx.Err(), terminationErr)
		case <-wait:
			if sawExit {
				stopReceiving()
				closeAfterDrainTimeout()
				return microsandboxExecResult(collector, exitCode, exitCode == 0), nil
			}
			gone, probeErr := microsandboxExecProcessGone(ctx, probeAlive, pid)
			if probeErr != nil {
				slog.Warn("failed to probe microsandbox exec process liveness; continuing to wait", "pid", pid, "error", probeErr)
				resetWaitTimer(silenceInterval)
				continue
			}
			if !gone {
				resetWaitTimer(silenceInterval)
				continue
			}
			slog.Warn(
				"microsandbox exec process is gone but the stream never reported its exit; closing handle",
				"pid", pid,
				"silence_window", silenceInterval,
			)
			stopReceiving()
			if closeErr := closeHandle(); closeErr != nil {
				slog.Warn("failed to close microsandbox exec handle after a lost exit", "error", closeErr)
			}
			collector.finish()
			return microsandboxExecResult(collector, -1, false), fmt.Errorf("microsandbox exec process %d exited without reporting its status; a process it started is still holding the output pipes open", pid)
		case result, ok := <-received:
			if !ok {
				collector.finish()
				if !sawExit {
					return microsandboxExecResult(collector, -1, false), fmt.Errorf("microsandbox exec stream ended without reporting a process exit status")
				}
				return microsandboxExecResult(collector, exitCode, exitCode == 0), nil
			}
			if result.err != nil {
				collector.finish()
				return ExecResult{}, result.err
			}
			event := result.event
			if event == nil || event.Kind == microsandbox.ExecEventDone {
				collector.finish()
				if !sawExit {
					return microsandboxExecResult(collector, -1, false), fmt.Errorf("microsandbox exec stream ended without reporting a process exit status")
				}
				return microsandboxExecResult(collector, exitCode, exitCode == 0), nil
			}

			switch event.Kind {
			case microsandbox.ExecEventStarted:
				pid = event.PID
				if probeAlive != nil && silenceInterval > 0 && pid != 0 {
					resetWaitTimer(silenceInterval)
				}
			case microsandbox.ExecEventStdout:
				collector.writeBytes(event.Data, StdioStdout)
				if sawExit {
					resetWaitTimer(idleGrace)
				} else if probeAlive != nil && silenceInterval > 0 && pid != 0 {
					resetWaitTimer(silenceInterval)
				}
			case microsandbox.ExecEventStderr:
				collector.writeBytes(event.Data, StdioStderr)
				if sawExit {
					resetWaitTimer(idleGrace)
				} else if probeAlive != nil && silenceInterval > 0 && pid != 0 {
					resetWaitTimer(silenceInterval)
				}
			case microsandbox.ExecEventExited:
				exitCode = event.ExitCode
				sawExit = true
				resetWaitTimer(idleGrace)
			case microsandbox.ExecEventFailed:
				collector.finish()
				return ExecResult{}, formatMicrosandboxExecFailure(event.Failure)
			case microsandbox.ExecEventStdinError:
				collector.writeChunk(ExecChunk{Text: formatMicrosandboxExecFailure(event.Failure).Error() + "\n", Stream: StdioStderr})
			}
		}
	}
}

func receiveMicrosandboxExecEvents(ctx context.Context, recv microsandboxExecEventReceiver) <-chan microsandboxExecReceiveResult {
	received := make(chan microsandboxExecReceiveResult, 1)
	go func() {
		defer close(received)
		for {
			// ExecHandle is not safe for concurrent use. More importantly, the
			// SDK documents that canceling Recv only releases the Go caller while
			// the Rust receive continues in the background. Keep exactly one Recv
			// loop for the lifetime of the stream; silence timers must never use
			// Recv cancellation as their clock.
			event, err := recv(ctx)
			select {
			case received <- microsandboxExecReceiveResult{event: event, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil || event == nil || event.Kind == microsandbox.ExecEventDone {
				return
			}
		}
	}()
	return received
}

func microsandboxExecResult(collector *microsandboxExecCollector, exitCode int, success bool) ExecResult {
	return ExecResult{
		ExitCode:      exitCode,
		Success:       success,
		Stdout:        collector.stdout.String(),
		Stderr:        collector.stderr.String(),
		Output:        collector.output.String(),
		SecurityFacts: collector.securityObserver.SecurityFacts(),
	}
}

// microsandboxExecLivenessProbeFor asks the guest about a pid over a separate
// exec session, which is unaffected by the pipes the original session is still
// waiting on.
func microsandboxExecLivenessProbeFor(sandbox *microsandbox.Sandbox) microsandboxExecLivenessProbe {
	if sandbox == nil {
		return nil
	}
	return func(ctx context.Context, pid uint32) (bool, error) {
		output, err := sandbox.Exec(ctx, "sh", []string{"-c", microsandboxExecLivenessProbeCommand(pid)})
		if err != nil {
			return false, err
		}
		return output.ExitCode() == 0, nil
	}
}

func microsandboxExecLivenessProbeCommand(pid uint32) string {
	return fmt.Sprintf(
		"kill -0 %[1]d 2>/dev/null || exit 1; "+
			"stat=$(cat /proc/%[1]d/stat 2>/dev/null) || exit 0; "+
			"rest=${stat##*) }; state=${rest%%%% *}; [ \"$state\" != Z ]",
		pid,
	)
}

// microsandboxExecProcessGone answers only when it is sure. A probe that fails
// leaves the caller waiting, because "the guest could not be asked" and "the
// process is gone" must not lead to the same decision.
func microsandboxExecProcessGone(ctx context.Context, probeAlive microsandboxExecLivenessProbe, pid uint32) (bool, error) {
	if probeAlive == nil || pid == 0 {
		return false, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, microsandboxExecLivenessProbeTimeout)
	defer cancel()
	alive, err := probeAlive(probeCtx, pid)
	if err != nil {
		return false, err
	}
	return !alive, nil
}

func newMicrosandboxRuntime(config *appconfig.Config) (SandboxRuntime, error) {
	return &microsandboxRuntime{config: config, lifecycleHandles: map[string]*microsandbox.Sandbox{}}, nil
}

func (c *microsandboxExecCollector) writeChunk(chunk ExecChunk) {
	if chunk.Text == "" {
		return
	}
	c.appendChunk(chunk)
	c.securityObserver.Observe(chunk)
}

func (c *microsandboxExecCollector) finish() {
	c.writeChunk(ExecChunk{Text: c.stdoutDecoder.Finish(), Stream: StdioStdout})
	c.writeChunk(ExecChunk{Text: c.stderrDecoder.Finish(), Stream: StdioStderr})
	c.securityObserver.Finish()
}

func (c *microsandboxExecCollector) writeBytes(data []byte, stream StdioStream) {
	decoder := &c.stdoutDecoder
	if NormalizeStdioStream(stream) == StdioStderr {
		decoder = &c.stderrDecoder
	}
	c.writeChunk(ExecChunk{Text: decoder.Write(data), Stream: stream})
}

func (c *microsandboxExecCollector) appendChunk(chunk ExecChunk) {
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

const (
	microsandboxInitGuestDir    = "/.agent-compose/run"
	microsandboxInitGuestSocket = microsandboxInitGuestDir + "/init.sock"
)

func (r *microsandboxRuntime) sandboxInitClient(session *Sandbox, vmState VMState) *sandboxinit.Client {
	return sandboxinit.NewClientWithDialer(microsandboxInitGuestSocket, func(ctx context.Context) (net.Conn, error) {
		name := r.sandboxName(session, vmState)
		sandbox, err := r.connectSandbox(ctx, session, vmState, false)
		if err != nil {
			return nil, fmt.Errorf("connect microsandbox init sandbox: %w", err)
		}
		conn, err := newMicrosandboxInitConn(ctx, sandbox, sandboxInitBinaryPath(r.config), microsandboxInitGuestSocket)
		if err != nil {
			r.releaseSandboxHandle(name, sandbox)
			return nil, err
		}
		conn.onClose = func() { r.releaseSandboxHandle(name, sandbox) }
		return conn, nil
	})
}

func (r *microsandboxRuntime) sandboxInitConfigured(session *Sandbox, vmState VMState) bool {
	if session == nil {
		return false
	}
	// A recorded state is authoritative. The old host directory identifies an
	// init VM created before that state existed. Without either, an existing VM
	// is legacy even when the flag is now on; treating it as init would wait
	// for a guest socket that was never created.
	if state := strings.TrimSpace(vmState.SandboxInitState); state != "" {
		return state == SandboxInitStateEnabled
	}
	if _, err := os.Stat(sandboxInitHostDir(r.config, session.Summary.ID)); err == nil {
		return true
	}
	return vmState.StartedAt.IsZero() && SandboxInitEnabledFor(r.config, vmState)
}

func (r *microsandboxRuntime) waitForSandboxInit(ctx context.Context, session *Sandbox, vmState VMState) error {
	timeout := 2 * time.Minute
	if r.config != nil && r.config.SandboxStartTimeout > 0 {
		timeout = r.config.SandboxStartTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := r.sandboxInitClient(session, vmState)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		if info, err := client.VerifySandbox(waitCtx, session.Summary.ID); err == nil {
			if err := requireSandboxInitEgressCapabilities(info, r.config, session.NetworkPolicy); err != nil {
				return err
			}
			if err := requireSandboxInitLandlockCapability(info, r.config); err != nil {
				return err
			}
			return nil
		} else if errors.Is(err, sandboxinit.ErrSandboxMismatch) {
			return err
		} else {
			lastErr = err
		}
		select {
		case <-waitCtx.Done():
			if lastErr == nil {
				lastErr = waitCtx.Err()
			}
			return fmt.Errorf("microsandbox init did not become ready within %s: %w", timeout, lastErr)
		case <-ticker.C:
		}
	}
}

func (r *microsandboxRuntime) EnsureSandbox(ctx context.Context, session *Sandbox, vmState VMState, proxyState ProxyState) (SandboxVMInfo, error) {
	if err := RequireSandboxNetworkEnforcementOnPath(RuntimeDriverMicrosandbox, session.Summary.ID, session.NetworkPolicy,
		SandboxUDPDriverPolicy, r.config.EgressUnenforceablePolicy); err != nil {
		return SandboxVMInfo{}, err
	}
	if _, err := sandboxWorkspaceMount(session, RuntimeDriverMicrosandbox); err != nil {
		return SandboxVMInfo{}, err
	}
	name := r.sandboxName(session, vmState)
	if err := r.ensureReady(ctx); err != nil {
		return SandboxVMInfo{}, err
	}

	sandbox, created, restarted, err := r.getOrCreateSandbox(ctx, session, vmState, proxyState)
	if err != nil {
		return SandboxVMInfo{}, err
	}
	defer r.releaseSandboxHandle(name, sandbox)

	usesInit := r.sandboxInitConfigured(session, vmState)
	if created {
		// This call just created the VM (including a stale-runtime rebuild), so
		// the creation decision is the authority. An empty state on an older
		// stored sandbox must not make us drive the fresh init VM as legacy.
		usesInit = SandboxInitEnabledFor(r.config, vmState)
	}
	if usesInit {
		if err := r.waitForSandboxInit(ctx, session, vmState); err != nil {
			return SandboxVMInfo{}, err
		}
		bootstrap := directoryOnlyGuestSandboxBootstrapExecSpecForSandbox(r.config, session)
		result, err := runSandboxInitExec(ctx, sandboxInitExecTarget{
			client:     r.sandboxInitClient(session, vmState),
			sandboxID:  session.Summary.ID,
			defaultCwd: "/",
		}, bootstrap, nil)
		if err != nil {
			return SandboxVMInfo{}, err
		}
		if err := requireSandboxInitExecSuccess(result, "microsandbox init bootstrap"); err != nil {
			return SandboxVMInfo{}, err
		}
	} else if err := r.ensureDirectoryOnlyGuestSandboxBootstrap(ctx, sandbox, session, name); err != nil {
		return SandboxVMInfo{}, err
	}

	// With init, Jupyter is the init main process launched via --main-shell.
	// Probing it with the short legacy launch window and then starting another
	// Jupyter would race two processes for the same port.
	needLaunch := (created || restarted) && !usesInit
	if jupyterEnabled(proxyState) && !usesInit && !needLaunch {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		probeErr := waitForJupyterProxy(probeCtx, proxyState)
		cancel()
		needLaunch = probeErr != nil
	}
	if jupyterEnabled(proxyState) && needLaunch {
		if err := r.launchJupyter(ctx, sandbox, proxyState); err != nil {
			return SandboxVMInfo{}, err
		}
	}
	if jupyterEnabled(proxyState) {
		readyCtx, cancel := context.WithTimeout(ctx, r.config.JupyterReadyTimeout)
		readyErr := waitForJupyterProxy(readyCtx, proxyState)
		cancel()
		if readyErr != nil {
			if logText := readSandboxJupyterLog(session); jupyterLogIndicatesReady(logText) {
				slog.Warn("microsandbox jupyter probe timed out after guest reported ready", "sandbox_id", session.Summary.ID, "error", readyErr)
			} else if logText != "" {
				return SandboxVMInfo{}, fmt.Errorf("%w\nGuest log:\n%s", readyErr, logText)
			} else {
				return SandboxVMInfo{}, readyErr
			}
		}
	}
	initState := SandboxInitStateDisabled
	if usesInit {
		initState = SandboxInitStateEnabled
	}
	return SandboxVMInfo{
		BoxID:            name,
		JupyterURL:       jupyterDirectURL(proxyState),
		SandboxInitState: initState,
	}, nil
}

func (r *microsandboxRuntime) StopSandbox(ctx context.Context, session *Sandbox, vmState VMState) (bool, error) {
	name := r.sandboxName(session, vmState)
	if err := r.ensureReady(ctx); err != nil {
		return false, err
	}
	handle, err := microsandbox.GetSandbox(ctx, name)
	if err != nil {
		if microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			return true, nil
		}
		return false, err
	}
	defer closeMicrosandboxHandle(handle)
	status, err := handle.Status(ctx)
	if err != nil {
		return false, err
	}
	if status != microsandbox.SandboxStatusRunning && status != microsandbox.SandboxStatusDraining {
		r.discardLifecycleHandle(name)
		return false, nil
	}

	if sandbox := r.takeLifecycleHandle(name); sandbox != nil {
		defer func() {
			if sandbox != nil {
				r.closeSandboxHandle(sandbox)
			}
		}()
		if err := stopMicrosandbox(ctx, sandbox); err != nil {
			r.trackLifecycleHandle(name, sandbox)
			sandbox = nil
			return false, err
		}
		return false, nil
	}

	sandbox, stale, err := r.connectLiveSandbox(ctx, handle, name)
	if err != nil {
		return false, err
	}
	if stale || sandbox == nil {
		r.discardLifecycleHandle(name)
		return true, nil
	}
	defer r.releaseSandboxHandle(name, sandbox)
	if err := stopMicrosandbox(ctx, sandbox); err != nil {
		return false, err
	}
	return false, nil
}

// microsandboxGracefulStopTimeout bounds the graceful wait. The SDK's Stop
// waits for the exact sandbox run to finish and its context does not force a
// kill, so an init that does not exit leaves the daemon blocked indefinitely.
// After this budget the VM is force-killed: a stop request has already decided
// the runtime must not keep running.
const microsandboxGracefulStopTimeout = 10 * time.Second

func stopMicrosandbox(ctx context.Context, sandbox *microsandbox.Sandbox) error {
	if sandbox == nil {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(ctx, microsandboxGracefulStopTimeout)
	defer cancel()
	err := sandbox.Stop(stopCtx, microsandbox.WithStopTimeout(microsandboxGracefulStopTimeout))
	if err == nil || microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		return nil
	}
	slog.Warn("agent-compose microsandbox graceful stop did not finish; forcing termination", "error", err)
	killCtx, killCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer killCancel()
	if killErr := sandbox.Kill(killCtx); killErr != nil && !microsandbox.IsKind(killErr, microsandbox.ErrSandboxNotFound) {
		return fmt.Errorf("microsandbox graceful stop failed (%v) and forced kill failed: %w", err, killErr)
	}
	return nil
}

func (r *microsandboxRuntime) RemoveSandbox(ctx context.Context, session *Sandbox, vmState VMState) error {
	unlock, err := r.createLocks.lockContext(ctx, session.Summary.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := r.StopSandbox(ctx, session, vmState); err != nil {
		return err
	}
	name := r.sandboxName(session, vmState)
	r.discardLifecycleHandle(name)
	if err := microsandbox.RemoveSandbox(ctx, name); err != nil &&
		!microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		return fmt.Errorf("remove microsandbox %s: %w", name, err)
	}
	if err := r.removeRootfsDiskFiles(session.Summary.ID); err != nil {
		return err
	}
	_ = os.RemoveAll(sandboxInitHostDir(r.config, session.Summary.ID))
	return nil
}

func (r *microsandboxRuntime) Exec(ctx context.Context, session *Sandbox, vmState VMState, spec ExecSpec) (ExecResult, error) {
	name := r.sandboxName(session, vmState)
	if err := r.ensureReady(ctx); err != nil {
		return ExecResult{}, err
	}

	sandbox, err := r.connectSandbox(ctx, session, vmState, true)
	if err != nil {
		return ExecResult{}, err
	}
	defer r.releaseSandboxHandle(name, sandbox)
	if r.sandboxInitConfigured(session, vmState) {
		return runSandboxInitExec(ctx, sandboxInitExecTarget{
			client:     r.sandboxInitClient(session, vmState),
			sandboxID:  session.Summary.ID,
			defaultCwd: r.config.GuestWorkspacePath,
		}, spec, nil)
	}
	return executeUserCommandAfterBootstrap(
		func() error {
			return r.ensureDirectoryOnlyGuestSandboxBootstrap(ctx, sandbox, session, name)
		},
		func() (ExecResult, error) {
			marker := spec.Marker
			if marker == "" {
				marker = newExecMarker()
			}
			spec.Env = execEnvMapWithMarker(spec.Env, marker)
			output, err := sandbox.Exec(ctx, spec.Command, spec.Args, r.execOptions(ctx, spec)...)
			if err != nil {
				if ctx.Err() != nil {
					cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), execTerminationTimeout)
					defer cancel()
					terminationErr := microsandboxMarkedExecTerminator(sandbox, marker)(cleanupCtx)
					return ExecResult{}, execTerminationResultError(RuntimeDriverMicrosandbox, marker, err, terminationErr)
				}
				return ExecResult{}, err
			}
			return ExecResult{
				ExitCode:      output.ExitCode(),
				Stdout:        output.Stdout(),
				Stderr:        output.Stderr(),
				Output:        output.Stdout() + output.Stderr(),
				Success:       output.Success(),
				SecurityFacts: countExecSecurityFacts(output.Stderr()),
			}, nil
		},
	)
}

func (r *microsandboxRuntime) ExecStream(ctx context.Context, session *Sandbox, vmState VMState, spec ExecSpec, stream ExecStreamWriter) (ExecResult, error) {
	name := r.sandboxName(session, vmState)
	if err := r.ensureReady(ctx); err != nil {
		return ExecResult{}, err
	}

	sandbox, err := r.connectSandbox(ctx, session, vmState, true)
	if err != nil {
		return ExecResult{}, err
	}
	defer r.releaseSandboxHandle(name, sandbox)
	if r.sandboxInitConfigured(session, vmState) {
		return runSandboxInitExec(ctx, sandboxInitExecTarget{
			client:     r.sandboxInitClient(session, vmState),
			sandboxID:  session.Summary.ID,
			defaultCwd: r.config.GuestWorkspacePath,
		}, spec, stream)
	}
	return executeUserCommandAfterBootstrap(
		func() error {
			return r.ensureDirectoryOnlyGuestSandboxBootstrap(ctx, sandbox, session, name)
		},
		func() (ExecResult, error) {
			marker := spec.Marker
			if marker == "" {
				marker = newExecMarker()
			}
			spec.Env = execEnvMapWithMarker(spec.Env, marker)
			var terminateTree func(context.Context) error
			if !spec.KillOnlyOnCancel {
				terminateTree = microsandboxMarkedExecTerminator(sandbox, marker)
			}
			handle, err := sandbox.ExecStream(ctx, spec.Command, spec.Args, r.execOptions(ctx, spec)...)
			if err != nil {
				return ExecResult{}, err
			}
			handleClosed := false
			closeHandle := func() error {
				if handleClosed {
					return nil
				}
				handleClosed = true
				return handle.Close()
			}
			defer func() {
				if err := closeHandle(); err != nil {
					slog.Warn("failed to close microsandbox exec handle", "error", err)
				}
			}()

			collector := &microsandboxExecCollector{stream: stream, securityObserver: newSecurityFactsObserver()}
			return consumeMicrosandboxExecStream(
				ctx,
				handle.Recv,
				closeHandle,
				func(cleanupCtx context.Context) error {
					return terminateMicrosandboxExec(cleanupCtx, handle, terminateTree)
				},
				collector,
				microsandboxExecExitIdleGracePeriod,
				microsandboxExecLivenessProbeFor(sandbox),
				microsandboxExecSilenceProbeInterval,
			)
		},
	)
}

func (r *microsandboxRuntime) ensureDirectoryOnlyGuestSandboxBootstrap(ctx context.Context, sandbox *microsandbox.Sandbox, session *Sandbox, sandboxName string) error {
	spec := directoryOnlyGuestSandboxBootstrapExecSpec(r.config)
	output, err := sandbox.Exec(ctx, spec.Command, spec.Args, r.execOptions(ctx, spec)...)
	result := ExecResult{}
	if output != nil {
		result = ExecResult{
			ExitCode:      output.ExitCode(),
			Stdout:        output.Stdout(),
			Stderr:        output.Stderr(),
			Output:        output.Stdout() + output.Stderr(),
			Success:       output.Success(),
			SecurityFacts: countExecSecurityFacts(output.Stderr()),
		}
	}
	sandboxID := ""
	if session != nil {
		sandboxID = session.Summary.ID
	}
	if err != nil {
		return formatDirectoryOnlyGuestSandboxBootstrapError(directoryOnlyGuestBootstrapErrorContext{
			Driver: RuntimeDriverMicrosandbox, SandboxID: sandboxID, RuntimeID: sandboxName, Result: result, ExecErr: err,
		})
	}
	if !result.Success {
		return formatDirectoryOnlyGuestSandboxBootstrapError(directoryOnlyGuestBootstrapErrorContext{
			Driver: RuntimeDriverMicrosandbox, SandboxID: sandboxID, RuntimeID: sandboxName, Result: result,
		})
	}
	return nil
}

func (r *microsandboxRuntime) Stats(ctx context.Context, session *Sandbox, vmState VMState) (SandboxStats, error) {
	if err := r.ensureReady(ctx); err != nil {
		return SandboxStats{}, err
	}
	name := r.sandboxName(session, vmState)
	handle, err := microsandbox.GetSandbox(ctx, name)
	if err != nil {
		if microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			return SandboxStats{}, fmt.Errorf("sandbox box is not initialized")
		}
		return SandboxStats{}, err
	}
	defer closeMicrosandboxHandle(handle)
	status, err := handle.Status(ctx)
	if err != nil {
		return SandboxStats{}, err
	}
	if status != microsandbox.SandboxStatusRunning && status != microsandbox.SandboxStatusDraining {
		return SandboxStats{}, fmt.Errorf("sandbox box is not running")
	}
	metrics, err := handle.Metrics(ctx)
	if err != nil {
		return SandboxStats{}, err
	}
	return microsandboxStatsFromMetrics(session, vmState, metrics), nil
}

func (r *microsandboxRuntime) ensureReady(ctx context.Context) error {
	r.initMu.Lock()
	defer r.initMu.Unlock()
	if r.ready {
		return nil
	}
	runtimeConfig, err := r.prepareEnvironment()
	if err != nil {
		return err
	}
	// The v0.8 SDK replaced EnsureInstalled(WithSkipDownload) with an explicit
	// runtime resolution that takes no context, so honor caller cancellation
	// before entering it.
	if err := ctx.Err(); err != nil {
		return err
	}
	// ResolveRuntime is the SDK's availability check, not a config lookup: it
	// requires a complete msb + libkrunfw pair and fails otherwise (the SDK
	// defines IsRuntimeInstalled as ResolveRuntime succeeding). Resolution
	// never downloads, unlike EnsureRuntime, which installs the SDK's pinned
	// runtime whenever nothing resolves. The resolved pair is intentionally
	// discarded: prepareEnvironment has just installed it into that home and
	// exported the installed paths.
	//
	// Those exported paths are what make this check meaningful: a fresh SDK
	// config resolves them above the mounted artifacts, and a default backend
	// cached before the environment was set falls back to the same pair under
	// MSB_HOME. Either way, this validates the installed files rather than the
	// mount they were copied from.
	if _, err := microsandbox.ResolveRuntime(runtimeConfig); err != nil {
		return fmt.Errorf("resolve microsandbox runtime: %w", err)
	}
	r.ready = true
	return nil
}

// prepareEnvironment provisions the microsandbox home and the mounted runtime
// artifacts, then returns the home the v0.8 SDK resolves before any sandbox
// operation.
func (r *microsandboxRuntime) prepareEnvironment() (microsandbox.RuntimeConfig, error) {
	if err := os.MkdirAll(r.config.MicrosandboxHome, 0o755); err != nil {
		return microsandbox.RuntimeConfig{}, fmt.Errorf("create microsandbox home: %w", err)
	}
	// The v0.8 SDK's native backend keeps sandbox state under fixed home
	// subdirectories (sandboxes/, plus the legacy agent/ path) and does not
	// create them itself before creating a sandbox directory, so a bare home
	// leaves the parent missing and the first sandbox start fails with ENOENT.
	// Pre-create them.
	for _, sub := range []string{"sandboxes", "agent"} {
		if err := os.MkdirAll(filepath.Join(r.config.MicrosandboxHome, sub), 0o755); err != nil {
			return microsandbox.RuntimeConfig{}, fmt.Errorf("create microsandbox %s dir: %w", sub, err)
		}
	}
	if _, err := os.Stat(r.config.MicrosandboxMSBPath); err != nil {
		return microsandbox.RuntimeConfig{}, fmt.Errorf("microsandbox msb binary missing at %s: %w", r.config.MicrosandboxMSBPath, err)
	}
	if _, err := os.Stat(r.config.MicrosandboxLibPath); err != nil {
		return microsandbox.RuntimeConfig{}, fmt.Errorf("microsandbox Go FFI library missing at %s: %w", r.config.MicrosandboxLibPath, err)
	}
	if err := validateMicrosandboxDiskTools(); err != nil {
		return microsandbox.RuntimeConfig{}, err
	}
	libkrunfwPath, err := r.resolveLibkrunfwPath()
	if err != nil {
		return microsandbox.RuntimeConfig{}, err
	}
	if libkrunfwPath == "" {
		return microsandbox.RuntimeConfig{}, fmt.Errorf("microsandbox libkrunfw not found next to %s", r.config.MicrosandboxLibPath)
	}
	installedMSBPath, installedLibkrunfwPath, err := installMicrosandboxRuntimePair(r.config.MicrosandboxHome, r.config.MicrosandboxMSBPath, libkrunfwPath)
	if err != nil {
		return microsandbox.RuntimeConfig{}, err
	}

	prependEnvPath("PATH", filepath.Dir(r.config.MicrosandboxMSBPath))
	prependEnvPath("LD_LIBRARY_PATH", filepath.Dir(r.config.MicrosandboxLibPath))
	_ = os.Setenv("MSB_HOME", r.config.MicrosandboxHome)
	// Export the installed pair, not the mount it was copied from. The SDK
	// layers MSB_PATH/MSB_LIBKRUNFW_PATH over persisted config, so a fresh
	// resolution must name the same files as the home installation; a default
	// backend cached before this environment was set still falls back to that
	// home. Both paths then validate the installation the driver just made.
	_ = os.Setenv("MSB_PATH", installedMSBPath)
	_ = os.Setenv("MSB_LIBKRUNFW_PATH", installedLibkrunfwPath)
	if err := r.writeMicrosandboxConfig(installedMSBPath, installedLibkrunfwPath); err != nil {
		return microsandbox.RuntimeConfig{}, err
	}
	return microsandbox.RuntimeConfig{Home: r.config.MicrosandboxHome}, nil
}

func (r *microsandboxRuntime) resolveLibkrunfwPath() (string, error) {
	libDir := filepath.Dir(r.config.MicrosandboxLibPath)
	var selected string
	var selectedVersion []int
	entries, err := os.ReadDir(libDir)
	if err != nil {
		return "", fmt.Errorf("read microsandbox lib directory %s: %w", libDir, err)
	}
	for _, entry := range entries {
		match := filepath.Join(libDir, entry.Name())
		info, err := os.Lstat(match)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		version, ok := parseLibkrunfwVersion(filepath.Base(match))
		if !ok {
			continue
		}
		if selected == "" || compareIntVersions(version, selectedVersion) > 0 {
			selected = match
			selectedVersion = version
		}
	}
	if selected != "" {
		return selected, nil
	}
	for _, name := range []string{microsandboxLibkrunfwSoname, microsandboxLibkrunfwLink} {
		path := filepath.Join(libDir, name)
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	return "", nil
}

func parseLibkrunfwVersion(name string) ([]int, bool) {
	const prefix = "libkrunfw.so."
	versionText, ok := strings.CutPrefix(name, prefix)
	if !ok || versionText == "" {
		return nil, false
	}
	parts := strings.Split(versionText, ".")
	version := make([]int, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return nil, false
		}
		value, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		version = append(version, value)
	}
	return version, true
}

func compareIntVersions(left []int, right []int) int {
	maxLen := len(left)
	if len(right) > maxLen {
		maxLen = len(right)
	}
	for i := 0; i < maxLen; i++ {
		var leftValue int
		if i < len(left) {
			leftValue = left[i]
		}
		var rightValue int
		if i < len(right) {
			rightValue = right[i]
		}
		if leftValue > rightValue {
			return 1
		}
		if leftValue < rightValue {
			return -1
		}
	}
	return 0
}

// writeMicrosandboxConfig records the installed runtime pair in the
// microsandbox config, so the persisted configuration names the same files the
// SDK resolver selects instead of the mount they were copied from.
func (r *microsandboxRuntime) writeMicrosandboxConfig(msbPath string, libkrunfwPath string) error {
	configPath := filepath.Join(r.config.MicrosandboxHome, "config.json")
	payload := map[string]any{}
	if data, err := os.ReadFile(configPath); err == nil {
		if strings.TrimSpace(string(data)) != "" {
			if err := json.Unmarshal(data, &payload); err != nil {
				return fmt.Errorf("decode microsandbox config %s: %w", configPath, err)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read microsandbox config %s: %w", configPath, err)
	}

	payload["home"] = r.config.MicrosandboxHome
	paths := ensureJSONObject(payload, "paths")
	paths["msb"] = msbPath
	paths["libkrunfw"] = libkrunfwPath

	registries := ensureJSONObject(payload, "registries")
	r.removeGeneratedMicrosandboxRegistryCA(registries)

	configuredInsecureHosts := map[string]struct{}{}
	for _, host := range r.config.MicrosandboxInsecure {
		trimmed := strings.TrimSpace(host)
		if trimmed == "" {
			continue
		}
		configuredInsecureHosts[trimmed] = struct{}{}
	}
	if existingHosts, ok := registries["hosts"].(map[string]any); ok {
		for host := range existingHosts {
			trimmed := strings.TrimSpace(host)
			if !strings.HasPrefix(trimmed, "127.0.0.1:") && !strings.HasPrefix(trimmed, "localhost:") {
				continue
			}
			if _, keep := configuredInsecureHosts[trimmed]; keep {
				continue
			}
			delete(existingHosts, host)
		}
	}
	if len(configuredInsecureHosts) > 0 {
		hosts := ensureJSONObject(registries, "hosts")
		for host := range configuredInsecureHosts {
			ensureJSONObject(hosts, host)["insecure"] = true
		}
	}

	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode microsandbox config %s: %w", configPath, err)
	}
	if err := os.WriteFile(configPath, append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write microsandbox config %s: %w", configPath, err)
	}
	return nil
}

func (r *microsandboxRuntime) removeGeneratedMicrosandboxRegistryCA(registries map[string]any) {
	localCAPath := filepath.Join(r.config.MicrosandboxHome, "registry-local-ca.pem")
	bundlePath := filepath.Join(r.config.MicrosandboxHome, "registry-ca-bundle.pem")
	existingPath := strings.TrimSpace(jsonStringValue(registries["ca_certs"]))
	if existingPath == localCAPath || existingPath == bundlePath {
		delete(registries, "ca_certs")
	}
	_ = os.Remove(localCAPath)
	_ = os.Remove(bundlePath)
}

func (r *microsandboxRuntime) sandboxStateDir(name string) string {
	return filepath.Join(r.config.MicrosandboxHome, "sandboxes", name)
}

func (r *microsandboxRuntime) sandboxAgentSockPath(name string) string {
	return filepath.Join(r.sandboxStateDir(name), "runtime", "agent.sock")
}

func (r *microsandboxRuntime) cleanupStaleSandboxState(name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	stateDir := r.sandboxStateDir(name)
	if err := os.RemoveAll(stateDir); err != nil {
		return fmt.Errorf("remove stale microsandbox state %s: %w", stateDir, err)
	}
	return nil
}

func (r *microsandboxRuntime) isStaleMicrosandboxConnectionError(name string, err error) bool {
	if err == nil {
		return false
	}
	errText := strings.ToLower(strings.TrimSpace(err.Error()))
	if strings.Contains(errText, "failed to connect to agent relay") &&
		(strings.Contains(errText, "connection refused") ||
			strings.Contains(errText, "no such file") ||
			strings.Contains(errText, "os error 111") ||
			strings.Contains(errText, "os error 2")) {
		return true
	}
	sockPath := r.sandboxAgentSockPath(name)
	conn, dialErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
	if dialErr != nil {
		dialText := strings.ToLower(strings.TrimSpace(dialErr.Error()))
		return strings.Contains(dialText, "connection refused") || strings.Contains(dialText, "no such file")
	}
	_ = conn.Close()
	return false
}

func (r *microsandboxRuntime) connectLiveSandbox(ctx context.Context, handle *microsandbox.Sandbox, name string) (*microsandbox.Sandbox, bool, error) {
	// v0.8 unified lookup and connection: the returned resource is used
	// directly and guest operations prepare it. Ping is the cheap probe that
	// the guest agent is still reachable, replacing the removed Connect call.
	if _, pingErr := handle.Ping(ctx); pingErr != nil {
		closeMicrosandboxHandle(handle)
		if microsandbox.IsKind(pingErr, microsandbox.ErrSandboxNotFound) || r.isStaleMicrosandboxConnectionError(name, pingErr) {
			if cleanupErr := r.cleanupStaleSandboxState(name); cleanupErr != nil {
				return nil, false, cleanupErr
			}
			slog.Warn("agent-compose microsandbox cleaned stale sandbox state", "sandbox", name, "error", pingErr)
			return nil, true, nil
		}
		return nil, false, pingErr
	}
	return handle, false, nil
}

// NeedsCreate reports whether the sandbox's runtime does not yet exist or has
// gone stale and must be rebuilt. It is the sandbox-host's existence probe for
// the two-phase ensure split.
//
// A handle that survives microsandbox.GetSandbox but whose agent relay has died
// must still report true: the daemon only resolves the create-time proxy
// environment on this path, and a stale-handle rebuild that goes through the
// reuse path would recreate the sandbox without it.
func (r *microsandboxRuntime) NeedsCreate(ctx context.Context, session *Sandbox, vmState VMState) (bool, error) {
	if err := r.ensureReady(ctx); err != nil {
		return false, err
	}
	name := r.sandboxName(session, vmState)
	handle, err := microsandbox.GetSandbox(ctx, name)
	if err != nil {
		if microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			return true, nil
		}
		return false, err
	}
	defer closeMicrosandboxHandle(handle)
	status, err := handle.Status(ctx)
	if err != nil {
		return false, err
	}
	if status != microsandbox.SandboxStatusRunning && status != microsandbox.SandboxStatusDraining {
		// A stopped sandbox is reused via Start and does not need a fresh create;
		// its runtime already holds the environment it was created with.
		return false, nil
	}
	sandbox, stale, err := r.connectLiveSandbox(ctx, handle, name)
	if err != nil {
		return false, err
	}
	if stale || sandbox == nil {
		return true, nil
	}
	r.releaseSandboxHandle(name, sandbox)
	return false, nil
}

func (r *microsandboxRuntime) IsSandboxAlive(ctx context.Context, session *Sandbox, vmState VMState) (bool, error) {
	if err := r.ensureReady(ctx); err != nil {
		return false, err
	}
	name := r.sandboxName(session, vmState)
	handle, err := microsandbox.GetSandbox(ctx, name)
	if err != nil {
		if microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			if cleanupErr := r.cleanupStaleSandboxState(name); cleanupErr != nil {
				return false, cleanupErr
			}
			return false, nil
		}
		return false, err
	}
	defer closeMicrosandboxHandle(handle)
	status, err := handle.Status(ctx)
	if err != nil {
		return false, err
	}
	if status != microsandbox.SandboxStatusRunning && status != microsandbox.SandboxStatusDraining {
		r.discardLifecycleHandle(name)
		return false, nil
	}
	sandbox, stale, err := r.connectLiveSandbox(ctx, handle, name)
	if err != nil {
		return false, err
	}
	if stale || sandbox == nil {
		r.discardLifecycleHandle(name)
		return false, nil
	}
	r.releaseSandboxHandle(name, sandbox)
	return true, nil
}

// TerminateProcessTree ends every guest process tagged with marker, without
// holding an exec handle. It implements ProcessTreeTerminator. A sandbox that
// is no longer running has nothing to terminate, so it is a success.
func (r *microsandboxRuntime) TerminateProcessTree(ctx context.Context, session *Sandbox, vmState VMState, marker string) error {
	if strings.TrimSpace(marker) == "" {
		return fmt.Errorf("process tree marker is required")
	}
	alive, err := r.IsSandboxAlive(ctx, session, vmState)
	if err != nil {
		return err
	}
	if !alive {
		return nil
	}
	if r.sandboxInitConfigured(session, vmState) {
		return r.sandboxInitClient(session, vmState).KillTree(ctx, marker)
	}
	name := r.sandboxName(session, vmState)
	sandbox, err := r.connectSandbox(ctx, session, vmState, false)
	if err != nil {
		return err
	}
	defer r.releaseSandboxHandle(name, sandbox)
	return microsandboxMarkedExecTerminator(sandbox, marker)(ctx)
}

func (r *microsandboxRuntime) getOrCreateSandbox(ctx context.Context, session *Sandbox, vmState VMState, proxyState ProxyState) (*microsandbox.Sandbox, bool, bool, error) {
	unlock := r.createLocks.lock(session.Summary.ID)
	defer unlock()
	name := r.sandboxName(session, vmState)
	handle, err := microsandbox.GetSandbox(ctx, name)
	if err != nil {
		if !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			return nil, false, false, err
		}
		if !vmState.StoppedAt.IsZero() {
			return nil, false, false, fmt.Errorf("microsandbox runtime state for stopped sandbox %s is missing; refusing to recreate it during resume", session.Summary.ID)
		}
		sandbox, err := r.createSandbox(ctx, session, vmState, proxyState, name)
		if err == nil {
			r.trackLifecycleHandle(name, sandbox)
		}
		return sandbox, true, true, err
	}
	status, err := handle.Status(ctx)
	if err != nil {
		closeMicrosandboxHandle(handle)
		return nil, false, false, err
	}
	if status == microsandbox.SandboxStatusRunning || status == microsandbox.SandboxStatusDraining {
		sandbox, stale, err := r.connectLiveSandbox(ctx, handle, name)
		if err != nil {
			return nil, false, false, err
		}
		if stale {
			sandbox, err := r.createSandbox(ctx, session, vmState, proxyState, name)
			if err == nil {
				r.trackLifecycleHandle(name, sandbox)
			}
			return sandbox, true, true, err
		}
		if err := requireReusedMicrosandboxResourceLimits(ctx, handle, session.ResourceLimits); err != nil {
			r.releaseSandboxHandle(name, sandbox)
			return nil, false, false, err
		}
		return sandbox, false, false, nil
	}
	if err := requireReusedMicrosandboxResourceLimits(ctx, handle, session.ResourceLimits); err != nil {
		closeMicrosandboxHandle(handle)
		return nil, false, false, err
	}
	if err := handle.EnsureRunning(ctx); err != nil {
		closeMicrosandboxHandle(handle)
		return nil, false, false, err
	}
	r.trackLifecycleHandle(name, handle)
	return handle, false, true, nil
}

func (r *microsandboxRuntime) connectSandbox(ctx context.Context, session *Sandbox, vmState VMState, startIfStopped bool) (*microsandbox.Sandbox, error) {
	name := r.sandboxName(session, vmState)
	handle, err := microsandbox.GetSandbox(ctx, name)
	if err != nil {
		if microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			return nil, fmt.Errorf("sandbox box is not initialized")
		}
		return nil, err
	}
	status, err := handle.Status(ctx)
	if err != nil {
		closeMicrosandboxHandle(handle)
		return nil, err
	}
	if status == microsandbox.SandboxStatusRunning || status == microsandbox.SandboxStatusDraining {
		sandbox, stale, err := r.connectLiveSandbox(ctx, handle, name)
		if err != nil {
			return nil, err
		}
		if stale {
			return nil, fmt.Errorf("sandbox box is not initialized")
		}
		return sandbox, nil
	}
	if !startIfStopped {
		closeMicrosandboxHandle(handle)
		return nil, fmt.Errorf("sandbox box is not running")
	}
	defer func() {
		if r := recover(); r != nil {
			panic(r)
		}
	}()
	if startErr := handle.EnsureRunning(ctx); startErr != nil {
		closeMicrosandboxHandle(handle)
		return nil, startErr
	}
	r.trackLifecycleHandle(name, handle)
	return handle, nil
}

func (r *microsandboxRuntime) createSandbox(ctx context.Context, session *Sandbox, vmState VMState, proxyState ProxyState, name string) (*microsandbox.Sandbox, error) {
	appconfig.ApplyDefaultGuestPaths(r.config)
	manifest, err := loadDirectoryRuntimeMountManifest(session, RuntimeDriverMicrosandbox)
	if err != nil {
		return nil, err
	}
	mounts := r.microsandboxCreateMounts(manifest, name)
	initEnabled := SandboxInitEnabledFor(r.config, vmState)
	imageRef := resolveSandboxGuestImage(vmState.Image, session.Summary.GuestImage, defaultGuestImageForDriver(r.config, RuntimeDriverMicrosandbox))
	imagePullTimeout := r.config.ImagePullTimeout
	if imagePullTimeout <= 0 {
		imagePullTimeout = defaultImagePullTimeout
	}
	baseDisk, err := r.resolveMicrosandboxBaseDisk(ctx, imageRef, session.Summary.PullPolicy, imagePullTimeout)
	if err != nil {
		return nil, err
	}
	rootfsDisk, err := r.ensureRootfsDiskWithCacheLock(ctx, session.Summary.ID, baseDisk)
	if err != nil {
		return nil, fmt.Errorf("provision microsandbox rootfs disk: %w", err)
	}
	rootfsCreated := rootfsDisk.Created
	defer func() {
		if rootfsCreated {
			if cleanupErr := removeMicrosandboxRootfsDiskPair(r.config.MicrosandboxHome, rootfsDisk.Path, true); cleanupErr != nil {
				slog.Warn("agent-compose microsandbox failed to clean newly-created rootfs disk", "sandbox_id", session.Summary.ID, "path", rootfsDisk.Path, "error", cleanupErr)
			}
		}
	}()

	imageEnv := baseDisk.Env
	env, err := sandboxEnvMapWithProxy(ctx, session)
	if err != nil {
		return nil, err
	}
	if env == nil {
		env = map[string]string{}
	}
	// Merge image ENV as baseline — user/session env vars and agent-compose
	// defaults override image-defined values (matching Docker daemon behavior).
	for _, e := range imageEnv {
		if key, value, ok := parseEnvEntry(e); ok {
			if _, exists := env[key]; !exists {
				env[key] = value
			}
		}
	}
	env["GOPATH"] = "/usr/local/go"
	env["PATH"] = "/root/.local/bin:/usr/local/go/bin:/root/.cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	env["SANDBOX_ID"] = session.Summary.ID
	env["WORKSPACE"] = r.config.GuestWorkspacePath
	env["STATE_ROOT"] = r.config.GuestStateRoot
	env["RUNTIME_ROOT"] = r.config.GuestRuntimeRoot
	env["LOG_ROOT"] = r.config.GuestLogRoot
	env["JUPYTER_TOKEN"] = proxyState.Token
	for key, value := range sandboxInitIsolationEnv(r.config) {
		// The daemon carries its mode in the create-time environment. Fall
		// back to this process's configuration only for an older daemon that
		// did not send one, so a sandbox-host started with a different mode
		// cannot silently override the daemon's admission report.
		if _, explicit := env[key]; !explicit {
			env[key] = value
		}
	}
	// The declared network policy decides egress. DNS rebind protection is a
	// daemon-level setting that defaults to on; a deployment that turns it off
	// is allowed to resolve names pointing at private addresses, so say so once
	// in the log instead of leaving the reduced isolation implicit.
	if !r.config.MicrosandboxDNSRebindProtection {
		r.warnRebindDisabled.Do(func() {
			slog.Warn("agent-compose microsandbox DNS rebind protection is disabled",
				"setting", "MICROSANDBOX_DNS_REBIND_PROTECTION",
				"consequence", "guests can resolve names that point at private addresses")
		})
	}
	network, err := microsandboxSDKNetworkConfig(session.NetworkPolicy, r.config.MicrosandboxDNSRebindProtection)
	if err != nil {
		return nil, err
	}
	// Microsandbox sizes its VM in whole vCPUs, so a fractional declaration
	// is refused instead of rounded.
	resources, err := microVMSandboxResources(r.config, session.ResourceLimits)
	if err != nil {
		return nil, err
	}
	options := []microsandbox.SandboxOption{
		microsandbox.WithImageDisk(rootfsDisk.Path, "ext4"),
		microsandbox.WithWorkdir("/"),
		microsandbox.WithShell("/bin/bash"),
		microsandbox.WithEnv(env),
		microsandbox.WithNetwork(network),
		microsandbox.WithPullPolicy(microsandbox.PullPolicyNever),
		microsandbox.WithMounts(mounts),
		microsandbox.WithLabels(map[string]string{microsandboxManagedLabel: "true", microsandboxSandboxIDLabel: session.Summary.ID}),
		microsandbox.WithMemory(resources.MemoryMiB),
		microsandbox.WithCPUs(resources.CPUs),
	}
	if jupyterEnabled(proxyState) && proxyState.HostPort > 0 {
		options = append(options, microsandbox.WithPorts(map[uint16]uint16{uint16(proxyState.HostPort): uint16(proxyState.GuestPort)}))
	}
	if initEnabled {
		args := []string{"--control-socket", microsandboxInitGuestSocket}
		if jupyterEnabled(proxyState) {
			args = append(args, "--main-shell", jupyterLaunchCommand(r.config, proxyState, false))
		}
		options = append(options, microsandbox.WithInit(microsandbox.Init.Cmd(
			sandboxInitBinaryPath(r.config),
			microsandbox.InitOptions{Args: args},
		)))
	}
	sandbox, err := microsandbox.CreateSandbox(ctx, name, options...)
	if err != nil {
		return nil, err
	}
	rootfsCreated = false
	return sandbox, nil
}

func (r *microsandboxRuntime) microsandboxBindMount(hostPath string, readonly bool) microsandbox.MountConfig {
	mount := microsandbox.Mount.Bind(hostPath, microsandbox.MountOptions{Readonly: readonly})
	if quotaGB := r.microsandboxBindQuotaGB(); quotaGB > 0 {
		mount.QuotaMiB = uint32(quotaGB) * 1024
	}
	return mount
}

func (r *microsandboxRuntime) microsandboxBindQuotaGB() int32 {
	return configuredSandboxResources(r.config).DiskSizeGB
}

func (r *microsandboxRuntime) launchJupyter(ctx context.Context, sandbox *microsandbox.Sandbox, proxyState ProxyState) error {
	// Use the launch command WITHOUT the directory-only bootstrap: the guest
	// sandbox bootstrap already ran unconditionally in ensureDirectoryOnlyGuestSandboxBootstrap
	// before this call, so re-running it here is redundant. Worse, the embedded
	// bootstrap (~1.5s of symlink setup) can consume the entire observeCtx window
	// below before the script reaches "nohup jupyterlab", so closing the exec
	// handle tears the still-bootstrapping process down and jupyter never starts.
	command := jupyterLaunchCommand(r.config, proxyState, true)
	// Run from "/" (not GuestWorkspacePath): /workspace is a symlink created by the
	// earlier bootstrap, so cwd=/workspace could fail chdir if anything is off.
	// Matches the boxlite driver; jupyter still serves /workspace via --ServerApp.root_dir.
	handle, err := sandbox.ExecStream(ctx, "/bin/bash", []string{"-lc", command}, r.execOptions(ctx, ExecSpec{Cwd: "/"})...)
	if err != nil {
		return err
	}
	defer r.closeMicrosandboxExecHandle(handle)

	var stdout bytes.Buffer
	var stderr bytes.Buffer

	observeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	for {
		recvCtx, recvCancel := context.WithTimeout(observeCtx, 250*time.Millisecond)
		event, recvErr := handle.Recv(recvCtx)
		recvCancel()
		if recvErr != nil {
			if errors.Is(recvErr, context.Canceled) || errors.Is(recvErr, context.DeadlineExceeded) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if observeCtx.Err() != nil {
					return nil
				}
				continue
			}
			return recvErr
		}
		if event == nil || event.Kind == microsandbox.ExecEventDone {
			return nil
		}
		switch event.Kind {
		case microsandbox.ExecEventStdout:
			stdout.Write(event.Data)
		case microsandbox.ExecEventStderr:
			stderr.Write(event.Data)
		case microsandbox.ExecEventFailed:
			return formatMicrosandboxExecFailure(event.Failure)
		case microsandbox.ExecEventExited:
			if event.ExitCode != 0 {
				message := strings.TrimSpace(firstNonEmpty(stderr.String(), stdout.String(), fmt.Sprintf("exit code %d", event.ExitCode)))
				return fmt.Errorf("launch jupyter in microsandbox: %s", message)
			}
			return nil
		}
	}
}

func (r *microsandboxRuntime) closeMicrosandboxExecHandle(handle *microsandbox.ExecHandle) {
	if handle == nil {
		return
	}
	go func() {
		if err := handle.Close(); err != nil {
			slog.Warn("failed to close microsandbox exec handle", "error", err)
		}
	}()
}

func (r *microsandboxRuntime) execOptions(ctx context.Context, spec ExecSpec) []microsandbox.ExecOption {
	options := make([]microsandbox.ExecOption, 0, 3)
	if strings.TrimSpace(spec.Cwd) != "" {
		options = append(options, microsandbox.WithExecCwd(spec.Cwd))
	}
	if len(spec.Env) > 0 {
		options = append(options, microsandbox.WithExecEnv(spec.Env))
	}
	if deadline, ok := ctx.Deadline(); ok {
		if timeout := time.Until(deadline); timeout > 0 {
			options = append(options, microsandbox.WithExecTimeout(timeout))
		}
	}
	return options
}

func (r *microsandboxRuntime) sandboxName(session *Sandbox, vmState VMState) string {
	return firstNonEmpty(strings.TrimSpace(vmState.BoxName), strings.TrimSpace(vmState.BoxID), strings.TrimSpace(session.Summary.RuntimeRef), "agent-compose-"+session.Summary.ID)
}

func microsandboxStatsFromMetrics(session *Sandbox, vmState VMState, metrics *microsandbox.Metrics) SandboxStats {
	sandboxID := ""
	driverName := RuntimeDriverMicrosandbox
	if session != nil {
		sandboxID = session.Summary.ID
		driverName = firstNonEmpty(session.Summary.Driver, driverName)
	}
	if metrics == nil {
		return unknownSandboxStats(sandboxID, firstNonEmpty(driverName, vmState.Driver, RuntimeDriverMicrosandbox), "microsandbox metrics are unavailable")
	}
	stats := SandboxStats{
		SandboxID:        sandboxID,
		Driver:           firstNonEmpty(driverName, vmState.Driver, RuntimeDriverMicrosandbox),
		SampledAt:        time.Now().UTC(),
		CPUPercent:       metricOK(metrics.CPUPercent, MetricUnitPercent),
		MemoryUsageBytes: metricOK(float64(metrics.MemoryBytes), MetricUnitBytes),
		MemoryLimitBytes: metricOK(float64(metrics.MemoryLimitBytes), MetricUnitBytes),
		MemoryPercent:    metricUnknown(MetricUnitPercent, "memory limit is unknown"),
		NetworkRxBytes:   metricOK(float64(metrics.NetRxBytes), MetricUnitBytes),
		NetworkTxBytes:   metricOK(float64(metrics.NetTxBytes), MetricUnitBytes),
		BlockReadBytes:   metricOK(float64(metrics.DiskReadBytes), MetricUnitBytes),
		BlockWriteBytes:  metricOK(float64(metrics.DiskWriteBytes), MetricUnitBytes),
		UptimeSeconds:    metricOK(metrics.Uptime.Seconds(), MetricUnitSeconds),
	}
	if metrics.MemoryLimitBytes > 0 {
		stats.MemoryPercent = metricOK(float64(metrics.MemoryBytes)/float64(metrics.MemoryLimitBytes)*100, MetricUnitPercent)
	}
	return stats
}

func (r *microsandboxRuntime) releaseSandboxHandle(name string, sandbox *microsandbox.Sandbox) {
	if sandbox == nil {
		return
	}
	if sandbox.OwnsLifecycleOrFalse() && r.isTrackedLifecycleHandle(name, sandbox) {
		return
	}
	r.closeSandboxHandle(sandbox)
}

func (r *microsandboxRuntime) trackLifecycleHandle(name string, sandbox *microsandbox.Sandbox) {
	if sandbox == nil || !sandbox.OwnsLifecycleOrFalse() {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	r.lifecycleMu.Lock()
	previous := r.lifecycleHandles[name]
	r.lifecycleHandles[name] = sandbox
	r.lifecycleMu.Unlock()
	if previous != nil && previous != sandbox {
		r.closeSandboxHandle(previous)
	}
}

func (r *microsandboxRuntime) takeLifecycleHandle(name string) *microsandbox.Sandbox {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	handle := r.lifecycleHandles[name]
	delete(r.lifecycleHandles, name)
	return handle
}

func (r *microsandboxRuntime) discardLifecycleHandle(name string) {
	if handle := r.takeLifecycleHandle(name); handle != nil {
		r.closeSandboxHandle(handle)
	}
}

func (r *microsandboxRuntime) isTrackedLifecycleHandle(name string, sandbox *microsandbox.Sandbox) bool {
	name = strings.TrimSpace(name)
	if name == "" || sandbox == nil {
		return false
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	return r.lifecycleHandles[name] == sandbox
}

func (r *microsandboxRuntime) closeSandboxHandle(sandbox *microsandbox.Sandbox) {
	closeMicrosandboxHandle(sandbox)
}

func closeMicrosandboxHandle(sandbox *microsandbox.Sandbox) {
	if sandbox == nil {
		return
	}
	if err := sandbox.Close(); err != nil && !microsandbox.IsKind(err, microsandbox.ErrInvalidHandle) {
		slog.Warn("failed to close microsandbox handle", "error", err)
	}
}

func formatMicrosandboxExecFailure(failure *microsandbox.ExecFailure) error {
	if failure == nil {
		return fmt.Errorf("execute command failed")
	}
	message := strings.TrimSpace(failure.Message)
	if message == "" {
		message = strings.TrimSpace(firstNonEmpty(failure.Kind, failure.Path))
	}
	if message == "" {
		message = "execute command failed"
	}
	return fmt.Errorf("%s", message)
}

func ensureJSONObject(root map[string]any, key string) map[string]any {
	if existing, ok := root[key]; ok {
		if typed, ok := existing.(map[string]any); ok {
			return typed
		}
	}
	created := map[string]any{}
	root[key] = created
	return created
}

func jsonStringValue(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}
