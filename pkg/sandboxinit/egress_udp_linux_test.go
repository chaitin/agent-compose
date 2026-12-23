//go:build linux

package sandboxinit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/chaitin/agent-compose/pkg/egress"
	"golang.org/x/sys/unix"
)

// fakeUDPTunnelProxy is a host-local fake daemon forward proxy that speaks the
// CONNECT + 4-byte length framed UDP tunnel protocol. It records each request
// and every datagram frame so tests can assert the exact wire contract without
// touching a real network or the public internet.
type fakeUDPTunnelProxy struct {
	listener net.Listener
	status   string

	mu        sync.Mutex
	requests  []string
	datagrams [][]byte
	active    int
	// closeAfterFrames makes the fake daemon close a tunnel after echoing that
	// many datagram frames, so tests can drive a half-closed peer immediately.
	closeAfterFrames int
	echoed           int
}

func startFakeUDPTunnelProxy(t *testing.T, status string) *fakeUDPTunnelProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &fakeUDPTunnelProxy{listener: listener, status: status}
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

func (p *fakeUDPTunnelProxy) handle(conn net.Conn) {
	p.mu.Lock()
	p.active++
	p.mu.Unlock()
	defer func() {
		_ = conn.Close()
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
	}()

	reader := bufio.NewReader(conn)
	header, err := readProxyHeader(reader)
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
	scratch := make([]byte, egress.MaxUDPDatagramSize)
	for {
		payload, err := readTestUDPFrame(reader, scratch)
		if err != nil {
			return
		}
		p.mu.Lock()
		p.datagrams = append(p.datagrams, append([]byte(nil), payload...))
		p.echoed++
		closeTunnel := p.closeAfterFrames > 0 && p.echoed >= p.closeAfterFrames
		p.mu.Unlock()
		if err := writeTestUDPFrame(conn, payload); err != nil {
			return
		}
		if closeTunnel {
			return
		}
	}
}

func (p *fakeUDPTunnelProxy) url(user, password string) string {
	return fmt.Sprintf("http://%s:%s@%s", user, password, p.listener.Addr().String())
}

func (p *fakeUDPTunnelProxy) receivedRequests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.requests...)
}

func (p *fakeUDPTunnelProxy) receivedDatagrams() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	datagrams := make([][]byte, len(p.datagrams))
	for index, payload := range p.datagrams {
		datagrams[index] = append([]byte(nil), payload...)
	}
	return datagrams
}

func (p *fakeUDPTunnelProxy) activeConnections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active
}

func (p *fakeUDPTunnelProxy) setCloseAfterFrames(frames int) {
	p.mu.Lock()
	p.closeAfterFrames = frames
	p.echoed = 0
	p.mu.Unlock()
}

func waitForProxyActive(t *testing.T, proxy *fakeUDPTunnelProxy, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := proxy.activeConnections(); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake UDP tunnel active connections = %d, want %d", proxy.activeConnections(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readTestUDPFrame and writeTestUDPFrame implement the wire protocol
// independently of production helpers so tests can catch framing mistakes.
func readTestUDPFrame(reader io.Reader, scratch []byte) ([]byte, error) {
	var header [egress.UDPFrameHeaderSize]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length > egress.MaxUDPDatagramSize {
		return nil, fmt.Errorf("test frame length %d exceeds %d", length, egress.MaxUDPDatagramSize)
	}
	if int(length) > len(scratch) {
		return nil, fmt.Errorf("test frame length %d exceeds receive buffer", length)
	}
	if length > 0 {
		if _, err := io.ReadFull(reader, scratch[:length]); err != nil {
			return nil, err
		}
	}
	return scratch[:length], nil
}

func writeTestUDPFrame(writer io.Writer, payload []byte) error {
	if len(payload) > egress.MaxUDPDatagramSize {
		return fmt.Errorf("test payload %d exceeds frame limit", len(payload))
	}
	var header [egress.UDPFrameHeaderSize]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	if _, err := writer.Write(header[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := writer.Write(payload)
	return err
}

func startUDPEnforceInit(t *testing.T, proxyURL string) (string, <-chan EgressAuditEvent) {
	t.Helper()
	t.Setenv("HTTP_PROXY", proxyURL)
	events := make(chan EgressAuditEvent, 16)
	_, socket := startTestInitWithOptions(t, Options{
		SandboxID:       "sandbox-1",
		MainShell:       "sleep 120",
		EgressMode:      EgressModeEnforce,
		EgressAuditSink: func(event EgressAuditEvent) { events <- event },
	})
	return socket, events
}

func runEgressUDPHelper(ctx context.Context, socket, mode, target, dnsName string) (string, error) {
	return runEgressHelperRequest(ctx, socket, Request{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestEgressUDPHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_INIT_UDP_HELPER":  "1",
			"INIT_EGRESS_UDP_MODE":     mode,
			"INIT_EGRESS_UDP_TARGET":   target,
			"INIT_EGRESS_UDP_DNS_NAME": dnsName,
		},
	})
}

func waitForUDPAuditEvent(t *testing.T, events <-chan EgressAuditEvent, match func(EgressAuditEvent) bool) EgressAuditEvent {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case event := <-events:
			if match(event) {
				return event
			}
		case <-deadline:
			t.Fatal("timed out waiting for the expected UDP audit event")
		}
	}
}

func assertNoUDPAuditEvents(t *testing.T, events <-chan EgressAuditEvent) {
	t.Helper()
	if extra := drainUDPAuditEvents(events); len(extra) > 0 {
		t.Fatalf("unexpected extra UDP audit events: %+v", extra)
	}
}

func assertRequestHeader(t *testing.T, request string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(request, want) {
			t.Fatalf("CONNECT request does not contain %q:\n%s", want, request)
		}
	}
	if strings.Count(request, egressTransportHeaderLine()) != 1 {
		t.Fatalf("CONNECT request should carry exactly one transport header:\n%s", request)
	}
}

func egressTransportHeaderLine() string {
	return "X-Agent-Compose-Transport: udp\r\n"
}

