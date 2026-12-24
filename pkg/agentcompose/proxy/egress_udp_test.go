package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
)

func allowUDPEndpointPolicy(pattern string) egress.Policy {
	return egress.NewPolicy(egress.Deny, egress.Rule{
		ID:        "network.allow",
		Match:     egress.MatchEndpoint,
		Names:     []string{pattern},
		Action:    egress.Allow,
		Transport: egress.TransportUDP,
	})
}

func listenLocalUDPServer(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listening on a local UDP server: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readServerUDPDatagram(t *testing.T, server *net.UDPConn) ([]byte, *net.UDPAddr) {
	t.Helper()
	if err := server.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting the local UDP read deadline: %v", err)
	}
	buffer := make([]byte, egress.MaxUDPDatagramSize+1)
	n, source, err := server.ReadFromUDP(buffer)
	if err != nil {
		t.Fatalf("reading a datagram on the local UDP server: %v", err)
	}
	return append([]byte(nil), buffer[:n]...), source
}

func connectUDPProxy(t *testing.T, server *httptest.Server, target string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	connection := dialProxy(t, server)
	writeConnectWithHeaders(t, connection, target, testSandboxID, testCredential, map[string]string{
		egress.TransportHeader: egress.TransportHeaderUDP,
	})
	if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		_ = connection.Close()
		t.Fatalf("setting the proxy read deadline: %v", err)
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = connection.Close()
		t.Fatalf("reading the UDP CONNECT response: %v", err)
	}
	return connection, reader, response
}

// writeRawUDPFrame writes the wire format directly instead of reusing the
// production encoder, so these tests pin the framing the sandbox init has to
// implement independently.
func writeRawUDPFrame(t *testing.T, writer io.Writer, payload []byte) {
	t.Helper()
	frame := make([]byte, egress.UDPFrameHeaderSize+len(payload))
	binary.BigEndian.PutUint32(frame[:egress.UDPFrameHeaderSize], uint32(len(payload)))
	copy(frame[egress.UDPFrameHeaderSize:], payload)
	if _, err := writer.Write(frame); err != nil {
		t.Fatalf("writing a UDP frame: %v", err)
	}
}

