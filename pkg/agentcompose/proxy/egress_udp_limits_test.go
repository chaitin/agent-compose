package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
)

// fakeUDPClock is a deterministic clock for the per-tunnel rate limiter. It
// counts calls so a test can wait until the relay has processed a known number
// of datagrams before advancing time, instead of guessing with a sleep.
type fakeUDPClock struct {
	mu    sync.Mutex
	now   time.Time
	calls int
}

func newFakeUDPClock() *fakeUDPClock {
	return &fakeUDPClock{now: time.Unix(1_700_000_000, 0)}
}

func (c *fakeUDPClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.now
}

func (c *fakeUDPClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeUDPClock) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func waitUntil(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if condition() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitForLimiterCalls(t *testing.T, clock *fakeUDPClock, want int) {
	t.Helper()
	waitUntil(t, fmt.Sprintf("%d limiter calls", want), func() bool {
		return clock.callCount() >= want
	})
}

func waitForActiveUDPSandboxTunnels(t *testing.T, p *EgressProxy, sandboxID string, want int) {
	t.Helper()
	waitUntil(t, fmt.Sprintf("%d active UDP tunnels for %s", want, sandboxID), func() bool {
		return p.udpTunnels.activeCount(sandboxID) == want
	})
}

func allowUDPAndTCPPolicy() egress.Policy {
	return egress.NewPolicy(egress.Deny,
		egress.Rule{
			ID:        "network.allow-udp",
			Match:     egress.MatchEndpoint,
			Names:     []string{"udp.example:5353/udp"},
			Action:    egress.Allow,
			Transport: egress.TransportUDP,
		},
		egress.Rule{
			ID:     "network.allow-tcp",
			Match:  egress.MatchEndpoint,
			Names:  []string{"allowed.example:443/https"},
			Action: egress.Allow,
		},
	)
}

func TestNormalizeUDPRateLimitsAppliesDefaults(t *testing.T) {
	limits, maxTunnels := normalizeUDPRateLimits(EgressProxyOptions{})
	if limits.datagramRate != DefaultEgressUDPDatagramRate ||
		limits.datagramBurst != DefaultEgressUDPDatagramBurst ||
		limits.byteRate != DefaultEgressUDPByteRate ||
		limits.byteBurst != DefaultEgressUDPByteBurst ||
		maxTunnels != DefaultEgressUDPMaxTunnelsPerSandbox {
		t.Fatalf("normalized defaults = %+v, max tunnels %d; want the DefaultEgressUDP* values", limits, maxTunnels)
	}

	overrides := EgressProxyOptions{
		UDPMaxTunnelsPerSandbox: 7,
		UDPDatagramRate:         11,
		UDPDatagramBurst:        13,
		UDPByteRate:             17,
		UDPByteBurst:            19,
	}
	limits, maxTunnels = normalizeUDPRateLimits(overrides)
	if limits != (udpRateLimits{datagramRate: 11, datagramBurst: 13, byteRate: 17, byteBurst: 19}) || maxTunnels != 7 {
		t.Fatalf("normalized overrides = %+v, max tunnels %d; want the option values", limits, maxTunnels)
	}

	// A non-positive value uses the default for that option alone.
	limits, maxTunnels = normalizeUDPRateLimits(EgressProxyOptions{
		UDPMaxTunnelsPerSandbox: -1,
		UDPDatagramRate:         11,
		UDPByteRate:             -5,
	})
	if limits.datagramRate != 11 || limits.byteRate != DefaultEgressUDPByteRate ||
		limits.datagramBurst != DefaultEgressUDPDatagramBurst ||
		maxTunnels != DefaultEgressUDPMaxTunnelsPerSandbox {
		t.Fatalf("partially overridden limits = %+v, max tunnels %d; want defaults for absent fields", limits, maxTunnels)
	}
}

func TestUDPTunnelRateLimiterBudgetsAndRefill(t *testing.T) {
	t.Run("datagram budget drops excess and refills with time", func(t *testing.T) {
		clock := newFakeUDPClock()
		limiter := newUDPTunnelRateLimiter(clock.Now, udpRateLimits{
			datagramRate: 4, datagramBurst: 2, byteRate: 100000, byteBurst: 100000,
		})
		for i := 0; i < 2; i++ {
			if !limiter.allow(100) {
				t.Fatalf("initial burst datagram %d was not allowed", i+1)
			}
		}
		if limiter.allow(100) {
			t.Fatal("a third datagram within the same instant passed the two-datagram burst")
		}
		if got := limiter.dropped(); got != (udpDropCounts{datagrams: 1, bytes: 100}) {
			t.Fatalf("dropped = %+v, want one 100-byte datagram", got)
		}
		clock.advance(500 * time.Millisecond) // two datagram tokens at 4/s
		for i := 0; i < 2; i++ {
			if !limiter.allow(100) {
				t.Fatalf("refilled datagram %d was not allowed", i+1)
			}
		}
		if limiter.allow(100) {
			t.Fatal("a datagram beyond the refilled burst was allowed")
		}
		if got := limiter.dropped(); got != (udpDropCounts{datagrams: 2, bytes: 200}) {
			t.Fatalf("dropped = %+v, want two 100-byte datagrams", got)
		}
	})

	t.Run("byte budget is checked atomically with the datagram budget", func(t *testing.T) {
		clock := newFakeUDPClock()
		limiter := newUDPTunnelRateLimiter(clock.Now, udpRateLimits{
			datagramRate: 2, datagramBurst: 2, byteRate: 1, byteBurst: 10,
		})
		if !limiter.allow(6) {
			t.Fatal("the first 6-byte datagram was not allowed")
		}
		// Four byte tokens remain, so a 5-byte datagram is refused. The refusal
		// must not consume the second datagram token.
		if limiter.allow(5) {
			t.Fatal("a 5-byte datagram passed with only 4 byte tokens left")
		}
		if !limiter.allow(4) {
			t.Fatal("the last datagram token was consumed by a byte-budget refusal")
		}
		if limiter.allow(0) {
			t.Fatal("a zero-length datagram passed after the datagram budget was exhausted")
		}
		if got := limiter.dropped(); got != (udpDropCounts{datagrams: 2, bytes: 5}) {
			t.Fatalf("dropped = %+v, want 5 bytes over two dropped datagrams", got)
		}
	})

	t.Run("zero-length datagrams cost only a datagram token", func(t *testing.T) {
		clock := newFakeUDPClock()
		limiter := newUDPTunnelRateLimiter(clock.Now, udpRateLimits{
			datagramRate: 2, datagramBurst: 2, byteRate: 1, byteBurst: 10,
		})
		for i := 0; i < 2; i++ {
			if !limiter.allow(0) {
				t.Fatalf("zero-length datagram %d consumed byte tokens or failed in the datagram burst", i+1)
			}
		}
		if limiter.allow(0) {
			t.Fatal("a third zero-length datagram passed the datagram burst")
		}
		if got := limiter.dropped(); got != (udpDropCounts{datagrams: 1}) {
			t.Fatalf("dropped = %+v, want one datagram and zero bytes", got)
		}
	})
}

func TestUDPTunnelTableEnforcesCapConcurrently(t *testing.T) {
	const limit = 3
	table := newUDPTunnelTable(limit)
	if release, ok := table.acquire("other-sandbox"); !ok {
		t.Fatal("the other sandbox could not take its own slot")
	} else {
		defer release()
	}

	const contestants = 64
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var releases []func()
	for i := 0; i < contestants; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if release, ok := table.acquire("sandbox-1"); ok {
				mu.Lock()
				releases = append(releases, release)
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(releases) != limit {
		t.Fatalf("%d concurrent acquisitions succeeded, want exactly the cap %d", len(releases), limit)
	}
	if got := table.activeCount("sandbox-1"); got != limit {
		t.Fatalf("active sandbox-1 tunnels = %d, want %d", got, limit)
	}
	if got := table.activeCount("other-sandbox"); got != 1 {
		t.Fatalf("active other-sandbox tunnels = %d, want 1 unaffected by the cap", got)
	}
	if _, ok := table.acquire("sandbox-1"); ok {
		t.Fatal("an acquisition succeeded while the sandbox was at its cap")
	}

	for _, release := range releases {
		release()
		release() // a repeated cleanup must not free another tunnel's slot
	}
	if got := table.activeCount("sandbox-1"); got != 0 {
		t.Fatalf("active sandbox-1 tunnels after release = %d, want 0", got)
	}
	if got := table.activeCount("other-sandbox"); got != 1 {
		t.Fatalf("releasing sandbox-1 changed other-sandbox active tunnels to %d, want 1", got)
	}
	if release, ok := table.acquire("sandbox-1"); !ok {
		t.Fatal("a slot was not reusable after every holder released it")
	} else {
		release()
	}
}

func TestEgressProxyCapsActiveUDPTunnelsPerSandbox(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	var dials atomic.Int64
	proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.UDPMaxTunnelsPerSandbox = 2
		options.Dial = func(_ context.Context, network, _ string) (net.Conn, error) {
			if network != "udp" {
				return nil, fmt.Errorf("dialed network %q, want udp", network)
			}
			dials.Add(1)
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	var open []net.Conn
	for i := 0; i < 2; i++ {
		connection, _, response := connectUDPProxy(t, server, "udp.example:5353")
		// The response body is the tunnel's client side and stays open until
		// the test ends; close it with the connection instead of early.
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != http.StatusOK {
			_ = connection.Close()
			t.Fatalf("UDP tunnel %d status = %d, want 200", i+1, response.StatusCode)
		}
		open = append(open, connection)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2 for the two admitted tunnels", got)
	}

	// A third tunnel while the sandbox holds its cap is an engine refusal, not
	// a policy denial, and must not dial or consume a slot.
	connection, _, response := connectUDPProxy(t, server, "udp.example:5353")
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the cap refusal body: %v", err)
	}
	_ = response.Body.Close()
	_ = connection.Close()
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over-cap CONNECT status = %d, want 429", response.StatusCode)
	}
	if rule := response.Header.Get("X-Agent-Compose-Egress-Rule"); rule != EgressRuleUDPTunnelLimit {
		t.Fatalf("over-cap deny rule = %q, want %q", rule, EgressRuleUDPTunnelLimit)
	}
	if !strings.Contains(string(body), "active UDP tunnels") {
		t.Fatalf("over-cap body = %q, want the per-sandbox tunnel limit reason", body)
	}
	if strings.Contains(string(body), testCredential) {
		t.Fatalf("over-cap body leaked the sandbox credential: %q", body)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("an over-cap CONNECT dialed upstream: dials = %d, want 2", got)
	}

	records := recorder.collected()
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3: two allowed tunnels and one cap refusal", len(records))
	}
	for i := 0; i < 2; i++ {
		if !records[i].Allowed() || records[i].Status != http.StatusOK {
			t.Fatalf("record %d = %+v, want an allowed 200 UDP tunnel", i, records[i])
		}
	}
	denied := records[2]
	if denied.Allowed() || denied.Status != http.StatusTooManyRequests {
		t.Fatalf("cap record = %+v, want a denied 429", denied)
	}
	if denied.Result.RuleID != EgressRuleUDPTunnelLimit {
		t.Fatalf("cap record rule = %q, want %q", denied.Result.RuleID, EgressRuleUDPTunnelLimit)
	}
	if denied.Request.Consumer != testSandboxID || denied.Request.Transport != egress.TransportUDP ||
		denied.Request.Name != "udp.example:5353/udp" {
		t.Fatalf("cap record request = %+v, want the sandbox's UDP L4 request", denied.Request)
	}
	if len(denied.Request.ResolvedIPs) != 1 || denied.Request.ResolvedIPs[0] != testAllowedIP {
		t.Fatalf("cap record resolved IPs = %v, want [%s]", denied.Request.ResolvedIPs, testAllowedIP)
	}
	if strings.Contains(denied.Result.Reason, testCredential) {
		t.Fatalf("cap record reason leaked the sandbox credential: %q", denied.Result.Reason)
	}

	// Ending one tunnel returns its slot; a new tunnel is admitted.
	_ = open[0].Close()
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 1)
	replacement, _, replacementResponse := connectUDPProxy(t, server, "udp.example:5353")
	defer func() { _ = replacementResponse.Body.Close() }()
	if replacementResponse.StatusCode != http.StatusOK {
		_ = replacement.Close()
		t.Fatalf("CONNECT after a tunnel closed status = %d, want 200", replacementResponse.StatusCode)
	}
	if got := dials.Load(); got != 3 {
		t.Fatalf("dials after slot release = %d, want 3", got)
	}
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 2)

	// Closing every tunnel releases the slots back to zero.
	_ = replacement.Close()
	_ = open[1].Close()
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 0)
}

