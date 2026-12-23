//go:build linux

package sandboxinit

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type recvmmsgReviewChild struct {
	listener int
	command  *exec.Cmd
	output   bytes.Buffer
	stderr   bytes.Buffer
	waited   bool
}

func (c *recvmmsgReviewChild) killQuiet() {
	if c.waited || c.command == nil || c.command.Process == nil {
		return
	}
	_ = c.command.Process.Kill()
	_ = c.command.Wait()
	c.waited = true
}

func (c *recvmmsgReviewChild) kill(t *testing.T) {
	t.Helper()
	c.killQuiet()
}

func (c *recvmmsgReviewChild) wait(t *testing.T, timeout time.Duration) string {
	t.Helper()
	if c.waited {
		t.Fatal("helper waited twice")
	}
	done := make(chan error, 1)
	go func() { done <- c.command.Wait() }()
	select {
	case err := <-done:
		c.waited = true
		if err != nil {
			t.Fatalf("helper %v\nstdout=%s\nstderr=%s", err, c.output.String(), c.stderr.String())
		}
	case <-time.After(timeout):
		_ = c.command.Process.Kill()
		waitErr := <-done
		c.waited = true
		t.Fatalf("helper timed out (wait: %v)\nstdout=%s\nstderr=%s", waitErr, c.output.String(), c.stderr.String())
	}
	return c.output.String()
}

// startRecvmmsgReviewChild runs this test binary as a helper that installs an
// egress filter, hands its listener to the parent and receives on targetFD.
func startRecvmmsgReviewChild(t *testing.T, targetFD int, mode string, env map[string]string) *recvmmsgReviewChild {
	t.Helper()
	return startRecvmmsgReviewProcess(t, mode, []int{targetFD}, env)
}

func startRecvmmsgReviewProcess(t *testing.T, mode string, extraFDs []int, env map[string]string) *recvmmsgReviewChild {
	t.Helper()
	handoff, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	parent, child := os.NewFile(uintptr(handoff[0]), "handoff-parent"), os.NewFile(uintptr(handoff[1]), "handoff-child")
	extraFiles := []*os.File{child}
	for _, fd := range extraFDs {
		duplicate, err := unix.Dup(fd)
		if err != nil {
			_ = parent.Close()
			for _, extra := range extraFiles {
				_ = extra.Close()
			}
			t.Fatal(err)
		}
		extraFiles = append(extraFiles, os.NewFile(uintptr(duplicate), fmt.Sprintf("extra-fd-%d", fd)))
	}
	command := exec.Command(os.Args[0], "-test.run=^TestRecvmmsgReviewHelperProcess$")
	command.ExtraFiles = extraFiles
	command.Env = append(os.Environ(), "RECVMMSG_REVIEW_HELPER="+mode)
	for key, value := range env {
		command.Env = append(command.Env, key+"="+value)
	}
	result := &recvmmsgReviewChild{listener: -1, command: command}
	command.Stdout, command.Stderr = &result.output, &result.stderr
	if err := command.Start(); err != nil {
		_ = parent.Close()
		for _, extra := range extraFiles {
			_ = extra.Close()
		}
		t.Fatalf("start recvmmsg helper: %v", err)
	}
	for _, extra := range extraFiles {
		_ = extra.Close()
	}
	if err := waitFD(int(parent.Fd()), unix.POLLIN, 5*time.Second); err != nil {
		_ = parent.Close()
		result.kill(t)
		t.Fatalf("recvmmsg helper listener handoff: %v stdout=%s stderr=%s", err, result.output.String(), result.stderr.String())
	}
	listener, err := receiveListener(parent)
	_ = parent.Close()
	if err != nil {
		result.kill(t)
		t.Fatalf("recvmmsg helper listener: %v stdout=%s stderr=%s", err, result.output.String(), result.stderr.String())
	}
	result.listener = listener
	t.Cleanup(func() {
		result.killQuiet()
		if result.listener >= 0 {
			_ = unix.Close(result.listener)
			result.listener = -1
		}
	})
	return result
}

// recvmmsgReviewEnv is a real supervisor with one mapped loopback UDP socket
// and its own receive worker. The parent drives notifications directly so the
// tests observe handler and worker progress without a full init process.
type recvmmsgReviewEnv struct {
	t          *testing.T
	super      *egressSupervisor
	target     int
	sender     int
	targetAddr unix.Sockaddr
	original   []byte
	closed     bool
}