func readRawUDPFrame(t *testing.T, reader io.Reader) []byte {
	t.Helper()
	header := make([]byte, egress.UDPFrameHeaderSize)
	if _, err := io.ReadFull(reader, header); err != nil {
		t.Fatalf("reading a UDP frame header: %v", err)
	}
	length := binary.BigEndian.Uint32(header)
	if length > egress.MaxUDPDatagramSize {
		t.Fatalf("UDP frame length = %d, want at most %d", length, egress.MaxUDPDatagramSize)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(reader, payload); err != nil {
		t.Fatalf("reading a %d-byte UDP frame payload: %v", length, err)
	}
	return payload
}

func TestEgressProxyTunnelsAnAllowedUDPConnect(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	dialed := make(chan string, 1)
	proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.Dial = func(_ context.Context, network, address string) (net.Conn, error) {
			dialed <- network + " " + address
			if network != "udp" {
				return nil, fmt.Errorf("dialed network %q, want udp", network)
			}
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, reader, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = response.Body.Close()
		_ = connection.Close()
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}
	select {
	case got := <-dialed:
		want := "udp " + net.JoinHostPort(testAllowedIP, "5353")
		if got != want {
			t.Fatalf("dialed %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the UDP tunnel did not dial the resolved address")
	}

	// Two frames written together stay two datagrams upstream.
	writeRawUDPFrame(t, connection, []byte("first"))
	writeRawUDPFrame(t, connection, []byte("second"))
	firstDatagram, clientAddress := readServerUDPDatagram(t, upstreamServer)
	if string(firstDatagram) != "first" {
		t.Fatalf("upstream datagram 1 = %q, want %q", firstDatagram, "first")
	}
	secondDatagram, secondAddress := readServerUDPDatagram(t, upstreamServer)
	if string(secondDatagram) != "second" {
		t.Fatalf("upstream datagram 2 = %q, want %q", secondDatagram, "second")
	}
	if !clientAddress.IP.Equal(secondAddress.IP) || clientAddress.Port != secondAddress.Port {
		t.Fatalf("upstream saw datagrams from %s and %s, want one connected socket", clientAddress, secondAddress)
	}

	// Two datagrams from upstream arrive as two frames.
	if _, err := upstreamServer.WriteToUDP([]byte("answer-one"), clientAddress); err != nil {
		t.Fatalf("writing the first upstream datagram: %v", err)
	}
	if _, err := upstreamServer.WriteToUDP([]byte("answer-two"), clientAddress); err != nil {
		t.Fatalf("writing the second upstream datagram: %v", err)
	}
	if got := readRawUDPFrame(t, reader); string(got) != "answer-one" {
		t.Fatalf("first answer frame = %q, want %q", got, "answer-one")
	}
	if got := readRawUDPFrame(t, reader); string(got) != "answer-two" {
		t.Fatalf("second answer frame = %q, want %q", got, "answer-two")
	}

	// A zero-length frame is a valid empty datagram, not an end of stream.
	writeRawUDPFrame(t, connection, nil)
	if got, _ := readServerUDPDatagram(t, upstreamServer); len(got) != 0 {
		t.Fatalf("empty upstream datagram = %q, want a zero-length datagram", got)
	}
	if _, err := upstreamServer.WriteToUDP(nil, clientAddress); err != nil {
		t.Fatalf("writing the empty upstream datagram: %v", err)
	}
	if got := readRawUDPFrame(t, reader); len(got) != 0 {
		t.Fatalf("empty client frame = %q, want a zero-length datagram", got)
	}

	records := recorder.collected()
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1: an allowed UDP decision is recorded once", len(records))
	}
	record := records[0]
	if !record.Allowed() || record.Status != http.StatusOK || record.Result.RuleID != "network.allow" {
		t.Fatalf("record = %+v, want one allowed 200 decision from network.allow", record)
	}
	request := record.Request
	if request.Name != "udp.example:5353/udp" {
		t.Fatalf("recorded name = %q, want the canonical UDP endpoint", request.Name)
	}
	if request.Transport != egress.TransportUDP {
		t.Fatalf("recorded transport = %q, want %q", request.Transport, egress.TransportUDP)
	}
	if request.Layer != egress.LayerL4 || request.DeferL7 || request.Method != "" || request.Path != "" {
		t.Fatalf("recorded request = %+v, want an L4 decision with no L7 fields or deferral", request)
	}
	if len(request.ResolvedIPs) != 1 || request.ResolvedIPs[0] != testAllowedIP {
		t.Fatalf("recorded resolved IPs = %v, want [%s]", request.ResolvedIPs, testAllowedIP)
	}
}

// TestEgressProxyTunnelsAUDPDatagramSentWithTheConnectRequest covers a client
// that pipelines its first frame with the CONNECT request: the bytes sit in the
// server's bufio reader after hijacking and must be fed into the frame decoder.
func TestEgressProxyTunnelsAUDPDatagramSentWithTheConnectRequest(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	proxyServer, _ := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection := dialProxy(t, server)
	defer func() { _ = connection.Close() }()
	frame := make([]byte, egress.UDPFrameHeaderSize+len("first"))
	binary.BigEndian.PutUint32(frame[:egress.UDPFrameHeaderSize], uint32(len("first")))
	copy(frame[egress.UDPFrameHeaderSize:], "first")
	request := "CONNECT udp.example:5353 HTTP/1.1\r\nHost: udp.example:5353\r\n" +
		"Proxy-Authorization: " + proxyBasicAuth(testSandboxID, testCredential) + "\r\n" +
		egress.TransportHeader + ": " + egress.TransportHeaderUDP + "\r\n\r\n" + string(frame)
	if _, err := connection.Write([]byte(request)); err != nil {
		t.Fatalf("writing CONNECT with a pipelined UDP frame: %v", err)
	}
	if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting the proxy read deadline: %v", err)
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("reading the UDP CONNECT response: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}
	if got, _ := readServerUDPDatagram(t, upstreamServer); string(got) != "first" {
		t.Fatalf("upstream received %q, want the frame pipelined with CONNECT", got)
	}
}

func TestEgressProxyUDPTunnelPreservesLargeDatagram(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	proxyServer, _ := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, reader, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = response.Body.Close()
		_ = connection.Close()
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}

	payload := make([]byte, egress.MaxUDPDatagramSize)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	writeRawUDPFrame(t, connection, payload)
	got, clientAddress := readServerUDPDatagram(t, upstreamServer)
	if len(got) != len(payload) || !bytes.Equal(got, payload) {
		t.Fatalf("upstream received a %d-byte altered datagram, want the %d-byte payload", len(got), len(payload))
	}

	reply := make([]byte, egress.MaxUDPDatagramSize)
	for i := range reply {
		reply[i] = byte((i * 7) % 253)
	}
	if _, err := upstreamServer.WriteToUDP(reply, clientAddress); err != nil {
		t.Fatalf("writing the large upstream datagram: %v", err)
	}
	gotReply := readRawUDPFrame(t, reader)
	if len(gotReply) != len(reply) || !bytes.Equal(gotReply, reply) {
		t.Fatalf("client received a %d-byte altered frame, want the %d-byte reply", len(gotReply), len(reply))
	}
}

func TestEgressProxyDeniesUDPConnectByPolicy(t *testing.T) {
	tests := []struct {
		name     string
		policy   egress.Policy
		target   string
		wantRule string
	}{
		{
			name: "an endpoint allowed only for TCP is denied for UDP",
			// allowEndpointPolicy leaves Rule.Transport at its TCP default, so the
			// same endpoint name and protocol must still be denied for a UDP request.
			policy:   allowEndpointPolicy("udp.example:5353/udp"),
			target:   "udp.example:5353",
			wantRule: "",
		},
		{
			name: "a declared UDP denial is enforced",
			policy: egress.NewPolicy(egress.Allow, egress.Rule{
				ID:        "network.deny",
				Match:     egress.MatchEndpoint,
				Names:     []string{"blocked.example:5353/udp"},
				Action:    egress.Deny,
				Transport: egress.TransportUDP,
			}),
			target:   "blocked.example:5353",
			wantRule: "network.deny",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policies := &proxyTestPolicies{policies: []egress.Policy{test.policy}}
			dialed := make(chan struct{}, 1)
			proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
				options.Dial = func(context.Context, string, string) (net.Conn, error) {
					dialed <- struct{}{}
					return nil, errors.New("a denied UDP request must not dial")
				}
			})
			server := httptest.NewServer(proxyServer)
			defer server.Close()

			connection, _, response := connectUDPProxy(t, server, test.target)
			defer func() {
				_ = response.Body.Close()
				_ = connection.Close()
			}()
			if response.StatusCode != http.StatusForbidden {
				t.Fatalf("CONNECT status = %d, want 403", response.StatusCode)
			}
			if rule := response.Header.Get("X-Agent-Compose-Egress-Rule"); rule != test.wantRule {
				t.Fatalf("deny rule = %q, want %q", rule, test.wantRule)
			}
			select {
			case <-dialed:
				t.Fatal("a denied UDP request dialed an upstream socket")
			default:
			}
			records := recorder.collected()
			if len(records) != 1 || records[0].Allowed() {
				t.Fatalf("records = %+v, want one deny", records)
			}
			request := records[0].Request
			if request.Name != test.target+"/udp" || request.Transport != egress.TransportUDP {
				t.Fatalf("recorded request = %+v, want the canonical UDP endpoint and transport", request)
			}
			if request.Layer != egress.LayerL4 || request.DeferL7 || request.Method != "" || request.Path != "" {
				t.Fatalf("recorded request = %+v, want an L4 decision with no L7 fields or deferral", request)
			}
		})
	}
}

