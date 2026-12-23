//go:build linux

package sandboxinit

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/chaitin/agent-compose/pkg/sandboxsupervisor"
	"golang.org/x/sys/unix"
)

func runUnconnectedHelper(ctx context.Context, socket, mode, target string, extra map[string]string) (string, error) {
	env := map[string]string{
		"GO_WANT_INIT_EGRESS_HELPER": "1",
		"INIT_EGRESS_HELPER_MODE":    mode,
		"INIT_EGRESS_HELPER_TARGET":  target,
	}
	for key, value := range extra {
		env[key] = value
	}
	return runEgressHelperRequest(ctx, socket, Request{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestEgressHelperProcess$"},
		Env:     env,
	})
}

func startRelayUDPEnforceInit(t *testing.T, proxyURL string) (string, <-chan EgressAuditEvent) {
	t.Helper()
	const token = "relay-token"
	supervisorSocket := filepath.Join(t.TempDir(), "supervisor.sock")
	startRelaySupervisor(t, sandboxsupervisor.ServerOptions{
		SocketPath: supervisorSocket,
		Token:      token,
		SandboxID:  "sandbox-1",
		ProxyURL:   proxyURL,
	})
	t.Setenv(EgressRelaySocketEnvVar, supervisorSocket)
	t.Setenv(EgressEngineHostsEnvVar, "")
	events := make(chan EgressAuditEvent, 16)
	_, socket := startTestInitWithOptions(t, Options{
		SandboxID:       "sandbox-1",
		MainShell:       "sleep 120",
		EgressMode:      EgressModeEnforce,
		EgressAuditSink: func(event EgressAuditEvent) { events <- event },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := NewClient(socket).ConfigureEgress(ctx, token); err != nil {
		t.Fatalf("ConfigureEgress() error = %v", err)
	}
	return socket, events
}

func expectOutputContains(t *testing.T, output string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
}

func expectOutputNotContains(t *testing.T, output string, unwanted ...string) {
	t.Helper()
	for _, item := range unwanted {
		if strings.Contains(output, item) {
			t.Fatalf("helper output = %q, must not contain %q", output, item)
		}
	}
}

func waitForAllowEvent(t *testing.T, events <-chan EgressAuditEvent, host string, port int) {
	t.Helper()
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy" && event.Host == host && event.Port == port
	})
	if event.Host != host || event.Port != port {
		t.Fatalf("allowed event = %+v, want %s:%d", event, host, port)
	}
}

func assertProxyRequestsFor(t *testing.T, proxy *fakeUDPTunnelProxy, targets ...string) {
	t.Helper()
	requests := proxy.receivedRequests()
	if len(requests) != len(targets) {
		t.Fatalf("proxy requests = %d, want %d:\n%s", len(requests), len(targets), strings.Join(requests, "\n"))
	}
	for _, target := range targets {
		found := false
		for _, request := range requests {
			if strings.Contains(request, "CONNECT "+target+" HTTP/1.1\r\n") &&
				strings.Contains(request, egressTransportHeaderLine()) {
				found = true
			}
		}
		if !found {
			t.Fatalf("proxy requests do not contain a UDP CONNECT for %s:\n%s", target, strings.Join(requests, "\n"))
		}
	}
}

func TestInitEgressUDPUnconnectedSendtoMultipleDestinations(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendto", "203.0.113.9:443", map[string]string{
		"INIT_EGRESS_UDP_TARGET2": "198.51.100.7:8080",
	})
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"local 0.0.0.0:",
		"peer-error",
		"one-from 203.0.113.9:443",
		"one-payload to-one",
		"two-from 198.51.100.7:8080",
		"two-payload to-two",
	)
	expectOutputNotContains(t, output, "peer-unexpected")
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443", "198.51.100.7:8080")
	for _, request := range proxy.receivedRequests() {
		if !strings.Contains(request, "X-Agent-Compose-Binary-B64: ") {
			t.Fatalf("UDP CONNECT request lacks the binary attribution for a new flow:\n%s", request)
		}
	}
	datagrams := proxy.receivedDatagrams()
	if len(datagrams) != 2 || string(datagrams[0]) != "to-one" || string(datagrams[1]) != "to-two" {
		t.Fatalf("proxy datagrams = %q, want [to-one to-two]", datagrams)
	}
	auditEvents := drainUDPAuditEvents(events)
	if len(auditEvents) != 2 {
		t.Fatalf("audit events = %+v, want one allow per created flow", auditEvents)
	}
	allowed := make(map[string]bool, len(auditEvents))
	for _, event := range auditEvents {
		if event.Decision != "allow" || event.Reason != "udp-l4-proxy" {
			t.Fatalf("unexpected audit event = %+v, want an allowed UDP flow", event)
		}
		allowed[net.JoinHostPort(event.Host, strconv.Itoa(event.Port))] = true
	}
	for _, target := range []string{"203.0.113.9:443", "198.51.100.7:8080"} {
		if !allowed[target] {
			t.Fatalf("audit events = %+v, missing the allowed flow for %s", auditEvents, target)
		}
	}
}

