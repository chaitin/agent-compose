package driver

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// These are opt-in Docker integration tests: they need a Docker daemon and a
// guest image whose ac-init relays unconnected UDP through the daemon forward
// proxy (set AGENT_COMPOSE_TEST_DOCKER_INIT_IMAGE). They use a host-local fake
// daemon proxy and never reach the public network.
//
// The fake proxy must be reachable from sandbox containers on the Docker bridge
// network and the init control socket must fit the Linux sun_path limit. Run
// the compiled test binary from a container with --network host and a short
// host-visible /tmp (see AGENT_COMPOSE_TEST_HOST_TMP) so the Docker daemon can
// bind-mount the sandbox's state and control-socket directories.

const (
	dockerUDPTestFrameHeaderSize = 4
	dockerUDPTestDatagramLimit   = 65507
)

// dockerFakeUDPTunnelProxy is a host-local fake daemon forward proxy for the
// UDP-over-CONNECT tunnel. It records the CONNECT request and then reads
// 4-byte big-endian length-prefixed datagrams, echoing each payload back as a
// single framed datagram. That mirrors the daemon proxy's wire contract without
// needing a real upstream UDP service.
type dockerFakeUDPTunnelProxy struct {
	listener net.Listener
	status   string

	mu        sync.Mutex
	requests  []string
	datagrams [][]byte
}

func startDockerFakeUDPTunnelProxy(t *testing.T, status string) *dockerFakeUDPTunnelProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &dockerFakeUDPTunnelProxy{listener: listener, status: status}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go proxy.handle(conn)
		}
	}()
	return proxy
}

func (p *dockerFakeUDPTunnelProxy) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	header, err := readDockerProxyHeader(reader)
	if err != nil {
		return
	}
	p.mu.Lock()
	p.requests = append(p.requests, header)
	p.mu.Unlock()
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 %s\r\n\r\n", p.status); err != nil {
		return
	}
	if !strings.HasPrefix(p.status, "200") {
		return
	}
	scratch := make([]byte, dockerUDPTestDatagramLimit)
	for {
		payload, err := readDockerUDPFrame(reader, scratch)
		if err != nil {
			return
		}
		p.mu.Lock()
		p.datagrams = append(p.datagrams, append([]byte(nil), payload...))
		p.mu.Unlock()
		if err := writeDockerUDPFrame(conn, payload); err != nil {
			return
		}
	}
}

func (p *dockerFakeUDPTunnelProxy) port() int {
	return p.listener.Addr().(*net.TCPAddr).Port
}

func (p *dockerFakeUDPTunnelProxy) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.requests...)
}

func (p *dockerFakeUDPTunnelProxy) receivedDatagrams() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	datagrams := make([][]byte, len(p.datagrams))
	for index, payload := range p.datagrams {
		datagrams[index] = append([]byte(nil), payload...)
	}
	return datagrams
}

// readDockerUDPFrame and writeDockerUDPFrame implement the wire protocol
// independently of the production relay helpers so the test catches framing
// mismatches instead of sharing them.
func readDockerUDPFrame(reader io.Reader, scratch []byte) ([]byte, error) {
	var header [dockerUDPTestFrameHeaderSize]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length > dockerUDPTestDatagramLimit {
		return nil, fmt.Errorf("UDP frame length %d exceeds %d", length, dockerUDPTestDatagramLimit)
	}
	if int(length) > len(scratch) {
		return nil, fmt.Errorf("UDP frame length %d exceeds receive buffer", length)
	}
	if length > 0 {
		if _, err := io.ReadFull(reader, scratch[:length]); err != nil {
			return nil, err
		}
	}
	return scratch[:length], nil
}

func writeDockerUDPFrame(writer io.Writer, payload []byte) error {
	if len(payload) > dockerUDPTestDatagramLimit {
		return fmt.Errorf("UDP datagram of %d bytes exceeds %d", len(payload), dockerUDPTestDatagramLimit)
	}
	var header [dockerUDPTestFrameHeaderSize]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	if err := writeDockerAll(writer, header[:]); err != nil {
		return err
	}
	return writeDockerAll(writer, payload)
}

func writeDockerAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := writer.Write(data)
		if err != nil {
			return err
		}
		if written <= 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

// startDockerUDPEgressSandboxForTest starts an enforce-mode sandbox wired to a
// fake daemon UDP tunnel proxy reachable through the Docker bridge gateway.
func startDockerUDPEgressSandboxForTest(t *testing.T, status string) (*dockerRuntime, *Sandbox, *dockerFakeUDPTunnelProxy) {
	t.Helper()
	image := strings.TrimSpace(os.Getenv("AGENT_COMPOSE_TEST_DOCKER_INIT_IMAGE"))
	if image == "" {
		t.Skip("set AGENT_COMPOSE_TEST_DOCKER_INIT_IMAGE to a guest image with the unconnected-UDP ac-init")
	}
	hostTmp := hostVisibleTestDir(t)
	gateway := dockerBridgeGatewayIP(t)
	proxy := startDockerFakeUDPTunnelProxy(t, status)
	proxyURL := fmt.Sprintf("http://sandbox-1:secret@%s:%d", gateway, proxy.port())
	runtime, sandbox := startDockerInitSandboxForTest(t, hostTmp, image, "enforce",
		SandboxEnvVar{Name: "HTTP_PROXY", Value: proxyURL},
		SandboxEnvVar{Name: "HTTPS_PROXY", Value: proxyURL},
	)
	return runtime, sandbox, proxy
}

// TestDockerSandboxInitEgressUDPUnconnectedIntegration drives the real
// sandbox-init unconnected UDP relay from a workload. One unconnected Python
// UDP socket sends to two different external destinations, using sendto and
// sendmsg, and sends again to the first destination so the per-(socket,
// destination) flow is reused. For every reply, recvfrom must report the
// original destination rather than the loopback reply relay, and the proxy must
// have seen exactly one authenticated UDP CONNECT per destination.
func TestDockerSandboxInitEgressUDPUnconnectedIntegration(t *testing.T) {
	runtime, sandbox, proxy := startDockerUDPEgressSandboxForTest(t, "200 Connection Established")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	command := `python3 -c 'import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(20)
try:
    s.getpeername()
    print("peer-unexpected")
except OSError as error:
    print("peer-error", error.errno)
s.sendto(b"first", ("203.0.113.9", 443))
data, source = s.recvfrom(2048)
print("first", "%s:%d" % source, data.decode())
s.sendmsg([b"second"], [], 0, ("198.51.100.7", 8080))
data, source = s.recvfrom(2048)
print("second", "%s:%d" % source, data.decode())
s.sendto(b"again", ("203.0.113.9", 443))
data, source = s.recvfrom(2048)
print("again", "%s:%d" % source, data.decode())
s.close()'`
	result, err := runtime.Exec(ctx, sandbox, VMState{}, ExecSpec{
		Command: "/bin/sh",
		Args:    []string{"-c", command},
		Cwd:     "/",
	})
	if err != nil {
		t.Fatalf("Exec(unconnected UDP) error = %v; stderr: %s; init logs:\n%s", err, result.Stderr, sandboxInitLogs(t, runtime, sandbox, ctx))
	}
	for _, want := range []string{
		"peer-error 107",
		"first 203.0.113.9:443 first",
		"second 198.51.100.7:8080 second",
		"again 203.0.113.9:443 again",
	} {
		if !strings.Contains(result.Stdout, want) {
			t.Fatalf("workload output = %q, want %q; stderr: %s; init logs:\n%s", result.Stdout, want, result.Stderr, sandboxInitLogs(t, runtime, sandbox, ctx))
		}
	}

	// The second sendto to the first destination reuses its flow, so only two
	// tunnels (and two CONNECT requests) exist for the three datagrams.
	requireDockerUDPConnectRequests(t, proxy.received(), []string{"203.0.113.9:443", "198.51.100.7:8080"}, sandbox.Summary.ID)
	requireDockerUDPDatagrams(t, proxy.receivedDatagrams(), "first", "second", "again")
}