func TestEgressProxyUDPReusesDestinationGuards(t *testing.T) {
	allowAll := egress.NewPolicy(egress.Allow)
	allowedRange := egress.NewPolicy(egress.Deny, egress.Rule{
		ID:         "network.allow",
		Match:      egress.MatchEndpoint,
		Names:      []string{"udp.example:5353/udp"},
		Action:     egress.Allow,
		Transport:  egress.TransportUDP,
		AllowedIPs: []string{"203.0.113.0/24"},
	})
	tests := []struct {
		name            string
		policy          egress.Policy
		target          string
		addresses       []net.IP
		lookupErr       error
		wantStatus      int
		wantRule        string
		wantRecordRule  string
		wantDialAddress string
	}{
		{
			name:            "an IPv6-only destination is dialled by its pinned address",
			policy:          allowUDPEndpointPolicy("udp.example:5353/udp"),
			target:          "udp.example:5353",
			addresses:       []net.IP{net.ParseIP("2001:db8::1")},
			wantStatus:      http.StatusOK,
			wantRecordRule:  "network.allow",
			wantDialAddress: "udp [2001:db8::1]:5353",
		},
		{
			name:            "an address inside the declared allowed_ips range is tunnelled",
			policy:          allowedRange,
			target:          "udp.example:5353",
			addresses:       []net.IP{net.ParseIP("203.0.113.10")},
			wantStatus:      http.StatusOK,
			wantRecordRule:  "network.allow",
			wantDialAddress: "udp 203.0.113.10:5353",
		},
		{
			name:           "an address outside the declared allowed_ips range is refused",
			policy:         allowedRange,
			target:         "udp.example:5353",
			addresses:      []net.IP{net.ParseIP("198.51.100.7")},
			wantStatus:     http.StatusForbidden,
			wantRule:       "network.allow",
			wantRecordRule: "network.allow",
		},
		{
			name:           "an unnamed destination is refused",
			policy:         allowAll,
			target:         "udp.example:5353",
			lookupErr:      errors.New("no such host"),
			wantStatus:     http.StatusForbidden,
			wantRule:       EgressRuleUnresolvedAddress,
			wantRecordRule: EgressRuleUnresolvedAddress,
		},
		{
			name:           "a blocked address is refused",
			policy:         allowAll,
			target:         "loopback.example:5353",
			addresses:      []net.IP{net.ParseIP("127.0.0.1")},
			wantStatus:     http.StatusForbidden,
			wantRule:       EgressRuleBlockedAddress,
			wantRecordRule: EgressRuleBlockedAddress,
		},
		{
			name:           "a control-plane port is refused",
			policy:         allowAll,
			target:         "kube.internal:2379",
			addresses:      []net.IP{net.ParseIP("203.0.113.10")},
			wantStatus:     http.StatusForbidden,
			wantRule:       EgressRuleBlockedPort,
			wantRecordRule: EgressRuleBlockedPort,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policies := &proxyTestPolicies{policies: []egress.Policy{test.policy}}
			upstreamServer := listenLocalUDPServer(t)
			dialed := make(chan string, 1)
			proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
				options.LookupIP = func(context.Context, string) ([]net.IP, error) {
					if test.lookupErr != nil {
						return nil, test.lookupErr
					}
					return test.addresses, nil
				}
				options.Dial = func(_ context.Context, network, address string) (net.Conn, error) {
					dialed <- network + " " + address
					return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
				}
			})
			server := httptest.NewServer(proxyServer)
			defer server.Close()

			connection, _, response := connectUDPProxy(t, server, test.target)
			defer func() {
				_ = response.Body.Close()
				_ = connection.Close()
			}()
			if response.StatusCode != test.wantStatus {
				t.Fatalf("CONNECT status = %d, want %d", response.StatusCode, test.wantStatus)
			}
			if rule := response.Header.Get("X-Agent-Compose-Egress-Rule"); rule != test.wantRule {
				t.Fatalf("deny rule = %q, want %q", rule, test.wantRule)
			}

			if test.wantDialAddress != "" {
				select {
				case got := <-dialed:
					if got != test.wantDialAddress {
						t.Fatalf("dialed %q, want %q", got, test.wantDialAddress)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the allowed UDP tunnel did not dial the resolved address")
				}
			} else {
				select {
				case got := <-dialed:
					t.Fatalf("refused UDP request dialed %q", got)
				default:
				}
			}

			records := recorder.collected()
			if len(records) != 1 {
				t.Fatalf("records = %d, want 1", len(records))
			}
			if records[0].Allowed() != (test.wantStatus == http.StatusOK) {
				t.Fatalf("record allowed = %v, want status %d", records[0].Allowed(), test.wantStatus)
			}
			if records[0].Result.RuleID != test.wantRecordRule {
				t.Fatalf("record rule = %q, want %q", records[0].Result.RuleID, test.wantRecordRule)
			}
			if records[0].Request.Transport != egress.TransportUDP {
				t.Fatalf("record transport = %q, want %q", records[0].Request.Transport, egress.TransportUDP)
			}
			if records[0].Request.Name != test.target+"/udp" {
				t.Fatalf("record name = %q, want %q", records[0].Request.Name, test.target+"/udp")
			}
		})
	}
}

func TestEgressProxyUDPUpstreamDialFailureReturns502(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.Dial = func(_ context.Context, network, _ string) (net.Conn, error) {
			if network != "udp" {
				return nil, fmt.Errorf("dialed network %q, want udp", network)
			}
			return nil, errors.New("upstream UDP socket refused")
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, _, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = response.Body.Close()
		_ = connection.Close()
	}()
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT status = %d, want 502", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the 502 body: %v", err)
	}
	if !strings.Contains(string(body), "upstream UDP connection failed") {
		t.Fatalf("502 body = %q, want a clear UDP dial failure", body)
	}

	records := recorder.collected()
	if len(records) != 1 || !records[0].Allowed() {
		t.Fatalf("records = %+v, want one allowed decision", records)
	}
	if records[0].Request.Transport != egress.TransportUDP || records[0].Request.Name != "udp.example:5353/udp" {
		t.Fatalf("recorded request = %+v, want the canonical UDP endpoint and transport", records[0].Request)
	}
}

type closeTrackingConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func newCloseTrackingConn(conn net.Conn) *closeTrackingConn {
	return &closeTrackingConn{Conn: conn, closed: make(chan struct{})}
}

func (c *closeTrackingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestEgressProxyUDPTunnelClosesUpstreamWhenClientCloses(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	upstreams := make(chan *closeTrackingConn, 1)
	proxyServer, _ := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			conn, err := net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
			if err != nil {
				return nil, err
			}
			tracked := newCloseTrackingConn(conn)
			upstreams <- tracked
			return tracked, nil
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, _, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = response.Body.Close()
		_ = connection.Close()
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}
	// Prove the relay is active before ending the client side.
	writeRawUDPFrame(t, connection, []byte("ping"))
	if got, _ := readServerUDPDatagram(t, upstreamServer); string(got) != "ping" {
		t.Fatalf("upstream received %q, want %q", got, "ping")
	}
	upstream := <-upstreams
	if err := connection.Close(); err != nil {
		t.Fatalf("closing the client connection: %v", err)
	}
	select {
	case <-upstream.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the client did not close the upstream UDP socket")
	}
}

func TestEgressProxyUDPTunnelRejectsOversizedFrame(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	upstreams := make(chan *closeTrackingConn, 1)
	proxyServer, _ := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			conn, err := net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
			if err != nil {
				return nil, err
			}
			tracked := newCloseTrackingConn(conn)
			upstreams <- tracked
			return tracked, nil
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, reader, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = response.Body.Close()
		_ = connection.Close()
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}
	header := make([]byte, egress.UDPFrameHeaderSize)
	binary.BigEndian.PutUint32(header, uint32(egress.MaxUDPDatagramSize+1))
	if _, err := connection.Write(header); err != nil {
		t.Fatalf("writing an oversized frame header: %v", err)
	}
	upstream := <-upstreams
	select {
	case <-upstream.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("an oversized frame did not close the upstream UDP socket")
	}
	if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting the client read deadline: %v", err)
	}
	if _, err := reader.ReadByte(); err == nil {
		t.Fatal("an oversized frame left the client side of the tunnel open")
	} else {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("the client side of the tunnel stayed open after an oversized frame: %v", err)
		}
	}
}

// readSignalConn reports the first Read so the context-cancellation test can
// wait until both relay directions are blocked before it ends the context.
type readSignalConn struct {
	net.Conn
	once    sync.Once
	started chan struct{}
}

func newReadSignalConn(conn net.Conn) *readSignalConn {
	return &readSignalConn{Conn: conn, started: make(chan struct{})}
}

func (c *readSignalConn) Read(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Read(p)
}

func waitForSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestRelayUDPFramesStopsOnContextCancellation(t *testing.T) {
	tests := []struct {
		name             string
		newContext       func() (context.Context, context.CancelFunc)
		cancelAfterStart bool
		wantErr          error
	}{
		{
			name:             "explicit cancellation",
			newContext:       func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			cancelAfterStart: true,
		},
		{
			name: "deadline",
			newContext: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 100*time.Millisecond)
			},
			wantErr: context.DeadlineExceeded,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := test.newContext()
			defer cancel()
			clientRelay, clientPeer := net.Pipe()
			upstreamRelay, upstreamPeer := net.Pipe()
			defer func() { _ = clientPeer.Close() }()
			defer func() { _ = upstreamPeer.Close() }()
			client := newReadSignalConn(clientRelay)
			upstream := newReadSignalConn(upstreamRelay)
			result := make(chan error, 1)
			go func() { result <- relayUDPFrames(ctx, client, client, upstream, udpRelayConfig{}) }()
			waitForSignal(t, client.started, "the client-to-upstream read")
			waitForSignal(t, upstream.started, "the upstream-to-client read")
			if test.cancelAfterStart {
				cancel()
			}
			select {
			case err := <-result:
				if test.wantErr == nil && err != nil {
					t.Fatalf("relay error = %v, want nil for an ordinary cancellation", err)
				}
				if test.wantErr != nil && !errors.Is(err, test.wantErr) {
					t.Fatalf("relay error = %v, want %v", err, test.wantErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the UDP relay did not stop when its context ended")
			}
			if _, err := clientPeer.Write([]byte("x")); err == nil {
				t.Fatal("the client side of the relay stayed open after cancellation")
			}
			if _, err := upstreamPeer.Write([]byte("x")); err == nil {
				t.Fatal("the upstream side of the relay stayed open after cancellation")
			}
		})
	}
}

func TestEgressProxyUDPTunnelClosesIdleTunnel(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	upstreams := make(chan *closeTrackingConn, 1)
	var logs bytes.Buffer
	var logsMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(writerFunc(func(data []byte) (int, error) {
		logsMu.Lock()
		defer logsMu.Unlock()
		return logs.Write(data)
	}), &slog.HandlerOptions{Level: slog.LevelWarn}))
	proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.Logger = logger
		options.UDPIdleTimeout = 100 * time.Millisecond
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			conn, err := net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
			if err != nil {
				return nil, err
			}
			tracked := newCloseTrackingConn(conn)
			upstreams <- tracked
			return tracked, nil
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, reader, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = response.Body.Close()
		_ = connection.Close()
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}
	upstream := <-upstreams
	select {
	case <-upstream.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("an idle UDP tunnel did not close its upstream socket")
	}
	if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting the client read deadline: %v", err)
	}
	if _, err := reader.ReadByte(); err == nil {
		t.Fatal("an idle UDP tunnel left the client side open")
	} else {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("the client side of the idle UDP tunnel stayed open: %v", err)
		}
	}
	records := recorder.collected()
	if len(records) != 1 || !records[0].Allowed() || records[0].Request.Transport != egress.TransportUDP {
		t.Fatalf("records = %+v, want one allowed UDP decision", records)
	}
	// An idle close is normal tunnel termination, not a forwarding failure.
	logsMu.Lock()
	idleLogs := logs.String()
	logsMu.Unlock()
	if strings.Contains(idleLogs, "egress proxy forward failed") {
		t.Fatalf("an idle UDP tunnel logged a forwarding failure:\n%s", idleLogs)
	}
}