func TestInitEgressUDPUnconnectedSendmsgFromBoundSocket(t *testing.T) {
	requireEnforceSupport(t)
	for _, tc := range []struct {
		bindMode string
		local    string
	}{
		{bindMode: "loopback", local: "local 127.0.0.1:"},
		{bindMode: "wildcard", local: "local 0.0.0.0:"},
	} {
		t.Run(tc.bindMode, func(t *testing.T) {
			proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
			socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendmsg", "203.0.113.9:443", map[string]string{
				"INIT_EGRESS_UDP_TARGET2": "198.51.100.7:8080",
				"INIT_EGRESS_UDP_BIND":    tc.bindMode,
			})
			if err != nil {
				t.Fatalf("run helper: %v\n%s", err, output)
			}
			expectOutputContains(t, output,
				tc.local,
				"one-from 203.0.113.9:443",
				"one-payload to-one",
				"two-from 198.51.100.7:8080",
				"two-payload to-two",
			)
			assertProxyRequestsFor(t, proxy, "203.0.113.9:443", "198.51.100.7:8080")
			waitForAllowEvent(t, events, "203.0.113.9", 443)
			waitForAllowEvent(t, events, "198.51.100.7", 8080)
		})
	}
}

func TestInitEgressUDPUnconnectedConcreteLocalBind(t *testing.T) {
	requireEnforceSupport(t)
	ip := firstNonLoopbackIPv4(t)
	if ip == nil {
		t.Skip("no non-loopback IPv4 interface address is available")
	}
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendto", "203.0.113.9:443", map[string]string{
		"INIT_EGRESS_UDP_BIND": "concrete:" + ip.String(),
	})
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"local "+ip.String()+":",
		"one-from 203.0.113.9:443",
		"one-payload to-one",
	)
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
}

func TestInitEgressUDPUnconnectedDualStackECN(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-dualstack-ecn", "203.0.113.9:443", nil)
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"dualstack-from 203.0.113.9:443",
		"dualstack-payload dualstack-ecn",
	)
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
}

func TestInitEgressUDPUnconnectedRecvmmsgSourceRestore(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-recvmmsg", "203.0.113.9:443", nil)
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"recvmmsg-count-0:2",
		"recvmmsg-from-0-0 203.0.113.9:443",
		"recvmmsg-payload-0-0 r-one",
		"recvmmsg-msglen-0-0:5",
		"recvmmsg-from-0-1 203.0.113.9:443",
		"recvmmsg-payload-0-1 r-two",
		"recvmmsg-msglen-0-1:5",
		"recvmmsg-count-1:1",
		"recvmmsg-from-1-0 203.0.113.9:443",
		"recvmmsg-payload-1-0 r-three",
		"recvmmsg-count-2:1",
		"recvmmsg-from-2-0 203.0.113.9:443",
		"recvmmsg-payload-2-0 r-four",
		"recvmmsg-timeout-eagain:true",
	)
	expectOutputContains(t, output, "recvmmsg-namelen-0-0:16")
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
}

func TestInitEgressUDPLocalRecvmmsgKernelPath(t *testing.T) {
	requireEnforceSupport(t)
	socket, events := startUDPEnforceInit(t, "http://sandbox-1:secret@127.0.0.1:1")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runUnconnectedHelper(ctx, socket, "udp-local-recvmmsg", "", nil)
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	client := outputLineValue(t, output, "local-client ")
	expectOutputContains(t, output,
		"recvmmsg-count-local:2",
		"recvmmsg-from-local-0 "+client,
		"recvmmsg-payload-local-0 local-one",
		"recvmmsg-from-local-1 "+client,
		"recvmmsg-payload-local-1 local-two",
	)
	// The local socket is not mapped, so no flow/audit allow is expected; the
	// local sendto path records nothing on allow.
	for {
		select {
		case event := <-events:
			if event.Decision == "deny" {
				t.Fatalf("unexpected deny event for local recvmmsg: %+v", event)
			}
		default:
			return
		}
	}
}