// TestEgressUDPHelperProcess is the workload helper executed by the host-level
// init tests. It only runs when the parent test launches this binary through
// sandbox init with GO_WANT_INIT_UDP_HELPER=1.
func TestEgressUDPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_INIT_UDP_HELPER") != "1" {
		return
	}
	mode := os.Getenv("INIT_EGRESS_UDP_MODE")
	target := os.Getenv("INIT_EGRESS_UDP_TARGET")
	fail := func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
		os.Exit(1)
	}

	switch mode {
	case "connect-echo":
		fd, from := udpHelperConnect(target, fail)
		defer func() { _ = unix.Close(fd) }()
		peer, err := unix.Getpeername(fd)
		if err != nil {
			fail("getpeername-error:%v", err)
		}
		fmt.Printf("peer %s\n", udpHelperSockaddr(peer))

		if err := unix.Send(fd, []byte("send-ping"), 0); err != nil {
			fail("send-error:%v", err)
		}
		buffer := make([]byte, 2048)
		read, source, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("recvfrom-error:%v", err)
		}
		fmt.Printf("%s from %s\n", "recv", udpHelperSockaddr(source))
		fmt.Printf("recv-payload %s\n", buffer[:read])

		if _, err := unix.Write(fd, []byte("write-ping")); err != nil {
			fail("write-error:%v", err)
		}
		read, source, err = unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("write-recvfrom-error:%v", err)
		}
		fmt.Printf("write-from %s\n", udpHelperSockaddr(source))
		fmt.Printf("write-payload %s\n", buffer[:read])

		if err := unix.Send(fd, []byte("msg-ping"), 0); err != nil {
			fail("msg-send-error:%v", err)
		}
		read, _, _, source, err = unix.Recvmsg(fd, buffer, nil, 0)
		if err != nil {
			fail("recvmsg-error:%v", err)
		}
		fmt.Printf("msg-from %s\n", udpHelperSockaddr(source))
		fmt.Printf("msg-payload %s\n", buffer[:read])
		_ = from
	case "connect-deny":
		fd, _ := udpHelperConnect(target, fail)
		defer func() { _ = unix.Close(fd) }()
		fail("connect-unexpectedly-succeeded")
	case "sendmmsg":
		fd, _ := udpHelperConnect(target, fail)
		defer func() { _ = unix.Close(fd) }()
		sent, err := sendTestmmsg(fd, []testSendmmsg{
			{payload: []byte("one")},
			{payload: []byte("two")},
		})
		if err != nil {
			fail("sendmmsg-error:%v", err)
		}
		fmt.Printf("sendmmsg-sent:%d\n", sent)
		buffer := make([]byte, 2048)
		for index := 0; index < sent; index++ {
			read, source, err := unix.Recvfrom(fd, buffer, 0)
			if err != nil {
				fail("sendmmsg-recvfrom-error:%v", err)
			}
			fmt.Printf("mmsg-from %s\n", udpHelperSockaddr(source))
			fmt.Printf("mmsg-payload %s\n", buffer[:read])
		}
	case "dns-target":
		name := os.Getenv("INIT_EGRESS_UDP_DNS_NAME")
		addresses, err := net.LookupHost(name)
		if err != nil || len(addresses) == 0 {
			fail("lookup-error:%v", err)
		}
		ip := net.ParseIP(addresses[0])
		if ip == nil {
			fail("lookup-error:non-ip answer %q", addresses[0])
		}
		fmt.Printf("synthetic %s\n", ip)
		address := &net.UDPAddr{IP: ip, Port: 443}
		fd, err := udpHelperConnectAddr(address)
		if err != nil {
			fail("connect-error:%v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		peer, err := unix.Getpeername(fd)
		if err != nil {
			fail("getpeername-error:%v", err)
		}
		fmt.Printf("peer %s\n", udpHelperSockaddr(peer))
		if err := unix.Send(fd, []byte("dns-ping"), 0); err != nil {
			fail("send-error:%v", err)
		}
		buffer := make([]byte, 2048)
		read, source, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("recvfrom-error:%v", err)
		}
		fmt.Printf("from %s\n", udpHelperSockaddr(source))
		fmt.Printf("recv-payload %s\n", buffer[:read])
	case "disconnect":
		fd, _ := udpHelperConnect(target, fail)
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Send(fd, []byte("disconnect-ping"), 0); err != nil {
			fail("send-error:%v", err)
		}
		buffer := make([]byte, 2048)
		read, source, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("recvfrom-error:%v", err)
		}
		fmt.Printf("from %s\n", udpHelperSockaddr(source))
		fmt.Printf("recv-payload %s\n", buffer[:read])
		raw := unix.RawSockaddr{Family: unix.AF_UNSPEC}
		_, _, errno := unix.Syscall(unix.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&raw)), unsafe.Sizeof(raw))
		fmt.Printf("disconnect:%d\n", int(errno))
		if errno != 0 {
			os.Exit(1)
		}
		_, err = unix.Getpeername(fd)
		fmt.Printf("post-disconnect-peer:%v\n", err)
		if err == nil {
			fail("post-disconnect-peer:unexpected success")
		}
	case "recvfrom-flags":
		fd, _ := udpHelperConnect(target, fail)
		defer func() { _ = unix.Close(fd) }()
		buffer := make([]byte, 2048)
		_, _, err := unix.Recvfrom(fd, buffer, unix.MSG_DONTWAIT)
		fmt.Printf("dontwait-eagain:%t\n", errors.Is(err, unix.EAGAIN))
		if !errors.Is(err, unix.EAGAIN) {
			fail("dontwait-error:%v", err)
		}
		if err := unix.Send(fd, []byte("peek-ping"), 0); err != nil {
			fail("send-error:%v", err)
		}
		peekRead, peekSource, err := unix.Recvfrom(fd, buffer, unix.MSG_PEEK)
		if err != nil {
			fail("peek-error:%v", err)
		}
		fmt.Printf("peek-from %s\n", udpHelperSockaddr(peekSource))
		fmt.Printf("peek-payload %s\n", buffer[:peekRead])
		read, source, err := unix.Recvfrom(fd, buffer, 0)
		if err != nil {
			fail("consuming-recvfrom-error:%v", err)
		}
		fmt.Printf("consuming-from %s\n", udpHelperSockaddr(source))
		fmt.Printf("consuming-payload %s\n", buffer[:read])
	case "go-udp":
		conn, err := net.DialTimeout("udp", target, 5*time.Second)
		if err != nil {
			fail("go-dial-error:%v", err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Printf("go-peer %s\n", conn.RemoteAddr())
		if _, err := conn.Write([]byte("go-ping")); err != nil {
			fail("go-write-error:%v", err)
		}
		buffer := make([]byte, 2048)
		udpConn, ok := conn.(*net.UDPConn)
		if !ok {
			fail("go-connection-type:%T", conn)
		}
		read, source, err := udpConn.ReadFromUDP(buffer)
		if err != nil {
			fail("go-read-error:%v", err)
		}
		fmt.Printf("go-from %s\n", source)
		fmt.Printf("go-payload %s\n", buffer[:read])
	default:
		fail("unknown-mode:%s", mode)
	}
}

func udpHelperConnect(target string, fail func(string, ...any)) (int, *net.UDPAddr) {
	address, err := net.ResolveUDPAddr("udp", target)
	if err != nil {
		fail("resolve-error:%v", err)
	}
	fd, err := udpHelperConnectAddr(address)
	if err != nil {
		fail("connect-error:%v", err)
	}
	return fd, address
}