// writerFunc adapts a function to io.Writer so a test can capture slog output
// without another buffered writer wrapper.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(data []byte) (int, error) { return f(data) }

func TestRelayUDPFramesIdleTimeoutReturnsNil(t *testing.T) {
	clientRelay, clientPeer := net.Pipe()
	upstreamRelay, upstreamPeer := net.Pipe()
	defer func() { _ = clientPeer.Close() }()
	defer func() { _ = upstreamPeer.Close() }()
	result := make(chan error, 1)
	go func() {
		result <- relayUDPFrames(context.Background(), clientRelay, clientRelay, upstreamRelay, udpRelayConfig{idleTimeout: 50 * time.Millisecond})
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("idle relay returned error = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the idle UDP relay did not close")
	}
}

// scriptedUDPConn is a net.Conn test double for relay and framing tests.
// Queued datagrams are returned one per Read, Writes and SetReadDeadline calls
// are recorded, and emptyReads signals that the relay is blocked waiting for
// the next upstream datagram.
type scriptedUDPConn struct {
	mu            sync.Mutex
	datagrams     [][]byte
	eofAfterQueue bool
	writes        [][]byte
	deadlines     []time.Time
	idleNotified  bool
	closed        bool
	wake          chan struct{}
	closeCh       chan struct{}
	emptyReads    chan struct{}
}

func newScriptedUDPConn() *scriptedUDPConn {
	return &scriptedUDPConn{
		wake:       make(chan struct{}, 1),
		closeCh:    make(chan struct{}),
		emptyReads: make(chan struct{}, 16),
	}
}

func (c *scriptedUDPConn) queue(datagram []byte) {
	c.mu.Lock()
	c.datagrams = append(c.datagrams, append([]byte(nil), datagram...))
	c.idleNotified = false
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *scriptedUDPConn) Read(p []byte) (int, error) {
	for {
		c.mu.Lock()
		if len(c.datagrams) > 0 {
			datagram := c.datagrams[0]
			c.datagrams = c.datagrams[1:]
			n := copy(p, datagram)
			c.mu.Unlock()
			return n, nil
		}
		if c.eofAfterQueue {
			c.mu.Unlock()
			return 0, io.EOF
		}
		if c.closed {
			c.mu.Unlock()
			return 0, net.ErrClosed
		}
		notify := !c.idleNotified
		c.idleNotified = true
		c.mu.Unlock()
		if notify {
			select {
			case c.emptyReads <- struct{}{}:
			default:
			}
		}
		select {
		case <-c.wake:
		case <-c.closeCh:
			return 0, net.ErrClosed
		}
	}
}

func (c *scriptedUDPConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	c.writes = append(c.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (c *scriptedUDPConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, t)
	c.mu.Unlock()
	return nil
}

func (c *scriptedUDPConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptedUDPConn) SetWriteDeadline(time.Time) error { return nil }
func (c *scriptedUDPConn) LocalAddr() net.Addr              { return nil }
func (c *scriptedUDPConn) RemoteAddr() net.Addr             { return nil }

func (c *scriptedUDPConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.closeCh)
	}
	return nil
}

func (c *scriptedUDPConn) writeSnapshot() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	writes := make([][]byte, len(c.writes))
	for i, write := range c.writes {
		writes[i] = append([]byte(nil), write...)
	}
	return writes
}

func (c *scriptedUDPConn) deadlineSnapshot() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.deadlines...)
}

// frameQueueReader feeds framed datagrams to the relay in batches. waiting
// signals that every queued frame has been consumed and the relay is asking
// for the next one, proving the batch finished processing and refreshed (or
// throttled) its idle deadline.
type frameQueueReader struct {
	frames    chan []byte
	waiting   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	current   []byte
}

func newFrameQueueReader() *frameQueueReader {
	return &frameQueueReader{
		frames:  make(chan []byte, 16),
		waiting: make(chan struct{}, 4),
		closed:  make(chan struct{}),
	}
}

func (r *frameQueueReader) push(payload []byte) {
	frame := make([]byte, egress.UDPFrameHeaderSize+len(payload))
	binary.BigEndian.PutUint32(frame[:egress.UDPFrameHeaderSize], uint32(len(payload)))
	copy(frame[egress.UDPFrameHeaderSize:], payload)
	r.frames <- frame
}

func (r *frameQueueReader) Read(p []byte) (int, error) {
	for {
		if len(r.current) > 0 {
			n := copy(p, r.current)
			r.current = r.current[n:]
			return n, nil
		}
		select {
		case frame, ok := <-r.frames:
			if !ok {
				return 0, io.EOF
			}
			r.current = frame
			continue
		case <-r.closed:
			return 0, io.EOF
		default:
		}
		select {
		case r.waiting <- struct{}{}:
		default:
		}
		select {
		case frame, ok := <-r.frames:
			if !ok {
				return 0, io.EOF
			}
			r.current = frame
		case <-r.closed:
			return 0, io.EOF
		}
	}
}

func (r *frameQueueReader) stop() {
	r.closeOnce.Do(func() {
		close(r.closed)
		close(r.frames)
	})
}

// encodeUDPFrame independently builds the wire format so expected frames do
// not depend on the production encoder.
func encodeUDPFrame(payload []byte) []byte {
	frame := make([]byte, egress.UDPFrameHeaderSize+len(payload))
	binary.BigEndian.PutUint32(frame[:egress.UDPFrameHeaderSize], uint32(len(payload)))
	copy(frame[egress.UDPFrameHeaderSize:], payload)
	return frame
}