func TestInitEgressUDPUnconnectedIPv6Destinations(t *testing.T) {
	requireEnforceSupport(t)
	if !ipv6LoopbackAvailable() {
		t.Skip("IPv6 loopback is unavailable")
	}
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendto", "[2001:db8::1]:443", map[string]string{
		"INIT_EGRESS_UDP_TARGET2": "[2001:db8::2]:8443",
	})
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"local [::]:",
		"one-from [2001:db8::1]:443",
		"one-payload to-one",
		"two-from [2001:db8::2]:8443",
		"two-payload to-two",
	)
	assertProxyRequestsFor(t, proxy, "[2001:db8::1]:443", "[2001:db8::2]:8443")
	waitForAllowEvent(t, events, "2001:db8::1", 443)
	waitForAllowEvent(t, events, "2001:db8::2", 8443)
}

func TestInitEgressUDPUnconnectedFlowCoexistsWithDNSAndLocal(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	waitForDNSPort(t)

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-flow-dns", "203.0.113.9:443", map[string]string{
		"INIT_EGRESS_HELPER_DNS_NAME": "allowed.example",
	})
	if err != nil {
		t.Fatalf("run flow+dns helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"ext-from 203.0.113.9:443",
		"ext-payload ext-one",
		"dns-from 8.8.8.8:53",
		"synthetic 198.1",
	)
	waitForAllowEvent(t, events, "203.0.113.9", 443)
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")

	output, err = runUnconnectedHelper(ctx, socket, "udp-unconnected-flow-local", "203.0.113.9:443", nil)
	if err != nil {
		t.Fatalf("run flow+local helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"ext-from 203.0.113.9:443",
		"ext-payload ext-one",
		"local-req local-req",
		"local-from 127.0.0.1:",
		"local-payload local-reply",
	)
	expectOutputNotContains(t, output, "local-from 203.0.113.9:443")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
}

func TestInitEgressUDPUnconnectedSendmmsgAllExternal(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendmmsg", "203.0.113.9:443", map[string]string{
		"INIT_EGRESS_UDP_TARGET2": "198.51.100.7:8080",
	})
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"sendmmsg-sent:2",
		"msg-len-0:5",
		"msg-len-1:5",
	)
	replies := parseSendmmsgReplies(t, output)
	if got := replies["m-one"]; got != "203.0.113.9:443" {
		t.Fatalf("m-one reply source = %q, want 203.0.113.9:443 (replies %v)", got, replies)
	}
	if got := replies["m-two"]; got != "198.51.100.7:8080" {
		t.Fatalf("m-two reply source = %q, want 198.51.100.7:8080 (replies %v)", got, replies)
	}
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443", "198.51.100.7:8080")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
	waitForAllowEvent(t, events, "198.51.100.7", 8080)
}

func TestInitEgressUDPUnconnectedSendmmsgReusesOneFlow(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendmmsg", "203.0.113.9:443", map[string]string{
		"INIT_EGRESS_UDP_TARGET2": "203.0.113.9:443",
	})
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output, "sendmmsg-sent:2", "msg-len-0:5", "msg-len-1:5")
	replies := parseSendmmsgReplies(t, output)
	if len(replies) != 2 || replies["m-one"] != "203.0.113.9:443" || replies["m-two"] != "203.0.113.9:443" {
		t.Fatalf("replies = %v, want both from 203.0.113.9:443", replies)
	}
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
	// Two messages reusing one new flow emit one flow-creation allow, not one
	// event per message or per reply receive.
	assertNoUDPAuditEvents(t, events)
}

func TestInitEgressUDPUnconnectedECNControl(t *testing.T) {
	requireEnforceSupport(t)
	for _, tc := range []struct {
		name     string
		target   string
		form     string
		wantFrom string
		skip     func() bool
	}{
		{
			name: "ipv4-byte", target: "203.0.113.9:443", form: "",
			wantFrom: "203.0.113.9:443",
		},
		{
			name: "ipv4-int", target: "203.0.113.9:443", form: "int",
			wantFrom: "203.0.113.9:443",
		},
		{
			name: "ipv6-tclass", target: "[2001:db8::1]:443", form: "",
			wantFrom: "[2001:db8::1]:443",
			skip:     func() bool { return !ipv6LoopbackAvailable() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil && tc.skip() {
				t.Skip("IPv6 loopback is unavailable")
			}
			proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
			socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-ecn", tc.target, map[string]string{
				"INIT_EGRESS_UDP_ECN_FORM": tc.form,
			})
			if err != nil {
				t.Fatalf("run helper: %v\n%s", err, output)
			}
			expectOutputContains(t, output,
				"ecn-from "+tc.wantFrom,
				"ecn-payload ecn-ping",
			)
			assertProxyRequestsFor(t, proxy, tc.target)
			datagrams := proxy.receivedDatagrams()
			if len(datagrams) != 1 || string(datagrams[0]) != "ecn-ping" {
				t.Fatalf("proxy datagrams = %q, want [ecn-ping]", datagrams)
			}
			waitForAllowEvent(t, events, hostOf(t, tc.target), portOf(t, tc.target))
		})
	}
}