// TestDockerSandboxInitEgressUDPUnconnectedSendmsgIntegration covers a single
// unconnected sendmsg to an external destination followed by recvfrom, proving
// the sendmsg syscall path produces the same source restoration and tunnel
// attribution as sendto.
func TestDockerSandboxInitEgressUDPUnconnectedSendmsgIntegration(t *testing.T) {
	runtime, sandbox, proxy := startDockerUDPEgressSandboxForTest(t, "200 Connection Established")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	command := `python3 -c 'import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(20)
s.sendmsg([b"sendmsg-payload"], [], 0, ("198.51.100.7", 8080))
data, source = s.recvfrom(2048)
print("sendmsg", "%s:%d" % source, data.decode())
s.close()'`
	result, err := runtime.Exec(ctx, sandbox, VMState{}, ExecSpec{
		Command: "/bin/sh",
		Args:    []string{"-c", command},
		Cwd:     "/",
	})
	if err != nil {
		t.Fatalf("Exec(unconnected UDP sendmsg) error = %v; stderr: %s; init logs:\n%s", err, result.Stderr, sandboxInitLogs(t, runtime, sandbox, ctx))
	}
	if want := "sendmsg 198.51.100.7:8080 sendmsg-payload"; !strings.Contains(result.Stdout, want) {
		t.Fatalf("workload output = %q, want %q; stderr: %s; init logs:\n%s", result.Stdout, want, result.Stderr, sandboxInitLogs(t, runtime, sandbox, ctx))
	}
	requireDockerUDPConnectRequests(t, proxy.received(), []string{"198.51.100.7:8080"}, sandbox.Summary.ID)
	requireDockerUDPDatagrams(t, proxy.receivedDatagrams(), "sendmsg-payload")
}

// TestDockerSandboxInitEgressUDPConnectedIntegration covers the connected UDP
// relay path: connect is mediated through a loopback relay, getpeername reports
// the original target, and send/recv round-trip through the daemon tunnel.
func TestDockerSandboxInitEgressUDPConnectedIntegration(t *testing.T) {
	runtime, sandbox, proxy := startDockerUDPEgressSandboxForTest(t, "200 Connection Established")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	command := `python3 -c 'import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(20)
s.connect(("203.0.113.9", 443))
peer = s.getpeername()
print("peer", "%s:%d" % peer)
s.send(b"connected-payload")
print("reply", s.recv(2048).decode())
s.close()'`
	result, err := runtime.Exec(ctx, sandbox, VMState{}, ExecSpec{
		Command: "/bin/sh",
		Args:    []string{"-c", command},
		Cwd:     "/",
	})
	if err != nil {
		t.Fatalf("Exec(connected UDP) error = %v; stderr: %s; init logs:\n%s", err, result.Stderr, sandboxInitLogs(t, runtime, sandbox, ctx))
	}
	for _, want := range []string{"peer 203.0.113.9:443", "reply connected-payload"} {
		if !strings.Contains(result.Stdout, want) {
			t.Fatalf("workload output = %q, want %q; stderr: %s; init logs:\n%s", result.Stdout, want, result.Stderr, sandboxInitLogs(t, runtime, sandbox, ctx))
		}
	}
	requireDockerUDPConnectRequests(t, proxy.received(), []string{"203.0.113.9:443"}, sandbox.Summary.ID)
	requireDockerUDPDatagrams(t, proxy.receivedDatagrams(), "connected-payload")
}