func newRecvmmsgReviewEnv(t *testing.T) *recvmmsgReviewEnv {
	t.Helper()
	target, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Bind(target, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		_ = unix.Close(target)
		t.Fatal(err)
	}
	targetAddr, err := unix.Getsockname(target)
	if err != nil {
		_ = unix.Close(target)
		t.Fatal(err)
	}
	sender, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(target)
		t.Fatal(err)
	}
	if err := unix.Bind(sender, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		_ = unix.Close(target)
		_ = unix.Close(sender)
		t.Fatal(err)
	}
	senderAddr, err := unix.Getsockname(sender)
	if err != nil {
		_ = unix.Close(target)
		_ = unix.Close(sender)
		t.Fatal(err)
	}
	original, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 443})
	if err != nil {
		_ = unix.Close(target)
		_ = unix.Close(sender)
		t.Fatal(err)
	}
	peer := rawDNSReplySource(senderAddr)
	if len(peer) == 0 {
		_ = unix.Close(target)
		_ = unix.Close(sender)
		t.Fatal("no raw peer source for loopback sender")
	}
	q, err := newRecvWorker()
	if err != nil {
		_ = unix.Close(target)
		_ = unix.Close(sender)
		t.Fatal(err)
	}
	super := &egressSupervisor{
		mode:           EgressModeEnforce,
		sandboxID:      "sandbox-1",
		logger:         nil,
		dnsSockets:     make(map[uint64]dnsSocketDestination),
		receives:       q,
		connectTimeout: 10 * time.Second,
	}
	if err := super.rememberSocketDestination(target, original, peer); err != nil {
		q.close()
		_ = unix.Close(target)
		_ = unix.Close(sender)
		t.Fatal(err)
	}
	env := &recvmmsgReviewEnv{t: t, super: super, target: target, sender: sender, targetAddr: targetAddr, original: original}
	t.Cleanup(env.close)
	return env
}

func (e *recvmmsgReviewEnv) close() {
	if e.closed {
		return
	}
	e.closed = true
	if e.super != nil {
		if e.super.receives != nil {
			e.super.receives.close()
		}
		if e.super.dns != nil {
			e.super.dns.close()
		}
		e.super = nil
	}
	if e.target >= 0 {
		_ = unix.Close(e.target)
		e.target = -1
	}
	if e.sender >= 0 {
		_ = unix.Close(e.sender)
		e.sender = -1
	}
}

func (e *recvmmsgReviewEnv) send(payloads ...string) {
	e.t.Helper()
	for _, payload := range payloads {
		if err := unix.Sendto(e.sender, []byte(payload), 0, e.targetAddr); err != nil {
			e.t.Fatalf("send datagram %q: %v", payload, err)
		}
	}
}

func (e *recvmmsgReviewEnv) startCall(count, flags, timeoutMs int) *recvmmsgReviewChild {
	e.t.Helper()
	return startRecvmmsgReviewChild(e.t, e.target, "call", map[string]string{
		"RECVMMSG_REVIEW_COUNT":      strconv.Itoa(count),
		"RECVMMSG_REVIEW_FLAGS":      strconv.Itoa(flags),
		"RECVMMSG_REVIEW_TIMEOUT_MS": strconv.Itoa(timeoutMs),
	})
}

func receiveRecvmmsgReviewNotification(t *testing.T, listener int) seccompNotif {
	t.Helper()
	return receiveRecvmmsgReviewNotificationNR(t, listener, int32(unix.SYS_RECVMMSG))
}

func receiveRecvmmsgReviewNotificationNR(t *testing.T, listener int, wantNR int32) seccompNotif {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("no recvmmsg notification arrived")
		}
		if err := waitFD(listener, unix.POLLIN, remaining); err != nil {
			t.Fatalf("wait for recvmmsg notification: %v", err)
		}
		var request seccompNotif
		if err := ioctlNotifRecv(listener, &request); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			t.Fatalf("receive recvmmsg notification: %v", err)
		}
		if request.Data.NR == wantNR {
			return request
		}
		// A helper's startup should not notify these syscalls, but keep the
		// listener moving if an implementation introduces one.
		replyContinue(listener, request.ID)
	}
}

func handleRecvmmsgNotification(t *testing.T, super *egressSupervisor, listener int, request *seccompNotif, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		super.handleNotification(listener, request, "session-1", "marker-1")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("recvmmsg notification handler blocked the serving loop")
	}
}

func recvmmsgReviewOutput(t *testing.T, output, prefix string) map[string]string {
	t.Helper()
	values := make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || !strings.HasPrefix(key, prefix) {
			continue
		}
		values[strings.TrimPrefix(key, prefix)] = value
	}
	return values
}