func udpHelperConnectAddr(address *net.UDPAddr) (int, error) {
	family := unix.AF_INET
	if address.IP.To4() == nil {
		family = unix.AF_INET6
	}
	sockaddr, err := unixSockaddrFromUDPAddr(address)
	if err != nil {
		return -1, err
	}
	fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err := unix.Connect(fd, sockaddr); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func udpHelperSockaddr(address unix.Sockaddr) string {
	switch value := address.(type) {
	case *unix.SockaddrInet4:
		return net.JoinHostPort(net.IP(value.Addr[:]).String(), strconv.Itoa(value.Port))
	case *unix.SockaddrInet6:
		return net.JoinHostPort(net.IP(value.Addr[:]).String(), strconv.Itoa(value.Port))
	default:
		return fmt.Sprintf("%T", address)
	}
}

func TestUDPTunnelFrameProtocol(t *testing.T) {
	payloads := [][]byte{
		{},
		[]byte("one"),
		bytes.Repeat([]byte("x"), egress.MaxUDPDatagramSize),
	}
	var wire bytes.Buffer
	for _, payload := range payloads {
		if err := writeTestUDPFrame(&wire, payload); err != nil {
			t.Fatalf("writeTestUDPFrame(%d bytes) error = %v", len(payload), err)
		}
	}
	encoded := wire.Bytes()
	if len(encoded) < 4 || !bytes.Equal(encoded[:4], []byte{0, 0, 0, 0}) {
		t.Fatalf("empty datagram frame = %x, want a zero big-endian length", encoded[:min(4, len(encoded))])
	}
	if !bytes.Equal(encoded[4:8], []byte{0, 0, 0, 3}) {
		t.Fatalf("second frame header = %x, want 3 in big-endian", encoded[4:8])
	}

	reader := bytes.NewReader(encoded)
	scratch := make([]byte, egress.MaxUDPDatagramSize)
	for index, want := range payloads {
		got, err := egress.ReadUDPFrame(reader, scratch)
		if err != nil {
			t.Fatalf("ReadUDPFrame(frame %d) error = %v", index, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("frame %d payload length = %d, want %d", index, len(got), len(want))
		}
	}
	if _, err := egress.ReadUDPFrame(reader, scratch); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadUDPFrame() at end error = %v, want EOF", err)
	}

	var oversized bytes.Buffer
	var header [egress.UDPFrameHeaderSize]byte
	binary.BigEndian.PutUint32(header[:], egress.MaxUDPDatagramSize+1)
	oversized.Write(header[:])
	if _, err := egress.ReadUDPFrame(&oversized, scratch); err == nil {
		t.Fatal("ReadUDPFrame() accepted an oversized frame length")
	}
	if _, err := egress.EncodeUDPFrame(nil, make([]byte, egress.MaxUDPDatagramSize+1)); err == nil {
		t.Fatal("EncodeUDPFrame() accepted an oversized datagram")
	}
}

func TestEncodeUDPFrameMatchesWrittenFrames(t *testing.T) {
	for _, payload := range [][]byte{
		{},
		[]byte("one"),
		bytes.Repeat([]byte("x"), egress.MaxUDPDatagramSize),
	} {
		var want bytes.Buffer
		if err := writeTestUDPFrame(&want, payload); err != nil {
			t.Fatalf("writeTestUDPFrame(%d bytes) error = %v", len(payload), err)
		}
		buffer := make([]byte, egress.UDPFrameHeaderSize+len(payload))
		got, err := egress.EncodeUDPFrame(buffer, payload)
		if err != nil {
			t.Fatalf("EncodeUDPFrame(%d bytes) error = %v", len(payload), err)
		}
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("EncodeUDPFrame(%d bytes) = %x, want %x", len(payload), got, want.Bytes())
		}
		reused, err := egress.EncodeUDPFrame(buffer[:0], payload)
		if err != nil {
			t.Fatalf("EncodeUDPFrame(%d bytes, reused buffer) error = %v", len(payload), err)
		}
		if len(reused) > 0 && &reused[0] != &got[0] {
			t.Fatalf("EncodeUDPFrame(%d bytes) allocated instead of reusing the buffer", len(payload))
		}
	}
	if _, err := egress.EncodeUDPFrame(nil, make([]byte, egress.MaxUDPDatagramSize+1)); err == nil {
		t.Fatal("EncodeUDPFrame() accepted an oversized datagram")
	}
}

// recordingConn is a minimal net.Conn that records each tunnel Write so tests
// can prove one datagram frame is written in a single call.
type recordingConn struct {
	mu      sync.Mutex
	writes  int
	data    bytes.Buffer
	written chan []byte
}

func (c *recordingConn) Read([]byte) (int, error) { return 0, io.EOF }

func (c *recordingConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	written, err := c.data.Write(p)
	c.mu.Unlock()
	if c.written != nil {
		c.written <- append([]byte(nil), p...)
	}
	return written, err
}

func (c *recordingConn) Close() error                     { return nil }
func (c *recordingConn) LocalAddr() net.Addr              { return nil }
func (c *recordingConn) RemoteAddr() net.Addr             { return nil }
func (c *recordingConn) SetDeadline(time.Time) error      { return nil }
func (c *recordingConn) SetReadDeadline(time.Time) error  { return nil }
func (c *recordingConn) SetWriteDeadline(time.Time) error { return nil }

func (c *recordingConn) writeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

func (c *recordingConn) recorded() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.data.Bytes()...)
}

func TestUDPRelayStreamSendWritesOneFramePerWrite(t *testing.T) {
	conn := &recordingConn{}
	stream := &udpRelayStream{
		idleTimeout: time.Second,
		tunnel:      &udpTunnel{conn: conn},
		stopped:     make(chan struct{}),
	}
	payloads := [][]byte{[]byte("one"), bytes.Repeat([]byte("two"), 32), {}}
	var want bytes.Buffer
	for _, payload := range payloads {
		if err := writeTestUDPFrame(&want, payload); err != nil {
			t.Fatal(err)
		}
		if err := stream.send(payload, time.Second); err != nil {
			t.Fatalf("send(%d bytes) error = %v", len(payload), err)
		}
	}
	if got := conn.writeCount(); got != len(payloads) {
		t.Fatalf("send() made %d Write calls for %d frames, want one per frame", got, len(payloads))
	}
	if !bytes.Equal(conn.recorded(), want.Bytes()) {
		t.Fatalf("send() wrote %x, want %x", conn.recorded(), want.Bytes())
	}
}

func TestUDPRelayStreamSendSerializesConcurrentFrames(t *testing.T) {
	conn := &recordingConn{}
	stream := &udpRelayStream{
		idleTimeout: time.Second,
		tunnel:      &udpTunnel{conn: conn},
		stopped:     make(chan struct{}),
	}
	const senders, perSender = 4, 8
	var wg sync.WaitGroup
	for sender := 0; sender < senders; sender++ {
		wg.Add(1)
		go func(sender int) {
			defer wg.Done()
			for index := 0; index < perSender; index++ {
				payload := []byte(fmt.Sprintf("sender-%d-frame-%d", sender, index))
				if err := stream.send(payload, time.Second); err != nil {
					t.Errorf("send() error = %v", err)
					return
				}
			}
		}(sender)
	}
	wg.Wait()
	total := senders * perSender
	if got := conn.writeCount(); got != total {
		t.Fatalf("concurrent send() made %d Write calls for %d frames, want one per frame", got, total)
	}
	reader := bytes.NewReader(conn.recorded())
	scratch := make([]byte, egress.MaxUDPDatagramSize)
	seen := make(map[string]int, total)
	for index := 0; index < total; index++ {
		frame, err := egress.ReadUDPFrame(reader, scratch)
		if err != nil {
			t.Fatalf("concurrent frame %d read error = %v", index, err)
		}
		seen[string(frame)]++
	}
	for sender := 0; sender < senders; sender++ {
		for index := 0; index < perSender; index++ {
			payload := fmt.Sprintf("sender-%d-frame-%d", sender, index)
			if seen[payload] != 1 {
				t.Fatalf("frame %q appeared %d times, want exactly once", payload, seen[payload])
			}
		}
	}
}