func TestEgressProxyReleasesUDPSlotWhenDialFails(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	var dials atomic.Int64
	proxyServer, _ := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.UDPMaxTunnelsPerSandbox = 1
		options.Dial = func(_ context.Context, network, _ string) (net.Conn, error) {
			if network != "udp" {
				return nil, fmt.Errorf("dialed network %q, want udp", network)
			}
			if dials.Add(1) == 1 {
				return nil, errors.New("upstream UDP socket refused")
			}
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	failed, _, failedResponse := connectUDPProxy(t, server, "udp.example:5353")
	if failedResponse.StatusCode != http.StatusBadGateway {
		_ = failed.Close()
		_ = failedResponse.Body.Close()
		t.Fatalf("failed dial status = %d, want 502", failedResponse.StatusCode)
	}
	_ = failed.Close()
	_ = failedResponse.Body.Close()
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 0)

	accepted, _, acceptedResponse := connectUDPProxy(t, server, "udp.example:5353")
	if acceptedResponse.StatusCode != http.StatusOK {
		_ = accepted.Close()
		_ = acceptedResponse.Body.Close()
		t.Fatalf("CONNECT after a failed dial status = %d, want 200: the failed tunnel leaked its slot", acceptedResponse.StatusCode)
	}
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 1)
	_ = accepted.Close()
	_ = acceptedResponse.Body.Close()
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 0)
}