func TestUDPIdleRefreshInterval(t *testing.T) {
	tests := []struct {
		name        string
		idleTimeout time.Duration
		want        time.Duration
	}{
		{name: "disabled timeout", idleTimeout: 0, want: 0},
		{name: "negative timeout", idleTimeout: -time.Second, want: 0},
		{name: "default two-minute timeout is capped at one second", idleTimeout: 2 * time.Minute, want: time.Second},
		{name: "one-second timeout refreshes at a quarter", idleTimeout: time.Second, want: 250 * time.Millisecond},
		{name: "fifty-millisecond timeout refreshes at a quarter", idleTimeout: 50 * time.Millisecond, want: 12500 * time.Microsecond},
		{name: "floor applies above half the timeout", idleTimeout: 4 * time.Millisecond, want: time.Millisecond},
		{name: "floor relaxes below half the timeout", idleTimeout: 2 * time.Millisecond, want: 500 * time.Microsecond},
		{name: "sub-millisecond timeout stays at a quarter", idleTimeout: time.Millisecond, want: 250 * time.Microsecond},
		{name: "tiny timeout stays positive", idleTimeout: 2 * time.Nanosecond, want: time.Nanosecond},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := udpIdleRefreshInterval(test.idleTimeout)
			if got != test.want {
				t.Fatalf("udpIdleRefreshInterval(%v) = %v, want %v", test.idleTimeout, got, test.want)
			}
			if test.idleTimeout > 0 && got >= test.idleTimeout {
				t.Fatalf("udpIdleRefreshInterval(%v) = %v, want an interval shorter than the idle timeout", test.idleTimeout, got)
			}
		})
	}
}

func TestDatagramsToClientFramesWritesOneWritePerFrame(t *testing.T) {
	payloads := [][]byte{
		[]byte("first"),
		nil,
		bytes.Repeat([]byte{0x5a}, egress.MaxUDPDatagramSize),
	}
	upstream := newScriptedUDPConn()
	upstream.eofAfterQueue = true
	for _, payload := range payloads {
		upstream.queue(payload)
	}
	var writes [][]byte
	client := writerFunc(func(data []byte) (int, error) {
		writes = append(writes, append([]byte(nil), data...))
		return len(data), nil
	})
	refreshes := 0
	if err := datagramsToClientFrames(upstream, client, func() { refreshes++ }, nil); !errors.Is(err, io.EOF) {
		t.Fatalf("datagramsToClientFrames error = %v, want io.EOF", err)
	}
	if len(writes) != len(payloads) {
		t.Fatalf("Write calls = %d, want one per datagram (%d)", len(writes), len(payloads))
	}
	for i, payload := range payloads {
		want := encodeUDPFrame(payload)
		if !bytes.Equal(writes[i], want) {
			t.Fatalf("write %d = %d bytes, want the %d-byte header+payload frame", i, len(writes[i]), len(want))
		}
	}
	if refreshes != len(payloads) {
		t.Fatalf("refresh calls = %d, want %d", refreshes, len(payloads))
	}
}

type chunkedWriter struct {
	max   int
	calls int
	buf   bytes.Buffer
}

func (w *chunkedWriter) Write(data []byte) (int, error) {
	w.calls++
	if len(data) > w.max {
		data = data[:w.max]
	}
	return w.buf.Write(data)
}

func TestDatagramsToClientFramesShortWrites(t *testing.T) {
	payload := []byte("short")
	wire := encodeUDPFrame(payload)

	t.Run("partial writes complete the frame", func(t *testing.T) {
		upstream := newScriptedUDPConn()
		upstream.eofAfterQueue = true
		upstream.queue(payload)
		client := &chunkedWriter{max: 2}
		if err := datagramsToClientFrames(upstream, client, func() {}, nil); !errors.Is(err, io.EOF) {
			t.Fatalf("datagramsToClientFrames error = %v, want io.EOF", err)
		}
		if client.calls <= 1 {
			t.Fatalf("Write calls = %d, want the short frame split across a few writes", client.calls)
		}
		if !bytes.Equal(client.buf.Bytes(), wire) {
			t.Fatalf("client received %x, want %x", client.buf.Bytes(), wire)
		}
	})

	t.Run("no progress is io.ErrShortWrite", func(t *testing.T) {
		upstream := newScriptedUDPConn()
		upstream.eofAfterQueue = true
		upstream.queue(payload)
		client := writerFunc(func([]byte) (int, error) { return 0, nil })
		err := datagramsToClientFrames(upstream, client, func() {}, nil)
		if !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("datagramsToClientFrames error = %v, want io.ErrShortWrite", err)
		}
	})

	t.Run("write error is preserved", func(t *testing.T) {
		upstream := newScriptedUDPConn()
		upstream.eofAfterQueue = true
		upstream.queue(payload)
		sentinel := errors.New("client write failed")
		client := writerFunc(func([]byte) (int, error) { return 0, sentinel })
		err := datagramsToClientFrames(upstream, client, func() {}, nil)
		if !errors.Is(err, sentinel) {
			t.Fatalf("datagramsToClientFrames error = %v, want the client write error", err)
		}
	})
}

func TestDatagramsToClientFramesRejectsOversizedUpstreamDatagram(t *testing.T) {
	upstream := newScriptedUDPConn()
	upstream.queue(make([]byte, egress.MaxUDPDatagramSize+1))
	writes := 0
	refreshes := 0
	client := writerFunc(func(data []byte) (int, error) {
		writes++
		return len(data), nil
	})
	err := datagramsToClientFrames(upstream, client, func() { refreshes++ }, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds the 65507-byte frame limit") {
		t.Fatalf("datagramsToClientFrames error = %v, want an oversized datagram error", err)
	}
	if writes != 0 {
		t.Fatalf("Write calls = %d, want none for an oversized datagram", writes)
	}
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want none for a rejected datagram", refreshes)
	}
}

