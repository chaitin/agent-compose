//go:build linux

package sandboxinit

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
	"golang.org/x/sys/unix"
)

func testUDPFlowCount(s *egressSupervisor) int {
	s.udpMu.Lock()
	defer s.udpMu.Unlock()
	return len(s.udpFlows)
}

func acquireTestUDPFlow(t *testing.T, s *egressSupervisor, fd, domain int, host string, port int, payload string) *udpFlow {
	t.Helper()
	rawDestination := rawUDPDestination(t, host, port)
	destination, err := decodeConnectAddress(rawDestination)
	if err != nil {
		t.Fatal(err)
	}
	destination.SandboxID = "sandbox-1"
	keyDestination, ok := udpFlowDestinationKey(domain, destination)
	if !ok {
		t.Fatalf("udpFlowDestinationKey(%s:%d) failed", host, port)
	}
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	flow, created, reason, err := s.acquireUDPFlow(fd, domain, rawDestination, destination,
		udpFlowKey{inode: inode, destination: keyDestination}, inode, cookie)
	if flow == nil {
		t.Fatalf("acquireUDPFlow(%s:%d) reason = %q, err = %v", host, port, reason, err)
	}
	if !created {
		t.Fatalf("acquireUDPFlow(%s:%d) created = false, want true", host, port)
	}
	if err := flow.stream.send([]byte(payload), 2*time.Second); err != nil {
		t.Fatalf("flow send(%s:%d): %v", host, port, err)
	}
	return flow
}

func replySourceOf(t *testing.T, from unix.Sockaddr) string {
	t.Helper()
	raw := rawDNSReplySource(from)
	key, ok := replySourceAddrPort(raw)
	if !ok {
		t.Fatalf("reply source %v has no address key", from)
	}
	return key.String()
}

func TestUDPUnconnectedFlowRestoresPerDestinationSource(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()

	first := acquireTestUDPFlow(t, s, fd, unix.AF_INET, "203.0.113.9", 443, "first-flow")
	if flow, created, _, err := acquireReusedTestUDPFlow(t, s, fd, unix.AF_INET, "203.0.113.9", 443); err != nil || created || flow != first {
		t.Fatalf("reuse flow = %v created=%t err=%v, want the existing flow", flow, created, err)
	}
	second := acquireTestUDPFlow(t, s, fd, unix.AF_INET, "198.51.100.7", 8080, "second-flow")
	if first.source == second.source {
		t.Fatalf("two flows share reply source %s", first.source)
	}
	buffer := make([]byte, 128)
	flowsByPayload := map[string]*udpFlow{
		"first-flow":  first,
		"second-flow": second,
	}
	fromByPayload := make(map[string]unix.Sockaddr, len(flowsByPayload))
	for range flowsByPayload {
		read, from, err := recvUDPDeadline(fd, buffer, 5*time.Second)
		if err != nil {
			t.Fatalf("receive flow reply: %v", err)
		}
		payload := string(buffer[:read])
		if _, ok := flowsByPayload[payload]; !ok {
			t.Fatalf("reply payload = %q, want one of the two flows", payload)
		}
		fromByPayload[payload] = from
	}
	for payload, flow := range flowsByPayload {
		from := fromByPayload[payload]
		if got := replySourceOf(t, from); got != flow.source.String() {
			t.Fatalf("reply %s source = %s, want the flow's relay source %s", payload, got, flow.source)
		}
		mapping, ok, err := s.socketReplyMapping(fd)
		if err != nil || !ok || mapping.empty() {
			t.Fatalf("socketReplyMapping() = %+v, %t, %v; want flow mappings", mapping, ok, err)
		}
		rawDestinations := map[string]string{
			first.source.String():  "203.0.113.9:443",
			second.source.String(): "198.51.100.7:8080",
		}
		actual := rawDNSReplySource(from)
		restored := restoreReplySource(mapping.raw, mapping.peer, mapping.flows, actual)
		restoredAddr, err := decodeConnectAddress(restored)
		if err != nil || net.JoinHostPort(restoredAddr.Host, strconv.Itoa(restoredAddr.Port)) != rawDestinations[flow.source.String()] {
			t.Fatalf("restored source = %x (%+v, %v), want %s", restored, restoredAddr, err, rawDestinations[flow.source.String()])
		}
	}
	if got := testUDPFlowCount(s); got != 2 {
		t.Fatalf("flow count = %d, want 2", got)
	}
	requests := proxy.receivedRequests()
	if len(requests) != 2 {
		t.Fatalf("proxy requests = %d, want 2:\n%s", len(requests), strings.Join(requests, "\n"))
	}
	for _, want := range []string{"CONNECT 203.0.113.9:443 HTTP/1.1\r\n", "CONNECT 198.51.100.7:8080 HTTP/1.1\r\n"} {
		found := false
		for _, request := range requests {
			if strings.Contains(request, want) && strings.Contains(request, egressTransportHeaderLine()) {
				found = true
			}
		}
		if !found {
			t.Fatalf("proxy requests do not contain %q with transport header:\n%s", want, strings.Join(requests, "\n"))
		}
	}
}