func TestUDPRelayStreamWorkloadToTunnelWritesOneFramePerWrite(t *testing.T) {
	relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()
	client, err := net.DialUDP("udp4", nil, relay.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	conn := &recordingConn{written: make(chan []byte, 4)}
	stream := &udpRelayStream{
		idleTimeout: time.Second,
		relay:       relay,
		tunnel:      &udpTunnel{conn: conn},
		stopped:     make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		stream.workloadToTunnel()
		close(done)
	}()
	payloads := [][]byte{[]byte("first"), []byte("second-frame")}
	scratch := make([]byte, egress.MaxUDPDatagramSize)
	for index, payload := range payloads {
		if _, err := client.Write(payload); err != nil {
			t.Fatal(err)
		}
		select {
		case frame := <-conn.written:
			decoded, err := egress.ReadUDPFrame(bytes.NewReader(frame), scratch)
			if err != nil {
				t.Fatalf("workload frame %d decode error = %v", index, err)
			}
			if !bytes.Equal(decoded, payload) {
				t.Fatalf("workload frame %d = %q, want %q", index, decoded, payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for workload frame %d", index)
		}
	}
	if got := conn.writeCount(); got != len(payloads) {
		t.Fatalf("workloadToTunnel made %d Write calls for %d frames, want one per frame", got, len(payloads))
	}
	_ = relay.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("workloadToTunnel did not stop after the relay closed")
	}
}

func TestUDPConnectRequestCarriesTransportAndAttribution(t *testing.T) {
	target := &egressProxyTarget{authHeader: "Basic dGVzdA=="}
	request := string(target.connectRequest(EgressAuditEvent{
		SandboxID: "sandbox-1",
		SessionID: "session-1",
		Marker:    "marker-1",
		PID:       42,
		Binary:    "/usr/bin/python3",
		Family:    "inet6",
		Host:      "2001:db8::1",
		Port:      443,
	}, egress.TransportUDP))
	for _, want := range []string{
		"CONNECT [2001:db8::1]:443 HTTP/1.1\r\n",
		"Host: [2001:db8::1]:443\r\n",
		"Proxy-Authorization: Basic dGVzdA==\r\n",
		"X-Agent-Compose-Sandbox: sandbox-1\r\n",
		"X-Agent-Compose-Session: session-1\r\n",
		"X-Agent-Compose-Marker: marker-1\r\n",
		"X-Agent-Compose-Pid: 42\r\n",
		"X-Agent-Compose-Binary-B64: L3Vzci9iaW4vcHl0aG9uMw==\r\n",
		egressTransportHeaderLine(),
	} {
		if !strings.Contains(request, want) {
			t.Fatalf("UDP CONNECT request does not contain %q:\n%s", want, request)
		}
	}
	if !strings.HasSuffix(request, "\r\n\r\n") {
		t.Fatalf("UDP CONNECT request does not end with a blank line: %q", request)
	}
	if !strings.HasSuffix(request, egressTransportHeaderLine()+"\r\n") {
		t.Fatalf("UDP CONNECT request does not end with the transport header: %q", request)
	}
	if strings.Count(request, egressTransportHeaderLine()) != 1 {
		t.Fatalf("UDP CONNECT request has the wrong transport header count:\n%s", request)
	}
}

func TestUDPRelayMappingRestoresOnlyMatchingPeer(t *testing.T) {
	s := &egressSupervisor{}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	original, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 443})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41234})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.rememberSocketDestination(fd, original, peer); err != nil {
		t.Fatalf("rememberSocketDestination() error = %v", err)
	}
	raw, mappedPeer, err := s.socketDestination(fd)
	if err != nil || !bytes.Equal(raw, original) || !bytes.Equal(mappedPeer, peer) {
		t.Fatalf("socketDestination() = %x/%x, %v; want original and relay peer", raw, mappedPeer, err)
	}
	alias, err := unix.Dup(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(alias) }()
	if raw, mappedPeer, err := s.socketDestination(alias); err != nil || !bytes.Equal(raw, original) || !bytes.Equal(mappedPeer, peer) {
		t.Fatalf("duplicated socket lost the relay mapping: %x/%x, %v", raw, mappedPeer, err)
	}

	matching := rawDNSReplySource(&unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}, Port: 41234})
	if got := restoreSocketReplySource(raw, mappedPeer, matching); !bytes.Equal(got, original) {
		t.Fatalf("restore with the relay peer = %x, want the original destination", got)
	}
	other := rawDNSReplySource(&unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}, Port: 41235})
	if got := restoreSocketReplySource(raw, mappedPeer, other); !bytes.Equal(got, other) {
		t.Fatalf("restore with another peer = %x, want the actual source", got)
	}
	dnsSource := rawDNSReplySource(&unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}, Port: 53})
	if got := restoreSocketReplySource(raw, mappedPeer, dnsSource); !bytes.Equal(got, dnsSource) {
		t.Fatalf("restore with a DNS stub source = %x, want the actual source", got)
	}

	// The DNS mapping path stays unchanged: a nil peer matches the DNS stub.
	dnsFD, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dnsFD) }()
	if err := s.rememberDNSSocket(dnsFD, original); err != nil {
		t.Fatalf("rememberDNSSocket() error = %v", err)
	}
	dnsRaw, dnsPeer, err := s.socketDestination(dnsFD)
	if err != nil || !bytes.Equal(dnsRaw, original) || dnsPeer != nil {
		t.Fatalf("DNS mapping = %x/%x, %v; want original with a nil peer", dnsRaw, dnsPeer, err)
	}
	if got := restoreSocketReplySource(dnsRaw, dnsPeer, dnsSource); !bytes.Equal(got, original) {
		t.Fatalf("DNS restore with a stub source = %x, want the original nameserver", got)
	}
	if got := restoreSocketReplySource(dnsRaw, dnsPeer, other); !bytes.Equal(got, other) {
		t.Fatalf("DNS restore with another source = %x, want the actual source", got)
	}
}