func TestEgressProxyRateLimitsUDPDatagramsAndKeepsTunnelOpen(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	clock := newFakeUDPClock()
	upstreamServer := listenLocalUDPServer(t)
	proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.UDPDatagramRate = 2
		options.UDPDatagramBurst = 2
		options.UDPByteRate = 1 << 20
		options.UDPByteBurst = 1 << 20
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	proxyServer.udpNow = clock.Now
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, _, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = connection.Close()
		_ = response.Body.Close()
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}
	baseline := clock.callCount()

	// The limiter starts with two datagram tokens: the first two pass and the
	// next two are dropped without closing the tunnel.
	for _, payload := range []string{"a", "b", "c", "d"} {
		writeRawUDPFrame(t, connection, []byte(payload))
	}
	waitForLimiterCalls(t, clock, baseline+4)
	for _, want := range []string{"a", "b"} {
		got, _ := readServerUDPDatagram(t, upstreamServer)
		if string(got) != want {
			t.Fatalf("upstream datagram = %q, want %q", got, want)
		}
	}

	// Advancing one second refills two tokens at the configured rate. The
	// bytes after the drop must be the new datagrams, proving c and d were
	// dropped in order rather than queued or the tunnel being torn down.
	clock.advance(time.Second)
	for _, payload := range []string{"e", "f"} {
		writeRawUDPFrame(t, connection, []byte(payload))
	}
	waitForLimiterCalls(t, clock, baseline+6)
	for _, want := range []string{"e", "f"} {
		got, _ := readServerUDPDatagram(t, upstreamServer)
		if string(got) != want {
			t.Fatalf("upstream datagram after refill = %q, want %q (a rate-limited datagram leaked through)", got, want)
		}
	}

	records := recorder.collected()
	if len(records) != 1 || !records[0].Allowed() || records[0].Request.Transport != egress.TransportUDP {
		t.Fatalf("records = %+v, want one allowed UDP tunnel decision; dropped datagrams are not new decisions", records)
	}
	_ = connection.Close()
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 0)
}