// acquireReusedTestUDPFlow exercises the reuse path without sending another
// frame, so a second caller observes the slot without creating a duplicate.
func acquireReusedTestUDPFlow(t *testing.T, s *egressSupervisor, fd, domain int, host string, port int) (*udpFlow, bool, string, error) {
	t.Helper()
	rawDestination := rawUDPDestination(t, host, port)
	destination, _ := decodeConnectAddress(rawDestination)
	destination.SandboxID = "sandbox-1"
	keyDestination, _ := udpFlowDestinationKey(domain, destination)
	inode, cookie, _ := dnsSocketIdentity(fd)
	return s.acquireUDPFlow(fd, domain, rawDestination, destination,
		udpFlowKey{inode: inode, destination: keyDestination}, inode, cookie)
}

func TestUDPUnconnectedFlowIdleTimeoutAndCloseCleanup(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, 150*time.Millisecond, 4)
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	flow := acquireTestUDPFlow(t, s, fd, unix.AF_INET, "203.0.113.9", 443, "idle-flow")
	waitForProxyActive(t, proxy, 1)
	buffer := make([]byte, 64)
	read, _, err := recvUDPDeadline(fd, buffer, 5*time.Second)
	if err != nil || string(buffer[:read]) != "idle-flow" {
		t.Fatalf("idle flow reply = %q, %v; want idle-flow", buffer[:read], err)
	}
	if got := testUDPFlowCount(s); got != 1 {
		t.Fatalf("flow count = %d, want 1", got)
	}
	select {
	case <-flow.stream.done:
	case <-time.After(5 * time.Second):
		t.Fatal("idle unconnected flow did not stop")
	}
	// Removing the slot/mapping happens in the stream's onClose callback after
	// done closes; poll briefly for the callback to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if testUDPFlowCount(s) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := testUDPFlowCount(s); got != 0 {
		t.Fatalf("flow count after idle timeout = %d, want 0", got)
	}
	waitForProxyActive(t, proxy, 0)
	dnsMu := &s.dnsMu
	dnsMu.Lock()
	_, mapped := s.dnsSockets[flow.inode]
	dnsMu.Unlock()
	if mapped {
		t.Fatal("idle flow kept its reply-source mapping")
	}

	// A second flow proves cleanup leaves the supervisor usable and close()
	// promptly stops it.
	second := acquireTestUDPFlow(t, s, fd, unix.AF_INET, "198.51.100.7", 8080, "close-flow")
	waitForProxyActive(t, proxy, 1)
	s.close()
	select {
	case <-second.stream.done:
	default:
		t.Fatal("close() returned before the unconnected flow stopped")
	}
	if got := testUDPFlowCount(s); got != 0 {
		t.Fatalf("flow count after close = %d, want 0", got)
	}
	waitForProxyActive(t, proxy, 0)
}