// TestDockerSandboxInitEgressUDPDeniedIntegration proves a proxy refusal reaches
// the workload as a failed UDP send instead of falling through to a direct
// datagram: the fake proxy answers 403, and the unconnected sendto raises
// ECONNREFUSED after the authenticated UDP CONNECT was attempted.
func TestDockerSandboxInitEgressUDPDeniedIntegration(t *testing.T) {
	runtime, sandbox, proxy := startDockerUDPEgressSandboxForTest(t, "403 Forbidden")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	command := `python3 -c 'import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(20)
try:
    s.sendto(b"denied", ("203.0.113.9", 443))
    print("unexpected-success")
except OSError as error:
    print("denied", error.errno)
s.close()'`
	result, err := runtime.Exec(ctx, sandbox, VMState{}, ExecSpec{
		Command: "/bin/sh",
		Args:    []string{"-c", command},
		Cwd:     "/",
	})
	if err != nil {
		t.Fatalf("Exec(denied unconnected UDP) error = %v; stderr: %s; init logs:\n%s", err, result.Stderr, sandboxInitLogs(t, runtime, sandbox, ctx))
	}
	if !strings.Contains(result.Stdout, "denied 111") {
		t.Fatalf("workload output = %q, want a refused UDP send; stderr: %s; init logs:\n%s", result.Stdout, result.Stderr, sandboxInitLogs(t, runtime, sandbox, ctx))
	}
	if strings.Contains(result.Stdout, "unexpected-success") {
		t.Fatalf("workload output = %q, want a refused UDP send", result.Stdout)
	}
	requireDockerUDPConnectRequests(t, proxy.received(), []string{"203.0.113.9:443"}, sandbox.Summary.ID)
	if datagrams := proxy.receivedDatagrams(); len(datagrams) != 0 {
		t.Fatalf("proxy received %d datagram(s) for a refused tunnel, want none", len(datagrams))
	}
}

// requireDockerUDPConnectRequests asserts the proxy saw exactly one authenticated
// UDP CONNECT for each target and no other requests. Every request must carry
// the transport negotiation header, the proxy credential for sandbox-1, and the
// sandbox identity header derived from the running sandbox.
func requireDockerUDPConnectRequests(t *testing.T, requests, targets []string, sandboxID string) {
	t.Helper()
	if len(requests) != len(targets) {
		t.Fatalf("proxy requests = %d, want %d:\n%s", len(requests), len(targets), strings.Join(requests, "\n"))
	}
	// base64("sandbox-1:secret"), the credential placed in the proxy URL above.
	const basicCredential = "Basic c2FuZGJveC0xOnNlY3JldA=="
	required := []string{
		"X-Agent-Compose-Transport: udp\r\n",
		"Proxy-Authorization: " + basicCredential + "\r\n",
		"X-Agent-Compose-Sandbox: " + sandboxID + "\r\n",
	}
	for _, target := range targets {
		matches := 0
		for _, request := range requests {
			if !strings.Contains(request, "CONNECT "+target+" HTTP/1.1\r\n") {
				continue
			}
			matches++
			for _, want := range required {
				if !strings.Contains(request, want) {
					t.Fatalf("CONNECT %s request does not contain %q:\n%s", target, want, request)
				}
			}
		}
		if matches != 1 {
			t.Fatalf("CONNECT requests for %s = %d, want 1:\n%s", target, matches, strings.Join(requests, "\n"))
		}
	}
}

// requireDockerUDPDatagrams asserts the proxy received exactly the expected
// datagram payloads, ignoring ordering between independent tunnels.
func requireDockerUDPDatagrams(t *testing.T, datagrams [][]byte, want ...string) {
	t.Helper()
	got := make(map[string]int, len(datagrams))
	for _, payload := range datagrams {
		got[string(payload)]++
	}
	expected := make(map[string]int, len(want))
	for _, payload := range want {
		expected[payload]++
	}
	if len(got) != len(expected) {
		t.Fatalf("proxy datagrams = %q, want %q", datagramStrings(datagrams), want)
	}
	for payload, count := range expected {
		if got[payload] != count {
			t.Fatalf("proxy datagram %q count = %d, want %d; all datagrams: %q", payload, got[payload], count, datagramStrings(datagrams))
		}
	}
}

func datagramStrings(datagrams [][]byte) []string {
	values := make([]string, len(datagrams))
	for index, payload := range datagrams {
		values[index] = string(payload)
	}
	return values
}