func TestRecvmmsgAsyncCallSemantics(t *testing.T) {
	requireEnforceSupport(t)
	cases := []struct {
		name       string
		send       []string
		count      int
		flags      int
		timeoutMs  int
		wantErrno  unix.Errno
		wantCount  int
		wantSource string
	}{
		{
			name:       "restored-source",
			send:       []string{"hello"},
			count:      1,
			flags:      0,
			timeoutMs:  2000,
			wantCount:  1,
			wantSource: "203.0.113.9:443",
		},
		{
			name:       "partial-timeout",
			send:       []string{"one"},
			count:      4,
			flags:      0,
			timeoutMs:  150,
			wantCount:  1,
			wantSource: "203.0.113.9:443",
		},
		{
			name:      "timeout-eagain",
			count:     1,
			flags:     0,
			timeoutMs: 100,
			wantErrno: unix.EAGAIN,
		},
		{
			name:      "nonblocking-eagain",
			count:     1,
			flags:     unix.MSG_DONTWAIT,
			timeoutMs: -1,
			wantErrno: unix.EAGAIN,
		},
		{
			name:       "wait-for-one",
			send:       []string{"one"},
			count:      4,
			flags:      unix.MSG_WAITFORONE,
			timeoutMs:  2000,
			wantCount:  1,
			wantSource: "203.0.113.9:443",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newRecvmmsgReviewEnv(t)
			if len(tc.send) > 0 {
				env.send(tc.send...)
			}
			child := env.startCall(tc.count, tc.flags, tc.timeoutMs)
			request := receiveRecvmmsgReviewNotification(t, child.listener)
			handleRecvmmsgNotification(t, env.super, child.listener, &request, 2*time.Second)
			output := child.wait(t, 5*time.Second)
			values := recvmmsgReviewOutput(t, output, "recvmmsg-")
			if tc.wantErrno != 0 {
				got, err := strconv.Atoi(values["errno"])
				if err != nil || unix.Errno(got) != tc.wantErrno {
					t.Fatalf("helper output = %q, want errno %v", output, tc.wantErrno)
				}
				return
			}
			count, err := strconv.Atoi(values["count"])
			if err != nil || count != tc.wantCount {
				t.Fatalf("helper output = %q, want count %d", output, tc.wantCount)
			}
			for index, payload := range tc.send[:tc.wantCount] {
				if got := values[fmt.Sprintf("payload-%d", index)]; got != payload {
					t.Fatalf("payload %d = %q, want %q", index, got, payload)
				}
				if got := values[fmt.Sprintf("from-%d", index)]; got != tc.wantSource {
					t.Fatalf("source %d = %q, want %q", index, got, tc.wantSource)
				}
				if got := values[fmt.Sprintf("namelen-%d", index)]; got != strconv.Itoa(len(env.original)) {
					t.Fatalf("name length %d = %q, want %d", index, got, len(env.original))
				}
				if got := values[fmt.Sprintf("msglen-%d", index)]; got != strconv.Itoa(len(payload)) {
					t.Fatalf("message length %d = %q, want %d", index, got, len(payload))
				}
			}
		})
	}
}

// A MSG_PEEK batch leaves both a retained packet and a kernel datagram in
// place; the following consuming call receives the same data and the third
// nonblocking call observes the empty queue.
func TestRecvmmsgPeekPreservesDatagram(t *testing.T) {
	requireEnforceSupport(t)
	env := newRecvmmsgReviewEnv(t)
	env.send("peek-data")
	child := startRecvmmsgReviewChild(t, env.target, "peek-sequence", nil)
	for phase := 0; phase < 3; phase++ {
		request := receiveRecvmmsgReviewNotification(t, child.listener)
		handleRecvmmsgNotification(t, env.super, child.listener, &request, 2*time.Second)
	}
	output := child.wait(t, 5*time.Second)
	peek := recvmmsgReviewOutput(t, output, "peek-")
	consume := recvmmsgReviewOutput(t, output, "consume-")
	empty := recvmmsgReviewOutput(t, output, "empty-")
	for _, phase := range []struct {
		name   string
		values map[string]string
	}{
		{"peek", peek},
		{"consume", consume},
	} {
		if phase.values["count"] != "1" || phase.values["payload-0"] != "peek-data" ||
			phase.values["from-0"] != "203.0.113.9:443" || phase.values["namelen-0"] != strconv.Itoa(len(env.original)) {
			t.Fatalf("%s output = %q", phase.name, output)
		}
	}
	if empty["errno"] != strconv.Itoa(int(unix.EAGAIN)) {
		t.Fatalf("nonblocking after peek+consume output = %q, want EAGAIN", output)
	}
	// The consuming call removed the only datagram from the kernel queue.
	probe := make([]byte, 64)
	if _, _, err := unix.Recvfrom(env.target, probe, unix.MSG_DONTWAIT); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("datagram remained after consuming receive: %v", err)
	}
}

