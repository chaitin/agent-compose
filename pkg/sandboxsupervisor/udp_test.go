package sandboxsupervisor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
)

const proxyOKResponse = "HTTP/1.1 200 Connection Established\r\n\r\n"

// scriptedProxy is a fake daemon forward proxy. It records every CONNECT
// request and invokes the handler once the request headers have been read.
type scriptedProxy struct {
	listener net.Listener
	handler  func(conn net.Conn, reader *bufio.Reader, request string)

	mu       sync.Mutex
	requests []string
}

func startScriptedProxy(t *testing.T, handler func(conn net.Conn, reader *bufio.Reader, request string)) *scriptedProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake daemon proxy: %v", err)
	}
	proxy := &scriptedProxy{listener: listener, handler: handler}
	go proxy.serve()
	t.Cleanup(func() { _ = listener.Close() })
	return proxy
}

func (p *scriptedProxy) address() string { return p.listener.Addr().String() }

func (p *scriptedProxy) serve() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		go p.handle(conn)
	}
}

func (p *scriptedProxy) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	request, err := readProxyRequest(reader)
	if err != nil {
		return
	}
	p.mu.Lock()
	p.requests = append(p.requests, request)
	p.mu.Unlock()
	p.handler(conn, reader, request)
}

func readProxyRequest(reader *bufio.Reader) (string, error) {
	var request strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		request.WriteString(line)
		if strings.TrimRight(line, "\r\n") == "" {
			return request.String(), nil
		}
	}
}

func (p *scriptedProxy) lastRequest() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		return ""
	}
	return p.requests[len(p.requests)-1]
}

func (p *scriptedProxy) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// echoProxyHandler answers CONNECT with 200 and an optional pushed payload, then
// echoes every byte the relay sends.
func echoProxyHandler(push []byte) func(net.Conn, *bufio.Reader, string) {
	return func(conn net.Conn, reader *bufio.Reader, _ string) {
		response := append([]byte(proxyOKResponse), push...)
		if _, err := conn.Write(response); err != nil {
			return
		}
		_, _ = io.Copy(conn, reader)
	}
}

