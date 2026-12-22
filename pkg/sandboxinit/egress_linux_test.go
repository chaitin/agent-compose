//go:build linux

package sandboxinit

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
)

// TestMain lets this test binary act as the init trampoline. The production
// entry point lives in cmd/ac-init, but the host tests run the init server
// in-process, so os.Executable() is this test binary; intercept the internal
// flag before the testing package parses its own flags.
func TestMain(m *testing.M) {
	if index := execChildIndex(os.Args); index >= 0 {
		args := os.Args[index+1:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		if err := RunExecChild(args); err != nil {
			fmt.Fprintln(os.Stderr, "sandbox init exec child failed:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func execChildIndex(args []string) int {
	for index, arg := range args {
		if arg == "--exec-child" {
			return index
		}
	}
	return -1
}

func TestEgressFilterProgram(t *testing.T) {
	const arch = uint32(0x1234)
	syscalls := egressFilterSyscalls{
		Connect:      42,
		IOUringSetup: 43,
		Sendto:       44,
		Sendmsg:      45,
		Sendmmsg:     49,
		Recvfrom:     46,
		Getpeername:  47,
		Recvmsg:      48,
		Recvmmsg:     50,
	}
	notify := uint32(unix.SECCOMP_RET_USER_NOTIF)
	allow := uint32(unix.SECCOMP_RET_ALLOW)
	program := buildEgressFilter(arch, syscalls)
	if len(program) != 27 {
		t.Fatalf("filter length = %d, want 27", len(program))
	}
	cases := []struct {
		name string
		nr   int32
		args [6]uint64
		want uint32
	}{
		{name: "connect", nr: 42, want: notify},
		{name: "io_uring_setup", nr: 43, want: uint32(unix.SECCOMP_RET_ERRNO) | uint32(unix.EPERM)},
		{name: "sendmsg", nr: 45, want: notify},
		{name: "sendmmsg", nr: 49, want: notify},
		{name: "recvfrom", nr: 46, want: notify},
		{name: "getpeername", nr: 47, want: notify},
		{name: "recvmsg", nr: 48, want: notify},
		{name: "recvmmsg", nr: 50, want: notify},
		{name: "sendto without destination", nr: 44, want: allow},
		{name: "sendto with destination", nr: 44, args: [6]uint64{0, 0, 0, 0, 0x1000, 0}, want: notify},
		{name: "sendto with high-word destination", nr: 44, args: [6]uint64{0, 0, 0, 0, 1 << 32, 0}, want: notify},
		{name: "unrelated syscall", nr: 1, want: allow},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			action := seccompFilterAction(program, seccompData{NR: test.nr, Arch: arch, Args: test.args})
			if action != test.want {
				t.Fatalf("action = %#x, want %#x", action, test.want)
			}
		})
	}
	if action := seccompFilterAction(program, seccompData{NR: 42, Arch: arch + 1}); action != uint32(unix.SECCOMP_RET_KILL_PROCESS) {
		t.Fatalf("architecture mismatch action = %#x, want SECCOMP_RET_KILL_PROCESS", action)
	}

	// The legacy SCM_RIGHTS handoff omits sendmmsg from the filter: notifying
	// the handoff's own sendmmsg would deadlock before init has the listener.
	legacy := buildEgressFilter(arch, egressFilterSyscalls{Connect: 42, IOUringSetup: 43, Sendto: 44, Sendmsg: 45, Recvfrom: 46, Getpeername: 47, Recvmsg: 48, Recvmmsg: 50})
	if len(legacy) != 25 {
		t.Fatalf("legacy filter length = %d, want 25", len(legacy))
	}
	if action := seccompFilterAction(legacy, seccompData{NR: 49, Arch: arch}); action != allow {
		t.Fatalf("legacy sendmmsg action = %#x, want allow", action)
	}
	if action := seccompFilterAction(legacy, seccompData{NR: 45, Arch: arch}); action != notify {
		t.Fatalf("legacy sendmsg action = %#x, want user notification", action)
	}
	if action := seccompFilterAction(legacy, seccompData{NR: 50, Arch: arch}); action != notify {
		t.Fatalf("legacy recvmmsg action = %#x, want user notification", action)
	}
}

// seccompFilterAction runs the classic BPF subset buildEgressFilter emits.
func seccompFilterAction(program []unix.SockFilter, data seccompData) uint32 {
	buffer := make([]byte, 64)
	binary.NativeEndian.PutUint32(buffer[seccompDataNR:], uint32(data.NR))
	binary.NativeEndian.PutUint32(buffer[seccompDataArch:], data.Arch)
	for index, argument := range data.Args {
		binary.NativeEndian.PutUint64(buffer[seccompDataArgs+index*8:], argument)
	}
	var accumulator uint32
	for pc := 0; pc < len(program); pc++ {
		instruction := program[pc]
		switch instruction.Code {
		case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
			accumulator = binary.NativeEndian.Uint32(buffer[instruction.K:])
		case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K:
			if accumulator == instruction.K {
				pc += int(instruction.Jt)
			} else {
				pc += int(instruction.Jf)
			}
		case unix.BPF_RET | unix.BPF_K:
			return instruction.K
		default:
			panic(fmt.Sprintf("unexpected seccomp filter instruction %#x at %d", instruction.Code, pc))
		}
	}
	panic("seccomp filter fell off the end")
}

func TestParseKernelRelease(t *testing.T) {
	cases := []struct {
		release string
		major   int
		minor   int
		wantErr bool
	}{
		{release: "6.8.0", major: 6, minor: 8},
		{release: "5.5.19-1-MANJARO", major: 5, minor: 5},
		{release: "4.19.0", major: 4, minor: 19},
		{release: "broken", wantErr: true},
	}
	for _, test := range cases {
		major, minor, err := parseKernelRelease(test.release)
		if test.wantErr {
			if err == nil {
				t.Fatalf("parseKernelRelease(%q) error = nil, want a failure", test.release)
			}
			continue
		}
		if err != nil {
			t.Fatalf("parseKernelRelease(%q) error = %v", test.release, err)
		}
		if major != test.major || minor != test.minor {
			t.Fatalf("parseKernelRelease(%q) = %d.%d, want %d.%d", test.release, major, minor, test.major, test.minor)
		}
	}
}

func TestInitEgressAuditReportsConnect(t *testing.T) {
	if err := egressInterceptionSupported(); err != nil {
		t.Skipf("seccomp user notification is unavailable: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_ = conn.Close()
		}
		accepted <- err
	}()

	events := make(chan EgressAuditEvent, 4)
	_, socket := startTestInitWithOptions(t, Options{
		MainShell:       "sleep 120",
		EgressMode:      EgressModeAudit,
		EgressAuditSink: func(event EgressAuditEvent) { events <- event },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	target := listener.Addr().String()
	output, err := runEgressHelper(ctx, socket, target)
	if err != nil {
		t.Fatalf("run helper: %v", err)
	}
	if !strings.Contains(output, "dial-ok") {
		t.Fatalf("helper output = %q, want a successful dial", output)
	}
	select {
	case event := <-events:
		assertAuditEvent(t, event, target)
	case <-time.After(10 * time.Second):
		t.Fatal("no egress audit event was reported")
	}
	if err := <-accepted; err != nil {
		t.Fatalf("listener accept error = %v", err)
	}
}

func TestInitEgressAuditTTYSession(t *testing.T) {
	if err := egressInterceptionSupported(); err != nil {
		t.Skipf("seccomp user notification is unavailable: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	accepted := make(chan error, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			_ = conn.Close()
		}
		accepted <- acceptErr
	}()
	events := make(chan EgressAuditEvent, 2)
	_, socket := startTestInitWithOptions(t, Options{
		MainShell:       "sleep 120",
		EgressMode:      EgressModeAudit,
		EgressAuditSink: func(event EgressAuditEvent) { events <- event },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	target := listener.Addr().String()
	output, err := runEgressHelperTTY(ctx, socket, target)
	if err != nil {
		t.Fatalf("run tty helper: %v", err)
	}
	if !strings.Contains(output, "dial-ok") {
		t.Fatalf("tty helper output = %q, want a successful dial", output)
	}
	select {
	case event := <-events:
		assertAuditEvent(t, event, target)
	case <-time.After(10 * time.Second):
		t.Fatal("no egress audit event was reported for the tty session")
	}
	if err := <-accepted; err != nil {
		t.Fatalf("listener accept error = %v", err)
	}
}

func TestInitEgressAuditConcurrentSessions(t *testing.T) {
	if err := egressInterceptionSupported(); err != nil {
		t.Skipf("seccomp user notification is unavailable: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	const sessions = 3
	var acceptWG sync.WaitGroup
	acceptWG.Add(sessions)
	go func() {
		for i := 0; i < sessions; i++ {
			conn, acceptErr := listener.Accept()
			if acceptErr == nil {
				_ = conn.Close()
			}
			acceptWG.Done()
		}
	}()

	events := make(chan EgressAuditEvent, sessions*2)
	_, socket := startTestInitWithOptions(t, Options{
		MainShell:       "sleep 120",
		EgressMode:      EgressModeAudit,
		EgressAuditSink: func(event EgressAuditEvent) { events <- event },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	target := listener.Addr().String()
	errs := make(chan error, sessions)
	var runWG sync.WaitGroup
	for i := 0; i < sessions; i++ {
		runWG.Add(1)
		go func() {
			defer runWG.Done()
			output, err := runEgressHelper(ctx, socket, target)
			if err != nil {
				errs <- err
				return
			}
			if !strings.Contains(output, "dial-ok") {
				errs <- fmt.Errorf("helper output = %q, want dial-ok", output)
			}
		}()
	}
	runWG.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent helper: %v", err)
	}
	acceptWG.Wait()
	for i := 0; i < sessions; i++ {
		select {
		case event := <-events:
			assertAuditEvent(t, event, target)
		case <-time.After(10 * time.Second):
			t.Fatalf("collected %d of %d egress audit events", i, sessions)
		}
	}
}

func assertAuditEvent(t *testing.T, event EgressAuditEvent, target string) {
	t.Helper()
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	if event.Family != "inet" || event.Host != host || event.Port != port {
		t.Fatalf("event = %+v, want %s/%d (%s)", event, host, port, target)
	}
	if event.PID <= 0 {
		t.Fatalf("event.PID = %d, want the connecting process", event.PID)
	}
}

// runEgressHelper runs this test binary as the workload under init. The helper
// function dials the target, which the init supervisor must observe.
func runEgressHelper(ctx context.Context, socket, target string) (string, error) {
	return runEgressHelperMode(ctx, socket, "dial", target)
}

func runEgressHelperMode(ctx context.Context, socket, mode, target string) (string, error) {
	return runEgressHelperRequest(ctx, socket, Request{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestEgressHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_INIT_EGRESS_HELPER": "1",
			"INIT_EGRESS_HELPER_MODE":    mode,
			"INIT_EGRESS_HELPER_TARGET":  target,
		},
	})
}

func runEgressHelperTTY(ctx context.Context, socket, target string) (string, error) {
	return runEgressHelperRequest(ctx, socket, Request{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestEgressHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_INIT_EGRESS_HELPER": "1",
			"INIT_EGRESS_HELPER_TARGET":  target,
		},
		TTY:  true,
		Rows: 24,
		Cols: 80,
	})
}

func runEgressHelperRequest(ctx context.Context, socket string, request Request) (string, error) {
	client := NewClient(socket)
	session, err := client.Exec(ctx, request)
	if err != nil {
		return "", fmt.Errorf("exec helper: %w", err)
	}
	defer func() { _ = session.Close() }()
	var output strings.Builder
	exitCode := -1
	for {
		frame, err := session.Next(ctx)
		if err != nil {
			return output.String(), fmt.Errorf("read helper frame: %w", err)
		}
		switch frame.Type {
		case FrameStdout, FrameStderr:
			output.Write(frame.Data)
		case FrameExit:
			exitCode = frame.Code
		}
		if frame.Type == FrameExit {
			break
		}
	}
	if exitCode != 0 {
		return output.String(), fmt.Errorf("helper exit code = %d; output: %s", exitCode, output.String())
	}
	return output.String(), nil
}

// TestEgressHelperProcess is the workload. It only runs when the parent test
// starts this binary through init with GO_WANT_INIT_EGRESS_HELPER=1.
func TestEgressHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_INIT_EGRESS_HELPER") != "1" {
		return
	}
	fail := func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
		os.Exit(1)
	}
	status, err := os.ReadFile("/proc/self/status")
	if err == nil {
		for _, line := range strings.Split(string(status), "\n") {
			if strings.HasPrefix(line, "Seccomp_filters:") {
				fmt.Printf("filters:%s\n", strings.TrimSpace(strings.TrimPrefix(line, "Seccomp_filters:")))
				break
			}
		}
	}
	mode := os.Getenv("INIT_EGRESS_HELPER_MODE")
	if mode == "hardening" {
		fmt.Printf("unshare:%v\n", unix.Unshare(0))
		fmt.Printf("mount:%v\n", unix.Mount("none", "/tmp", "tmpfs", 0, ""))
		_, _, errno := unix.Syscall6(unix.SYS_SENDMMSG, 0, 0, 0, 0, 0, 0)
		fmt.Printf("sendmmsg:%v\n", errno)
		return
	}
	if mode == "env" {
		fmt.Printf("http-proxy:%s\n", os.Getenv("HTTP_PROXY"))
		fmt.Printf("https-proxy:%s\n", os.Getenv("HTTPS_PROXY"))
		fmt.Printf("no-proxy:%s\n", os.Getenv("NO_PROXY"))
		return
	}
	if mode == "udp-sendmsg-ancillary" {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(fd) }()
		control := unix.PktInfo4(&unix.Inet4Pktinfo{Spec_dst: [4]byte{127, 0, 0, 1}})
		if _, err := unix.SendmsgN(fd, []byte("probe"), control, &unix.SockaddrInet4{Addr: [4]byte{8, 8, 8, 8}, Port: 9999}, 0); err != nil {
			fmt.Printf("sendmsg-error:%v\n", err)
			return
		}
		fmt.Println("sendmsg-ok")
		return
	}
	if mode == "udp-sendmmsg-external" {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(fd) }()
		rawDestination, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IPv4(8, 8, 8, 8), Port: 9999})
		if err != nil {
			fmt.Printf("sockaddr-error:%v\n", err)
			os.Exit(1)
		}
		sent, err := sendTestmmsg(fd, []testSendmmsg{{payload: []byte("probe"), name: rawDestination}})
		if err != nil {
			fmt.Printf("sendmmsg-error:%v\n", err)
			return
		}
		fmt.Printf("sendmmsg-ok:%d\n", sent)
		return
	}
	if mode == "udp-sendmmsg-connected-dns" {
		query := buildDNSQuery(os.Getenv("INIT_EGRESS_HELPER_DNS_NAME"), dnsmessage.TypeA)
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Connect(fd, &unix.SockaddrInet4{Addr: [4]byte{8, 8, 8, 8}, Port: 53}); err != nil {
			fmt.Printf("connect-error:%v\n", err)
			os.Exit(1)
		}
		sent, err := sendTestmmsg(fd, []testSendmmsg{{payload: query}, {payload: query}})
		if err != nil {
			fmt.Printf("sendmmsg-error:%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("sendmmsg-sent:%d\n", sent)
		response := make([]byte, 4096)
		for index := 0; index < sent; index++ {
			read, _, err := unix.Recvfrom(fd, response, 0)
			if err != nil {
				fmt.Printf("recvfrom-error:%v\n", err)
				os.Exit(1)
			}
			if index != 0 {
				continue
			}
			ip, err := firstAAnswer(response[:read])
			if err != nil {
				fmt.Printf("dns-parse-error:%v\n", err)
				os.Exit(1)
			}
			fmt.Printf("synthetic %s\n", ip)
		}
		return
	}
	if mode == "udp-sendmmsg-local" {
		server, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(server) }()
		if err := unix.Bind(server, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			fmt.Printf("bind-error:%v\n", err)
			os.Exit(1)
		}
		address, err := unix.Getsockname(server)
		local, ok := address.(*unix.SockaddrInet4)
		if err != nil || !ok {
			fmt.Printf("getsockname-error:%v\n", err)
			os.Exit(1)
		}
		rawDestination, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IP(local.Addr[:]), Port: local.Port})
		if err != nil {
			fmt.Printf("sockaddr-error:%v\n", err)
			os.Exit(1)
		}
		client, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(client) }()
		sent, err := sendTestmmsg(client, []testSendmmsg{{payload: []byte("local"), name: rawDestination}})
		if err != nil {
			fmt.Printf("sendmmsg-error:%v\n", err)
			os.Exit(1)
		}
		buffer := make([]byte, 16)
		read, _, err := unix.Recvfrom(server, buffer, 0)
		if err != nil {
			fmt.Printf("recvfrom-error:%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("sendmmsg-local:%d/%d\n", sent, read)
		return
	}
	if mode == "udp-sendmmsg-mixed" {
		// A safe local destination as the first message must not hide an
		// external destination in a later message of the same sendmmsg call.
		server, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(server) }()
		if err := unix.Bind(server, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			fmt.Printf("bind-error:%v\n", err)
			os.Exit(1)
		}
		address, err := unix.Getsockname(server)
		local, ok := address.(*unix.SockaddrInet4)
		if err != nil || !ok {
			fmt.Printf("getsockname-error:%v\n", err)
			os.Exit(1)
		}
		localDestination, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IP(local.Addr[:]), Port: local.Port})
		if err != nil {
			fmt.Printf("sockaddr-error:%v\n", err)
			os.Exit(1)
		}
		externalDestination, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IPv4(8, 8, 8, 8), Port: 9999})
		if err != nil {
			fmt.Printf("sockaddr-error:%v\n", err)
			os.Exit(1)
		}
		client, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(client) }()
		sent, err := sendTestmmsg(client, []testSendmmsg{
			{payload: []byte("local"), name: localDestination},
			{payload: []byte("external"), name: externalDestination},
		})
		if err != nil {
			fmt.Printf("sendmmsg-error:%v\n", err)
			return
		}
		fmt.Printf("sendmmsg-ok:%d\n", sent)
		return
	}
	if mode == "udp-unconnected-sendto" || mode == "udp-unconnected-sendmsg" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		target2 := strings.TrimSpace(os.Getenv("INIT_EGRESS_UDP_TARGET2"))
		if target2 == "" {
			target2 = target
		}
		address1, _, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		address2, _, family2, err := udpHelperTarget(target2)
		if err != nil {
			fail("target2-error:%v", err)
		}
		if family != family2 {
			fail("target-family-mismatch")
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := udpHelperBind(fd, family, os.Getenv("INIT_EGRESS_UDP_BIND")); err != nil {
			fail("bind-error:%v", err)
		}
		if local, err := unix.Getsockname(fd); err == nil {
			fmt.Printf("local %s\n", udpHelperSockaddr(local))
		}
		if _, err := unix.Getpeername(fd); err != nil {
			fmt.Printf("peer-error %v\n", err)
		} else {
			fmt.Println("peer-unexpected")
		}
		send := func(address unix.Sockaddr, payload []byte) error {
			if mode == "udp-unconnected-sendmsg" {
				_, err := unix.SendmsgN(fd, payload, nil, address, 0)
				return err
			}
			return unix.Sendto(fd, payload, 0, address)
		}
		buffer := make([]byte, 2048)
		if err := send(address1, []byte("to-one")); err != nil {
			fail("send-one-error:%v", err)
		}
		read, from, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("recv-one-error:%v", err)
		}
		fmt.Printf("one-from %s\none-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		if err := send(address2, []byte("to-two")); err != nil {
			fail("send-two-error:%v", err)
		}
		read, _, _, from, err = unix.Recvmsg(fd, buffer, nil, 0)
		if err != nil {
			fail("recv-two-error:%v", err)
		}
		fmt.Printf("two-from %s\ntwo-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		return
	}
	if mode == "udp-unconnected-sendmmsg" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		target2 := strings.TrimSpace(os.Getenv("INIT_EGRESS_UDP_TARGET2"))
		address1, raw1, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		_ = address1
		messages := []testSendmmsg{{payload: []byte("m-one"), name: raw1}}
		if target2 != "" {
			_, raw2, family2, err := udpHelperTarget(target2)
			if err != nil {
				fail("target2-error:%v", err)
			}
			if family != family2 {
				fail("target-family-mismatch")
			}
			messages = append(messages, testSendmmsg{payload: []byte("m-two"), name: raw2})
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := udpHelperBind(fd, family, os.Getenv("INIT_EGRESS_UDP_BIND")); err != nil {
			fail("bind-error:%v", err)
		}
		sent, lengths, err := sendTestmmsgResults(fd, messages)
		if err != nil {
			fmt.Printf("sendmmsg-error:%v\n", err)
			return
		}
		fmt.Printf("sendmmsg-sent:%d\n", sent)
		for index := 0; index < sent && index < len(lengths); index++ {
			fmt.Printf("msg-len-%d:%d\n", index, lengths[index])
		}
		buffer := make([]byte, 2048)
		for index := 0; index < sent; index++ {
			read, from, err := unix.Recvfrom(fd, buffer, 0)
			if err != nil {
				fail("mmsg-recv-error:%v", err)
			}
			fmt.Printf("mmsg-from %s\nmmsg-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		}
		return
	}
	if mode == "udp-sendmmsg-unnamed-external" {
		rawDestination, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IPv4(8, 8, 8, 8), Port: 9999})
		if err != nil {
			fail("sockaddr-error:%v", err)
		}
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		sent, _, err := sendTestmmsgResults(fd, []testSendmmsg{
			{payload: []byte("unnamed")},
			{payload: []byte("external"), name: rawDestination},
		})
		if err != nil {
			fmt.Printf("sendmmsg-error:%v\n", err)
			return
		}
		fmt.Printf("sendmmsg-ok:%d\n", sent)
		return
	}
	if mode == "udp-sendmmsg-dns-external" {
		rawDestination, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IPv4(8, 8, 8, 8), Port: 53})
		if err != nil {
			fail("sockaddr-error:%v", err)
		}
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		sent, _, err := sendTestmmsgResults(fd, []testSendmmsg{
			{payload: []byte("dns-probe"), name: rawDestination},
		})
		if err != nil {
			fmt.Printf("sendmmsg-error:%v\n", err)
			return
		}
		fmt.Printf("sendmmsg-ok:%d\n", sent)
		return
	}
	if mode == "udp-tfo-bypass" {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		destination := &unix.SockaddrInet4{Addr: [4]byte{8, 8, 8, 8}, Port: 53}
		if err := unix.Sendto(fd, []byte("tfo"), unix.MSG_FASTOPEN, destination); err != nil {
			fmt.Printf("tfo-sendto-error:%v\n", err)
		} else {
			fmt.Println("tfo-sendto-ok")
		}
		if _, err := unix.SendmsgN(fd, []byte("tfo"), nil, destination, unix.MSG_FASTOPEN); err != nil {
			fmt.Printf("tfo-sendmsg-error:%v\n", err)
		} else {
			fmt.Println("tfo-sendmsg-ok")
		}
		return
	}
	if mode == "udp-unconnected-flow-dns" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, _, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		buffer := make([]byte, 4096)
		if err := unix.Sendto(fd, []byte("ext-one"), 0, address); err != nil {
			fail("ext-send-error:%v", err)
		}
		read, from, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("ext-recv-error:%v", err)
		}
		fmt.Printf("ext-from %s\next-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		query := buildDNSQuery(os.Getenv("INIT_EGRESS_HELPER_DNS_NAME"), dnsmessage.TypeA)
		if err := unix.Sendto(fd, query, 0, &unix.SockaddrInet4{Addr: [4]byte{8, 8, 8, 8}, Port: 53}); err != nil {
			fail("dns-send-error:%v", err)
		}
		read, from, err = unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("dns-recv-error:%v", err)
		}
		fmt.Printf("dns-from %s\n", udpHelperSockaddr(from))
		ip, err := firstAAnswer(buffer[:read])
		if err != nil {
			fail("dns-parse-error:%v", err)
		}
		fmt.Printf("synthetic %s\n", ip)
		return
	}
	if mode == "udp-unconnected-flow-local" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, _, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		server, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("server-socket-error:%v", err)
		}
		defer func() { _ = unix.Close(server) }()
		if err := udpHelperBind(server, family, "loopback"); err != nil {
			fail("server-bind-error:%v", err)
		}
		serverRaw, err := unix.Getsockname(server)
		if err != nil {
			fail("server-name-error:%v", err)
		}
		client, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(client) }()
		buffer := make([]byte, 2048)
		if err := unix.Sendto(client, []byte("ext-one"), 0, address); err != nil {
			fail("ext-send-error:%v", err)
		}
		read, from, err := unix.Recvfrom(client, buffer, 0)
		if err != nil {
			fail("ext-recv-error:%v", err)
		}
		fmt.Printf("ext-from %s\next-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		if err := unix.Sendto(client, []byte("local-req"), 0, serverRaw); err != nil {
			fail("local-send-error:%v", err)
		}
		read, clientSource, err := unix.Recvfrom(server, buffer, 0)
		if err != nil {
			fail("local-server-recv-error:%v", err)
		}
		fmt.Printf("local-req %s\n", buffer[:read])
		if err := unix.Sendto(server, []byte("local-reply"), 0, clientSource); err != nil {
			fail("local-reply-error:%v", err)
		}
		read, from, err = unix.Recvfrom(client, buffer, 0)
		if err != nil {
			fail("local-client-recv-error:%v", err)
		}
		fmt.Printf("local-from %s\nlocal-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		return
	}
	if mode == "udp-connected-sendto-explicit" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, _, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Connect(fd, address); err != nil {
			fail("connect-error:%v", err)
		}
		peer, err := unix.Getpeername(fd)
		if err != nil {
			fail("peer-error:%v", err)
		}
		fmt.Printf("peer %s\n", udpHelperSockaddr(peer))
		buffer := make([]byte, 2048)
		if err := unix.Sendto(fd, []byte("explicit-one"), 0, address); err != nil {
			fail("explicit-sendto-error:%v", err)
		}
		read, from, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("explicit-recv-error:%v", err)
		}
		fmt.Printf("explicit-from %s\nexplicit-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		if _, err := unix.SendmsgN(fd, []byte("explicit-two"), nil, address, 0); err != nil {
			fail("explicit-sendmsg-error:%v", err)
		}
		read, from, err = unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("explicit-recv-two-error:%v", err)
		}
		fmt.Printf("explicit-two-from %s\nexplicit-two-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		return
	}
	if mode == "udp-unconnected-ecn" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, _, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := udpHelperBind(fd, family, os.Getenv("INIT_EGRESS_UDP_BIND")); err != nil {
			fail("bind-error:%v", err)
		}
		if _, err := unix.SendmsgN(fd, []byte("ecn-ping"), testECNControl(family, os.Getenv("INIT_EGRESS_UDP_ECN_FORM")), address, 0); err != nil {
			fail("ecn-send-error:%v", err)
		}
		buffer := make([]byte, 256)
		read, from, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("ecn-recv-error:%v", err)
		}
		fmt.Printf("ecn-from %s\necn-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		return
	}
	if mode == "udp-unconnected-gso" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, _, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		payload := []byte(os.Getenv("INIT_EGRESS_UDP_GSO_PAYLOAD"))
		if len(payload) == 0 {
			payload = []byte("abcdeFGHIJklmno")
		}
		gsoSize, _ := strconv.Atoi(os.Getenv("INIT_EGRESS_UDP_GSO_SIZE"))
		if gsoSize <= 0 {
			gsoSize = 5
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := udpHelperBind(fd, family, os.Getenv("INIT_EGRESS_UDP_BIND")); err != nil {
			fail("bind-error:%v", err)
		}
		oob := testGSOCmsg(uint16(gsoSize))
		if os.Getenv("INIT_EGRESS_UDP_GSO_ECN") == "1" {
			oob = append(oob, testECNControl(family, "")...)
		}
		sent, err := unix.SendmsgN(fd, payload, oob, address, 0)
		if err != nil {
			fail("gso-send-error:%v", err)
		}
		if sent != len(payload) {
			fail("gso-sent-mismatch:%d/%d", sent, len(payload))
		}
		expected := 1
		if len(payload) > 0 {
			expected = (len(payload) + gsoSize - 1) / gsoSize
		}
		fmt.Printf("gso-sent:%d\n", sent)
		buffer := make([]byte, 4096)
		for index := 0; index < expected; index++ {
			read, from, err := unix.Recvfrom(fd, buffer, 0)
			if err != nil {
				fail("gso-recv-error-%d:%v", index, err)
			}
			fmt.Printf("gso-from-%d %s\n", index, udpHelperSockaddr(from))
			fmt.Printf("gso-len-%d:%d\n", index, read)
			if len(payload) <= 64 {
				fmt.Printf("gso-payload-%d %s\n", index, buffer[:read])
			}
		}
		return
	}
	if mode == "udp-unconnected-ecn-gso-sendmmsg" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, rawDestination, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		_ = address
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := udpHelperBind(fd, family, os.Getenv("INIT_EGRESS_UDP_BIND")); err != nil {
			fail("bind-error:%v", err)
		}
		oob := append(testGSOCmsg(4), testECNControl(family, "")...)
		messages := []testSendmmsg{
			{payload: []byte("gso1gso2"), name: rawDestination, control: oob},
			{payload: []byte("plain"), name: rawDestination},
		}
		sent, lengths, err := sendTestmmsgResults(fd, messages)
		if err != nil {
			fail("cmsg-mmsg-error:%v", err)
		}
		fmt.Printf("cmsg-mmsg-sent:%d\n", sent)
		for index := 0; index < sent && index < len(lengths); index++ {
			fmt.Printf("cmsg-mmsg-len-%d:%d\n", index, lengths[index])
		}
		buffer := make([]byte, 256)
		for index := 0; index < 3; index++ {
			read, from, err := unix.Recvfrom(fd, buffer, 0)
			if err != nil {
				fail("cmsg-mmsg-recv-error-%d:%v", index, err)
			}
			fmt.Printf("cmsg-mmsg-from-%d %s\n", index, udpHelperSockaddr(from))
			fmt.Printf("cmsg-mmsg-payload-%d %s\n", index, buffer[:read])
		}
		return
	}
	if mode == "udp-connected-ecn-gso" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, _, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Connect(fd, address); err != nil {
			fail("connect-error:%v", err)
		}
		oob := append(testGSOCmsg(5), testECNControl(family, "")...)
		sent, err := unix.SendmsgN(fd, []byte("abcdeFGHIJklmno"), oob, nil, 0)
		if err != nil {
			fail("connected-oob-send-error:%v", err)
		}
		fmt.Printf("connected-oob-sent:%d\n", sent)
		buffer := make([]byte, 256)
		for index := 0; index < 3; index++ {
			read, from, err := unix.Recvfrom(fd, buffer, 0)
			if err != nil {
				fail("connected-oob-recv-error-%d:%v", index, err)
			}
			fmt.Printf("connected-oob-from-%d %s\n", index, udpHelperSockaddr(from))
			fmt.Printf("connected-oob-payload-%d %s\n", index, buffer[:read])
		}
		return
	}
	if mode == "udp-sendmsg-bad-control" || mode == "udp-sendmmsg-bad-control" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, rawDestination, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		variant := os.Getenv("INIT_EGRESS_UDP_BAD_CMSG")
		payload := []byte("bad-control")
		if variant == "gso-too-many" {
			payload = []byte(strings.Repeat("x", 100))
		}
		control, buildErr := badTestControl(variant)
		if buildErr != nil {
			fail("bad-control-build-error:%v", buildErr)
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if mode == "udp-sendmsg-bad-control" {
			if _, err := unix.SendmsgN(fd, payload, control, address, 0); err != nil {
				fmt.Printf("bad-cmsg-error:%v\n", err)
				return
			}
			fmt.Println("bad-cmsg-ok")
			return
		}
		sent, _, err := sendTestmmsgResults(fd, []testSendmmsg{{
			payload: payload,
			name:    rawDestination,
			control: control,
		}})
		if err != nil {
			fmt.Printf("mmsg-bad-error:%v\n", err)
			return
		}
		fmt.Printf("mmsg-bad-ok:%d\n", sent)
		return
	}
	if mode == "udp-unconnected-dualstack-ecn" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		host, portText, err := net.SplitHostPort(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		ip := net.ParseIP(host)
		ip4 := ip.To4()
		if ip4 == nil {
			fail("target-error:not-ipv4")
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			fail("target-port-error:%v", err)
		}
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0); err != nil {
			fail("dualstack-option-error:%v", err)
		}
		var mapped [16]byte
		mapped[10], mapped[11] = 0xff, 0xff
		copy(mapped[12:], ip4)
		destination := &unix.SockaddrInet6{Addr: mapped, Port: port}
		if _, err := unix.SendmsgN(fd, []byte("dualstack-ecn"), testECNControl(unix.AF_INET, os.Getenv("INIT_EGRESS_UDP_ECN_FORM")), destination, 0); err != nil {
			fail("dualstack-send-error:%v", err)
		}
		buffer := make([]byte, 256)
		read, from, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("dualstack-recv-error:%v", err)
		}
		fmt.Printf("dualstack-from %s\ndualstack-payload %s\n", udpHelperSockaddr(from), buffer[:read])
		return
	}
	if mode == "udp-unconnected-recvmmsg" {
		target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
		address, _, family, err := udpHelperTarget(target)
		if err != nil {
			fail("target-error:%v", err)
		}
		fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("socket-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := udpHelperBind(fd, family, os.Getenv("INIT_EGRESS_UDP_BIND")); err != nil {
			fail("bind-error:%v", err)
		}
		for _, payload := range []string{"r-one", "r-two"} {
			if err := unix.Sendto(fd, []byte(payload), 0, address); err != nil {
				fail("recvmmsg-send-error-%s:%v", payload, err)
			}
		}
		timeout := unix.NsecToTimespec(int64(2 * time.Second))
		count, results, err := recvTestmmsg(fd, 2, 0, &timeout)
		if err != nil {
			fail("recvmmsg-error-0:%v", err)
		}
		printRecvTestmmsg("0", count, results)
		if err := unix.SetNonblock(fd, true); err != nil {
			fail("setnonblock-error:%v", err)
		}
		if err := unix.Sendto(fd, []byte("r-three"), 0, address); err != nil {
			fail("recvmmsg-send-error-r-three:%v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		count, results = 0, nil
		for time.Now().Before(deadline) {
			polls := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			if ready, _ := unix.Poll(polls, 100); ready > 0 {
				count, results, err = recvTestmmsg(fd, 4, 0, nil)
				if err == nil && count > 0 {
					break
				}
				if err != nil && !errors.Is(err, unix.EAGAIN) {
					fail("recvmmsg-error-1:%v", err)
				}
			}
		}
		if count == 0 {
			fail("recvmmsg-timeout-1")
		}
		printRecvTestmmsg("1", count, results)
		if err := unix.SetNonblock(fd, false); err != nil {
			fail("setblocking-error:%v", err)
		}
		if err := unix.Sendto(fd, []byte("r-four"), 0, address); err != nil {
			fail("recvmmsg-send-error-r-four:%v", err)
		}
		timeout = unix.NsecToTimespec(int64(2 * time.Second))
		count, results, err = recvTestmmsg(fd, 4, unix.MSG_WAITFORONE, &timeout)
		if err != nil {
			fail("recvmmsg-error-2:%v", err)
		}
		printRecvTestmmsg("2", count, results)
		shortTimeout := unix.NsecToTimespec(int64(100 * time.Millisecond))
		_, _, err = recvTestmmsg(fd, 1, 0, &shortTimeout)
		fmt.Printf("recvmmsg-timeout-eagain:%t\n", errors.Is(err, unix.EAGAIN))
		return
	}
	if mode == "udp-local-recvmmsg" {
		server, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("server-socket-error:%v", err)
		}
		defer func() { _ = unix.Close(server) }()
		if err := unix.Bind(server, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			fail("server-bind-error:%v", err)
		}
		serverAddress, err := unix.Getsockname(server)
		if err != nil {
			fail("server-name-error:%v", err)
		}
		client, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("client-socket-error:%v", err)
		}
		defer func() { _ = unix.Close(client) }()
		if err := unix.Bind(client, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			fail("client-bind-error:%v", err)
		}
		clientAddress, err := unix.Getsockname(client)
		if err != nil {
			fail("client-name-error:%v", err)
		}
		for _, payload := range []string{"local-one", "local-two"} {
			if err := unix.Sendto(client, []byte(payload), 0, serverAddress); err != nil {
				fail("local-send-error-%s:%v", payload, err)
			}
		}
		timeout := unix.NsecToTimespec(int64(2 * time.Second))
		count, results, err := recvTestmmsg(server, 2, 0, &timeout)
		if err != nil {
			fail("local-recvmmsg-error:%v", err)
		}
		printRecvTestmmsg("local", count, results)
		fmt.Printf("local-client %s\n", udpHelperSockaddr(clientAddress))
		return
	}
	target := os.Getenv("INIT_EGRESS_HELPER_TARGET")
	if mode == "udp-connected-dns" {
		query := buildDNSQuery(os.Getenv("INIT_EGRESS_HELPER_DNS_NAME"), dnsmessage.TypeA)
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Connect(fd, &unix.SockaddrInet4{Addr: [4]byte{8, 8, 8, 8}, Port: 53}); err != nil {
			fmt.Printf("connect-error:%v\n", err)
			os.Exit(1)
		}
		peer, err := unix.Getpeername(fd)
		if err != nil {
			fmt.Printf("getpeername-error:%v\n", err)
			os.Exit(1)
		}
		peerAddr, _ := peer.(*unix.SockaddrInet4)
		if peerAddr == nil {
			fmt.Printf("peer-family:%T\n", peer)
			os.Exit(1)
		}
		fmt.Printf("peer %s:%d\n", net.IP(peerAddr.Addr[:]), peerAddr.Port)
		if err := unix.Send(fd, query, 0); err != nil {
			fmt.Printf("send-error:%v\n", err)
			os.Exit(1)
		}
		buffer := make([]byte, 4096)
		read, from, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fmt.Printf("recvfrom-error:%v\n", err)
			os.Exit(1)
		}
		if source, ok := from.(*unix.SockaddrInet4); ok {
			fmt.Printf("source %s:%d\n", net.IP(source.Addr[:]), source.Port)
		}
		ip, err := firstAAnswer(buffer[:read])
		if err != nil {
			fmt.Printf("dns-parse-error:%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("synthetic %s\n", ip)
		return
	}
	if mode == "udp-unconnected-getpeername" {
		query := buildDNSQuery(os.Getenv("INIT_EGRESS_HELPER_DNS_NAME"), dnsmessage.TypeA)
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Printf("socket-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = unix.Close(fd) }()
		// sendto records a DNS identity for the socket, but the socket stays
		// unconnected. getpeername must still report ENOTCONN.
		if err := unix.Sendto(fd, query, 0, &unix.SockaddrInet4{Addr: [4]byte{8, 8, 8, 8}, Port: 53}); err != nil {
			fmt.Printf("sendto-error:%v\n", err)
			os.Exit(1)
		}
		if _, err := unix.Getpeername(fd); !errors.Is(err, unix.ENOTCONN) {
			fmt.Printf("getpeername-error:%v\n", err)
			os.Exit(1)
		}
		fmt.Println("getpeername-enotconn")
		return
	}
	if mode == "udp-dns" || mode == "udp-sendmsg" {
		name := os.Getenv("INIT_EGRESS_HELPER_DNS_NAME")
		query := buildDNSQuery(name, dnsmessage.TypeA)
		var response []byte
		if mode == "udp-dns" {
			conn, err := net.ListenPacket("udp", "0.0.0.0:0")
			if err != nil {
				fmt.Printf("udp-error:%v\n", err)
				os.Exit(1)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := conn.WriteTo(query, &net.UDPAddr{IP: net.IPv4(8, 8, 8, 8), Port: 53}); err != nil {
				fmt.Printf("sendto-error:%v\n", err)
				os.Exit(1)
			}
			buffer := make([]byte, 4096)
			read, _, err := conn.ReadFrom(buffer)
			if err != nil {
				fmt.Printf("recvfrom-error:%v\n", err)
				os.Exit(1)
			}
			response = buffer[:read]
		} else {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
			if err != nil {
				fmt.Printf("socket-error:%v\n", err)
				os.Exit(1)
			}
			defer func() { _ = unix.Close(fd) }()
			if _, err := unix.SendmsgN(fd, query, nil, &unix.SockaddrInet4{Addr: [4]byte{8, 8, 8, 8}, Port: 53}, 0); err != nil {
				fmt.Printf("sendmsg-error:%v\n", err)
				os.Exit(1)
			}
			buffer := make([]byte, 4096)
			read, _, err := unix.Recvfrom(fd, buffer, 0)
			if err != nil {
				fmt.Printf("recvfrom-error:%v\n", err)
				os.Exit(1)
			}
			response = buffer[:read]
		}
		ip, err := firstAAnswer(response)
		if err != nil {
			fmt.Printf("dns-parse-error:%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("synthetic %s\n", ip)
		return
	}
	if mode == "dns-echo" {
		name := os.Getenv("INIT_EGRESS_HELPER_DNS_NAME")
		addresses, err := net.LookupHost(name)
		if err != nil || len(addresses) == 0 {
			fmt.Printf("dns-error:%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("synthetic %s\n", addresses[0])
		target = net.JoinHostPort(addresses[0], "443")
	}
	if mode == "policy-dns-proxy" {
		name := os.Getenv("INIT_EGRESS_HELPER_DNS_NAME")
		query := buildDNSQuery(name, dnsmessage.TypeA)
		conn, err := net.ListenPacket("udp", "0.0.0.0:0")
		if err != nil {
			fmt.Printf("udp-error:%v\n", err)
			os.Exit(1)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.WriteTo(query, &net.UDPAddr{IP: net.IPv4(8, 8, 8, 8), Port: 53}); err != nil {
			fmt.Printf("sendto-error:%v\n", err)
			os.Exit(1)
		}
		buffer := make([]byte, 4096)
		read, _, err := conn.ReadFrom(buffer)
		if err != nil {
			fmt.Printf("recvfrom-error:%v\n", err)
			os.Exit(1)
		}
		ip, err := firstAAnswer(buffer[:read])
		if err != nil {
			fmt.Printf("dns-parse-error:%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("synthetic %s\n", ip)
		target = net.JoinHostPort(ip.String(), os.Getenv("INIT_EGRESS_HELPER_TARGET"))
	}
	conn, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		fmt.Printf("dial-error:%v\n", err)
		os.Exit(1)
	}
	defer func() { _ = conn.Close() }()
	if mode == "echo" || mode == "dns-echo" || mode == "policy-dns-proxy" {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write([]byte("ping")); err != nil {
			fmt.Printf("write-error:%v\n", err)
			os.Exit(1)
		}
		echoed := make([]byte, 4)
		if _, err := io.ReadFull(conn, echoed); err != nil {
			fmt.Printf("read-error:%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("tunnel-ok %s\n", echoed)
		return
	}
	fmt.Println("dial-ok")
}

// udpHelperTarget resolves a helper target string and returns the unix
// sockaddr for Sendto/Sendmsg and the raw sockaddr bytes for sendmmsg.
func udpHelperTarget(target string) (unix.Sockaddr, []byte, int, error) {
	address, err := net.ResolveUDPAddr("udp", target)
	if err != nil {
		return nil, nil, 0, err
	}
	family := unix.AF_INET
	if address.IP.To4() == nil {
		family = unix.AF_INET6
	}
	sockaddr, err := unixSockaddrFromUDPAddr(address)
	if err != nil {
		return nil, nil, 0, err
	}
	raw, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: address.IP, Port: address.Port})
	if err != nil {
		return nil, nil, 0, err
	}
	return sockaddr, raw, family, nil
}

// udpHelperBind applies the requested test bind shape: unbound, wildcard
// ephemeral, or loopback ephemeral.
func udpHelperBind(fd, family int, mode string) error {
	switch mode {
	case "", "none":
		return nil
	case "wildcard":
		if family == unix.AF_INET6 {
			return unix.Bind(fd, &unix.SockaddrInet6{})
		}
		return unix.Bind(fd, &unix.SockaddrInet4{})
	case "loopback":
		if family == unix.AF_INET6 {
			return unix.Bind(fd, &unix.SockaddrInet6{Addr: [16]byte{15: 1}})
		}
		return unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}})
	default:
		if rawIP, ok := strings.CutPrefix(mode, "concrete:"); ok {
			ip := net.ParseIP(rawIP)
			if ip == nil {
				return fmt.Errorf("invalid concrete bind address %q", rawIP)
			}
			if family == unix.AF_INET6 {
				ip16 := ip.To16()
				if ip16 == nil {
					return fmt.Errorf("concrete bind address %q is not IPv6", ip)
				}
				var address [16]byte
				copy(address[:], ip16)
				return unix.Bind(fd, &unix.SockaddrInet6{Addr: address})
			}
			ip4 := ip.To4()
			if ip4 == nil {
				return fmt.Errorf("concrete bind address %q is not IPv4", ip)
			}
			var address [4]byte
			copy(address[:], ip4)
			return unix.Bind(fd, &unix.SockaddrInet4{Addr: address})
		}
		return fmt.Errorf("unknown bind mode %q", mode)
	}
}

// testCmsgControl builds one native Linux control message with full alignment
// padding, matching the buffers quic-go passes to sendmsg.
func testCmsgControl(level, typ int32, data []byte) []byte {
	control := make([]byte, unix.CmsgSpace(len(data)))
	binary.NativeEndian.PutUint64(control[0:8], uint64(unix.CmsgLen(len(data))))
	binary.NativeEndian.PutUint32(control[8:12], uint32(level))
	binary.NativeEndian.PutUint32(control[12:16], uint32(typ))
	copy(control[unix.CmsgLen(0):], data)
	return control
}

func testGSOCmsg(size uint16) []byte {
	var data [2]byte
	binary.NativeEndian.PutUint16(data[:], size)
	return testCmsgControl(unix.IPPROTO_UDP, unix.UDP_SEGMENT, data[:])
}

func testECNControl(family int, form string) []byte {
	if family == unix.AF_INET6 {
		var data [4]byte
		binary.NativeEndian.PutUint32(data[:], 2)
		return testCmsgControl(unix.IPPROTO_IPV6, unix.IPV6_TCLASS, data[:])
	}
	if form == "int" {
		var data [4]byte
		binary.NativeEndian.PutUint32(data[:], 2)
		return testCmsgControl(unix.IPPROTO_IP, unix.IP_TOS, data[:])
	}
	return testCmsgControl(unix.IPPROTO_IP, unix.IP_TOS, []byte{2})
}

func badTestControl(variant string) ([]byte, error) {
	switch variant {
	case "pktinfo":
		return unix.PktInfo4(&unix.Inet4Pktinfo{Spec_dst: [4]byte{127, 0, 0, 1}}), nil
	case "rights":
		return testCmsgControl(unix.SOL_SOCKET, unix.SCM_RIGHTS, []byte{0, 0, 0, 0}), nil
	case "ip-options":
		return testCmsgControl(unix.IPPROTO_IP, unix.IP_OPTIONS, []byte{1, 1, 1, 1}), nil
	case "gso-zero":
		return testGSOCmsg(0), nil
	case "gso-bad-len":
		return testCmsgControl(unix.IPPROTO_UDP, unix.UDP_SEGMENT, []byte{1}), nil
	case "gso-too-large":
		return testGSOCmsg(65535), nil
	case "gso-too-many":
		return testGSOCmsg(1), nil
	case "ecn-mismatch":
		return testECNControl(unix.AF_INET6, ""), nil
	case "garbage-short":
		return []byte{1, 2, 3}, nil
	case "garbage-len":
		control := make([]byte, 24)
		binary.NativeEndian.PutUint64(control[0:8], 100)
		binary.NativeEndian.PutUint32(control[8:12], uint32(unix.IPPROTO_IP))
		binary.NativeEndian.PutUint32(control[12:16], uint32(unix.IP_TOS))
		return control, nil
	case "too-large":
		return make([]byte, egressControlDataLimit+1), nil
	default:
		return nil, fmt.Errorf("unknown bad control variant %q", variant)
	}
}

// buildDNSQuery builds one UDP DNS query for the helper process.
func buildDNSQuery(name string, queryType dnsmessage.Type) []byte {
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 9, RecursionDesired: true})
	_ = builder.StartQuestions()
	_ = builder.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: queryType, Class: dnsmessage.ClassINET})
	message, err := builder.Finish()
	if err != nil {
		return nil
	}
	return message
}

// firstAAnswer returns the first A record of a DNS response.
func firstAAnswer(message []byte) (net.IP, error) {
	var parser dnsmessage.Parser
	if _, err := parser.Start(message); err != nil {
		return nil, err
	}
	if err := parser.SkipAllQuestions(); err != nil {
		return nil, err
	}
	answers, err := parser.AllAnswers()
	if err != nil {
		return nil, err
	}
	for _, answer := range answers {
		if resource, ok := answer.Body.(*dnsmessage.AResource); ok {
			return net.IP(resource.A[:]), nil
		}
	}
	return nil, fmt.Errorf("response has no A record")
}

func TestHardeningFilterProgram(t *testing.T) {
	program := buildHardeningFilter(0x1234, []uint32{42, 43})
	// arch load + arch check + nr load + two (check, ret) pairs + allow + kill.
	if len(program) != 9 {
		t.Fatalf("filter length = %d, want 9", len(program))
	}
	if program[1].K != 0x1234 {
		t.Fatalf("arch check = %#x, want 0x1234", program[1].K)
	}
	if program[1].Jf != 6 {
		t.Fatalf("arch mismatch jump = %d, want 6 (kill at 8)", program[1].Jf)
	}
	if program[3].K != 42 || program[5].K != 43 {
		t.Fatalf("syscall checks = %d/%d, want 42/43", program[3].K, program[5].K)
	}
	if program[4].K != uint32(unix.SECCOMP_RET_ERRNO)|uint32(unix.EPERM) || program[6].K != program[4].K {
		t.Fatalf("deny actions = %#x/%#x, want EPERM", program[4].K, program[6].K)
	}
	if program[7].K != uint32(unix.SECCOMP_RET_ALLOW) || program[8].K != uint32(unix.SECCOMP_RET_KILL_PROCESS) {
		t.Fatalf("terminal actions = %#x/%#x", program[7].K, program[8].K)
	}
}