func TestDNSEvictionPrefersDNSMappingsOverRelayMappings(t *testing.T) {
	relay := dnsSocketDestination{raw: []byte("relay-destination"), peer: []byte("relay-peer"), lastUsed: 1}
	dns := dnsSocketDestination{raw: []byte("dns-nameserver"), lastUsed: 2}
	s := &egressSupervisor{dnsSockets: map[uint64]dnsSocketDestination{
		1: relay,
		2: dns,
	}}
	if !s.evictOldestDNSSocketLocked() {
		t.Fatal("evictOldestDNSSocketLocked() could not evict a DNS mapping")
	}
	if _, ok := s.dnsSockets[1]; !ok {
		t.Fatal("eviction removed the connected UDP relay mapping while a DNS mapping existed")
	}
	if _, ok := s.dnsSockets[2]; ok {
		t.Fatal("eviction kept the older DNS mapping")
	}
	s.dnsSockets[2] = dns
	if !s.evictOldestDNSSocketLocked() {
		t.Fatal("evictOldestDNSSocketLocked() could not evict a relay mapping when no DNS mapping remained")
	}
	if len(s.dnsSockets) != 1 {
		t.Fatalf("remaining mappings = %d, want one relay mapping", len(s.dnsSockets))
	}
}

func TestDNSEvictionProtectsUnconnectedFlowMappings(t *testing.T) {
	flowMapping := dnsSocketDestination{
		flows: map[netip.AddrPort][]byte{
			netip.MustParseAddrPort("127.0.0.1:42001"): []byte("flow-destination"),
		},
		lastUsed: 1,
	}
	connected := dnsSocketDestination{raw: []byte("relay-destination"), peer: []byte("relay-peer"), lastUsed: 2}
	dns := dnsSocketDestination{raw: []byte("dns-nameserver"), lastUsed: 3}
	s := &egressSupervisor{dnsSockets: map[uint64]dnsSocketDestination{
		1: flowMapping,
		2: connected,
		3: dns,
	}}
	if !s.evictOldestDNSSocketLocked() {
		t.Fatal("evictOldestDNSSocketLocked() could not evict the DNS mapping")
	}
	if _, ok := s.dnsSockets[1]; !ok {
		t.Fatal("eviction removed the unconnected UDP flow mapping while a DNS mapping existed")
	}
	if _, ok := s.dnsSockets[2]; !ok {
		t.Fatal("eviction removed the connected relay mapping while a DNS mapping existed")
	}
	if _, ok := s.dnsSockets[3]; ok {
		t.Fatal("eviction kept the DNS mapping instead of the older protected mappings")
	}
	if !s.evictOldestDNSSocketLocked() {
		t.Fatal("evictOldestDNSSocketLocked() could not evict a protected mapping in fallback")
	}
	if len(s.dnsSockets) != 1 {
		t.Fatalf("remaining mappings after fallback eviction = %d, want 1", len(s.dnsSockets))
	}
}

func TestInitEgressUDPConnectedTunnelAllowsAndRestoresSource(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "connect-echo", "203.0.113.9:443", "")
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	for _, want := range []string{
		"peer 203.0.113.9:443",
		"recv from 203.0.113.9:443",
		"recv-payload send-ping",
		"write-from 203.0.113.9:443",
		"write-payload write-ping",
		"msg-from 203.0.113.9:443",
		"msg-payload msg-ping",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
	requests := proxy.receivedRequests()
	if len(requests) != 1 {
		t.Fatalf("proxy requests = %d, want 1:\n%s", len(requests), strings.Join(requests, "\n"))
	}
	assertRequestHeader(t, requests[0],
		"CONNECT 203.0.113.9:443 HTTP/1.1\r\n",
		"Host: 203.0.113.9:443\r\n",
		"Proxy-Authorization: Basic ",
		"X-Agent-Compose-Sandbox: sandbox-1\r\n",
		"X-Agent-Compose-Session: ",
		egressTransportHeaderLine(),
	)
	datagrams := proxy.receivedDatagrams()
	if len(datagrams) != 3 {
		t.Fatalf("proxy datagrams = %d, want 3: %q", len(datagrams), datagrams)
	}
	for index, want := range []string{"send-ping", "write-ping", "msg-ping"} {
		if string(datagrams[index]) != want {
			t.Fatalf("datagram %d = %q, want %q", index, datagrams[index], want)
		}
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
	})
	if event.Host != "203.0.113.9" || event.Port != 443 || event.Family != "inet" {
		t.Fatalf("audit event = %+v, want an allowed inet 203.0.113.9:443", event)
	}
	// Receive/send restoration on the already-mediated socket must not emit
	// per-datagram allow events after the connect decision.
	assertNoUDPAuditEvents(t, events)
}

func TestInitEgressUDPConnectedTunnelDenies(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "403 Forbidden")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "connect-deny", "203.0.113.9:443", "")
	if err == nil || !strings.Contains(output, "connect-error:connection refused") {
		t.Fatalf("helper error = %v, output = %q; want a connection-refused UDP connect", err, output)
	}
	requests := proxy.receivedRequests()
	if len(requests) != 1 || !strings.Contains(requests[0], "CONNECT 203.0.113.9:443 HTTP/1.1\r\n") {
		t.Fatalf("proxy requests = %q, want the refused UDP CONNECT", requests)
	}
	assertRequestHeader(t, requests[0], egressTransportHeaderLine())
	if datagrams := proxy.receivedDatagrams(); len(datagrams) != 0 {
		t.Fatalf("proxy received %d datagrams after refusal, want none", len(datagrams))
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "deny"
	})
	if event.Host != "203.0.113.9" || event.Port != 443 || !strings.Contains(event.Reason, "denied the UDP destination") {
		t.Fatalf("audit event = %+v, want a denied UDP destination with a proxy-denial reason", event)
	}
}

func TestInitEgressUDPConnectedTunnelUnreachableFailsClosed(t *testing.T) {
	requireEnforceSupport(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	socket, events := startUDPEnforceInit(t, "http://sandbox-1:secret@"+address)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "connect-deny", "203.0.113.9:443", "")
	if err == nil || !strings.Contains(output, "connect-error:connection refused") {
		t.Fatalf("helper error = %v, output = %q; want a fail-closed refusal", err, output)
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "deny"
	})
	if !strings.Contains(event.Reason, "handshake failed") || event.Port != 443 {
		t.Fatalf("audit event = %+v, want a UDP tunnel handshake failure", event)
	}
}

func TestInitEgressUDPConnectedTunnelDNSTarget(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	waitForDNSPort(t)

	output, err := runEgressUDPHelper(ctx, socket, "dns-target", "", "allowed.example")
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	synthetic := outputLineValue(t, output, "synthetic ")
	expectedPeer := net.JoinHostPort(synthetic, "443")
	for _, want := range []string{
		"peer " + expectedPeer,
		"from " + expectedPeer,
		"recv-payload dns-ping",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
	requests := proxy.receivedRequests()
	if len(requests) != 1 {
		t.Fatalf("proxy requests = %d, want 1:\n%s", len(requests), strings.Join(requests, "\n"))
	}
	assertRequestHeader(t, requests[0],
		"CONNECT allowed.example:443 HTTP/1.1\r\n",
		"Host: allowed.example:443\r\n",
		egressTransportHeaderLine(),
	)
	if datagrams := proxy.receivedDatagrams(); len(datagrams) != 1 || string(datagrams[0]) != "dns-ping" {
		t.Fatalf("proxy datagrams = %q, want the dns-ping frame", datagrams)
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
	})
	if event.Host != "allowed.example" || event.Port != 443 {
		t.Fatalf("audit event = %+v, want the allowed hostname destination", event)
	}
}

