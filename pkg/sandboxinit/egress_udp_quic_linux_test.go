//go:build linux

package sandboxinit

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
	"github.com/quic-go/quic-go/http3"
)

const (
	// quicHTTP3TestTarget is an RFC 5737 documentation address, so the client
	// never depends on a public network or DNS. The fake UDP tunnel proxy maps
	// this CONNECT destination to the loopback HTTP/3 server.
	quicHTTP3TestTarget       = "203.0.113.9:443"
	quicHTTP3TestURL          = "https://203.0.113.9:443/quic-test"
	quicHTTP3TestResponseBody = "http3-through-sandbox-init"
)

// forwardingUDPTunnelProxy is a host-local fake daemon forward proxy that
// speaks the CONNECT + 4-byte length framed UDP tunnel protocol and forwards
// each tunnel's datagrams to the real loopback HTTP/3 server. It records the
// CONNECT requests and the client-to-server datagram count so the test can
// verify the seccomp-mediated path reached the proxy instead of the network.
type forwardingUDPTunnelProxy struct {
	listener net.Listener
	target   *net.UDPAddr

	mu        sync.Mutex
	requests  []string
	datagrams int
	active    int
}

func startForwardingUDPTunnelProxy(t *testing.T, target *net.UDPAddr) *forwardingUDPTunnelProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &forwardingUDPTunnelProxy{listener: listener, target: target}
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

func (p *forwardingUDPTunnelProxy) handle(conn net.Conn) {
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
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	upstream, err := net.DialUDP("udp4", nil, p.target)
	if err != nil {
		return
	}
	defer func() { _ = upstream.Close() }()

	done := make(chan struct{})
	var finishOnce sync.Once
	finish := func() {
		finishOnce.Do(func() {
			close(done)
			_ = conn.Close()
			_ = upstream.Close()
		})
	}

	var wg sync.WaitGroup
	wg.Add(2)
	// Tunnel client -> HTTP/3 server.
	go func() {
		defer wg.Done()
		defer finish()
		scratch := make([]byte, egress.MaxUDPDatagramSize)
		for {
			payload, err := readTestUDPFrame(reader, scratch)
			if err != nil {
				return
			}
			p.mu.Lock()
			p.datagrams++
			p.mu.Unlock()
			if _, err := upstream.Write(payload); err != nil {
				return
			}
		}
	}()
	// HTTP/3 server -> tunnel client.
	go func() {
		defer wg.Done()
		defer finish()
		buffer := make([]byte, egress.MaxUDPDatagramSize)
		for {
			read, err := upstream.Read(buffer)
			if err != nil {
				return
			}
			if err := writeTestUDPFrame(conn, buffer[:read]); err != nil {
				return
			}
		}
	}()
	<-done
	wg.Wait()
}

func (p *forwardingUDPTunnelProxy) url(user, password string) string {
	return fmt.Sprintf("http://%s:%s@%s", user, password, p.listener.Addr().String())
}

func (p *forwardingUDPTunnelProxy) receivedRequests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.requests...)
}

func (p *forwardingUDPTunnelProxy) forwardedDatagrams() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.datagrams
}

// newQuicHTTP3TestCertificate creates a self-signed certificate valid for the
// documentation target IP and returns it with its PEM encoding for the helper's
// root CA pool.
func newQuicHTTP3TestCertificate(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agent-compose quic test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("203.0.113.9"), net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, certPEM
}

