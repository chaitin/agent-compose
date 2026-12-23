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
	buffer := make([]byte, udpMaxDatagramSize+1)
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
	frame := make([]byte, udpFrameHeaderSize+len(payload))
	binary.BigEndian.PutUint32(frame[:udpFrameHeaderSize], uint32(len(payload)))
	copy(frame[udpFrameHeaderSize:], payload)
	if _, err := writer.Write(frame); err != nil {
		t.Fatalf("writing a UDP frame: %v", err)
	}
}

func readRawUDPFrame(t *testing.T, reader io.Reader) []byte {
	t.Helper()
	header := make([]byte, udpFrameHeaderSize)
	if _, err := io.ReadFull(reader, header); err != nil {
		t.Fatalf("reading a UDP frame header: %v", err)
	}
	length := binary.BigEndian.Uint32(header)
	if length > udpMaxDatagramSize {
		t.Fatalf("UDP frame length = %d, want at most %d", length, udpMaxDatagramSize)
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
	frame := make([]byte, udpFrameHeaderSize+len("first"))
	binary.BigEndian.PutUint32(frame[:udpFrameHeaderSize], uint32(len("first")))
	copy(frame[udpFrameHeaderSize:], "first")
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

	payload := make([]byte, udpMaxDatagramSize)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	writeRawUDPFrame(t, connection, payload)
	got, clientAddress := readServerUDPDatagram(t, upstreamServer)
	if len(got) != len(payload) || !bytes.Equal(got, payload) {
		t.Fatalf("upstream received a %d-byte altered datagram, want the %d-byte payload", len(got), len(payload))
	}

	reply := make([]byte, udpMaxDatagramSize)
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
	header := make([]byte, udpFrameHeaderSize)
	binary.BigEndian.PutUint32(header, uint32(udpMaxDatagramSize+1))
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

func TestMeaningfulRelayErrorIgnoresIdleDeadline(t *testing.T) {
	type timeoutError struct{}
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