func TestInitEgressUDPConnectedTunnelSendmmsg(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "sendmmsg", "203.0.113.9:443", "")
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	for _, want := range []string{
		"sendmmsg-sent:2",
		"mmsg-from 203.0.113.9:443",
		"mmsg-payload one",
		"mmsg-from 203.0.113.9:443",
		"mmsg-payload two",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
	datagrams := proxy.receivedDatagrams()
	if len(datagrams) != 2 || string(datagrams[0]) != "one" || string(datagrams[1]) != "two" {
		t.Fatalf("proxy datagrams = %q, want [one two]", datagrams)
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
	})
	if event.Host != "203.0.113.9" || event.Port != 443 {
		t.Fatalf("audit event = %+v, want an allowed connected UDP sendmmsg", event)
	}
}

func TestInitEgressUDPConnectedTunnelIPv6(t *testing.T) {
	requireEnforceSupport(t)
	if !ipv6LoopbackAvailable() {
		t.Skip("IPv6 loopback is unavailable")
	}
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "connect-echo", "[2001:db8::1]:443", "")
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	for _, want := range []string{
		"peer [2001:db8::1]:443",
		"recv from [2001:db8::1]:443",
		"recv-payload send-ping",
		"msg-from [2001:db8::1]:443",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
	requests := proxy.receivedRequests()
	if len(requests) != 1 {
		t.Fatalf("proxy requests = %d, want 1:\n%s", len(requests), strings.Join(requests, "\n"))
	}
	assertRequestHeader(t, requests[0],
		"CONNECT [2001:db8::1]:443 HTTP/1.1\r\n",
		"Host: [2001:db8::1]:443\r\n",
		egressTransportHeaderLine(),
	)
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
	})
	if event.Family != "inet6" || event.Host != "2001:db8::1" || event.Port != 443 {
		t.Fatalf("audit event = %+v, want an allowed inet6 destination", event)
	}
}

func TestInitEgressUDPRecvfromFlagsAndEAGAIN(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "recvfrom-flags", "203.0.113.9:443", "")
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	for _, want := range []string{
		"dontwait-eagain:true",
		"peek-from 203.0.113.9:443",
		"peek-payload peek-ping",
		"consuming-from 203.0.113.9:443",
		"consuming-payload peek-ping",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
	if datagrams := proxy.receivedDatagrams(); len(datagrams) != 1 || string(datagrams[0]) != "peek-ping" {
		t.Fatalf("proxy datagrams = %q, want one peek-ping frame", datagrams)
	}
	waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
	})
	// The empty non-blocking receive must not be recorded as a policy denial.
	for {
		select {
		case event := <-events:
			if event.Decision == "deny" {
				t.Fatalf("unexpected deny audit event for a non-blocking empty receive: %+v", event)
			}
		default:
			return
		}
	}
}

func TestInitEgressUDPGoClient(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "go-udp", "203.0.113.9:443", "")
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	for _, want := range []string{
		"go-peer 203.0.113.9:443",
		"go-from 203.0.113.9:443",
		"go-payload go-ping",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
	waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
	})
}

func TestInitEgressUDPConcurrentExecSessions(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	targets := []string{"203.0.113.9:443", "203.0.113.10:8443"}
	outputs := make([]string, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for index, target := range targets {
		wg.Add(1)
		go func(index int, target string) {
			defer wg.Done()
			outputs[index], errs[index] = runEgressUDPHelper(ctx, socket, "connect-echo", target, "")
		}(index, target)
	}
	wg.Wait()
	for index, target := range targets {
		if errs[index] != nil {
			t.Fatalf("run helper %s: %v\n%s", target, errs[index], outputs[index])
		}
		if !strings.Contains(outputs[index], "peer "+target) || !strings.Contains(outputs[index], "msg-from "+target) {
			t.Fatalf("helper %s output = %q, want restored peer and source", target, outputs[index])
		}
	}
	requests := proxy.receivedRequests()
	if len(requests) != len(targets) {
		t.Fatalf("proxy requests = %d, want %d", len(requests), len(targets))
	}
	for _, target := range targets {
		found := false
		for _, request := range requests {
			if strings.Contains(request, "CONNECT "+target+" HTTP/1.1\r\n") && strings.Contains(request, egressTransportHeaderLine()) {
				found = true
			}
		}
		if !found {
			t.Fatalf("proxy requests do not contain a UDP CONNECT for %s:\n%s", target, strings.Join(requests, "\n"))
		}
	}
	for range targets {
		event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
			return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
		})
		if event.Port != 443 && event.Port != 8443 {
			t.Fatalf("audit event = %+v, want one of the concurrent UDP sessions", event)
		}
	}
}

func TestInitEgressUDPDisconnectCleansRelay(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "disconnect", "203.0.113.9:443", "")
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	for _, want := range []string{
		"from 203.0.113.9:443",
		"recv-payload disconnect-ping",
		"disconnect:0",
		"post-disconnect-peer:",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
	})
	if event.Host != "203.0.113.9" || event.Port != 443 {
		t.Fatalf("audit event = %+v, want the allowed UDP connect", event)
	}
	// The AF_UNSPEC reconnect must stop the relay stream and close its tunnel
	// instead of waiting for the idle timeout.
	waitForProxyActive(t, proxy, 0)
}

func outputLineValue(t *testing.T, output, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	t.Fatalf("output = %q, want a line starting with %q", output, prefix)
	return ""
}

func ipv6LoopbackAvailable() bool {
	conn, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func newUDPTestSupervisor(proxy *fakeUDPTunnelProxy, idle time.Duration, limit int) *egressSupervisor {
	proxyAddress := proxy.listener.Addr().(*net.TCPAddr)
	rawProxy, _ := sockaddrFromTCPAddr(proxyAddress)
	return &egressSupervisor{
		proxy: &egressProxyTarget{
			rawAddr:    rawProxy,
			authority:  proxyAddress.String(),
			authHeader: "Basic dGVzdA==",
		},
		connectTimeout: 2 * time.Second,
		udpIdleTimeout: idle,
		udpStreamLimit: limit,
	}
}

func rawUDPDestination(t *testing.T, host string, port int) []byte {
	t.Helper()
	raw, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.ParseIP(host), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func recvUDPWithTimeout(t *testing.T, fd int, buffer []byte, timeout time.Duration) (int, unix.Sockaddr) {
	t.Helper()
	read, from, err := recvUDPDeadline(fd, buffer, timeout)
	if err != nil {
		t.Fatalf("receive relayed UDP datagram: %v", err)
	}
	return read, from
}

func recvUDPDeadline(fd int, buffer []byte, timeout time.Duration) (int, unix.Sockaddr, error) {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, nil, errors.New("timed out waiting for a relayed UDP datagram")
		}
		polls := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		polled, err := unix.Poll(polls, int(remaining/time.Millisecond)+1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return 0, nil, fmt.Errorf("poll UDP socket: %w", err)
		}
		if polled == 0 {
			continue
		}
		read, from, err := unix.Recvfrom(fd, buffer, unix.MSG_DONTWAIT)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			continue
		}
		if err != nil {
			return 0, nil, fmt.Errorf("receive UDP datagram: %w", err)
		}
		return read, from, nil
	}
}