func hostOf(t *testing.T, target string) string {
	t.Helper()
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatal(err)
	}
	return host
}

func portOf(t *testing.T, target string) int {
	t.Helper()
	_, portText, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestInitEgressUDPUnconnectedGSOControl(t *testing.T) {
	requireEnforceSupport(t)
	t.Run("split-remainder-and-ecn", func(t *testing.T) {
		proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
		socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-gso", "203.0.113.9:443", map[string]string{
			"INIT_EGRESS_UDP_GSO_PAYLOAD": "abcdeFGHIJklm",
			"INIT_EGRESS_UDP_GSO_SIZE":    "5",
			"INIT_EGRESS_UDP_GSO_ECN":     "1",
		})
		if err != nil {
			t.Fatalf("run helper: %v\n%s", err, output)
		}
		expectOutputContains(t, output,
			"gso-sent:13",
			"gso-from-0 203.0.113.9:443",
			"gso-len-0:5",
			"gso-payload-0 abcde",
			"gso-from-1 203.0.113.9:443",
			"gso-len-1:5",
			"gso-payload-1 FGHIJ",
			"gso-from-2 203.0.113.9:443",
			"gso-len-2:3",
			"gso-payload-2 klm",
		)
		datagrams := proxy.receivedDatagrams()
		if len(datagrams) != 3 ||
			string(datagrams[0]) != "abcde" ||
			string(datagrams[1]) != "FGHIJ" ||
			string(datagrams[2]) != "klm" {
			t.Fatalf("proxy datagrams = %q, want [abcde FGHIJ klm]", datagrams)
		}
		assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
		waitForAllowEvent(t, events, "203.0.113.9", 443)
	})
	t.Run("payload-smaller-than-segment", func(t *testing.T) {
		proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
		socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-gso", "203.0.113.9:443", map[string]string{
			"INIT_EGRESS_UDP_GSO_PAYLOAD": "short",
			"INIT_EGRESS_UDP_GSO_SIZE":    "100",
		})
		if err != nil {
			t.Fatalf("run helper: %v\n%s", err, output)
		}
		expectOutputContains(t, output,
			"gso-sent:5",
			"gso-from-0 203.0.113.9:443",
			"gso-len-0:5",
			"gso-payload-0 short",
		)
		expectOutputNotContains(t, output, "gso-from-1")
		if datagrams := proxy.receivedDatagrams(); len(datagrams) != 1 || string(datagrams[0]) != "short" {
			t.Fatalf("proxy datagrams = %q, want [short]", datagrams)
		}
		waitForAllowEvent(t, events, "203.0.113.9", 443)
	})
	t.Run("twenty-kilobyte-quic-like-batch", func(t *testing.T) {
		proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
		socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		payload := strings.Repeat("0123456789", 2048)
		output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-gso", "203.0.113.9:443", map[string]string{
			"INIT_EGRESS_UDP_GSO_PAYLOAD": payload,
			"INIT_EGRESS_UDP_GSO_SIZE":    "1452",
			"INIT_EGRESS_UDP_GSO_ECN":     "1",
		})
		if err != nil {
			t.Fatalf("run helper: %v\n%s", err, output)
		}
		expectOutputContains(t, output, "gso-sent:20480", "gso-len-0:1452", "gso-len-14:152")
		if got := strings.Count(output, "gso-from-"); got != 15 {
			t.Fatalf("helper reply count = %d, want 15\n%s", got, output)
		}
		datagrams := proxy.receivedDatagrams()
		if len(datagrams) != 15 {
			t.Fatalf("proxy datagram count = %d, want 15", len(datagrams))
		}
		total := 0
		for index, datagram := range datagrams {
			want := 1452
			if index == 14 {
				want = 152
			}
			if len(datagram) != want {
				t.Fatalf("datagram %d length = %d, want %d", index, len(datagram), want)
			}
			total += len(datagram)
		}
		if total != len(payload) {
			t.Fatalf("total relayed bytes = %d, want %d", total, len(payload))
		}
		assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
		waitForAllowEvent(t, events, "203.0.113.9", 443)
	})
}