// TestRecvmmsgCanceledBatchReplay cancels a blocking batch after it consumed
// two datagrams, then replays them to a different exec listener on the same
// socket with source restoration intact.
func TestRecvmmsgCanceledBatchReplay(t *testing.T) {
	requireEnforceSupport(t)
	env := newRecvmmsgReviewEnv(t)
	env.send("r-one", "r-two")

	first := env.startCall(3, 0, 10000)
	firstRequest := receiveRecvmmsgReviewNotification(t, first.listener)
	handleRecvmmsgNotification(t, env.super, first.listener, &firstRequest, 2*time.Second)
	// The batch consumed both datagrams and is waiting for a third. Peeking
	// the kernel queue confirms the test-side observation without consuming.
	deadline := time.Now().Add(3 * time.Second)
	for {
		probe := make([]byte, 64)
		_, _, err := unix.Recvfrom(env.target, probe, unix.MSG_PEEK|unix.MSG_DONTWAIT)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("blocking recvmmsg did not consume the queued datagrams: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if slots := len(env.super.receives.slots); slots != 1 {
		t.Fatalf("pending recvmmsg slots = %d, want 1", slots)
	}

	first.kill(t)
	// The canceled notification invalidates; the next listener replays the
	// retained datagrams rather than losing them with the killed process.
	deadline = time.Now().Add(3 * time.Second)
	for notificationIDValid(first.listener, firstRequest.ID) {
		if time.Now().After(deadline) {
			t.Fatal("killed helper notification stayed valid")
		}
		time.Sleep(time.Millisecond)
	}
	// Wait until the canceled batch has released its pending slot and retained
	// its datagrams before the next listener peeks at them.
	for len(env.super.receives.slots) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("canceled recvmmsg request was not released")
		}
		time.Sleep(time.Millisecond)
	}

	// MSG_PEEK observes the retained head without consuming it.
	peek := env.startCall(1, unix.MSG_PEEK, 2000)
	peekRequest := receiveRecvmmsgReviewNotification(t, peek.listener)
	handleRecvmmsgNotification(t, env.super, peek.listener, &peekRequest, 2*time.Second)
	peekOutput := peek.wait(t, 5*time.Second)
	peekValues := recvmmsgReviewOutput(t, peekOutput, "recvmmsg-")
	if peekValues["count"] != "1" || peekValues["payload-0"] != "r-one" || peekValues["from-0"] != "203.0.113.9:443" {
		t.Fatalf("retained peek output = %q, want r-one with restored source", peekOutput)
	}

	// A later datagram is still received from the kernel after the retained
	// prefix, preserving stream order across both sources.
	env.send("r-three")
	second := env.startCall(3, 0, 2000)
	secondRequest := receiveRecvmmsgReviewNotification(t, second.listener)
	handleRecvmmsgNotification(t, env.super, second.listener, &secondRequest, 2*time.Second)
	output := second.wait(t, 5*time.Second)
	values := recvmmsgReviewOutput(t, output, "recvmmsg-")
	if values["count"] != "3" {
		t.Fatalf("replayed batch output = %q, want count 3", output)
	}
	for index, payload := range []string{"r-one", "r-two", "r-three"} {
		if got := values[fmt.Sprintf("payload-%d", index)]; got != payload {
			t.Fatalf("replayed payload %d = %q, want %q", index, got, payload)
		}
		if got := values[fmt.Sprintf("from-%d", index)]; got != "203.0.113.9:443" {
			t.Fatalf("replayed source %d = %q", index, got)
		}
	}
	// Replay came from the supervisor's retention cache, not a second kernel
	// delivery of the consumed datagrams.
	probe := make([]byte, 64)
	if _, _, err := unix.Recvfrom(env.target, probe, unix.MSG_DONTWAIT); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("kernel queue was not empty after replay: %v", err)
	}
}