func TestServerConnectsUDPTunnelThroughTheDaemonProxy(t *testing.T) {
	// The pushed bytes model the daemon starting a UDP flow immediately after
	// its CONNECT response; the handshake readers on both sides must preserve
	// them. The payload is one framed UDP datagram.
	datagram := []byte("hello-udp")
	pushedFrame := make([]byte, 4+len(datagram))
	binary.BigEndian.PutUint32(pushedFrame, uint32(len(datagram)))
	copy(pushedFrame[4:], datagram)
	proxy := startScriptedProxy(t, echoProxyHandler(pushedFrame))
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	startSupervisor(t, ServerOptions{
		SocketPath: socket,
		Token:      testToken,
		SandboxID:  "sandbox-1",
		ProxyURL:   "http://sandbox-1:secret@" + proxy.address(),
	})

	client := &Client{SocketPath: socket, Token: testToken, SandboxID: "sandbox-1", Timeout: 2 * time.Second}
	conn, err := client.ConnectUDP(context.Background(), "Allowed.Example:5353", Identity{
		SessionID: "session-1",
		Marker:    "marker-1",
		PID:       42,
		Binary:    "/usr/bin/curl",
	})
	if err != nil {
		t.Fatalf("ConnectUDP() error = %v, want nil", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set UDP tunnel deadline: %v", err)
	}

	gotPush := make([]byte, len(pushedFrame))
	if _, err := io.ReadFull(conn, gotPush); err != nil {
		t.Fatalf("read pushed UDP frame: %v", err)
	}
	if !bytes.Equal(gotPush, pushedFrame) {
		t.Fatalf("pushed UDP frame = %x, want %x", gotPush, pushedFrame)
	}

	clientDatagram := []byte("query-udp")
	clientFrame := make([]byte, 4+len(clientDatagram))
	binary.BigEndian.PutUint32(clientFrame, uint32(len(clientDatagram)))
	copy(clientFrame[4:], clientDatagram)
	if _, err := conn.Write(clientFrame); err != nil {
		t.Fatalf("write UDP frame through relay: %v", err)
	}
	echoed := make([]byte, len(clientFrame))
	if _, err := io.ReadFull(conn, echoed); err != nil {
		t.Fatalf("read echoed UDP frame: %v", err)
	}
	if !bytes.Equal(echoed, clientFrame) {
		t.Fatalf("echoed UDP frame = %x, want %x", echoed, clientFrame)
	}

	request := proxy.lastRequest()
	wantAuth := "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("sandbox-1:secret"))
	for _, want := range []string{
		"CONNECT allowed.example:5353 HTTP/1.1",
		wantAuth,
		egress.IdentityHeaderSandbox + ": sandbox-1",
		egress.IdentityHeaderSession + ": session-1",
		egress.IdentityHeaderMarker + ": marker-1",
		egress.IdentityHeaderPID + ": 42",
		egress.IdentityHeaderBinary + ": " + base64.StdEncoding.EncodeToString([]byte("/usr/bin/curl")),
		egress.TransportHeader + ": " + egress.TransportHeaderUDP,
	} {
		if !strings.Contains(request, want+"\r\n") {
			t.Fatalf("proxy CONNECT request %q does not contain %q", request, want)
		}
	}
	if !strings.HasSuffix(request, "\r\n\r\n") {
		t.Fatalf("proxy CONNECT request missing header terminator: %q", request)
	}
	if count := strings.Count(request, egress.TransportHeader); count != 1 {
		t.Fatalf("proxy CONNECT request carries %s %d times, want 1: %q", egress.TransportHeader, count, request)
	}
}

func TestServerUDPTunnelIgnoresDirectEndpoints(t *testing.T) {
	accepted := make(chan struct{}, 4)
	directListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct endpoint: %v", err)
	}
	t.Cleanup(func() { _ = directListener.Close() })
	go func() {
		for {
			conn, err := directListener.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			_ = conn.Close()
		}
	}()
	direct := directListener.Addr().String()

	proxy := startScriptedProxy(t, echoProxyHandler(nil))
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	startSupervisor(t, ServerOptions{
		SocketPath:      socket,
		Token:           testToken,
		SandboxID:       "sandbox-1",
		ProxyURL:        "http://sandbox-1:secret@" + proxy.address(),
		DirectEndpoints: []string{direct},
	})
	client := &Client{SocketPath: socket, Token: testToken, SandboxID: "sandbox-1", Timeout: 2 * time.Second}

	udpConn, err := client.ConnectUDP(context.Background(), direct, Identity{})
	if err != nil {
		t.Fatalf("ConnectUDP() to a direct endpoint error = %v, want the proxy path", err)
	}
	_ = udpConn.Close()
	if proxy.requestCount() != 1 {
		t.Fatalf("proxy received %d UDP requests, want 1", proxy.requestCount())
	}
	if !strings.Contains(proxy.lastRequest(), egress.TransportHeader+": "+egress.TransportHeaderUDP) {
		t.Fatalf("proxy UDP request lacks the transport header: %q", proxy.lastRequest())
	}
	select {
	case <-accepted:
		t.Fatal("UDP tunnel connected directly to a DirectEndpoint, want the daemon proxy")
	default:
	}

	tcpConn, err := client.Connect(context.Background(), direct, Identity{})
	if err != nil {
		t.Fatalf("Connect() to a direct endpoint error = %v, want nil", err)
	}
	_ = tcpConn.Close()
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("TCP Connect did not use the configured direct endpoint")
	}
	if proxy.requestCount() != 1 {
		t.Fatalf("TCP direct Connect reached the proxy: request count = %d, want 1", proxy.requestCount())
	}
}

func TestServerUDPFailsClosedWhenProxyDenies(t *testing.T) {
	proxy := startScriptedProxy(t, func(conn net.Conn, _ *bufio.Reader, _ string) {
		_, _ = conn.Write([]byte("HTTP/1.1 403 Forbidden\r\n\r\n"))
	})
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	startSupervisor(t, ServerOptions{
		SocketPath: socket,
		Token:      testToken,
		SandboxID:  "sandbox-1",
		ProxyURL:   "http://sandbox-1:secret@" + proxy.address(),
	})

	client := &Client{SocketPath: socket, Token: testToken, SandboxID: "sandbox-1", Timeout: 2 * time.Second}
	conn, err := client.ConnectUDP(context.Background(), "denied.example:443", Identity{})
	if err == nil {
		_ = conn.Close()
		t.Fatal("ConnectUDP() error = nil, want a refusal when the proxy denies the destination")
	}
	if !errors.Is(err, ErrSupervisorUnavailable) {
		t.Fatalf("ConnectUDP() error = %v, want ErrSupervisorUnavailable", err)
	}
	if !strings.Contains(err.Error(), "UDP tunnel unavailable") {
		t.Fatalf("ConnectUDP() error = %q, want the UDP tunnel refusal reason", err)
	}
	if !strings.Contains(proxy.lastRequest(), egress.TransportHeader+": "+egress.TransportHeaderUDP) {
		t.Fatalf("denied UDP request lacks the transport header: %q", proxy.lastRequest())
	}
}

