//go:build linux

package sandboxinit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startTestInit(t *testing.T, mainShell string) (context.CancelFunc, string) {
	t.Helper()
	return startTestInitWithOptions(t, Options{MainShell: mainShell})
}

func startTestInitWithOptions(t *testing.T, options Options) (context.CancelFunc, string) {
	t.Helper()
	// Enforce mode drops bounding-set capabilities before exec, which a
	// non-root test process cannot do. The Docker integration test covers that
	// path with the necessary privileges.
	if options.EgressMode == EgressModeEnforce && os.Geteuid() != 0 {
		t.Skip("mediated egress requires root to drop workload capabilities")
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "init.sock")
	options.ControlSocket = socket
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, options)
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("init socket %s did not appear", socket)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("init did not stop")
		}
	})
	return cancel, socket
}

func TestInitExecStreamsStdoutStderrAndExit(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	session, err := client.Exec(ctx, Request{
		Command: "/bin/sh",
		Args:    []string{"-c", "printf out; printf err >&2; exit 7"},
	})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	defer func() { _ = session.Close() }()

	var stdout, stderr strings.Builder
	exitCode := -1
	for {
		frame, err := session.Next(ctx)
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		switch frame.Type {
		case FrameStdout:
			stdout.Write(frame.Data)
		case FrameStderr:
			stderr.Write(frame.Data)
		case FrameExit:
			exitCode = frame.Code
		default:
			t.Fatalf("unexpected frame type %q", frame.Type)
		}
		if frame.Type == FrameExit {
			break
		}
	}
	if stdout.String() != "out" {
		t.Fatalf("stdout = %q, want %q", stdout.String(), "out")
	}
	if stderr.String() != "err" {
		t.Fatalf("stderr = %q, want %q", stderr.String(), "err")
	}
	if exitCode != 7 {
		t.Fatalf("exit code = %d, want 7", exitCode)
	}
}