// TestInitEgressUDPQuicHTTP3ThroughSeccomp runs a real quic-go HTTP/3 client
// with its default Linux transport (default QUIC config, unconnected UDP, no
// OOB disabling environment variables) inside the sandbox-init seccomp enforce
// path. Every client datagram therefore traverses the unconnected UDP L4 relay
// and the framed UDP tunnel to the fake daemon proxy, which forwards it to a
// real loopback HTTP/3 server.
//
// The fake proxy answers CONNECT for 203.0.113.9:443 with the real server's
// loopback UDP address, so no DNS or public network is involved. The helper
// prints the response; the parent test asserts response authenticity, the
// CONNECT request contract, and the allow audit event.
func TestInitEgressUDPQuicHTTP3ThroughSeccomp(t *testing.T) {
	for _, key := range []string{"QUIC_GO_DISABLE_ECN", "QUIC_GO_DISABLE_GSO"} {
		if value := os.Getenv(key); value != "" {
			if disabled, err := strconv.ParseBool(value); err == nil && disabled {
				t.Skipf("%s=%s disables the quic-go OOB defaults this test requires", key, value)
			}
		}
	}
	requireEnforceSupport(t)

	certificate, certPEM := newQuicHTTP3TestCertificate(t)
	serverConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	servedProtocols := make(chan string, 4)
	server := &http3.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate}},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			servedProtocols <- r.Proto
			w.Header().Set("X-Agent-Compose-QUIC-Test", "http3")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, quicHTTP3TestResponseBody)
		}),
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(serverConn) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = serverConn.Close()
		select {
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				t.Errorf("HTTP/3 server Serve() error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("HTTP/3 server did not stop")
		}
	})

	proxy := startForwardingUDPTunnelProxy(t, serverConn.LocalAddr().(*net.UDPAddr))
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runQuicHTTP3Helper(ctx, socket, quicHTTP3TestURL, base64.StdEncoding.EncodeToString(certPEM))
	if err != nil {
		t.Fatalf("run HTTP/3 helper: %v\n%s\naudit events: %+v\nproxy requests: %q",
			err, output, drainUDPAuditEvents(events), proxy.receivedRequests())
	}
	for _, want := range []string{
		"quic-proto:HTTP/3.0",
		"quic-status:200",
		"quic-body:" + quicHTTP3TestResponseBody,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}

	select {
	case protocol := <-servedProtocols:
		if protocol != "HTTP/3.0" {
			t.Fatalf("HTTP/3 server observed request protocol %q, want HTTP/3.0", protocol)
		}
	default:
		t.Fatal("the real HTTP/3 server never handled the helper's request")
	}
	if datagrams := proxy.forwardedDatagrams(); datagrams == 0 {
		t.Fatal("fake UDP tunnel proxy forwarded no client datagrams to the HTTP/3 server")
	}

	requests := proxy.receivedRequests()
	if len(requests) != 1 {
		t.Fatalf("proxy requests = %d, want 1:\n%s", len(requests), strings.Join(requests, "\n"))
	}
	assertRequestHeader(t, requests[0],
		"CONNECT "+quicHTTP3TestTarget+" HTTP/1.1\r\n",
		"Host: "+quicHTTP3TestTarget+"\r\n",
		"Proxy-Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("sandbox-1:secret"))+"\r\n",
		"X-Agent-Compose-Sandbox: sandbox-1\r\n",
		egressTransportHeaderLine(),
	)

	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy" &&
			event.Host == "203.0.113.9" && event.Port == 443
	})
	// quic-go's default HTTP/3 transport listens on a dual-stack AF_INET6
	// socket, so an IPv4-mapped destination is recorded as Family inet6 while
	// the CONNECT authority above stays 203.0.113.9:443.
	if event.Family != "inet" && event.Family != "inet6" {
		t.Fatalf("audit event = %+v, want an allowed internet UDP flow", event)
	}
}

// drainUDPAuditEvents reports already-recorded audit events without waiting,
// so a helper failure shows why init refused the QUIC datagram.
func drainUDPAuditEvents(events <-chan EgressAuditEvent) []EgressAuditEvent {
	var drained []EgressAuditEvent
	for {
		select {
		case event := <-events:
			drained = append(drained, event)
		default:
			return drained
		}
	}
}

func runQuicHTTP3Helper(ctx context.Context, socket, url, encodedCA string) (string, error) {
	return runEgressHelperRequest(ctx, socket, Request{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestEgressUDPQuicHTTP3HelperProcess$"},
		Env: map[string]string{
			"GO_WANT_INIT_QUIC_HELPER": "1",
			"INIT_EGRESS_QUIC_URL":     url,
			"INIT_EGRESS_QUIC_CA":      encodedCA,
		},
	})
}

// TestEgressUDPQuicHTTP3HelperProcess is the workload executed by the host
// seccomp test. It runs only when the parent test starts this binary through
// sandbox init with GO_WANT_INIT_QUIC_HELPER=1. It deliberately uses the
// default http3.Transport and QUIC configuration without disabling ECN/GSO so
// the real default quic-go Linux send path is exercised.
func TestEgressUDPQuicHTTP3HelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_INIT_QUIC_HELPER") != "1" {
		return
	}
	fail := func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
		os.Exit(1)
	}
	for _, key := range []string{"QUIC_GO_DISABLE_ECN", "QUIC_GO_DISABLE_GSO"} {
		if value := os.Getenv(key); value != "" {
			if disabled, err := strconv.ParseBool(value); err == nil && disabled {
				fail("quic-helper-error:%s=%q disables the required default OOB path", key, value)
			}
		}
	}
	encodedCA := os.Getenv("INIT_EGRESS_QUIC_CA")
	if encodedCA == "" {
		fail("quic-helper-error:missing INIT_EGRESS_QUIC_CA")
	}
	certPEM, err := base64.StdEncoding.DecodeString(encodedCA)
	if err != nil {
		fail("quic-helper-error:decode CA: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		fail("quic-helper-error:append CA certificate")
	}
	url := os.Getenv("INIT_EGRESS_QUIC_URL")
	if url == "" {
		fail("quic-helper-error:missing INIT_EGRESS_QUIC_URL")
	}

	transport := &http3.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
	defer func() { _ = transport.Close() }()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		fail("quic-get-error:%v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		fail("quic-body-error:%v", err)
	}
	fmt.Printf("quic-proto:%s\n", response.Proto)
	fmt.Printf("quic-status:%d\n", response.StatusCode)
	fmt.Printf("quic-body:%s\n", strings.TrimSpace(string(body)))
	if response.ProtoMajor != 3 {
		fail("quic-helper-error:unexpected protocol %s", response.Proto)
	}
	if response.StatusCode != http.StatusOK {
		fail("quic-helper-error:unexpected status %d", response.StatusCode)
	}
	if strings.TrimSpace(string(body)) != quicHTTP3TestResponseBody {
		fail("quic-helper-error:unexpected body %q", body)
	}
}