func TestServerUDPFailsClosedWhenProxyIsUnreachable(t *testing.T) {
	unreachable, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve an unreachable proxy address: %v", err)
	}
	address := unreachable.Addr().String()
	if err := unreachable.Close(); err != nil {
		t.Fatalf("close the reserved proxy address: %v", err)
	}
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	startSupervisor(t, ServerOptions{
		SocketPath: socket,
		Token:      testToken,
		SandboxID:  "sandbox-1",
		ProxyURL:   "http://sandbox-1:secret@" + address,
	})

	client := &Client{SocketPath: socket, Token: testToken, SandboxID: "sandbox-1", Timeout: 2 * time.Second}
	conn, err := client.ConnectUDP(context.Background(), "allowed.example:443", Identity{})
	if err == nil {
		_ = conn.Close()
		t.Fatal("ConnectUDP() error = nil, want a refusal when the proxy cannot be reached")
	}
	if !errors.Is(err, ErrSupervisorUnavailable) {
		t.Fatalf("ConnectUDP() error = %v, want ErrSupervisorUnavailable", err)
	}
	if !strings.Contains(err.Error(), "UDP tunnel unavailable") {
		t.Fatalf("ConnectUDP() error = %q, want the UDP tunnel refusal reason", err)
	}
}

func TestServerUDPRelayClosesWhenProxyEnds(t *testing.T) {
	proxy := startScriptedProxy(t, func(conn net.Conn, _ *bufio.Reader, _ string) {
		_, _ = conn.Write([]byte(proxyOKResponse + "last-frame"))
	})
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	startSupervisor(t, ServerOptions{
		SocketPath: socket,
		Token:      testToken,
		SandboxID:  "sandbox-1",
		ProxyURL:   "http://sandbox-1:secret@" + proxy.address(),
	})

	client := &Client{SocketPath: socket, Token: testToken, SandboxID: "sandbox-1", Timeout: 2 * time.Second}
	conn, err := client.ConnectUDP(context.Background(), "allowed.example:443", Identity{})
	if err != nil {
		t.Fatalf("ConnectUDP() error = %v, want nil", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set UDP tunnel deadline: %v", err)
	}
	got := make([]byte, len("last-frame"))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read frame sent before proxy close: %v", err)
	}
	if string(got) != "last-frame" {
		t.Fatalf("frame = %q, want %q", got, "last-frame")
	}
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read after proxy close error = %v, want EOF", err)
	}
}

func TestServerUDPRelayClosesUpstreamWhenClientEnds(t *testing.T) {
	proxyClosed := make(chan struct{}, 1)
	proxy := startScriptedProxy(t, func(conn net.Conn, reader *bufio.Reader, _ string) {
		if _, err := conn.Write([]byte(proxyOKResponse)); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, reader)
		proxyClosed <- struct{}{}
	})
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	startSupervisor(t, ServerOptions{
		SocketPath: socket,
		Token:      testToken,
		SandboxID:  "sandbox-1",
		ProxyURL:   "http://sandbox-1:secret@" + proxy.address(),
	})

	client := &Client{SocketPath: socket, Token: testToken, SandboxID: "sandbox-1", Timeout: 2 * time.Second}
	conn, err := client.ConnectUDP(context.Background(), "allowed.example:443", Identity{})
	if err != nil {
		t.Fatalf("ConnectUDP() error = %v, want nil", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close UDP tunnel: %v", err)
	}
	select {
	case <-proxyClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy connection stayed open after the UDP client closed")
	}
}