func TestInitPingAndList(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	// The control socket accepts before Run registers the main process, so a
	// loaded host can answer the first List request before it appears. Poll the
	// same observable contract instead of assuming startup order.
	deadline := time.Now().Add(10 * time.Second)
	for {
		processes, err := client.List(ctx)
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if len(processes) == 1 && processes[0].Main {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("List() = %#v, want exactly the main process", processes)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestInitHandshakeReportsSandboxIdentityAndCapabilities(t *testing.T) {
	_, socket := startTestInitWithOptions(t, Options{MainShell: "sleep 120", SandboxID: "sandbox-1"})
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	info, err := client.VerifySandbox(ctx, "sandbox-1")
	if err != nil {
		t.Fatalf("VerifySandbox() error = %v", err)
	}
	if info.SandboxID != "sandbox-1" {
		t.Fatalf("SandboxID = %q, want %q", info.SandboxID, "sandbox-1")
	}
	for _, capability := range []string{CapabilityExec, CapabilityInteraction, CapabilityKillTree, CapabilityProcessList, CapabilitySandboxIdentity} {
		if !info.Supports(capability) {
			t.Fatalf("capabilities = %v, want %q", info.Capabilities, capability)
		}
	}

	if _, err := client.VerifySandbox(ctx, "sandbox-2"); !errors.Is(err, ErrSandboxMismatch) {
		t.Fatalf("VerifySandbox(sandbox-2) error = %v, want ErrSandboxMismatch", err)
	}
}

func TestInitHandshakeAcceptsLegacyInitWithoutIdentity(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	info, err := client.VerifySandbox(ctx, "sandbox-1")
	if err != nil {
		t.Fatalf("VerifySandbox() error = %v", err)
	}
	if info.SandboxID != "" {
		t.Fatalf("SandboxID = %q, want empty for an init started without an identity", info.SandboxID)
	}
}

func TestInitKillTreeByMarker(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const marker = "test-marker"
	session, err := client.Exec(ctx, Request{
		Command: "/bin/sh",
		Args:    []string{"-c", "sleep 30"},
		Marker:  marker,
	})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	defer func() { _ = session.Close() }()

	if err := client.KillTree(ctx, marker); err != nil {
		t.Fatalf("KillTree() error = %v", err)
	}
	// The exec session must observe termination after the tree kill.
	for {
		frame, err := session.Next(ctx)
		if err != nil {
			t.Fatalf("Next() after KillTree error = %v", err)
		}
		if frame.Type == FrameExit {
			break
		}
	}
}

func TestInitTTYStreamsAndExits(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	session, err := client.Exec(ctx, Request{
		Command: "/bin/sh",
		Args:    []string{"-c", "printf tty-ok; exit 0"},
		TTY:     true,
		Rows:    24,
		Cols:    80,
	})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	defer func() { _ = session.Close() }()

	var output strings.Builder
	for {
		frame, err := session.Next(ctx)
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		if frame.Type == FrameStdout {
			output.Write(frame.Data)
		}
		if frame.Type == FrameExit {
			if frame.Code != 0 {
				t.Fatalf("exit code = %d, want 0", frame.Code)
			}
			break
		}
	}
	if !strings.Contains(output.String(), "tty-ok") {
		t.Fatalf("tty output = %q, want tty-ok", output.String())
	}
}

func TestInitImmediateExitDoesNotLoseTheExitFrame(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	// The loop deliberately exercises a fast-exit race many times. Under the
	// coverage run the worker can be CPU-starved, so allow generous headroom
	// rather than turning host load into a lost-exit-frame failure.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for i := 0; i < 50; i++ {
		session, err := client.Exec(ctx, Request{Command: "/bin/true"})
		if err != nil {
			t.Fatalf("Exec() iteration %d error = %v", i, err)
		}
		for {
			frame, err := session.Next(ctx)
			if err != nil {
				t.Fatalf("Next() iteration %d error = %v", i, err)
			}
			if frame.Type == FrameExit {
				break
			}
		}
		_ = session.Close()
	}
}

func TestInitConcurrentExecSessions(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	// Eight exec sessions are intentionally concurrent; coverage/CI workers can
	// be CPU-starved, so keep the stress but allow headroom.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const workers = 8
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			session, err := client.Exec(ctx, Request{
				Command: "/bin/sh",
				Args:    []string{"-c", "printf ok"},
			})
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = session.Close() }()
			var output strings.Builder
			for {
				frame, err := session.Next(ctx)
				if err != nil {
					errs <- err
					return
				}
				if frame.Type == FrameStdout {
					output.Write(frame.Data)
				}
				if frame.Type == FrameExit {
					if frame.Code != 0 || output.String() != "ok" {
						errs <- errors.New("unexpected exec output or exit")
						return
					}
					errs <- nil
					return
				}
			}
		}()
	}
	for i := 0; i < workers; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent exec error = %v", err)
		}
	}
}

func TestInitInteractiveStdinEcho(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	session, err := client.Exec(ctx, Request{Command: "/bin/cat"})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	defer func() { _ = session.Close() }()
	if err := session.SendStdin(ctx, []byte("hello\n")); err != nil {
		t.Fatalf("SendStdin() error = %v", err)
	}
	if err := session.CloseStdin(ctx); err != nil {
		t.Fatalf("CloseStdin() error = %v", err)
	}
	var output strings.Builder
	for {
		frame, err := session.Next(ctx)
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		if frame.Type == FrameStdout {
			output.Write(frame.Data)
		}
		if frame.Type == FrameExit {
			break
		}
	}
	if !strings.Contains(output.String(), "hello") {
		t.Fatalf("stdin echo output = %q", output.String())
	}
}

func TestInitSignalTerminatesSession(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	session, err := client.Exec(ctx, Request{Command: "/bin/sleep", Args: []string{"30"}})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	defer func() { _ = session.Close() }()
	if err := session.Signal(ctx, "KILL"); err != nil {
		t.Fatalf("Signal() error = %v", err)
	}
	for {
		frame, err := session.Next(ctx)
		if err != nil {
			t.Fatalf("Next() after signal error = %v", err)
		}
		if frame.Type == FrameExit {
			if frame.Code == 0 {
				t.Fatal("signaled session exited with code 0")
			}
			break
		}
	}
}