func TestEgressProxyRateLimitsUDPBytesAcrossBothDirections(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	clock := newFakeUDPClock()
	upstreamServer := listenLocalUDPServer(t)
	proxyServer, _ := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.UDPDatagramRate = 100
		options.UDPDatagramBurst = 100
		options.UDPByteRate = 100
		options.UDPByteBurst = 100
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	proxyServer.udpNow = clock.Now
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, reader, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = connection.Close()
		_ = response.Body.Close()
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}
	baseline := clock.callCount()

	// The 100-byte bucket is shared by both directions.
	c1 := bytes.Repeat([]byte{1}, 60) // passes: 40 bytes left
	c2 := bytes.Repeat([]byte{2}, 60) // dropped: only 40 bytes left
	writeRawUDPFrame(t, connection, c1)
	waitForLimiterCalls(t, clock, baseline+1)
	got, clientAddress := readServerUDPDatagram(t, upstreamServer)
	if !bytes.Equal(got, c1) {
		t.Fatalf("upstream received %d bytes, want the first client datagram", len(got))
	}
	writeRawUDPFrame(t, connection, c2)
	waitForLimiterCalls(t, clock, baseline+2)

	r1 := bytes.Repeat([]byte{3}, 30) // passes: 10 bytes left
	r2 := bytes.Repeat([]byte{4}, 20) // dropped: only 10 bytes left
	if _, err := upstreamServer.WriteToUDP(r1, clientAddress); err != nil {
		t.Fatalf("writing r1 upstream: %v", err)
	}
	waitForLimiterCalls(t, clock, baseline+3)
	if got := readRawUDPFrame(t, reader); !bytes.Equal(got, r1) {
		t.Fatalf("client received %d bytes, want the first upstream datagram", len(got))
	}
	if _, err := upstreamServer.WriteToUDP(r2, clientAddress); err != nil {
		t.Fatalf("writing r2 upstream: %v", err)
	}
	waitForLimiterCalls(t, clock, baseline+4)

	// One second refills the 100-byte bucket. The next upstream frame must be
	// r3, never the dropped r2.
	clock.advance(time.Second)
	r3 := bytes.Repeat([]byte{5}, 10)
	if _, err := upstreamServer.WriteToUDP(r3, clientAddress); err != nil {
		t.Fatalf("writing r3 upstream: %v", err)
	}
	waitForLimiterCalls(t, clock, baseline+5)
	if got := readRawUDPFrame(t, reader); !bytes.Equal(got, r3) {
		t.Fatalf("client received %d bytes, want the post-refill upstream datagram (a dropped datagram leaked through)", len(got))
	}

	// The client direction is limited by the same shared budget: this marker
	// passes after the refill, and the next upstream datagram must be it
	// rather than the dropped c2.
	c3 := bytes.Repeat([]byte{6}, 10)
	writeRawUDPFrame(t, connection, c3)
	waitForLimiterCalls(t, clock, baseline+6)
	got, _ = readServerUDPDatagram(t, upstreamServer)
	if !bytes.Equal(got, c3) {
		t.Fatalf("upstream received %d bytes, want the post-refill client datagram (a dropped datagram leaked through)", len(got))
	}
}