func TestServerUDPRelayPreservesPipelinedClientFrame(t *testing.T) {
	proxy := startScriptedProxy(t, echoProxyHandler(nil))
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	startSupervisor(t, ServerOptions{
		SocketPath: socket,
		Token:      testToken,
		SandboxID:  "sandbox-1",
		ProxyURL:   "http://sandbox-1:secret@" + proxy.address(),
	})

	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial supervisor socket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set supervisor deadline: %v", err)
	}
	// Pipeline one UDP datagram frame immediately after the handshake, the way
	// a caller may write request and first frame together.
	frame := []byte{0, 0, 0, 4, 'p', 'i', 'n', 'g'}
	var handshake bytes.Buffer
	if err := WriteRequest(&handshake, Request{
		Version:     ProtocolVersion,
		Op:          OpUDP,
		Token:       testToken,
		SandboxID:   "sandbox-1",
		Destination: "allowed.example:443",
	}); err != nil {
		t.Fatalf("write supervisor request: %v", err)
	}
	if _, err := conn.Write(append(handshake.Bytes(), frame...)); err != nil {
		t.Fatalf("write pipelined supervisor request and frame: %v", err)
	}

	reader := bufio.NewReader(conn)
	response, err := ReadResponse(reader)
	if err != nil {
		t.Fatalf("read supervisor response: %v", err)
	}
	if !response.OK {
		t.Fatalf("supervisor refused pipelined UDP request: %q", response.Reason)
	}
	echoed := make([]byte, len(frame))
	if _, err := io.ReadFull(reader, echoed); err != nil {
		t.Fatalf("read echoed pipelined frame: %v", err)
	}
	if !bytes.Equal(echoed, frame) {
		t.Fatalf("echoed pipelined frame = %x, want %x", echoed, frame)
	}
}

func TestClientUDPFailsClosedAgainstLegacySupervisor(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen legacy supervisor socket: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	requests := make(chan Request, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		request, err := ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		requests <- request
		// This is how a supervisor that predates OpUDP answers an operation it
		// does not know.
		_ = WriteResponse(conn, Response{Reason: "unsupported operation"})
	}()

	client := &Client{SocketPath: socket, Token: testToken, SandboxID: "sandbox-1", Timeout: 2 * time.Second}
	conn, err := client.ConnectUDP(context.Background(), "allowed.example:443", Identity{
		SessionID: "session-1",
		Marker:    "marker-1",
		PID:       7,
		Binary:    "/usr/bin/curl",
	})
	if err == nil {
		_ = conn.Close()
		t.Fatal("ConnectUDP() against a legacy supervisor error = nil, want fail closed")
	}
	if !errors.Is(err, ErrSupervisorUnavailable) {
		t.Fatalf("ConnectUDP() error = %v, want ErrSupervisorUnavailable", err)
	}
	if !strings.Contains(err.Error(), "unsupported operation") {
		t.Fatalf("ConnectUDP() error = %q, want the unsupported operation reason", err)
	}

	select {
	case request := <-requests:
		if request.Op != OpUDP {
			t.Fatalf("legacy supervisor request op = %q, want %q", request.Op, OpUDP)
		}
		if request.Version != ProtocolVersion || request.Token != testToken {
			t.Fatalf("legacy supervisor request version/token = %d/%q, want %d/%q", request.Version, request.Token, ProtocolVersion, testToken)
		}
		if request.SandboxID != "sandbox-1" || request.Destination != "allowed.example:443" {
			t.Fatalf("legacy supervisor request sandbox/destination = %q/%q", request.SandboxID, request.Destination)
		}
		if request.SessionID != "session-1" || request.Marker != "marker-1" || request.PID != 7 || request.Binary != "/usr/bin/curl" {
			t.Fatalf("legacy supervisor request lost attribution: %+v", request)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("legacy supervisor did not receive the UDP request")
	}
}

func TestServerRejectsUnknownOperation(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "supervisor.sock")
	startSupervisor(t, ServerOptions{
		SocketPath: socket,
		Token:      testToken,
		SandboxID:  "sandbox-1",
		ProxyURL:   "http://sandbox-1:secret@127.0.0.1:1",
	})

	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial supervisor socket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set supervisor deadline: %v", err)
	}
	if err := WriteRequest(conn, Request{
		Version:   ProtocolVersion,
		Op:        "future-transport",
		Token:     testToken,
		SandboxID: "sandbox-1",
	}); err != nil {
		t.Fatalf("write unknown operation request: %v", err)
	}
	response, err := ReadResponse(bufio.NewReader(conn))
	if err != nil {
		t.Fatalf("read supervisor response: %v", err)
	}
	if response.OK {
		t.Fatal("unknown operation response OK = true, want false")
	}
	if response.Reason != "unsupported operation" {
		t.Fatalf("unknown operation reason = %q, want %q", response.Reason, "unsupported operation")
	}
}