func TestDatagramsToClientFramesDropsRateLimitedDatagram(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	limiter := newUDPTunnelRateLimiter(func() time.Time { return now }, udpRateLimits{
		datagramRate: 1, datagramBurst: 1, byteRate: 1000, byteBurst: 1000,
	})
	upstream := newScriptedUDPConn()
	upstream.eofAfterQueue = true
	upstream.queue([]byte("keep"))
	upstream.queue([]byte("drop"))
	var writes [][]byte
	client := writerFunc(func(data []byte) (int, error) {
		writes = append(writes, append([]byte(nil), data...))
		return len(data), nil
	})
	refreshes := 0
	if err := datagramsToClientFrames(upstream, client, func() { refreshes++ }, limiter); !errors.Is(err, io.EOF) {
		t.Fatalf("datagramsToClientFrames error = %v, want io.EOF", err)
	}
	if len(writes) != 1 || !bytes.Equal(writes[0], encodeUDPFrame([]byte("keep"))) {
		t.Fatalf("writes = %q, want only the allowed datagram's frame", writes)
	}
	if refreshes != 2 {
		t.Fatalf("refresh calls = %d, want one per read including the dropped datagram", refreshes)
	}
	if got := limiter.dropped(); got != (udpDropCounts{datagrams: 1, bytes: 4}) {
		t.Fatalf("dropped = %+v, want one dropped 4-byte datagram", got)
	}
}

func TestUDPFrameEncodersAgree(t *testing.T) {
	payloads := [][]byte{
		nil,
		[]byte("payload"),
		bytes.Repeat([]byte{0x7f}, egress.MaxUDPDatagramSize),
	}
	for _, payload := range payloads {
		encoded, err := egress.EncodeUDPFrame(nil, payload)
		if err != nil {
			t.Fatalf("EncodeUDPFrame(%d bytes) error = %v", len(payload), err)
		}
		frame := make([]byte, egress.UDPFrameHeaderSize+len(payload))
		copy(frame[egress.UDPFrameHeaderSize:], payload)
		var buffered bytes.Buffer
		if err := egress.WriteBufferedUDPFrame(&buffered, frame); err != nil {
			t.Fatalf("WriteBufferedUDPFrame(%d bytes) error = %v", len(payload), err)
		}
		if want := encodeUDPFrame(payload); !bytes.Equal(encoded, want) || !bytes.Equal(buffered.Bytes(), want) {
			t.Fatalf("encoded frames for %d bytes = encoded %x, buffered %x; want %x", len(payload), encoded, buffered.Bytes(), want)
		}
	}

	var sink bytes.Buffer
	if _, err := egress.EncodeUDPFrame(nil, make([]byte, egress.MaxUDPDatagramSize+1)); err == nil {
		t.Fatal("EncodeUDPFrame accepted an oversized datagram")
	}
	if err := egress.WriteBufferedUDPFrame(&sink, make([]byte, egress.UDPFrameHeaderSize+egress.MaxUDPDatagramSize+1)); err == nil {
		t.Fatal("WriteBufferedUDPFrame accepted an oversized datagram")
	}
	if err := egress.WriteBufferedUDPFrame(&sink, make([]byte, egress.UDPFrameHeaderSize-1)); err == nil {
		t.Fatal("WriteBufferedUDPFrame accepted a frame shorter than its header")
	}
}

func TestRelayUDPFramesThrottlesIdleDeadlineRefresh(t *testing.T) {
	const idleTimeout = time.Second
	interval := udpIdleRefreshInterval(idleTimeout) // 250ms
	clock := newFakeUDPClock()
	client := newScriptedUDPConn()
	upstream := newScriptedUDPConn()
	frames := newFrameQueueReader()
	defer frames.stop()
	defer func() {
		_ = client.Close()
		_ = upstream.Close()
	}()

	result := make(chan error, 1)
	go func() {
		result <- relayUDPFrames(context.Background(), client, frames, upstream, udpRelayConfig{
			idleTimeout: idleTimeout,
			now:         clock.Now,
		})
	}()

	// Both forwarding directions start idle: the frame reader and the upstream
	// datagram reader report when the relay blocks waiting for their next input.
	waitForSignal(t, frames.waiting, "the relay to wait for client frames")
	waitForSignal(t, upstream.emptyReads, "the relay to wait for upstream datagrams")

	conns := []struct {
		name string
		conn *scriptedUDPConn
	}{
		{name: "client", conn: client},
		{name: "upstream", conn: upstream},
	}
	assertDeadlines := func(what string, wantCount int, wantDeadline time.Time) {
		t.Helper()
		for _, entry := range conns {
			deadlines := entry.conn.deadlineSnapshot()
			if len(deadlines) != wantCount {
				t.Fatalf("%s: %s SetReadDeadline calls = %d, want %d", what, entry.name, len(deadlines), wantCount)
			}
			if last := deadlines[len(deadlines)-1]; !last.Equal(wantDeadline) {
				t.Fatalf("%s: %s read deadline = %v, want %v", what, entry.name, last, wantDeadline)
			}
		}
	}
	waitForBatch := func(what string) {
		t.Helper()
		waitForSignal(t, frames.waiting, what+" (client frames)")
		waitForSignal(t, upstream.emptyReads, what+" (upstream datagrams)")
	}

	// The deadline covers the next possible refresh plus the idle timeout, so a
	// throttled packet cannot let the tunnel close before its idle timeout.
	initialDeadline := clock.Now().Add(idleTimeout).Add(interval)
	assertDeadlines("initial", 1, initialDeadline)

	// A burst within one refresh interval must not update either deadline.
	for _, payload := range []string{"a", "b", "c"} {
		frames.push([]byte(payload))
	}
	upstream.queue([]byte("u1"))
	waitForBatch("after a burst inside one refresh interval")
	assertDeadlines("after a burst inside one refresh interval", 1, initialDeadline)
	if got := upstream.writeSnapshot(); len(got) != 3 || string(got[0]) != "a" || string(got[2]) != "c" {
		t.Fatalf("upstream datagrams = %q, want a, b, c", got)
	}
	if got := client.writeSnapshot(); len(got) != 1 || !bytes.Equal(got[0], encodeUDPFrame([]byte("u1"))) {
		t.Fatalf("client frames = %q, want one u1 frame", got)
	}

	// Just before the interval elapses, traffic in either direction is still
	// throttled.
	clock.advance(interval - time.Nanosecond)
	frames.push([]byte("d"))
	upstream.queue([]byte("u2"))
	waitForBatch("just before the refresh interval elapses")
	assertDeadlines("just before the refresh interval elapses", 1, initialDeadline)

	// Once the interval elapses, a burst in both directions refreshes both
	// deadlines exactly once.
	clock.advance(time.Nanosecond)
	refreshedAt := clock.Now()
	for _, payload := range []string{"e", "f"} {
		frames.push([]byte(payload))
	}
	for _, payload := range []string{"u3", "u4"} {
		upstream.queue([]byte(payload))
	}
	waitForBatch("after the refresh interval elapses")
	assertDeadlines("after the refresh interval elapses", 2, refreshedAt.Add(idleTimeout).Add(interval))

	// A longer gap still yields one refresh for the whole burst, not one per
	// datagram.
	clock.advance(3 * interval)
	refreshedAt = clock.Now()
	for _, payload := range []string{"g", "h"} {
		frames.push([]byte(payload))
	}
	for _, payload := range []string{"u5", "u6"} {
		upstream.queue([]byte(payload))
	}
	waitForBatch("after a longer idle gap")
	assertDeadlines("after a longer idle gap", 3, refreshedAt.Add(idleTimeout).Add(interval))

	if got := len(upstream.writeSnapshot()); got != 8 {
		t.Fatalf("upstream datagram count = %d, want 8", got)
	}
	if got := len(client.writeSnapshot()); got != 6 {
		t.Fatalf("client frame count = %d, want 6", got)
	}

	frames.stop()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("relay error after the client frame stream ended = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the UDP relay did not stop after the client frame stream ended")
	}
}