func TestEgressProxyUDPDefaultsCarryAHealthyBidirectionalFlow(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	connection, reader, response := connectUDPProxy(t, server, "udp.example:5353")
	defer func() {
		_ = connection.Close()
		_ = response.Body.Close()
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", response.StatusCode)
	}

	// 200 datagrams each way at a QUIC-like 1200 bytes stay far inside the
	// default burst, so normal long-lived flow traffic is never dropped.
	const datagrams = 200
	payloadSize := 1200
	var clientAddress *net.UDPAddr
	for i := 0; i < datagrams; i++ {
		payload := bytes.Repeat([]byte{byte(i)}, payloadSize)
		writeRawUDPFrame(t, connection, payload)
		got, address := readServerUDPDatagram(t, upstreamServer)
		if !bytes.Equal(got, payload) {
			t.Fatalf("client datagram %d was altered or dropped under the default limits", i)
		}
		clientAddress = address
	}
	for i := 0; i < datagrams; i++ {
		payload := bytes.Repeat([]byte{byte(255 - i)}, payloadSize)
		if _, err := upstreamServer.WriteToUDP(payload, clientAddress); err != nil {
			t.Fatalf("writing upstream datagram %d: %v", i, err)
		}
		if got := readRawUDPFrame(t, reader); !bytes.Equal(got, payload) {
			t.Fatalf("upstream datagram %d was altered or dropped under the default limits", i)
		}
	}

	records := recorder.collected()
	if len(records) != 1 || !records[0].Allowed() || records[0].Status != http.StatusOK {
		t.Fatalf("records = %+v, want one allowed 200 UDP tunnel decision", records)
	}
	_ = connection.Close()
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 0)
}