// TestRecvmsgCanceledPacketReplayedByRecvmmsg keeps a packet consumed by a
// canceled recvmsg in the shared recovery cache, then verifies that recvmmsg
// MSG_PEEK observes it without consuming and that a following batch replays it
// ahead of a new kernel datagram with stream order and source restoration.
func TestRecvmsgCanceledPacketReplayedByRecvmmsg(t *testing.T) {
	requireEnforceSupport(t)
	env := newRecvmmsgReviewEnv(t)
	env.send("first")

	fd, err := unix.Dup(env.target)
	if err != nil {
		t.Fatal(err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(env.target, &stat); err != nil {
		_ = unix.Close(fd)
		t.Fatal(err)
	}
	packet, err := readDNSRecvmsgPacket(fd, 0)
	if err != nil {
		_ = unix.Close(fd)
		t.Fatal(err)
	}
	// Model a recvmsg that consumed the datagram after its notification was
	// canceled: the reply cannot be sent and the packet must be retained.
	recvmsg := &dnsRecvmsg{
		request:    seccompNotif{ID: 0},
		listenerFD: -1,
		fd:         fd,
		inode:      stat.Ino,
	}
	if retained := recvmsg.complete(packet, nil, nil, 0, 0); retained != packet {
		t.Fatal("canceled recvmsg dropped the consumed packet")
	}
	w := &recvWorker{
		retained: newRecvPacketCache(),
		payload:  make([]byte, egressDatagramLimit),
		control:  make([]byte, egressControlDataLimit),
	}
	defer w.retained.close()
	recvmsg.retainPacket(w, packet)
	if w.retained.peek(stat.Ino) != packet {
		t.Fatal("recvmsg did not retain the packet in the shared cache")
	}
	env.send("second")

	peek := env.startCall(1, unix.MSG_PEEK, 2000)
	peekOutput := attemptRecvmmsgCall(t, env, w, peek, 5*time.Second)
	peekValues := recvmmsgReviewOutput(t, peekOutput, "recvmmsg-")
	if peekValues["count"] != "1" || peekValues["payload-0"] != "first" ||
		peekValues["from-0"] != "203.0.113.9:443" ||
		peekValues["namelen-0"] != strconv.Itoa(len(env.original)) {
		t.Fatalf("retained MSG_PEEK output = %q", peekOutput)
	}
	if w.retained.peek(stat.Ino) != packet {
		t.Fatal("recvmmsg MSG_PEEK consumed the retained packet")
	}

	batch := env.startCall(2, 0, 2000)
	output := attemptRecvmmsgCall(t, env, w, batch, 5*time.Second)
	values := recvmmsgReviewOutput(t, output, "recvmmsg-")
	if values["count"] != "2" {
		t.Fatalf("cross-API replay output = %q, want count 2", output)
	}
	for index, payload := range []string{"first", "second"} {
		if got := values[fmt.Sprintf("payload-%d", index)]; got != payload {
			t.Fatalf("replayed payload %d = %q, want %q", index, got, payload)
		}
		if got := values[fmt.Sprintf("from-%d", index)]; got != "203.0.113.9:443" {
			t.Fatalf("replayed source %d = %q, want restored source", index, got)
		}
		if got := values[fmt.Sprintf("msglen-%d", index)]; got != strconv.Itoa(len(payload)) {
			t.Fatalf("replayed message length %d = %q, want %d", index, got, len(payload))
		}
	}
	if !w.retained.empty() {
		t.Fatal("replayed packets remained in the retention cache")
	}
	probe := make([]byte, 64)
	if _, _, err := unix.Recvfrom(env.target, probe, unix.MSG_DONTWAIT); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("kernel queue was not empty after cross-API replay: %v", err)
	}
}

// attemptRecvmmsgCall prepares a real recvmmsg notification and runs it
// directly against w so the shared cache and delivery path can be exercised
// without another supervisor worker. The child reports the syscall result.
func attemptRecvmmsgCall(t *testing.T, env *recvmmsgReviewEnv, w *recvWorker, child *recvmmsgReviewChild, timeout time.Duration) string {
	t.Helper()
	request := receiveRecvmmsgReviewNotification(t, child.listener)
	receive := env.super.prepareRecvmmsg(child.listener, &request)
	if receive == nil {
		t.Fatal("recvmmsg notification did not prepare an emulated call")
	}
	defer receive.close()
	if !receive.recvAttempt(w, time.Now()) {
		t.Fatal("ready recvmmsg call did not finish in one attempt")
	}
	return child.wait(t, timeout)
}

// TestRecvmmsgCanceledBatchReplayedByRecvmsg cancels a blocking batch after it
// consumed two datagrams, then verifies that recvmsg MSG_PEEK sees the retained
// head without consuming and that two subsequent recvmsg calls replay the batch
// in order with source restoration.
func TestRecvmmsgCanceledBatchReplayedByRecvmsg(t *testing.T) {
	requireEnforceSupport(t)
	env := newRecvmmsgReviewEnv(t)
	if err := unix.SetsockoptInt(env.target, unix.SOL_SOCKET, unix.SO_TIMESTAMP, 1); err != nil {
		t.Fatal(err)
	}
	firstPayload := "dns-one-" + strings.Repeat("a", 96-len("dns-one-"))
	secondPayload := "dns-two-" + strings.Repeat("b", 96-len("dns-two-"))
	env.send(firstPayload, secondPayload)

	first := env.startCall(3, 0, 10000)
	firstRequest := receiveRecvmmsgReviewNotification(t, first.listener)
	handleRecvmmsgNotification(t, env.super, first.listener, &firstRequest, 2*time.Second)
	deadline := time.Now().Add(3 * time.Second)
	for {
		probe := make([]byte, 64)
		_, _, err := unix.Recvfrom(env.target, probe, unix.MSG_PEEK|unix.MSG_DONTWAIT)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("blocking recvmmsg did not consume the queued datagrams: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	first.kill(t)
	for notificationIDValid(first.listener, firstRequest.ID) {
		if time.Now().After(deadline) {
			t.Fatal("killed helper notification stayed valid")
		}
		time.Sleep(time.Millisecond)
	}
	for len(env.super.receives.slots) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("canceled recvmmsg batch was not released")
		}
		time.Sleep(time.Millisecond)
	}

	t.Setenv("DNS_RECVMSG_REVIEW_SOURCE", "203.0.113.9:443")
	t.Setenv("DNS_RECVMSG_REVIEW_PEEK", "1")
	peek := runCrossRecvmsgCall(t, env)
	if payload, from, oobn := decodeCrossRecvmsgOutput(t, peek); payload != firstPayload || from != "203.0.113.9:443" || oobn == 0 {
		t.Fatalf("recvmsg MSG_PEEK payload=%q from=%q oobn=%d, want retained head %q, restored source, and ancillary data", payload, from, oobn, firstPayload)
	}

	t.Setenv("DNS_RECVMSG_REVIEW_PEEK", "0")
	for _, want := range []string{firstPayload, secondPayload} {
		output := runCrossRecvmsgCall(t, env)
		payload, from, oobn := decodeCrossRecvmsgOutput(t, output)
		if payload != want || from != "203.0.113.9:443" || oobn == 0 {
			t.Fatalf("cross-API replay payload=%q from=%q oobn=%d, want %q with restored source and ancillary data", payload, from, oobn, want)
		}
	}
	probe := make([]byte, 64)
	if _, _, err := unix.Recvfrom(env.target, probe, unix.MSG_DONTWAIT); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("kernel queue was not empty after recvmsg replay: %v", err)
	}
}