func TestMeaningfulRelayErrorIgnoresIdleDeadline(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "os deadline exceeded", err: os.ErrDeadlineExceeded, want: false},
		{name: "wrapped os deadline", err: &net.OpError{Op: "read", Net: "udp", Err: os.ErrDeadlineExceeded}, want: false},
		{name: "timeout net error", err: timeoutNetError{}, want: false},
		{name: "context deadline", err: context.DeadlineExceeded, want: false},
		{name: "real failure", err: errors.New("upstream failed"), want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := meaningfulRelayError(test.err)
			if (got != nil) != test.want {
				t.Fatalf("meaningfulRelayError(%v) = %v, want failure=%t", test.err, got, test.want)
			}
		})
	}
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return false }

func TestEgressProxyRejectsInvalidUDPNegotiation(t *testing.T) {
	tests := []struct {
		name     string
		request  string
		wantCode int
	}{
		{
			name: "an unknown transport header is refused",
			request: "CONNECT udp.example:5353 HTTP/1.1\r\nHost: udp.example:5353\r\n" +
				"Proxy-Authorization: " + proxyBasicAuth(testSandboxID, testCredential) + "\r\n" +
				egress.TransportHeader + ": sctp\r\n\r\n",
			wantCode: http.StatusBadRequest,
		},
		{
			name: "the any transport is not a negotiated tunnel",
			request: "CONNECT udp.example:5353 HTTP/1.1\r\nHost: udp.example:5353\r\n" +
				"Proxy-Authorization: " + proxyBasicAuth(testSandboxID, testCredential) + "\r\n" +
				egress.TransportHeader + ": any\r\n\r\n",
			wantCode: http.StatusBadRequest,
		},
		{
			name: "UDP transport on an absolute-form request is refused",
			request: "GET http://udp.example:5353/ HTTP/1.1\r\nHost: udp.example:5353\r\n" +
				"Proxy-Authorization: " + proxyBasicAuth(testSandboxID, testCredential) + "\r\n" +
				egress.TransportHeader + ": " + egress.TransportHeaderUDP + "\r\n\r\n",
			wantCode: http.StatusBadRequest,
		},
		{
			name: "a UDP CONNECT without a destination port is refused",
			request: "CONNECT udp.example HTTP/1.1\r\nHost: udp.example\r\n" +
				"Proxy-Authorization: " + proxyBasicAuth(testSandboxID, testCredential) + "\r\n" +
				egress.TransportHeader + ": " + egress.TransportHeaderUDP + "\r\n\r\n",
			wantCode: http.StatusBadRequest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policies := &proxyTestPolicies{policies: []egress.Policy{egress.NewPolicy(egress.Allow)}}
			dialed := make(chan struct{}, 1)
			proxyServer, _ := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
				options.Dial = func(context.Context, string, string) (net.Conn, error) {
					dialed <- struct{}{}
					return nil, errors.New("an invalid request must not dial")
				}
			})
			server := httptest.NewServer(proxyServer)
			defer server.Close()

			connection := dialProxy(t, server)
			defer func() { _ = connection.Close() }()
			if _, err := connection.Write([]byte(test.request)); err != nil {
				t.Fatalf("writing the malformed request: %v", err)
			}
			if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatalf("setting the proxy read deadline: %v", err)
			}
			response, err := http.ReadResponse(bufio.NewReader(connection), &http.Request{Method: http.MethodConnect})
			if err != nil {
				t.Fatalf("reading the malformed-request response: %v", err)
			}
			defer func() { _ = response.Body.Close() }()
			if response.StatusCode != test.wantCode {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantCode)
			}
			select {
			case <-dialed:
				t.Fatal("an invalid UDP negotiation dialed upstream")
			default:
			}
		})
	}
}