func TestEgressProxyUDPLimitsDoNotAffectTCPTunnels(t *testing.T) {
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPAndTCPPolicy()}}
	upstreamUDP := listenLocalUDPServer(t)
	upstreamSide, upstreamTCP := net.Pipe()
	defer func() { _ = upstreamSide.Close() }()
	proxyServer, _ := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.UDPMaxTunnelsPerSandbox = 1
		options.UDPDatagramRate = 1
		options.UDPDatagramBurst = 1
		options.UDPByteRate = 1
		options.UDPByteBurst = 3
		options.Dial = func(_ context.Context, network, _ string) (net.Conn, error) {
			switch network {
			case "udp":
				return net.DialUDP("udp4", nil, upstreamUDP.LocalAddr().(*net.UDPAddr))
			case "tcp":
				return upstreamTCP, nil
			default:
				return nil, fmt.Errorf("unexpected dial network %q", network)
			}
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()

	// Occupy the only UDP tunnel slot with a tunnel whose own datagram budget
	// is already exhausted by one frame.
	udpConnection, _, udpResponse := connectUDPProxy(t, server, "udp.example:5353")
	if udpResponse.StatusCode != http.StatusOK {
		_ = udpConnection.Close()
		_ = udpResponse.Body.Close()
		t.Fatalf("UDP CONNECT status = %d, want 200", udpResponse.StatusCode)
	}
	writeRawUDPFrame(t, udpConnection, []byte("one"))
	writeRawUDPFrame(t, udpConnection, []byte("two"))
	if got, _ := readServerUDPDatagram(t, upstreamUDP); string(got) != "one" {
		t.Fatalf("first UDP datagram = %q, want one", got)
	}
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 1)

	// A TCP CONNECT and its payload are unaffected by the full UDP cap and the
	// exhausted UDP datagram/byte budgets.
	connection := dialProxy(t, server)
	defer func() { _ = connection.Close() }()
	writeConnect(t, connection, "allowed.example:443", testSandboxID, testCredential)
	if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("setting the TCP tunnel read deadline: %v", err)
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("reading the TCP tunnel response: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("TCP CONNECT status = %d, want 200 while the UDP cap is full", response.StatusCode)
	}
	if got := proxyServer.udpTunnels.activeCount(testSandboxID); got != 1 {
		t.Fatalf("active UDP tunnels with a TCP tunnel open = %d, want the 1 UDP tunnel", got)
	}
	if _, err := connection.Write([]byte("ping")); err != nil {
		t.Fatalf("writing through the TCP tunnel: %v", err)
	}
	received := make([]byte, 4)
	if _, err := io.ReadFull(upstreamSide, received); err != nil {
		t.Fatalf("reading the TCP tunnel payload upstream: %v", err)
	}
	if string(received) != "ping" {
		t.Fatalf("upstream TCP payload = %q, want ping", received)
	}
	if _, err := upstreamSide.Write([]byte("pong")); err != nil {
		t.Fatalf("writing the TCP upstream answer: %v", err)
	}
	answer := make([]byte, 4)
	if _, err := io.ReadFull(reader, answer); err != nil {
		t.Fatalf("reading the TCP upstream answer: %v", err)
	}
	if string(answer) != "pong" {
		t.Fatalf("TCP upstream answer = %q, want pong", answer)
	}

	_ = udpConnection.Close()
	_ = udpResponse.Body.Close()
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 0)
}

type concurrentUDPConnectResult struct {
	status int
	rule   string
	body   string
	err    error
}