func TestUDPUnconnectedFlowAndStreamLimits(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 1)
	s.udpFlowSocketLimit = 2
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	rawFirst := rawUDPDestination(t, "203.0.113.9", 443)
	firstEvent, _ := decodeConnectAddress(rawFirst)
	firstEvent.SandboxID = "sandbox-1"
	keyFirst, _ := udpFlowDestinationKey(unix.AF_INET, firstEvent)
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	first, created, reason, err := s.acquireUDPFlow(fd, unix.AF_INET, rawFirst, firstEvent,
		udpFlowKey{inode: inode, destination: keyFirst}, inode, cookie)
	if first == nil || !created {
		t.Fatalf("first acquire = %v created=%t reason=%q err=%v", first, created, reason, err)
	}
	rawSecond := rawUDPDestination(t, "198.51.100.7", 8080)
	secondEvent, _ := decodeConnectAddress(rawSecond)
	secondEvent.SandboxID = "sandbox-1"
	keySecond, _ := udpFlowDestinationKey(unix.AF_INET, secondEvent)
	if flow, _, reason, _ := s.acquireUDPFlow(fd, unix.AF_INET, rawSecond, secondEvent,
		udpFlowKey{inode: inode, destination: keySecond}, inode, cookie); flow != nil || !strings.Contains(reason, "stream limit") {
		t.Fatalf("second flow = %v, reason %q; want the shared stream limit refusal", flow, reason)
	}
	// Closing the workload socket lets the next attempt prune the dead flow.
	_ = unix.Close(fd)
	replacement, reason, err := s.establishUDPRelayForTest(t, unix.AF_INET, rawSecond, secondEvent)
	if replacement == nil {
		t.Fatalf("replacement flow reason = %q, err = %v", reason, err)
	}
	select {
	case <-first.stream.done:
	case <-time.After(5 * time.Second):
		t.Fatal("pruned flow did not stop")
	}
}

func TestReserveUDPStreamPrunesClosedUDPFlows(t *testing.T) {
	s := &egressSupervisor{udpStreamLimit: 1}
	dead, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	live, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(dead)
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(live) }()
	deadInode, _, err := dnsSocketIdentity(dead)
	if err != nil {
		t.Fatal(err)
	}
	liveInode, _, err := dnsSocketIdentity(live)
	if err != nil {
		t.Fatal(err)
	}
	if deadInode == liveInode {
		t.Fatal("closed and live test sockets shared an inode")
	}
	if err := unix.Close(dead); err != nil {
		t.Fatal(err)
	}
	key := udpFlowKey{inode: deadInode}
	s.udpMu.Lock()
	s.ensureUDPStateLocked()
	s.udpFlows[key] = &udpFlowSlot{key: key, flow: &udpFlow{inode: deadInode}}
	s.udpMu.Unlock()

	release, err := s.reserveUDPStream(liveInode)
	if err != nil {
		t.Fatalf("reserveUDPStream() error = %v; a closed unconnected UDP flow should be pruned at the shared limit", err)
	}
	release()
	if got := testUDPFlowCount(s); got != 0 {
		t.Fatalf("udp flows after reserve = %d, want 0", got)
	}
}

func (s *egressSupervisor) establishUDPRelayForTest(t *testing.T, domain int, rawDestination []byte, destination EgressAuditEvent) (*udpRelayStream, string, error) {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	keyDestination, ok := udpFlowDestinationKey(domain, destination)
	if !ok {
		t.Fatal("destination key failed")
	}
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	flow, created, reason, err := s.acquireUDPFlow(fd, domain, rawDestination, destination,
		udpFlowKey{inode: inode, destination: keyDestination}, inode, cookie)
	if flow == nil || !created {
		return nil, reason, err
	}
	// The caller closes fd through defer, so detach the cleanup path from the
	// temporary socket by returning the flow's stream and letting the idle/close
	// path reclaim it.
	return flow.stream, "", nil
}

func TestUDPUnconnectedFlowPerSocketLimitAndConcurrentAcquire(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	s.udpFlowSocketLimit = 1
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	acquireTestUDPFlow(t, s, fd, unix.AF_INET, "203.0.113.9", 443, "per-socket-one")
	rawSecond := rawUDPDestination(t, "198.51.100.7", 8080)
	secondEvent, _ := decodeConnectAddress(rawSecond)
	secondEvent.SandboxID = "sandbox-1"
	keySecond, _ := udpFlowDestinationKey(unix.AF_INET, secondEvent)
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	if flow, _, reason, _ := s.acquireUDPFlow(fd, unix.AF_INET, rawSecond, secondEvent,
		udpFlowKey{inode: inode, destination: keySecond}, inode, cookie); flow != nil || !strings.Contains(reason, "flow limit for this socket") {
		t.Fatalf("second destination = %v, reason %q; want per-socket flow limit", flow, reason)
	}
}