func runCrossRecvmsgCall(t *testing.T, env *recvmmsgReviewEnv) string {
	t.Helper()
	helper := startDNSRecvmsgReviewHelper(t, env.target, "cross-recvmsg")
	request := receiveDNSRecvmsgReview(t, helper.listener)
	handleRecvmmsgNotification(t, env.super, helper.listener, &request, 2*time.Second)
	output, err := helper.outputAndWait()
	if err != nil || !strings.Contains(output, "replay-ok") {
		t.Fatalf("replayed recvmsg: %v %s", err, output)
	}
	return output
}

func decodeCrossRecvmsgOutput(t *testing.T, output string) (payload, from string, oobn int) {
	t.Helper()
	values := recvmmsgReviewOutput(t, output, "recvmsg-")
	if values["payload"] == "" || values["from"] == "" {
		t.Fatalf("recvmsg helper output = %q, want payload and source", output)
	}
	oobn, err := strconv.Atoi(values["oobn"])
	if err != nil {
		t.Fatalf("recvmsg helper oobn in %q: %v", output, err)
	}
	return values["payload"], values["from"], oobn
}

// TestRecvmmsgNotificationHandlerDoesNotBlock keeps one listener blocked on a
// pending recvmmsg batch while a second process inheriting that listener
// completes a receive on the same listener. The first batch must remain in the
// worker's pending set, not stall the serving loop.
func TestRecvmmsgNotificationHandlerDoesNotBlock(t *testing.T) {
	requireEnforceSupport(t)
	env := newRecvmmsgReviewEnv(t)
	fastPair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = unix.Close(fastPair[0])
		_ = unix.Close(fastPair[1])
	})
	syncPair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if syncPair[0] >= 0 {
			_ = unix.Close(syncPair[0])
			syncPair[0] = -1
		}
		if syncPair[1] >= 0 {
			_ = unix.Close(syncPair[1])
			syncPair[1] = -1
		}
	})
	if _, err := unix.Write(fastPair[0], []byte("fast-data")); err != nil {
		t.Fatal(err)
	}
	resultPath := t.TempDir() + "/result"
	first := startRecvmmsgReviewProcess(t, "serve-parent", []int{env.target, fastPair[1], syncPair[1]}, map[string]string{
		"RECVMMSG_REVIEW_COUNT":      "2",
		"RECVMMSG_REVIEW_TIMEOUT_MS": "10000",
		"RECVMMSG_REVIEW_RESULT":     resultPath,
	})
	_ = unix.Close(syncPair[1])
	syncPair[1] = -1

	firstRequest := receiveRecvmmsgReviewNotification(t, first.listener)
	if got := threadGroupID(int(firstRequest.PID)); got != first.command.Process.Pid {
		t.Fatalf("first notification pid %d belongs to tgid %d, want helper %d", firstRequest.PID, got, first.command.Process.Pid)
	}
	handleRecvmmsgNotification(t, env.super, first.listener, &firstRequest, 2*time.Second)
	if slots := len(env.super.receives.slots); slots != 1 {
		t.Fatalf("blocking recvmmsg pending slots = %d, want 1 (request did not reach the worker)", slots)
	}

	// Release the exec'd child, which inherited the same filter and listener.
	if _, err := unix.Write(syncPair[0], []byte{1}); err != nil {
		t.Fatal(err)
	}
	secondRequest := receiveRecvmmsgReviewNotificationNR(t, first.listener, int32(unix.SYS_SENDMSG))
	if secondRequest.ID == firstRequest.ID || threadGroupID(int(secondRequest.PID)) == first.command.Process.Pid {
		t.Fatalf("second notification = %+v, want the exec'd child's sendmsg", secondRequest)
	}
	handleRecvmmsgNotification(t, env.super, first.listener, &secondRequest, 2*time.Second)
	result := waitRecvmmsgReviewResult(t, resultPath, 5*time.Second)
	if !strings.Contains(result, "client-send-ok\n") {
		t.Fatalf("exec'd child result = %q, want a completed sendmsg", result)
	}
	received := make([]byte, 32)
	n, err := unix.Read(fastPair[0], received)
	if err != nil || string(received[:n]) != "fast-data" {
		t.Fatalf("fast socketpair received %q err=%v, want fast-data", received[:max(n, 0)], err)
	}
	// The first helper is still blocked in its intercepted recvmmsg while the
	// second notification was served.
	if err := unix.Kill(first.command.Process.Pid, 0); err != nil {
		t.Fatalf("blocking helper exited: %v", err)
	}
	if nr := procSyscallNR(t, int(firstRequest.PID)); nr != int32(unix.SYS_RECVMMSG) {
		t.Fatalf("blocking helper syscall = %d, want recvmmsg %d", nr, unix.SYS_RECVMMSG)
	}
	first.kill(t)
}