func TestInitEgressUDPUnconnectedGSOAndECNSendmmsg(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-ecn-gso-sendmmsg", "203.0.113.9:443", nil)
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"cmsg-mmsg-sent:2",
		"cmsg-mmsg-len-0:8",
		"cmsg-mmsg-len-1:5",
		"cmsg-mmsg-from-0 203.0.113.9:443",
		"cmsg-mmsg-payload-0 gso1",
		"cmsg-mmsg-from-1 203.0.113.9:443",
		"cmsg-mmsg-payload-1 gso2",
		"cmsg-mmsg-from-2 203.0.113.9:443",
		"cmsg-mmsg-payload-2 plain",
	)
	datagrams := proxy.receivedDatagrams()
	if len(datagrams) != 3 ||
		string(datagrams[0]) != "gso1" ||
		string(datagrams[1]) != "gso2" ||
		string(datagrams[2]) != "plain" {
		t.Fatalf("proxy datagrams = %q, want [gso1 gso2 plain]", datagrams)
	}
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
}

func TestInitEgressUDPUnconnectedInvalidControlFailsClosed(t *testing.T) {
	requireEnforceSupport(t)
	type controlCase struct {
		name           string
		mode           string
		variant        string
		wantReason     string
		proxyRequests  int
		helperErrorKey string
	}
	cases := []controlCase{
		{name: "pktinfo-sendmsg", mode: "udp-sendmsg-bad-control", variant: "pktinfo", wantReason: "ancillary data is not mediated", helperErrorKey: "bad-cmsg-error"},
		{name: "rights-sendmsg", mode: "udp-sendmsg-bad-control", variant: "rights", wantReason: "ancillary data is not mediated", helperErrorKey: "bad-cmsg-error"},
		{name: "ip-options-sendmsg", mode: "udp-sendmsg-bad-control", variant: "ip-options", wantReason: "ancillary data is not mediated", helperErrorKey: "bad-cmsg-error"},
		{name: "gso-zero-sendmsg", mode: "udp-sendmsg-bad-control", variant: "gso-zero", wantReason: "invalid UDP GSO", helperErrorKey: "bad-cmsg-error"},
		{name: "gso-bad-length-sendmsg", mode: "udp-sendmsg-bad-control", variant: "gso-bad-len", wantReason: "malformed sendmsg control data", helperErrorKey: "bad-cmsg-error"},
		{name: "gso-too-large-sendmsg", mode: "udp-sendmsg-bad-control", variant: "gso-too-large", wantReason: "invalid UDP GSO", helperErrorKey: "bad-cmsg-error"},
		{name: "ecn-family-mismatch", mode: "udp-sendmsg-bad-control", variant: "ecn-mismatch", wantReason: "does not match the socket family", helperErrorKey: "bad-cmsg-error"},
		{name: "garbage-short-sendmsg", mode: "udp-sendmsg-bad-control", variant: "garbage-short", wantReason: "malformed sendmsg control data", helperErrorKey: "bad-cmsg-error"},
		{name: "garbage-length-sendmsg", mode: "udp-sendmsg-bad-control", variant: "garbage-len", wantReason: "malformed sendmsg control data", helperErrorKey: "bad-cmsg-error"},
		{name: "too-large-sendmsg", mode: "udp-sendmsg-bad-control", variant: "too-large", wantReason: "too large to mediate", helperErrorKey: "bad-cmsg-error"},
		{name: "gso-too-many-segments", mode: "udp-sendmsg-bad-control", variant: "gso-too-many", wantReason: "segments exceed limit", helperErrorKey: "bad-cmsg-error"},
		{name: "rights-sendmmsg", mode: "udp-sendmmsg-bad-control", variant: "rights", wantReason: "ancillary data is not mediated", helperErrorKey: "mmsg-bad-error"},
		{name: "gso-zero-sendmmsg", mode: "udp-sendmmsg-bad-control", variant: "gso-zero", wantReason: "invalid UDP GSO", helperErrorKey: "mmsg-bad-error"},
		{name: "gso-too-many-segments-sendmmsg", mode: "udp-sendmmsg-bad-control", variant: "gso-too-many", wantReason: "segments exceed limit", helperErrorKey: "mmsg-bad-error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
			socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			output, err := runUnconnectedHelper(ctx, socket, tc.mode, "203.0.113.9:443", map[string]string{
				"INIT_EGRESS_UDP_BAD_CMSG": tc.variant,
			})
			if err != nil {
				t.Fatalf("run helper: %v\n%s", err, output)
			}
			expectOutputContains(t, output, tc.helperErrorKey+":connection refused")
			expectOutputNotContains(t, output, "bad-cmsg-ok", "mmsg-bad-ok")
			if tc.proxyRequests == 0 {
				if requests := proxy.receivedRequests(); len(requests) != 0 {
					t.Fatalf("proxy received %d requests for invalid control, want none:\n%s", len(requests), strings.Join(requests, "\n"))
				}
			} else if requests := proxy.receivedRequests(); len(requests) != tc.proxyRequests {
				t.Fatalf("proxy requests = %d, want %d", len(requests), tc.proxyRequests)
			}
			if datagrams := proxy.receivedDatagrams(); len(datagrams) != 0 {
				t.Fatalf("proxy received %d datagrams for invalid control, want none", len(datagrams))
			}
			event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
				return event.Decision == "deny"
			})
			if !strings.Contains(event.Reason, tc.wantReason) {
				t.Fatalf("audit event = %+v, want reason containing %q", event, tc.wantReason)
			}
		})
	}
}