func TestUDPUnconnectedFlowRestoreKeepsFlowsSeparate(t *testing.T) {
	// Pure mapping check: a reply from flow A's source must never restore flow
	// B's destination even when both are recorded on the same socket.
	s := newUDPTestSupervisor(startFakeUDPTunnelProxy(t, "200 Connection Established"), time.Hour, 4)
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	first := acquireTestUDPFlow(t, s, fd, unix.AF_INET, "203.0.113.9", 443, "a")
	second := acquireTestUDPFlow(t, s, fd, unix.AF_INET, "198.51.100.7", 8080, "b")
	mapping, ok, err := s.socketReplyMapping(fd)
	if err != nil || !ok {
		t.Fatalf("socketReplyMapping() = %v, %t, %v", mapping, ok, err)
	}
	firstSource := mustSourceSockaddr(t, first.source)
	secondSource := mustSourceSockaddr(t, second.source)
	if got := restoreReplySource(mapping.raw, mapping.peer, mapping.flows, firstSource); !bytes.Equal(got, first.rawDestination) {
		t.Fatalf("flow A source restored to %x, want flow A destination", got)
	}
	if got := restoreReplySource(mapping.raw, mapping.peer, mapping.flows, secondSource); !bytes.Equal(got, second.rawDestination) {
		t.Fatalf("flow B source restored to %x, want flow B destination", got)
	}
	other, _ := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1})
	if got := restoreReplySource(mapping.raw, mapping.peer, mapping.flows, other); !bytes.Equal(got, other) {
		t.Fatalf("unrelated source restored to %x, want the actual source", got)
	}
}

func TestUDPUnconnectedFlowBoundAddresses(t *testing.T) {
	for _, tc := range []struct {
		name string
		bind func(t *testing.T, fd int) bool
	}{
		{name: "wildcard", bind: func(t *testing.T, fd int) bool {
			if err := unix.Bind(fd, &unix.SockaddrInet4{}); err != nil {
				t.Fatalf("bind wildcard: %v", err)
			}
			return true
		}},
		{name: "concrete-local", bind: func(t *testing.T, fd int) bool {
			ip := firstNonLoopbackIPv4(t)
			if ip == nil {
				return false
			}
			var address [4]byte
			copy(address[:], ip.To4())
			if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: address}); err != nil {
				t.Skipf("bind to concrete local address %s: %v", ip, err)
			}
			return true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
			s := newUDPTestSupervisor(proxy, time.Hour, 4)
			defer s.close()
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(fd) }()
			if !tc.bind(t, fd) {
				t.Skip("no non-loopback local address is available")
			}
			local, _, err := localUDPAddress(fd)
			if err != nil || local == nil || local.Port == 0 {
				t.Fatalf("localUDPAddress() = %v, %v", local, err)
			}
			if !local.IP.IsUnspecified() {
				s.localIPs = map[string]struct{}{local.IP.String(): {}}
			}
			flow := acquireTestUDPFlow(t, s, fd, unix.AF_INET, "203.0.113.9", 443, "bound-"+tc.name)
			if flow.source.Port() == 0 {
				t.Fatal("flow has no reply source port")
			}
			buffer := make([]byte, 64)
			read, _, err := recvUDPDeadline(fd, buffer, 5*time.Second)
			if err != nil {
				t.Fatalf("receive: %v", err)
			}
			if string(buffer[:read]) != "bound-"+tc.name {
				t.Fatalf("payload = %q, want bound-%s", buffer[:read], tc.name)
			}
		})
	}
}

func TestUDPUnconnectedFlowConcurrentAcquireSameDestination(t *testing.T) {
	proxy := startFakeUDPTunnelProxy(t, "200 Connection Established")
	s := newUDPTestSupervisor(proxy, time.Hour, 4)
	defer s.close()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	rawDestination := rawUDPDestination(t, "203.0.113.9", 443)
	destination, _ := decodeConnectAddress(rawDestination)
	destination.SandboxID = "sandbox-1"
	keyDestination, _ := udpFlowDestinationKey(unix.AF_INET, destination)
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	const callers = 8
	flows := make([]*udpFlow, callers)
	created := make([]bool, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for index := 0; index < callers; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			flows[index], created[index], _, errs[index] = s.acquireUDPFlow(fd, unix.AF_INET, rawDestination, destination,
				udpFlowKey{inode: inode, destination: keyDestination}, inode, cookie)
		}(index)
	}
	wg.Wait()
	createdCount := 0
	for index := 0; index < callers; index++ {
		if errs[index] != nil {
			t.Fatalf("caller %d error = %v", index, errs[index])
		}
		if flows[index] != flows[0] {
			t.Fatalf("caller %d flow = %p, want shared %p", index, flows[index], flows[0])
		}
		if created[index] {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("created count = %d, want exactly 1 tunnel", createdCount)
	}
	if requests := proxy.receivedRequests(); len(requests) != 1 {
		t.Fatalf("proxy requests = %d, want 1:\n%s", len(requests), strings.Join(requests, "\n"))
	}
	if got := testUDPFlowCount(s); got != 1 {
		t.Fatalf("flow count = %d, want 1", got)
	}
}