func udpStreamCount(s *egressSupervisor) int {
	s.udpMu.Lock()
	defer s.udpMu.Unlock()
	return len(s.udpStreams)
}

func TestUDPRelayStreamIdleTimeoutCleansUp(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, 150*time.Millisecond, 4)
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	rawDestination := rawUDPDestination(t, "203.0.113.9", 443)
	stream, reason, err := s.establishUDPRelay(fd, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	})
	if stream == nil {
		t.Fatalf("establishUDPRelay() reason = %q, err = %v", reason, err)
	}
	waitForProxyActive(t, proxy, 1)
	if got := udpStreamCount(s); got != 1 {
		t.Fatalf("udp streams = %d, want 1", got)
	}

	if err := unix.Send(fd, []byte("idle-ping"), 0); err != nil {
		t.Fatalf("send through the relay: %v", err)
	}
	buffer := make([]byte, 64)
	read, _ := recvUDPWithTimeout(t, fd, buffer, 5*time.Second)
	if string(buffer[:read]) != "idle-ping" {
		t.Fatalf("relayed payload = %q, want idle-ping", buffer[:read])
	}

	select {
	case <-stream.done:
	case <-time.After(5 * time.Second):
		t.Fatal("idle UDP relay stream was not cleaned up")
	}
	if got := udpStreamCount(s); got != 0 {
		t.Fatalf("udp streams after idle timeout = %d, want 0", got)
	}
	waitForProxyActive(t, proxy, 0)
	// The mapping remains so an idle socket that stays open still reports its
	// original destination; only the stream resources are reclaimed.
	if raw, peer, err := s.socketDestination(fd); err != nil || !bytes.Equal(raw, rawDestination) || len(peer) == 0 {
		t.Fatalf("mapping after idle timeout = %x/%x, %v; want the original destination and relay peer", raw, peer, err)
	}
}

func TestUDPRelaySupervisorCloseStopsStreams(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	rawDestination := rawUDPDestination(t, "203.0.113.9", 443)
	stream, reason, err := s.establishUDPRelay(fd, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	})
	if stream == nil {
		t.Fatalf("establishUDPRelay() reason = %q, err = %v", reason, err)
	}
	waitForProxyActive(t, proxy, 1)
	s.close()
	select {
	case <-stream.done:
	default:
		t.Fatal("close() returned before the UDP relay stream stopped")
	}
	if got := udpStreamCount(s); got != 0 {
		t.Fatalf("udp streams after close = %d, want 0", got)
	}
	waitForProxyActive(t, proxy, 0)
}

func TestUDPRelayTunnelCloseStopsBothDirectionsImmediately(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	proxy.setCloseAfterFrames(1)
	// A long idle timeout proves cleanup came from the peer ending the tunnel,
	// not from the watchdog; a blocked workload reader must not delay teardown.
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	rawDestination := rawUDPDestination(t, "203.0.113.9", 443)
	stream, reason, err := s.establishUDPRelay(fd, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	})
	if stream == nil {
		t.Fatalf("establishUDPRelay() reason = %q, err = %v", reason, err)
	}
	if err := unix.Send(fd, []byte("close-me"), 0); err != nil {
		t.Fatalf("send through the relay: %v", err)
	}
	buffer := make([]byte, 64)
	read, _ := recvUDPWithTimeout(t, fd, buffer, 5*time.Second)
	if string(buffer[:read]) != "close-me" {
		t.Fatalf("relayed payload = %q, want close-me", buffer[:read])
	}
	select {
	case <-stream.done:
	case <-time.After(5 * time.Second):
		t.Fatal("tunnel EOF did not stop both relay directions promptly")
	}
	if got := udpStreamCount(s); got != 0 {
		t.Fatalf("udp streams after tunnel EOF = %d, want 0", got)
	}
	waitForProxyActive(t, proxy, 0)
}

func TestUDPRelayWithoutDaemonProxyFailsClosed(t *testing.T) {
	// A supervisor with neither a direct daemon proxy nor a configured
	// supervisor relay has no UDP path, so connected UDP must be refused before
	// the workload socket is touched.
	s := &egressSupervisor{}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	rawDestination := rawUDPDestination(t, "203.0.113.9", 443)
	stream, reason, _ := s.establishUDPRelay(fd, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	})
	if stream != nil || !strings.Contains(reason, "daemon egress proxy") {
		t.Fatalf("establishUDPRelay() without a proxy = %v, reason %q; want a fail-closed refusal", stream, reason)
	}
	if _, err := unix.Getpeername(fd); err == nil {
		t.Fatal("a refused UDP connect mutated the workload socket")
	}
}