func TestInitEgressUDPConnectedECNAndGSOControl(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runUnconnectedHelper(ctx, socket, "udp-connected-ecn-gso", "203.0.113.9:443", nil)
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"connected-oob-sent:15",
		"connected-oob-from-0 203.0.113.9:443",
		"connected-oob-payload-0 abcde",
		"connected-oob-from-1 203.0.113.9:443",
		"connected-oob-payload-1 FGHIJ",
		"connected-oob-from-2 203.0.113.9:443",
		"connected-oob-payload-2 klmno",
	)
	datagrams := proxy.receivedDatagrams()
	if len(datagrams) != 3 ||
		string(datagrams[0]) != "abcde" ||
		string(datagrams[1]) != "FGHIJ" ||
		string(datagrams[2]) != "klmno" {
		t.Fatalf("proxy datagrams = %q, want [abcde FGHIJ klmno]", datagrams)
	}
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
}

func parseSendmmsgReplies(t *testing.T, output string) map[string]string {
	t.Helper()
	replies := make(map[string]string)
	lines := strings.Split(output, "\n")
	for index := 0; index+1 < len(lines); index++ {
		if !strings.HasPrefix(lines[index], "mmsg-from ") {
			continue
		}
		if !strings.HasPrefix(lines[index+1], "mmsg-payload ") {
			continue
		}
		from := strings.TrimSpace(strings.TrimPrefix(lines[index], "mmsg-from "))
		payload := strings.TrimSpace(strings.TrimPrefix(lines[index+1], "mmsg-payload "))
		replies[payload] = from
	}
	return replies
}

func TestInitEgressUDPUnconnectedUnsupportedSendmmsgFailsClosed(t *testing.T) {
	requireEnforceSupport(t)
	for _, tc := range []struct {
		name       string
		mode       string
		wantReason string
	}{
		{name: "dns", mode: "udp-sendmmsg-dns-external", wantReason: "DNS egress is not mediated"},
		{name: "unnamed-external", mode: "udp-sendmmsg-unnamed-external", wantReason: "mixed or unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
			socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			output, err := runUnconnectedHelper(ctx, socket, tc.mode, "", nil)
			if err != nil {
				t.Fatalf("run helper: %v\n%s", err, output)
			}
			expectOutputContains(t, output, "sendmmsg-error:connection refused")
			expectOutputNotContains(t, output, "sendmmsg-ok")
			if requests := proxy.receivedRequests(); len(requests) != 0 {
				t.Fatalf("proxy received %d requests, want none:\n%s", len(requests), strings.Join(requests, "\n"))
			}
			event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
				return event.Decision == "deny"
			})
			if !strings.Contains(event.Reason, tc.wantReason) {
				t.Fatalf("audit event = %+v, want reason containing %q", event, tc.wantReason)
			}
		})
	}
}

func TestInitEgressUDPUnconnectedProxyDenialFailsClosed(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "403 Forbidden")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendto", "203.0.113.9:443", nil)
	if err == nil || !strings.Contains(output, "send-one-error:connection refused") {
		t.Fatalf("helper error = %v, output = %q; want the datagram refused", err, output)
	}
	expectOutputNotContains(t, output, "one-payload")
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	if datagrams := proxy.receivedDatagrams(); len(datagrams) != 0 {
		t.Fatalf("proxy received %d datagrams after refusal, want none", len(datagrams))
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "deny"
	})
	if !strings.Contains(event.Reason, "denied the UDP destination") || event.Host != "203.0.113.9" || event.Port != 443 {
		t.Fatalf("audit event = %+v, want a proxy denial for 203.0.113.9:443", event)
	}
}