func TestEgressProxyConcurrentUDPConnectsRespectPerSandboxCap(t *testing.T) {
	const (
		capTunnels = 4
		attempts   = 16
	)
	policies := &proxyTestPolicies{policies: []egress.Policy{allowUDPEndpointPolicy("udp.example:5353/udp")}}
	upstreamServer := listenLocalUDPServer(t)
	var dials atomic.Int64
	proxyServer, recorder := newTestEgressProxy(t, policies, func(options *EgressProxyOptions) {
		options.UDPMaxTunnelsPerSandbox = capTunnels
		options.Dial = func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return net.DialUDP("udp4", nil, upstreamServer.LocalAddr().(*net.UDPAddr))
		}
	})
	server := httptest.NewServer(proxyServer)
	defer server.Close()
	address := server.Listener.Addr().String()
	authorization := "Proxy-Authorization: " + proxyBasicAuth(testSandboxID, testCredential) + "\r\n"
	request := "CONNECT udp.example:5353 HTTP/1.1\r\nHost: udp.example:5353\r\n" +
		authorization + egress.TransportHeader + ": " + egress.TransportHeaderUDP + "\r\n\r\n"

	results := make(chan concurrentUDPConnectResult, attempts)
	release := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			connection, err := net.DialTimeout("tcp", address, 5*time.Second)
			if err != nil {
				results <- concurrentUDPConnectResult{err: fmt.Errorf("dialing the proxy: %w", err)}
				return
			}
			if _, err := connection.Write([]byte(request)); err != nil {
				_ = connection.Close()
				results <- concurrentUDPConnectResult{err: fmt.Errorf("writing UDP CONNECT: %w", err)}
				return
			}
			if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				_ = connection.Close()
				results <- concurrentUDPConnectResult{err: fmt.Errorf("setting the read deadline: %w", err)}
				return
			}
			response, err := http.ReadResponse(bufio.NewReader(connection), &http.Request{Method: http.MethodConnect})
			if err != nil {
				_ = connection.Close()
				results <- concurrentUDPConnectResult{err: fmt.Errorf("reading UDP CONNECT response: %w", err)}
				return
			}
			if response.StatusCode == http.StatusOK {
				// Keep the admitted tunnel open until the main test releases
				// it, so the cap is held while every other attempt runs.
				results <- concurrentUDPConnectResult{status: http.StatusOK}
				<-release
				_ = response.Body.Close()
				_ = connection.Close()
				return
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			_ = connection.Close()
			if readErr != nil {
				results <- concurrentUDPConnectResult{err: fmt.Errorf("reading refusal body: %w", readErr)}
				return
			}
			results <- concurrentUDPConnectResult{
				status: response.StatusCode,
				rule:   response.Header.Get("X-Agent-Compose-Egress-Rule"),
				body:   string(body),
			}
		}()
	}

	allowed := make([]concurrentUDPConnectResult, 0, capTunnels)
	refused := 0
	for i := 0; i < attempts; i++ {
		result := <-results
		if result.err != nil {
			close(release)
			wg.Wait()
			t.Fatalf("concurrent UDP CONNECT failed: %v", result.err)
		}
		switch result.status {
		case http.StatusOK:
			allowed = append(allowed, result)
		case http.StatusTooManyRequests:
			refused++
			if result.rule != EgressRuleUDPTunnelLimit {
				close(release)
				wg.Wait()
				t.Fatalf("concurrent over-cap deny rule = %q, want %q", result.rule, EgressRuleUDPTunnelLimit)
			}
			if !strings.Contains(result.body, "active UDP tunnels") || strings.Contains(result.body, testCredential) {
				close(release)
				wg.Wait()
				t.Fatalf("concurrent over-cap body = %q, want a credential-free tunnel limit reason", result.body)
			}
		default:
			close(release)
			wg.Wait()
			t.Fatalf("concurrent UDP CONNECT status = %d, want 200 or 429", result.status)
		}
	}
	if len(allowed) != capTunnels || refused != attempts-capTunnels {
		close(release)
		wg.Wait()
		t.Fatalf("concurrent results = %d allowed and %d refused, want %d and %d",
			len(allowed), refused, capTunnels, attempts-capTunnels)
	}
	if got := dials.Load(); got != capTunnels {
		t.Fatalf("dials = %d, want %d (over-cap attempts must not dial)", got, capTunnels)
	}
	if got := proxyServer.udpTunnels.activeCount(testSandboxID); got != capTunnels {
		t.Fatalf("active tunnels while held = %d, want %d", got, capTunnels)
	}

	close(release)
	wg.Wait()
	waitUntil(t, "every concurrent tunnel to release its slot", func() bool {
		return proxyServer.udpTunnels.activeCount(testSandboxID) == 0
	})

	records := recorder.collected()
	if len(records) != attempts {
		t.Fatalf("records = %d, want %d (one per attempt)", len(records), attempts)
	}
	allowedRecords, deniedRecords := 0, 0
	for _, record := range records {
		switch {
		case record.Allowed() && record.Status == http.StatusOK:
			allowedRecords++
		case !record.Allowed() && record.Status == http.StatusTooManyRequests && record.Result.RuleID == EgressRuleUDPTunnelLimit:
			deniedRecords++
		default:
			t.Fatalf("unexpected concurrent record = %+v", record)
		}
	}
	if allowedRecords != capTunnels || deniedRecords != attempts-capTunnels {
		t.Fatalf("records = %d allowed and %d cap-refused, want %d and %d",
			allowedRecords, deniedRecords, capTunnels, attempts-capTunnels)
	}

	// The released slots are reusable after the concurrent wave.
	reopened, _, reopenedResponse := connectUDPProxy(t, server, "udp.example:5353")
	if reopenedResponse.StatusCode != http.StatusOK {
		_ = reopened.Close()
		_ = reopenedResponse.Body.Close()
		t.Fatalf("CONNECT after concurrent release status = %d, want 200", reopenedResponse.StatusCode)
	}
	_ = reopened.Close()
	_ = reopenedResponse.Body.Close()
	waitForActiveUDPSandboxTunnels(t, proxyServer, testSandboxID, 0)
}