func TestUDPControlParsing(t *testing.T) {
	validCases := []struct {
		name        string
		control     []byte
		ecnIPv4     bool
		ecnIPv6     bool
		gsoSize     uint16
		violateFunc bool
	}{
		{name: "empty", control: nil},
		{name: "ecn-ipv4-byte", control: testECNControl(unix.AF_INET, ""), ecnIPv4: true},
		{name: "ecn-ipv4-int", control: testECNControl(unix.AF_INET, "int"), ecnIPv4: true},
		{name: "ecn-ipv6-tclass", control: testECNControl(unix.AF_INET6, ""), ecnIPv6: true},
		{name: "gso-padded", control: testGSOCmsg(1200), gsoSize: 1200},
		{name: "gso-unpadded", control: testGSOCmsg(1200)[:unix.CmsgLen(2)], gsoSize: 1200},
		{name: "gso-and-ecn", control: append(testGSOCmsg(1400), testECNControl(unix.AF_INET, "")...), ecnIPv4: true, gsoSize: 1400},
		{name: "ecn-and-gso", control: append(testECNControl(unix.AF_INET6, ""), testGSOCmsg(1400)...), ecnIPv6: true, gsoSize: 1400},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			control, err := parseUDPControl(tc.control)
			if err != nil {
				t.Fatalf("parseUDPControl() error = %v", err)
			}
			if control.ecnIPv4 != tc.ecnIPv4 || control.ecnIPv6 != tc.ecnIPv6 || control.gsoSize != tc.gsoSize {
				t.Fatalf("parseUDPControl() = %+v, want ecn4=%t ecn6=%t gso=%d", control, tc.ecnIPv4, tc.ecnIPv6, tc.gsoSize)
			}
		})
	}
	invalidCases := []struct {
		name    string
		control []byte
		want    error
	}{
		{name: "pktinfo", control: badMustControl(t, "pktinfo"), want: errUDPControlUnknown},
		{name: "rights", control: badMustControl(t, "rights"), want: errUDPControlUnknown},
		{name: "ip-options", control: badMustControl(t, "ip-options"), want: errUDPControlUnknown},
		{name: "gso-zero", control: badMustControl(t, "gso-zero"), want: errUDPControlInvalidGSO},
		{name: "gso-bad-len", control: badMustControl(t, "gso-bad-len"), want: errUDPControlMalformed},
		{name: "gso-too-large", control: badMustControl(t, "gso-too-large"), want: errUDPControlInvalidGSO},
		{name: "short", control: badMustControl(t, "garbage-short"), want: errUDPControlMalformed},
		{name: "length-overflow", control: badMustControl(t, "garbage-len"), want: errUDPControlMalformed},
		{name: "trailing-short", control: append(testGSOCmsg(5), 1, 2, 3), want: errUDPControlMalformed},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if _, err := parseUDPControl(tc.control); !errors.Is(err, tc.want) {
				t.Fatalf("parseUDPControl() error = %v, want %v", err, tc.want)
			}
		})
	}

	ipv4Destination := EgressAuditEvent{Family: "inet", Host: "203.0.113.9"}
	v4MappedDestination := EgressAuditEvent{Family: "inet6", Host: "203.0.113.9"}
	ipv6Destination := EgressAuditEvent{Family: "inet6", Host: "2001:db8::1"}
	if err := validateUDPControlForDestination(udpControl{ecnIPv4: true}, unix.AF_INET, ipv4Destination); err != nil {
		t.Fatalf("IPv4 ECN on IPv4 socket error = %v", err)
	}
	if err := validateUDPControlForDestination(udpControl{ecnIPv4: true}, unix.AF_INET6, v4MappedDestination); err != nil {
		t.Fatalf("IPv4 ECN on dual-stack socket to v4-mapped destination error = %v", err)
	}
	if err := validateUDPControlForDestination(udpControl{ecnIPv4: true}, unix.AF_INET6, ipv6Destination); !errors.Is(err, errUDPControlECNFamily) {
		t.Fatalf("IPv4 ECN on IPv6 destination error = %v, want errUDPControlECNFamily", err)
	}
	if err := validateUDPControlForDestination(udpControl{ecnIPv6: true}, unix.AF_INET, ipv4Destination); !errors.Is(err, errUDPControlECNFamily) {
		t.Fatalf("IPv6 ECN on IPv4 socket error = %v, want errUDPControlECNFamily", err)
	}
	if err := validateUDPControlForDestination(udpControl{ecnIPv6: true}, unix.AF_INET6, ipv6Destination); err != nil {
		t.Fatalf("IPv6 ECN on IPv6 destination error = %v", err)
	}
	if err := validateUDPControlForDestination(udpControl{gsoSize: 10}, unix.AF_INET6, ipv6Destination); err != nil {
		t.Fatalf("GSO on IPv6 socket error = %v", err)
	}
}