func TestInitEgressUDPUnconnectedSupervisorPath(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startRelayUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendto", "203.0.113.9:443", map[string]string{
		"INIT_EGRESS_UDP_TARGET2": "198.51.100.7:8080",
	})
	if err != nil {
		t.Fatalf("run helper via supervisor: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"one-from 203.0.113.9:443",
		"one-payload to-one",
		"two-from 198.51.100.7:8080",
		"two-payload to-two",
	)
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443", "198.51.100.7:8080")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
	waitForAllowEvent(t, events, "198.51.100.7", 8080)
}

func TestInitEgressUDPUnconnectedSupervisorDenialFailsClosed(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "403 Forbidden")
	socket, events := startRelayUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-unconnected-sendto", "203.0.113.9:443", nil)
	if err == nil || !strings.Contains(output, "send-one-error:connection refused") {
		t.Fatalf("helper error = %v, output = %q; want the datagram refused via supervisor", err, output)
	}
	expectOutputNotContains(t, output, "one-payload")
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	if datagrams := proxy.receivedDatagrams(); len(datagrams) != 0 {
		t.Fatalf("proxy received %d datagrams after supervisor refusal, want none", len(datagrams))
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "deny"
	})
	if !strings.Contains(event.Reason, "supervisor UDP tunnel failed") || event.Host != "203.0.113.9" || event.Port != 443 {
		t.Fatalf("audit event = %+v, want a supervisor UDP tunnel denial for 203.0.113.9:443", event)
	}
}

func TestInitEgressUDPConnectedSupervisorPath(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startRelayUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runEgressUDPHelper(ctx, socket, "connect-echo", "203.0.113.9:443", "")
	if err != nil {
		t.Fatalf("run helper via supervisor: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"peer 203.0.113.9:443",
		"recv from 203.0.113.9:443",
		"recv-payload send-ping",
		"msg-from 203.0.113.9:443",
	)
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	waitForAllowEvent(t, events, "203.0.113.9", 443)
}

func TestInitEgressUDPConnectedExplicitSendReusesRelay(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	output, err := runUnconnectedHelper(ctx, socket, "udp-connected-sendto-explicit", "203.0.113.9:443", nil)
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"peer 203.0.113.9:443",
		"explicit-from 203.0.113.9:443",
		"explicit-payload explicit-one",
		"explicit-two-from 203.0.113.9:443",
		"explicit-two-payload explicit-two",
	)
	// The explicit sendto/sendmsg must reuse the connected tunnel rather than
	// opening another flow; only connect opens one proxy request.
	assertProxyRequestsFor(t, proxy, "203.0.113.9:443")
	datagrams := proxy.receivedDatagrams()
	if len(datagrams) != 2 || string(datagrams[0]) != "explicit-one" || string(datagrams[1]) != "explicit-two" {
		t.Fatalf("proxy datagrams = %q, want [explicit-one explicit-two]", datagrams)
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy" && event.Host == "203.0.113.9"
	})
	_ = event
	// Explicit sends on the connected relay and their source restoration reuse
	// the audited connect decision instead of logging every datagram.
	assertNoUDPAuditEvents(t, events)
}

func TestInitEgressUDPUnconnectedConcurrentSessions(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	targets := []string{"203.0.113.9:443", "198.51.100.7:8080"}
	outputs := make([]string, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for index, target := range targets {
		wg.Add(1)
		go func(index int, target string) {
			defer wg.Done()
			outputs[index], errs[index] = runUnconnectedHelper(ctx, socket, "udp-unconnected-sendto", target, nil)
		}(index, target)
	}
	wg.Wait()
	for index, target := range targets {
		if errs[index] != nil {
			t.Fatalf("run helper %s: %v\n%s", target, errs[index], outputs[index])
		}
		expectOutputContains(t, outputs[index], "one-from "+target, "one-payload to-one", "two-from "+target, "two-payload to-two")
	}
	assertProxyRequestsFor(t, proxy, targets...)
	eventsSeen := map[string]bool{}
	for range targets {
		event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
			return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
		})
		eventsSeen[net.JoinHostPort(event.Host, portString(event.Port))] = true
	}
	for _, target := range targets {
		if !eventsSeen[target] {
			t.Fatalf("allowed events = %v, missing %s", eventsSeen, target)
		}
	}
}

func portString(port int) string {
	return strconv.Itoa(port)
}

type recvTestmmsgResult struct {
	from    unix.Sockaddr
	nameLen int
	msgLen  int
	flags   int
	payload []byte
}

