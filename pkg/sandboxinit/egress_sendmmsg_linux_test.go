//go:build linux

package sandboxinit

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// testSendmmsg is one message for sendTestmmsg. name is a raw sockaddr; nil
// means the kernel uses the connected peer.
type testSendmmsg struct {
	payload []byte
	name    []byte
	control []byte
}

// sendTestmmsg issues one SYS_SENDMMSG with messages laid out as the kernel's
// 64-bit mmsghdr ABI. It lets the helper process reproduce the syscall shape
// glibc's resolver uses on a connected UDP socket.
func sendTestmmsg(fd int, messages []testSendmmsg) (int, error) {
	sent, _, err := sendTestmmsgResults(fd, messages)
	return sent, err
}

// sendTestmmsgResults also returns each mmsghdr.msg_len the kernel wrote, so
// tests can verify mediated batches fill the ABI fields exactly.
func sendTestmmsgResults(fd int, messages []testSendmmsg) (int, []uint32, error) {
	headers := make([]rawMmsghdr, len(messages))
	vectors := make([]unix.Iovec, len(messages))
	for index := range messages {
		vectors[index] = unix.Iovec{Base: &messages[index].payload[0], Len: uint64(len(messages[index].payload))}
		headers[index].Msg.Iov = uint64(uintptr(unsafe.Pointer(&vectors[index])))
		headers[index].Msg.Iovlen = 1
		if len(messages[index].name) > 0 {
			headers[index].Msg.Name = uint64(uintptr(unsafe.Pointer(&messages[index].name[0])))
			headers[index].Msg.Namelen = uint32(len(messages[index].name))
		}
		if len(messages[index].control) > 0 {
			headers[index].Msg.Control = uint64(uintptr(unsafe.Pointer(&messages[index].control[0])))
			headers[index].Msg.Controllen = uint64(len(messages[index].control))
		}
	}
	sent, _, errno := unix.Syscall6(unix.SYS_SENDMMSG, uintptr(fd), uintptr(unsafe.Pointer(&headers[0])), uintptr(len(headers)), 0, 0, 0)
	lengths := make([]uint32, len(messages))
	for index := range headers {
		lengths[index] = headers[index].Msglen
	}
	runtime.KeepAlive(messages)
	runtime.KeepAlive(vectors)
	runtime.KeepAlive(headers)
	if errno != 0 {
		return int(sent), lengths, errno
	}
	return int(sent), lengths, nil
}

// TestInitEgressEnforceMediatesUnconnectedSendmmsg pins that an unconnected
// sendmmsg naming an external destination no longer reaches the kernel directly
// and is instead mediated through a UDP L4 tunnel with explicit framing. The
// helper uses port 9999 so DNS special handling is not involved.
func TestInitEgressEnforceMediatesUnconnectedSendmmsg(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runEgressHelperUDP(ctx, socket, "udp-sendmmsg-external", "")
	if err != nil {
		t.Fatalf("run helper: %v", err)
	}
	if !strings.Contains(output, "sendmmsg-ok:1") {
		t.Fatalf("helper output = %q, want the unconnected external sendmmsg mediated", output)
	}
	requests := proxy.receivedRequests()
	if len(requests) != 1 {
		t.Fatalf("proxy requests = %d, want 1:\n%s", len(requests), strings.Join(requests, "\n"))
	}
	assertRequestHeader(t, requests[0], "CONNECT 8.8.8.8:9999 HTTP/1.1\r\n", egressTransportHeaderLine())
	if datagrams := proxy.receivedDatagrams(); len(datagrams) != 1 || string(datagrams[0]) != "probe" {
		t.Fatalf("proxy datagrams = %q, want [probe]", datagrams)
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "allow" && event.Reason == "udp-l4-proxy"
	})
	if event.Host != "8.8.8.8" || event.Port != 9999 {
		t.Fatalf("event = %+v, want an allowed 8.8.8.8:9999 sendmmsg", event)
	}
}