// TestRecvmmsgPrepareFallbackLimits checks that unsupported batch shapes hand
// the syscall back to the kernel instead of partially emulating it.
func TestRecvmmsgPrepareFallbackLimits(t *testing.T) {
	requireEnforceSupport(t)
	env := newRecvmmsgReviewEnv(t)
	notification := func(args [6]uint64) *seccompNotif {
		return &seccompNotif{
			PID:  uint32(os.Getpid()),
			Data: seccompData{NR: int32(unix.SYS_RECVMMSG), Args: args},
		}
	}
	invalidLayout := newRecvmmsgTestLayout(1, 16, 28, 0)
	invalidLayout.headers[0].Msg.Iovlen = 0
	t.Cleanup(func() { runtime.KeepAlive(invalidLayout) })
	cases := []struct {
		name string
		args [6]uint64
	}{
		{"zero count", [6]uint64{uint64(env.target), uint64(invalidLayout.base()), 0, 0, 0, 0}},
		{"count over limit", [6]uint64{uint64(env.target), uint64(invalidLayout.base()), egressRecvmmsgBatchLimit + 1, 0, 0, 0}},
		{"zero base", [6]uint64{uint64(env.target), 0, 1, 0, 0, 0}},
		{"error queue", [6]uint64{uint64(env.target), uint64(invalidLayout.base()), 1, unix.MSG_ERRQUEUE, 0, 0}},
		{"unmapped socket", [6]uint64{uint64(env.sender), uint64(invalidLayout.base()), 1, 0, 0, 0}},
		{"invalid layout", [6]uint64{uint64(env.target), uint64(invalidLayout.base()), 1, 0, 0, 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if request := env.super.prepareRecvmmsg(-1, notification(tc.args)); request != nil {
				request.close()
				t.Fatal("unsupported recvmmsg shape was emulated")
			}
		})
	}
}

func waitRecvmmsgReviewResult(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.HasSuffix(string(data), "\n") &&
			(strings.Contains(string(data), "client-send-ok\n") || strings.Contains(string(data), "client-error:")) {
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("exec'd child result file %s: %v %q", path, err, data)
		}
		time.Sleep(time.Millisecond)
	}
}

func procSyscallNR(t *testing.T, tid int) int32 {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/syscall", tid))
	if err != nil {
		t.Fatalf("read syscall of %d: %v", tid, err)
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		t.Fatalf("empty syscall state for %d", tid)
	}
	nr, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatalf("syscall state %q: %v", data, err)
	}
	return int32(nr)
}

func TestRecvmmsgReviewHelperProcess(t *testing.T) {
	mode := os.Getenv("RECVMMSG_REVIEW_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "call", "peek-sequence":
		runRecvmmsgReviewCallHelper(t, mode)
	case "serve-parent":
		runRecvmmsgReviewServeParentHelper(t)
	case "exec-client":
		runRecvmmsgReviewExecClientHelper(t)
	default:
		t.Fatalf("unknown recvmmsg review helper mode %q", mode)
	}
}

func recvmmsgReviewInstallFilter(t *testing.T, handoffFD int) {
	t.Helper()
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	listener, err := installEgressFilter(false)
	if err != nil {
		t.Fatal(err)
	}
	handoff := os.NewFile(uintptr(handoffFD), "handoff")
	if err := sendListener(handoff, listener); err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(listener)
	_ = handoff.Close()
}