func recvTestmmsg(fd, count, flags int, timeout *unix.Timespec) (int, []recvTestmmsgResult, error) {
	if count <= 0 {
		return 0, nil, nil
	}
	names := make([][]byte, count)
	payloads := make([][]byte, count)
	iovs := make([]unix.Iovec, count)
	headers := make([]rawMmsghdr, count)
	for index := 0; index < count; index++ {
		names[index] = make([]byte, 28)
		payloads[index] = make([]byte, 4096)
		iovs[index] = unix.Iovec{Base: &payloads[index][0], Len: uint64(len(payloads[index]))}
		headers[index].Msg = rawMsghdr{
			Name:    uint64(uintptr(unsafe.Pointer(&names[index][0]))),
			Namelen: uint32(len(names[index])),
			Iov:     uint64(uintptr(unsafe.Pointer(&iovs[index]))),
			Iovlen:  1,
		}
	}
	var timeoutPointer uintptr
	if timeout != nil {
		timeoutPointer = uintptr(unsafe.Pointer(timeout))
	}
	n, _, errno := unix.Syscall6(unix.SYS_RECVMMSG, uintptr(fd), uintptr(unsafe.Pointer(&headers[0])), uintptr(count), uintptr(flags), timeoutPointer, 0)
	runtime.KeepAlive(timeout)
	runtime.KeepAlive(names)
	runtime.KeepAlive(payloads)
	runtime.KeepAlive(iovs)
	runtime.KeepAlive(headers)
	if errno != 0 {
		return 0, nil, unix.Errno(errno)
	}
	results := make([]recvTestmmsgResult, int(n))
	for index := 0; index < int(n); index++ {
		nameLen := int(headers[index].Msg.Namelen)
		var from unix.Sockaddr
		if nameLen >= 2 {
			switch binary.NativeEndian.Uint16(names[index][:2]) {
			case unix.AF_INET:
				if nameLen >= 8 {
					address := &unix.SockaddrInet4{Port: int(binary.BigEndian.Uint16(names[index][2:4]))}
					copy(address.Addr[:], names[index][4:8])
					from = address
				}
			case unix.AF_INET6:
				if nameLen >= 24 {
					address := &unix.SockaddrInet6{Port: int(binary.BigEndian.Uint16(names[index][2:4]))}
					copy(address.Addr[:], names[index][8:24])
					from = address
				}
			}
		}
		msgLen := int(headers[index].Msglen)
		payloadLen := min(msgLen, len(payloads[index]))
		results[index] = recvTestmmsgResult{
			from:    from,
			nameLen: nameLen,
			msgLen:  msgLen,
			flags:   int(headers[index].Msg.Flags),
			payload: append([]byte(nil), payloads[index][:payloadLen]...),
		}
	}
	return int(n), results, nil
}

func printRecvTestmmsg(phase string, count int, results []recvTestmmsgResult) {
	fmt.Printf("recvmmsg-count-%s:%d\n", phase, count)
	for index, result := range results {
		fmt.Printf("recvmmsg-from-%s-%d %s\n", phase, index, udpHelperSockaddr(result.from))
		fmt.Printf("recvmmsg-namelen-%s-%d:%d\n", phase, index, result.nameLen)
		fmt.Printf("recvmmsg-msglen-%s-%d:%d\n", phase, index, result.msgLen)
		fmt.Printf("recvmmsg-payload-%s-%d %s\n", phase, index, result.payload)
	}
}

func TestInitEgressEnforceRejectsMSG_FASTOPEN(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeEgressProxy(t, "200 Connection Established", true)
	t.Setenv("HTTP_PROXY", proxy.url("sandbox-1", "secret"))
	events := make(chan EgressAuditEvent, 8)
	_, socket := startTestInitWithOptions(t, Options{
		SandboxID:       "sandbox-1",
		MainShell:       "sleep 120",
		EgressMode:      EgressModeEnforce,
		EgressAuditSink: func(event EgressAuditEvent) { events <- event },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runUnconnectedHelper(ctx, socket, "udp-tfo-bypass", "", nil)
	if err != nil {
		t.Fatalf("run helper: %v\n%s", err, output)
	}
	expectOutputContains(t, output,
		"tfo-sendto-error:connection refused",
		"tfo-sendmsg-error:connection refused",
	)
	expectOutputNotContains(t, output, "tfo-sendto-ok", "tfo-sendmsg-ok")
	if requests := proxy.received(); len(requests) != 0 {
		t.Fatalf("proxy received %d requests for MSG_FASTOPEN, want none:\n%s", len(requests), strings.Join(requests, "\n"))
	}
	for index := 0; index < 2; index++ {
		event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
			return event.Decision == "deny" && strings.Contains(event.Reason, "MSG_FASTOPEN")
		})
		if event.Host != "8.8.8.8" || event.Port != 53 {
			t.Fatalf("MSG_FASTOPEN audit event = %+v, want 8.8.8.8:53", event)
		}
	}
}