func TestInitLargeOutputDoesNotDeadlock(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	session, err := client.Exec(ctx, Request{
		Command: "/bin/sh",
		Args:    []string{"-c", "head -c 1048576 /dev/zero"},
	})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	defer func() { _ = session.Close() }()
	var size int
	for {
		frame, err := session.Next(ctx)
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		if frame.Type == FrameStdout {
			size += len(frame.Data)
		}
		if frame.Type == FrameExit {
			break
		}
	}
	if size != 1048576 {
		t.Fatalf("stdout size = %d, want 1048576", size)
	}
}

func TestInitShutdownStopsTheMainProcess(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "init.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ControlSocket: socket, MainShell: "sleep 30"})
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("init socket did not appear")
		}
		time.Sleep(10 * time.Millisecond)
	}
	client := NewClient(socket)
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer shutdownCancel()
	if err := client.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("init did not stop after Shutdown")
	}
}

func TestInitRejectsUnsupportedProtocolVersion(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial init socket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	encoder := json.NewEncoder(conn)
	decoder := json.NewDecoder(conn)
	if err := encoder.Encode(Request{Version: 999, Type: RequestPing}); err != nil {
		t.Fatalf("encode request: %v", err)
	}
	var frame Frame
	if err := decoder.Decode(&frame); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if frame.Type != FrameError || !strings.Contains(frame.Message, "protocol version") {
		t.Fatalf("response = %#v, want a protocol version error", frame)
	}
}

func TestInitExitsWithTheMainProcessStatus(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "init.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ControlSocket: socket, MainShell: "exit 7"})
	}()
	select {
	case err := <-done:
		var exitErr *ExitError
		if !errors.As(err, &exitErr) || exitErr.Code != 7 {
			t.Fatalf("Run() error = %v, want ExitError{Code:7}", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("init did not exit with the main process")
	}
}

func TestBridgeCarriesTheProtocolOverStdio(t *testing.T) {
	_, socket := startTestInit(t, "")
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Bridge(ctx, socket, stdinR, stdoutW)
	}()
	if _, err := io.WriteString(stdinW, `{"version":1,"type":"ping"}`+"\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	decoder := json.NewDecoder(stdoutR)
	var frame Frame
	if err := decoder.Decode(&frame); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if frame.Type != FramePong {
		t.Fatalf("frame = %#v, want pong", frame)
	}
	_ = stdinW.Close()
	_ = stdoutR.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not stop after stdin closed")
	}
}

func TestInitRunsWithoutAMainShell(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "init.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{ControlSocket: socket, MainShell: ""})
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("init socket did not appear")
		}
		time.Sleep(10 * time.Millisecond)
	}
	client := NewClient(socket)
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer pingCancel()
	if err := client.Ping(pingCtx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if err := client.Shutdown(pingCtx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("init with no main did not stop after Shutdown")
	}
}

func TestInitTTYStdinEOFDoesNotHangUpTheTerminal(t *testing.T) {
	_, socket := startTestInit(t, "sleep 120")
	client := NewClient(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	session, err := client.Exec(ctx, Request{Command: "/bin/cat", TTY: true})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	defer func() { _ = session.Close() }()
	if err := session.SendStdin(ctx, []byte("tty-eof-ok\n")); err != nil {
		t.Fatalf("SendStdin() error = %v", err)
	}
	if err := session.CloseStdin(ctx); err != nil {
		t.Fatalf("CloseStdin() error = %v", err)
	}
	var output strings.Builder
	for {
		frame, err := session.Next(ctx)
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		if frame.Type == FrameStdout {
			output.Write(frame.Data)
		}
		if frame.Type == FrameExit {
			if frame.Code != 0 {
				t.Fatalf("exit code = %d, want 0", frame.Code)
			}
			break
		}
	}
	if !strings.Contains(output.String(), "tty-eof-ok") {
		t.Fatalf("TTY output = %q, want stdin echo", output.String())
	}
}