func runRecvmmsgReviewCallHelper(t *testing.T, mode string) {
	t.Helper()
	recvmmsgReviewInstallFilter(t, 3)
	socket := os.NewFile(4, "recvmmsg-target")
	if socket == nil {
		t.Fatal("missing recvmmsg target socket")
	}
	defer func() { _ = socket.Close() }()
	switch mode {
	case "peek-sequence":
		steps := []struct {
			prefix  string
			flags   int
			timeout *unix.Timespec
		}{
			{"peek", unix.MSG_PEEK, &unix.Timespec{Sec: 2}},
			{"consume", 0, &unix.Timespec{Sec: 2}},
			{"empty", unix.MSG_DONTWAIT, nil},
		}
		for _, step := range steps {
			n, results, err := recvTestmmsg(int(socket.Fd()), 1, step.flags, step.timeout)
			reportRecvmmsgReviewResult(step.prefix, n, results, err)
		}
	default:
		count := recvmmsgReviewEnvInt("RECVMMSG_REVIEW_COUNT", 1)
		flags := recvmmsgReviewEnvInt("RECVMMSG_REVIEW_FLAGS", 0)
		timeoutMs := recvmmsgReviewEnvInt("RECVMMSG_REVIEW_TIMEOUT_MS", -1)
		var timeout *unix.Timespec
		if timeoutMs >= 0 {
			ts := unix.NsecToTimespec(int64(timeoutMs) * int64(time.Millisecond))
			timeout = &ts
		}
		n, results, err := recvTestmmsg(int(socket.Fd()), count, flags, timeout)
		reportRecvmmsgReviewResult("recvmmsg", n, results, err)
	}
}

func reportRecvmmsgReviewResult(prefix string, count int, results []recvTestmmsgResult, err error) {
	if err != nil {
		fmt.Printf("%s-error:%v\n", prefix, err)
		var errno unix.Errno
		if errors.As(err, &errno) {
			fmt.Printf("%s-errno:%d\n", prefix, int(errno))
		}
		return
	}
	fmt.Printf("%s-count:%d\n", prefix, count)
	for index, result := range results {
		fmt.Printf("%s-from-%d:%s\n", prefix, index, udpHelperSockaddr(result.from))
		fmt.Printf("%s-namelen-%d:%d\n", prefix, index, result.nameLen)
		fmt.Printf("%s-msglen-%d:%d\n", prefix, index, result.msgLen)
		fmt.Printf("%s-flags-%d:%d\n", prefix, index, result.flags)
		fmt.Printf("%s-payload-%d:%s\n", prefix, index, result.payload)
	}
}

func recvmmsgReviewEnvInt(key string, fallback int) int {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		panic(fmt.Sprintf("invalid %s=%q: %v", key, value, err))
	}
	return parsed
}

func runRecvmmsgReviewServeParentHelper(t *testing.T) {
	t.Helper()
	recvmmsgReviewInstallFilter(t, 3)
	blocked := os.NewFile(4, "blocked-target")
	fast := os.NewFile(5, "fast-target")
	syncFile := os.NewFile(6, "sync")
	if blocked == nil || fast == nil || syncFile == nil {
		t.Fatal("missing serve-parent descriptors")
	}
	defer func() { _ = blocked.Close() }()
	client := exec.Command(os.Args[0], "-test.run=^TestRecvmmsgReviewHelperProcess$")
	client.ExtraFiles = []*os.File{fast, syncFile}
	client.Env = make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "RECVMMSG_REVIEW_HELPER=") {
			client.Env = append(client.Env, entry)
		}
	}
	client.Env = append(client.Env, "RECVMMSG_REVIEW_HELPER=exec-client")
	// If the parent test is killed on a handler regression, the exec'd child
	// must not remain blocked on its synchronization pipe.
	client.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: unix.SIGKILL}
	client.Stdout, client.Stderr = os.Stdout, os.Stderr
	if err := client.Start(); err != nil {
		t.Fatalf("start exec-client: %v", err)
	}
	_ = fast.Close()
	_ = syncFile.Close()
	count := recvmmsgReviewEnvInt("RECVMMSG_REVIEW_COUNT", 2)
	timeoutMs := recvmmsgReviewEnvInt("RECVMMSG_REVIEW_TIMEOUT_MS", 10000)
	ts := unix.NsecToTimespec(int64(timeoutMs) * int64(time.Millisecond))
	_, _, err := recvTestmmsg(int(blocked.Fd()), count, 0, &ts)
	// The parent kills this helper while its blocking batch is pending; any
	// return is reported so an unexpected completion is visible in its output.
	fmt.Printf("serve-parent-returned:%v\n", err)
}

func runRecvmmsgReviewExecClientHelper(t *testing.T) {
	t.Helper()
	fast := os.NewFile(3, "fast-target")
	syncFile := os.NewFile(4, "sync")
	if fast == nil || syncFile == nil {
		t.Fatal("missing exec-client descriptors")
	}
	defer func() { _ = fast.Close(); _ = syncFile.Close() }()
	var ready [1]byte
	if _, err := syncFile.Read(ready[:]); err != nil {
		t.Fatalf("read sync: %v", err)
	}
	var output strings.Builder
	if _, err := unix.SendmsgN(int(fast.Fd()), []byte("fast-data"), nil, nil, 0); err != nil {
		fmt.Fprintf(&output, "client-error:%v\n", err)
	} else {
		fmt.Fprint(&output, "client-send-ok\n")
	}
	if path := os.Getenv("RECVMMSG_REVIEW_RESULT"); path != "" {
		if err := os.WriteFile(path, []byte(output.String()), 0o600); err != nil {
			t.Fatalf("write result: %v", err)
		}
	}
	fmt.Print(output.String())
}