// TestInitEgressEnforceDeniesUnconnectedSendmmsgWhenProxyRefuses verifies the
// mediated sendmmsg path still fails closed when the daemon proxy denies the
// destination, without sending the workload payload.
func TestInitEgressEnforceDeniesUnconnectedSendmmsgWhenProxyRefuses(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeUDPTunnelProxy(t, "403 Forbidden")
	socket, events := startUDPEnforceInit(t, proxy.url("sandbox-1", "secret"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runEgressHelperUDP(ctx, socket, "udp-sendmmsg-external", "")
	if err != nil {
		t.Fatalf("run helper: %v", err)
	}
	if !strings.Contains(output, "sendmmsg-error:connection refused") || strings.Contains(output, "sendmmsg-ok") {
		t.Fatalf("helper output = %q, want the unconnected external sendmmsg refused", output)
	}
	requests := proxy.receivedRequests()
	if len(requests) != 1 || !strings.Contains(requests[0], "CONNECT 8.8.8.8:9999 HTTP/1.1\r\n") {
		t.Fatalf("proxy requests = %q, want the refused UDP CONNECT", requests)
	}
	if datagrams := proxy.receivedDatagrams(); len(datagrams) != 0 {
		t.Fatalf("proxy received %d datagrams after refusal, want none", len(datagrams))
	}
	event := waitForUDPAuditEvent(t, events, func(event EgressAuditEvent) bool {
		return event.Decision == "deny"
	})
	if event.Host != "8.8.8.8" || event.Port != 9999 || !strings.Contains(event.Reason, "denied the UDP destination") {
		t.Fatalf("event = %+v, want a denied UDP destination for 8.8.8.8:9999", event)
	}
}

// TestInitEgressEnforceAllowsConnectedSendmmsgDNS pins the syscall shape
// glibc 2.39 uses for getaddrinfo: connect the UDP socket to the configured
// nameserver (redirected to the policy stub) and call sendmmsg with msg_name
// NULL. The test sends two DNS queries in one sendmmsg call, as glibc does.
func TestInitEgressEnforceAllowsConnectedSendmmsgDNS(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeEgressProxy(t, "200 Connection Established", true)
	t.Setenv("HTTP_PROXY", proxy.url("sandbox-1", "secret"))
	_, socket := startTestInitWithOptions(t, Options{
		SandboxID:  "sandbox-1",
		MainShell:  "sleep 120",
		EgressMode: EgressModeEnforce,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	waitForDNSPort(t)
	output, err := runEgressHelperUDP(ctx, socket, "udp-sendmmsg-connected-dns", "allowed.example")
	if err != nil {
		t.Fatalf("run helper: %v", err)
	}
	for _, want := range []string{"sendmmsg-sent:2", "synthetic 198.1"} {
		if !strings.Contains(output, want) {
			t.Fatalf("helper output = %q, want %q", output, want)
		}
	}
	if requests := proxy.received(); len(requests) != 0 {
		t.Fatalf("proxy received %d requests for DNS datagrams", len(requests))
	}
}

// TestInitEgressEnforceAllowsLocalSendmmsg keeps named sendmmsg to a
// sandbox-local destination working, matching the existing local sendto and
// sendmsg bypass rules.
func TestInitEgressEnforceAllowsLocalSendmmsg(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeEgressProxy(t, "200 Connection Established", true)
	t.Setenv("HTTP_PROXY", proxy.url("sandbox-1", "secret"))
	_, socket := startTestInitWithOptions(t, Options{
		SandboxID:  "sandbox-1",
		MainShell:  "sleep 120",
		EgressMode: EgressModeEnforce,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runEgressHelperUDP(ctx, socket, "udp-sendmmsg-local", "")
	if err != nil {
		t.Fatalf("run helper: %v", err)
	}
	if !strings.Contains(output, "sendmmsg-local:1/5") {
		t.Fatalf("helper output = %q, want the local sendmmsg delivered", output)
	}
	if requests := proxy.received(); len(requests) != 0 {
		t.Fatalf("proxy received %d requests for a local datagram", len(requests))
	}
}

// TestInitEgressEnforceDeniesMixedSendmmsg sends one safe local message and one
// external message in the same call. The supervisor must inspect every message
// the kernel would act on, not only the first one.
func TestInitEgressEnforceDeniesMixedSendmmsg(t *testing.T) {
	requireEnforceSupport(t)
	proxy := startFakeEgressProxy(t, "200 Connection Established", true)
	t.Setenv("HTTP_PROXY", proxy.url("sandbox-1", "secret"))
	events := make(chan EgressAuditEvent, 4)
	_, socket := startTestInitWithOptions(t, Options{
		SandboxID:       "sandbox-1",
		MainShell:       "sleep 120",
		EgressMode:      EgressModeEnforce,
		EgressAuditSink: func(event EgressAuditEvent) { events <- event },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := runEgressHelperUDP(ctx, socket, "udp-sendmmsg-mixed", "")
	if err != nil {
		t.Fatalf("run helper: %v", err)
	}
	if !strings.Contains(output, "sendmmsg-error:connection refused") || strings.Contains(output, "sendmmsg-ok") {
		t.Fatalf("helper output = %q, want the mixed sendmmsg refused", output)
	}
	select {
	case event := <-events:
		if event.Decision != "deny" || event.Host != "8.8.8.8" || event.Port != 9999 {
			t.Fatalf("event = %+v, want the second message's 8.8.8.8:9999 destination denied", event)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no enforce event was reported for the mixed sendmmsg")
	}
	if requests := proxy.received(); len(requests) != 0 {
		t.Fatalf("proxy received %d requests for a datagram", len(requests))
	}
}

// TestSendmmsgBatchRollsBackFlowsWhenLaterDestinationIsRefused pins the
// all-or-nothing acquisition contract: a batch that cannot open a flow for a
// later destination must stop and remove the flows already opened for earlier
// destinations, release their admission quota, and record no allow audit for
// a batch that sent nothing.
func TestSendmmsgBatchRollsBackFlowsWhenLaterDestinationIsRefused(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	s.udpFlowSocketLimit = 1
	events := make(chan EgressAuditEvent, 4)
	s.sink = func(event EgressAuditEvent) { events <- event }
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	makeMessage := func(host string, port int) *sendmmsgExternal {
		t.Helper()
		raw := rawUDPDestination(t, host, port)
		destination, err := decodeConnectAddress(raw)
		if err != nil {
			t.Fatal(err)
		}
		destination.SandboxID = "sandbox-1"
		key, ok := udpFlowDestinationKey(unix.AF_INET, destination)
		if !ok {
			t.Fatalf("udpFlowDestinationKey(%s:%d) failed", host, port)
		}
		return &sendmmsgExternal{rawDestination: raw, destination: destination, addressKey: key}
	}
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	first := makeMessage("203.0.113.9", 443)
	second := makeMessage("198.51.100.7", 8080)
	flows, created, failed, reason := s.acquireSendmmsgFlows(fd, unix.AF_INET, []*sendmmsgExternal{first, second}, inode, cookie)
	if failed != second {
		t.Fatalf("failed message = %+v, want the second destination", failed)
	}
	if !strings.Contains(reason, "flow limit for this socket") {
		t.Fatalf("failure reason = %q, want the per-socket flow limit refusal", reason)
	}
	if flows != nil || len(created) != 0 {
		t.Fatalf("flows = %v created = %d, want the partial batch rolled back", flows, len(created))
	}
	if got := testUDPFlowCount(s); got != 0 {
		t.Fatalf("flow count after failed batch = %d, want 0", got)
	}
	select {
	case event := <-events:
		t.Fatalf("failed batch recorded an audit event: %+v", event)
	default:
	}
	// The flow opened for the first destination was stopped, so its tunnel
	// closes and the quota is free for a later send.
	waitForProxyActive(t, proxy, 0)
	next := makeMessage("203.0.113.9", 443)
	flows, created, failed, reason = s.acquireSendmmsgFlows(fd, unix.AF_INET, []*sendmmsgExternal{next}, inode, cookie)
	if failed != nil || flows == nil || len(created) != 1 {
		t.Fatalf("batch after rollback = flows=%v created=%d failed=%+v reason=%q, want one new flow", flows, len(created), failed, reason)
	}
	if got := testUDPFlowCount(s); got != 1 {
		t.Fatalf("flow count after retry = %d, want 1", got)
	}
}