func badMustControl(t *testing.T, variant string) []byte {
	t.Helper()
	control, err := badTestControl(variant)
	if err != nil {
		t.Fatal(err)
	}
	return control
}

func TestUDPGSOSegments(t *testing.T) {
	segments, err := udpGSOSegments([]byte("abcdefghijklm"), 5)
	if err != nil {
		t.Fatalf("udpGSOSegments() error = %v", err)
	}
	if len(segments) != 3 || string(segments[0]) != "abcde" || string(segments[1]) != "fghij" || string(segments[2]) != "klm" {
		t.Fatalf("segments = %q", segments)
	}
	segments, err = udpGSOSegments([]byte("abcd"), 5)
	if err != nil || len(segments) != 1 || string(segments[0]) != "abcd" {
		t.Fatalf("short payload segments = %q, err = %v", segments, err)
	}
	segments, err = udpGSOSegments(nil, 5)
	if err != nil || len(segments) != 1 || len(segments[0]) != 0 {
		t.Fatalf("empty payload segments = %q, err = %v", segments, err)
	}
	for _, tc := range []struct {
		name    string
		payload []byte
		size    uint16
	}{
		{name: "zero-size", payload: []byte("data"), size: 0},
		{name: "oversized-segment", payload: []byte("data"), size: 65535},
		{name: "too-many-segments", payload: make([]byte, 65), size: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := udpGSOSegments(tc.payload, tc.size); !errors.Is(err, errUDPControlInvalidGSO) {
				t.Fatalf("udpGSOSegments() error = %v, want errUDPControlInvalidGSO", err)
			}
		})
	}
	if segments, err := udpGSOSegments(make([]byte, 64), 1); err != nil || len(segments) != 64 {
		t.Fatalf("64 one-byte segments = %d, err = %v; want 64", len(segments), err)
	}
	if _, err := sendUDPControlPayload(nil, make([]byte, 100), udpControl{gsoSize: 1}, time.Second); !errors.Is(err, errUDPControlInvalidGSO) {
		t.Fatalf("oversized segment count error = %v, want errUDPControlInvalidGSO", err)
	}
}

func TestUDPControlGSOPartialSend(t *testing.T) {
	relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()
	server, client := net.Pipe()
	defer func() { _ = server.Close() }()
	stream := &udpRelayStream{
		tunnel:  &udpTunnel{conn: client, reader: client},
		relay:   relay,
		stopped: make(chan struct{}),
	}
	flow := &udpFlow{stream: stream}
	firstFrame := make(chan []byte, 1)
	go func() {
		frame, err := egress.ReadUDPFrame(server, make([]byte, 64))
		if err == nil {
			firstFrame <- append([]byte(nil), frame...)
		}
		_ = server.Close()
	}()
	sent, err := sendUDPControlPayload(flow, []byte("abcdefghijkl"), udpControl{gsoSize: 4}, 2*time.Second)
	if err == nil {
		t.Fatal("sendUDPControlPayload() error = nil, want a partial failure after the first segment")
	}
	if sent != 4 {
		t.Fatalf("sent bytes = %d, want 4", sent)
	}
	if got := <-firstFrame; string(got) != "abcd" {
		t.Fatalf("first relayed frame = %q, want abcd", got)
	}
}

func mustSourceSockaddr(t *testing.T, source netip.AddrPort) []byte {
	t.Helper()
	raw, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IP(source.Addr().AsSlice()), Port: int(source.Port())})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