func TestUDPRelayConcurrentStreamsStayIndependent(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	defer s.close()
	type concurrentWorkload struct {
		fd          int
		destination []byte
		payload     string
	}
	workloads := make([]concurrentWorkload, 2)
	for index, target := range []struct {
		host    string
		port    int
		payload string
	}{
		{host: "203.0.113.9", port: 443, payload: "stream-one"},
		{host: "203.0.113.10", port: 8443, payload: "stream-two"},
	} {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		rawDestination := rawUDPDestination(t, target.host, target.port)
		stream, reason, err := s.establishUDPRelay(fd, unix.AF_INET, rawDestination, EgressAuditEvent{
			SandboxID: "sandbox-1", Family: "inet", Host: target.host, Port: target.port,
		})
		if stream == nil {
			t.Fatalf("establishUDPRelay(%s) reason = %q, err = %v", target.host, reason, err)
		}
		workloads[index] = concurrentWorkload{fd: fd, destination: rawDestination, payload: target.payload}
	}
	if got := udpStreamCount(s); got != 2 {
		t.Fatalf("udp streams = %d, want 2", got)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(workloads))
	for _, workload := range workloads {
		wg.Add(1)
		go func(workload concurrentWorkload) {
			defer wg.Done()
			if err := unix.Send(workload.fd, []byte(workload.payload), 0); err != nil {
				errs <- fmt.Errorf("send %s: %w", workload.payload, err)
				return
			}
			buffer := make([]byte, 64)
			read, from, err := recvUDPDeadline(workload.fd, buffer, 5*time.Second)
			if err != nil {
				errs <- fmt.Errorf("receive %s: %w", workload.payload, err)
				return
			}
			if string(buffer[:read]) != workload.payload {
				errs <- fmt.Errorf("payload = %q, want %q", buffer[:read], workload.payload)
				return
			}
			if _, ok := udpAddrFromSockaddr(from); !ok {
				errs <- fmt.Errorf("unexpected source %T", from)
			}
		}(workload)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for _, workload := range workloads {
		raw, peer, err := s.socketDestination(workload.fd)
		if err != nil || !bytes.Equal(raw, workload.destination) || len(peer) == 0 {
			t.Fatalf("mapping = %x/%x, %v; want the stream's own destination and peer", raw, peer, err)
		}
	}
	datagrams := proxy.receivedDatagrams()
	if len(datagrams) != 2 {
		t.Fatalf("proxy datagrams = %d, want 2", len(datagrams))
	}
}

func TestUDPRelayStreamLimitPrunesClosedSockets(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 1)
	defer s.close()
	first, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	rawDestination := rawUDPDestination(t, "203.0.113.9", 443)
	stream, reason, err := s.establishUDPRelay(first, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	})
	if stream == nil {
		_ = unix.Close(first)
		t.Fatalf("first establishUDPRelay() reason = %q, err = %v", reason, err)
	}
	second, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(second) }()
	if denied, reason, _ := s.establishUDPRelay(second, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	}); denied != nil || !strings.Contains(reason, "stream limit") {
		t.Fatalf("second establishUDPRelay() = %v, reason %q; want the stream limit refusal", denied, reason)
	}
	if requests := proxy.receivedRequests(); len(requests) != 1 {
		t.Fatalf("proxy requests = %d, want the second socket to be refused before opening a tunnel", len(requests))
	}

	// Closing the live workload socket reclaims its slot on the next attempt.
	_ = unix.Close(first)
	replacement, reason, err := s.establishUDPRelay(second, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	})
	if replacement == nil {
		t.Fatalf("replacement establishUDPRelay() reason = %q, err = %v", reason, err)
	}
	select {
	case <-stream.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pruned relay stream did not stop")
	}
	if err := unix.Send(second, []byte("replacement"), 0); err != nil {
		t.Fatalf("send through the replacement stream: %v", err)
	}
	buffer := make([]byte, 64)
	read, _ := recvUDPWithTimeout(t, second, buffer, 5*time.Second)
	if string(buffer[:read]) != "replacement" {
		t.Fatalf("replacement payload = %q, want replacement", buffer[:read])
	}
}

func TestUDPRelaySupportsWildcardBoundSocket(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Bind(fd, &unix.SockaddrInet4{}); err != nil {
		t.Fatalf("bind wildcard UDP socket: %v", err)
	}
	rawDestination := rawUDPDestination(t, "203.0.113.9", 443)
	stream, reason, err := s.establishUDPRelay(fd, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	})
	if stream == nil {
		t.Fatalf("establishUDPRelay() on a wildcard-bound socket: reason = %q, err = %v", reason, err)
	}
	local, err := unix.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	if address, ok := udpAddrFromSockaddr(local); !ok || !address.IP.IsLoopback() || address.Port == 0 {
		t.Fatalf("redirected wildcard socket local address = %v, want a bound loopback address", local)
	}
	if err := unix.Send(fd, []byte("wildcard"), 0); err != nil {
		t.Fatalf("send through the wildcard relay: %v", err)
	}
	buffer := make([]byte, 64)
	read, _ := recvUDPWithTimeout(t, fd, buffer, 5*time.Second)
	if string(buffer[:read]) != "wildcard" {
		t.Fatalf("wildcard relay payload = %q, want wildcard", buffer[:read])
	}
}

func TestUDPRelayRejectsNonLoopbackBoundSocket(t *testing.T) {
	nonLoopback := firstNonLoopbackIPv4(t)
	if nonLoopback == nil {
		t.Skip("no non-loopback IPv4 interface address is available")
	}
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	var bound [4]byte
	copy(bound[:], nonLoopback.To4())
	if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: bound}); err != nil {
		t.Skipf("bind to non-loopback address %s: %v", nonLoopback, err)
	}
	rawDestination := rawUDPDestination(t, "203.0.113.9", 443)
	if stream, reason, _ := s.establishUDPRelay(fd, unix.AF_INET, rawDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	}); stream != nil || !strings.Contains(reason, "non-loopback") {
		t.Fatalf("establishUDPRelay() on a non-loopback bound socket = %v, reason %q; want a refusal", stream, reason)
	}
	if requests := proxy.receivedRequests(); len(requests) != 0 {
		t.Fatalf("proxy received %d requests for an unsupported socket, want none", len(requests))
	}
}

func TestUDPRelayStreamReplacesAPreviousStream(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	firstDestination := rawUDPDestination(t, "203.0.113.9", 443)
	first, reason, err := s.establishUDPRelay(fd, unix.AF_INET, firstDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "203.0.113.9", Port: 443,
	})
	if first == nil {
		t.Fatalf("first establishUDPRelay() reason = %q, err = %v", reason, err)
	}
	secondDestination := rawUDPDestination(t, "198.51.100.7", 8080)
	second, reason, err := s.establishUDPRelay(fd, unix.AF_INET, secondDestination, EgressAuditEvent{
		SandboxID: "sandbox-1", Family: "inet", Host: "198.51.100.7", Port: 8080,
	})
	if second == nil {
		t.Fatalf("second establishUDPRelay() reason = %q, err = %v", reason, err)
	}
	select {
	case <-first.done:
	case <-time.After(5 * time.Second):
		t.Fatal("replaced UDP relay stream did not stop")
	}
	if got := udpStreamCount(s); got != 1 {
		t.Fatalf("udp streams after reconnect = %d, want 1", got)
	}
	raw, peer, err := s.socketDestination(fd)
	if err != nil || !bytes.Equal(raw, secondDestination) || len(peer) == 0 {
		t.Fatalf("mapping after reconnect = %x/%x, %v; want the second destination", raw, peer, err)
	}
	if err := unix.Send(fd, []byte("second"), 0); err != nil {
		t.Fatalf("send through the replacement stream: %v", err)
	}
	buffer := make([]byte, 64)
	read, _ := recvUDPWithTimeout(t, fd, buffer, 5*time.Second)
	if string(buffer[:read]) != "second" {
		t.Fatalf("replacement payload = %q, want second", buffer[:read])
	}
	waitForProxyActive(t, proxy, 1)
	requests := proxy.receivedRequests()
	if len(requests) != 2 ||
		!strings.Contains(requests[0], "CONNECT 203.0.113.9:443 HTTP/1.1\r\n") ||
		!strings.Contains(requests[1], "CONNECT 198.51.100.7:8080 HTTP/1.1\r\n") {
		t.Fatalf("proxy requests = %q, want the first then second destination", requests)
	}
}

func firstNonLoopbackIPv4(t *testing.T) net.IP {
	t.Helper()
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err != nil || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		if ip4 := ip.To4(); ip4 != nil {
			return ip4
		}
	}
	return nil
}
