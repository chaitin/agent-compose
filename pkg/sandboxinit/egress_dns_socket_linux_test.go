//go:build linux

package sandboxinit

import (
	"bytes"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

// Advance the clock without reconnecting or sending a destination-bearing
// syscall: connected UDP resolvers can keep the same socket across idle time.
func TestDNSSocketLifetimeIntegration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &egressSupervisor{dnsSockets: make(map[uint64]dnsSocketDestination)}
		server := boundDNSReviewSocket(t)
		peer, err := unix.Getsockname(server)
		if err != nil {
			t.Fatal(err)
		}
		fd := boundDNSReviewSocket(t)
		if err := unix.Connect(fd, peer); err != nil {
			t.Fatal(err)
		}
		original := (&egressDNS{}).rawAddrForDomain(unix.AF_INET)
		original[4] = 8
		if err := s.rememberDNSSocket(fd, original); err != nil {
			t.Fatal(err)
		}
		for round := 0; round < 3; round++ {
			if round > 0 {
				time.Sleep(6 * time.Minute)
			}
			if err := unix.Sendto(fd, []byte("query"), 0, nil); err != nil {
				t.Fatal(err)
			}
			buffer := make([]byte, 16)
			_, from, err := unix.Recvfrom(server, buffer, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := unix.Sendto(server, []byte("answer"), 0, from); err != nil {
				t.Fatal(err)
			}
			if _, _, err := unix.Recvfrom(fd, buffer, 0); err != nil {
				t.Fatal(err)
			}
			source, _ := s.dnsSocketSource(fd)
			if !bytes.Equal(source, original) {
				t.Fatalf("round %d lost the configured source after idle time", round)
			}
		}
	})
}

func TestDNSSocketIdentityIntegration(t *testing.T) {
	s := &egressSupervisor{dnsSockets: make(map[uint64]dnsSocketDestination)}
	fd := boundDNSReviewSocket(t)
	original := []byte("configured-nameserver")
	if err := s.rememberDNSSocket(fd, original); err != nil {
		t.Fatal(err)
	}
	alias, err := unix.Dup(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(alias) }()
	if raw, err := s.dnsSocketSource(alias); err != nil || !bytes.Equal(raw, original) {
		t.Fatalf("dup lost socket identity: %x %v", raw, err)
	}
	inode, _, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	entry := s.dnsSockets[inode]
	entry.cookie++ // Deterministically simulate inode reuse by a new socket.
	s.dnsSockets[inode] = entry
	if raw, err := s.dnsSocketSource(fd); err != nil || raw != nil {
		t.Fatalf("stale cookie accepted: %x %v", raw, err)
	}
	other, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(other) }()
	var stat unix.Stat_t
	if err := unix.Fstat(other, &stat); err != nil {
		t.Fatal(err)
	}
	s.dnsSockets[stat.Ino] = entry
	if raw, err := s.dnsSocketSource(other); err != nil || raw != nil {
		t.Fatalf("Unix datagram accepted as DNS: %x %v", raw, err)
	}
}

func TestDNSSocketCapacityIntegration(t *testing.T) {
	var original unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &original); err != nil {
		t.Fatal(err)
	}
	want := uint64(dnsSocketCacheLimit + 128)
	if original.Cur < want {
		if original.Max < want {
			t.Skip("socket capacity regression requires enough file descriptors")
		}
		raised := original
		raised.Cur = want
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &raised); err != nil {
			t.Skipf("raise file descriptor limit: %v", err)
		}
		t.Cleanup(func() { _ = unix.Setrlimit(unix.RLIMIT_NOFILE, &original) })
	}
	s := &egressSupervisor{dnsSockets: make(map[uint64]dnsSocketDestination)}
	fds := make([]int, 0, dnsSocketCacheLimit)
	t.Cleanup(func() {
		for _, fd := range fds {
			if fd >= 0 {
				_ = unix.Close(fd)
			}
		}
	})
	for len(fds) < dnsSocketCacheLimit {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		fds = append(fds, fd)
		if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			t.Fatal(err)
		}
		if err := s.rememberDNSSocket(fd, []byte("nameserver")); err != nil {
			t.Fatal(err)
		}
	}
	// Give every mapping a distinct age, then refresh one of them. The fresh
	// mapping must survive an eviction while the oldest live mapping is removed.
	for index, fd := range fds {
		inode, _, err := dnsSocketIdentity(fd)
		if err != nil {
			t.Fatal(err)
		}
		entry := s.dnsSockets[inode]
		entry.lastUsed = uint64(index + 1)
		s.dnsSockets[inode] = entry
	}
	if raw, err := s.dnsSocketSource(fds[0]); err != nil || string(raw) != "nameserver" {
		t.Fatalf("refreshed mapping: %x %v", raw, err)
	}
	extra := boundDNSReviewSocket(t)
	if err := s.rememberDNSSocket(extra, []byte("extra")); err != nil {
		t.Fatalf("full live cache refused a new DNS redirect: %v", err)
	}
	if len(s.dnsSockets) != dnsSocketCacheLimit {
		t.Fatalf("cache size %d, want %d", len(s.dnsSockets), dnsSocketCacheLimit)
	}
	if raw, err := s.dnsSocketSource(extra); err != nil || string(raw) != "extra" {
		t.Fatalf("new redirect was not recorded: %x %v", raw, err)
	}
	if raw, err := s.dnsSocketSource(fds[0]); err != nil || string(raw) != "nameserver" {
		t.Fatalf("recently used mapping was evicted: %x %v", raw, err)
	}
	evicted, _, err := dnsSocketIdentity(fds[1])
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := s.dnsSockets[evicted]; exists {
		t.Fatal("least recently used mapping was not evicted first")
	}

	// A closed socket must be reclaimed before another live mapping is evicted.
	closed, _, err := dnsSocketIdentity(fds[2])
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Close(fds[2]); err != nil {
		t.Fatal(err)
	}
	fds[2] = -1
	s.dnsMu.Lock()
	s.dnsLastPrune = time.Time{}
	s.dnsMu.Unlock()
	second := boundDNSReviewSocket(t)
	if err := s.rememberDNSSocket(second, []byte("second")); err != nil {
		t.Fatalf("closed socket slot was not reclaimed: %v", err)
	}
	if _, exists := s.dnsSockets[closed]; exists {
		t.Fatal("closed socket mapping was retained")
	}
	if len(s.dnsSockets) != dnsSocketCacheLimit {
		t.Fatalf("cache size %d after reclaim, want %d", len(s.dnsSockets), dnsSocketCacheLimit)
	}
	if raw, err := s.dnsSocketSource(fds[0]); err != nil || string(raw) != "nameserver" {
		t.Fatalf("live mapping was evicted while a closed slot was available: %x %v", raw, err)
	}
	if raw, err := s.dnsSocketSource(second); err != nil || string(raw) != "second" {
		t.Fatalf("reclaimed redirect was not recorded: %x %v", raw, err)
	}
}

func TestDNSSocketTransferredLifecycleIntegration(t *testing.T) {
	if err := egressInterceptionSupported(); err != nil {
		t.Skip(err)
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}()
	if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	s := &egressSupervisor{dnsSockets: make(map[uint64]dnsSocketDestination)}
	if err := s.rememberDNSSocket(fd, []byte("nameserver")); err != nil {
		t.Fatal(err)
	}
	helper := startDNSRecvmsgReviewHelper(t, fd, "normal")
	_ = receiveDNSRecvmsgReview(t, helper.listener)
	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}
	fd = -1 // Only the child now holds the socket; init has no retained fd.
	if err := s.pruneDNSSockets(); err != nil || len(s.dnsSockets) != 1 {
		t.Fatalf("child's live socket was pruned: %v", err)
	}
	if err := helper.command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.command.Wait()
	if err := s.pruneDNSSockets(); err != nil || len(s.dnsSockets) != 0 {
		t.Fatalf("closed socket was retained: %v", err)
	}
}

func boundDNSReviewSocket(t *testing.T) int {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	return fd
}

func testRawIPv4Destination(address [4]byte, port int) []byte {
	return rawDNSReplySource(&unix.SockaddrInet4{Addr: address, Port: port})
}

func TestUpdateSocketDestinationResetsReusedInode(t *testing.T) {
	s := &egressSupervisor{dnsSockets: make(map[uint64]dnsSocketDestination)}
	fd := boundDNSReviewSocket(t)
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	oldRaw := testRawIPv4Destination([4]byte{203, 0, 113, 9}, 443)
	oldPeer := testRawIPv4Destination([4]byte{127, 0, 0, 1}, 41234)
	oldFlow := testRawIPv4Destination([4]byte{198, 51, 100, 7}, 8080)
	flowSource := netip.MustParseAddrPort("127.0.0.1:42001")
	if err := s.rememberSocketDestination(fd, oldRaw, oldPeer); err != nil {
		t.Fatal(err)
	}
	if err := s.rememberSocketFlow(fd, flowSource, oldFlow); err != nil {
		t.Fatal(err)
	}
	staleCookie := cookie + 1
	entry := s.dnsSockets[inode]
	entry.cookie = staleCookie
	s.dnsSockets[inode] = entry

	newRaw := testRawIPv4Destination([4]byte{203, 0, 113, 10}, 8443)
	newPeer := testRawIPv4Destination([4]byte{127, 0, 0, 1}, 41235)
	if err := s.rememberSocketDestination(fd, newRaw, newPeer); err != nil {
		t.Fatal(err)
	}
	entry = s.dnsSockets[inode]
	if entry.cookie != cookie {
		t.Fatalf("entry cookie = %d, want %d", entry.cookie, cookie)
	}
	if !bytes.Equal(entry.raw, newRaw) || !bytes.Equal(entry.peer, newPeer) {
		t.Fatalf("reused inode raw/peer = %x/%x, want %x/%x", entry.raw, entry.peer, newRaw, newPeer)
	}
	if len(entry.flows) != 0 {
		t.Fatalf("reused inode inherited %d flow mappings: %v", len(entry.flows), entry.flows)
	}

	// A DNS packet recorded on a later reuse must also drop the previous raw,
	// peer, and flow mappings instead of merging with them.
	if err := s.rememberSocketFlow(fd, flowSource, oldFlow); err != nil {
		t.Fatal(err)
	}
	entry = s.dnsSockets[inode]
	entry.cookie = staleCookie
	s.dnsSockets[inode] = entry
	newDNS := testRawIPv4Destination([4]byte{8, 8, 8, 8}, 53)
	if err := s.rememberDNSPacket(fd, newDNS, unix.AF_INET); err != nil {
		t.Fatal(err)
	}
	entry = s.dnsSockets[inode]
	if !bytes.Equal(entry.raw, newDNS) || len(entry.peer) != 0 || len(entry.flows) != 0 {
		t.Fatalf("reused inode DNS mapping = raw %x peer %x flows %v, want only the new raw destination", entry.raw, entry.peer, entry.flows)
	}
}

func TestSocketReplyMappingSnapshotsImmutableFlows(t *testing.T) {
	s := &egressSupervisor{dnsSockets: make(map[uint64]dnsSocketDestination)}
	fd := boundDNSReviewSocket(t)
	firstSource := netip.MustParseAddrPort("127.0.0.1:42001")
	secondSource := netip.MustParseAddrPort("127.0.0.1:42002")
	firstRaw := testRawIPv4Destination([4]byte{203, 0, 113, 9}, 443)
	secondRaw := testRawIPv4Destination([4]byte{198, 51, 100, 7}, 8080)
	if err := s.rememberSocketFlow(fd, firstSource, firstRaw); err != nil {
		t.Fatal(err)
	}
	firstSnapshot, ok, err := s.socketReplyMapping(fd)
	if err != nil || !ok {
		t.Fatalf("socketReplyMapping() = %+v, %t, %v; want the first flow", firstSnapshot, ok, err)
	}
	if !bytes.Equal(firstSnapshot.flows[firstSource], firstRaw) {
		t.Fatalf("first snapshot flow = %x, want %x", firstSnapshot.flows[firstSource], firstRaw)
	}
	if err := s.rememberSocketFlow(fd, secondSource, secondRaw); err != nil {
		t.Fatal(err)
	}
	if _, exists := firstSnapshot.flows[secondSource]; exists {
		t.Fatal("an earlier snapshot observed a flow added later")
	}
	live, ok, err := s.socketReplyMapping(fd)
	if err != nil || !ok {
		t.Fatalf("socketReplyMapping() = %+v, %t, %v; want both flows", live, ok, err)
	}
	if !bytes.Equal(live.flows[firstSource], firstRaw) || !bytes.Equal(live.flows[secondSource], secondRaw) {
		t.Fatalf("live flows = %v, want both original destinations", live.flows)
	}
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	s.forgetSocketFlowSource(inode, cookie, firstSource)
	if _, exists := live.flows[firstSource]; !exists {
		t.Fatal("a snapshot lost a flow when another flow was removed")
	}
	afterForget, ok, err := s.socketReplyMapping(fd)
	if err != nil || !ok {
		t.Fatalf("socketReplyMapping() after forgetting one flow = %+v, %t, %v", afterForget, ok, err)
	}
	if _, exists := afterForget.flows[firstSource]; exists {
		t.Fatal("forgetSocketFlowSource did not remove the forgotten flow")
	}
	if _, exists := afterForget.flows[secondSource]; !exists {
		t.Fatal("forgetSocketFlowSource removed the unrelated flow")
	}
	s.forgetSocketFlowSource(inode, cookie, secondSource)
	if mapping, ok, err := s.socketReplyMapping(fd); err != nil || ok {
		t.Fatalf("socketReplyMapping() after forgetting every flow = %+v, %t, %v; want no mapping", mapping, ok, err)
	}
}

func TestRememberDNSPacketCopiesFlowMap(t *testing.T) {
	s := &egressSupervisor{dnsSockets: make(map[uint64]dnsSocketDestination)}
	fd := boundDNSReviewSocket(t)
	raw := testRawIPv4Destination([4]byte{203, 0, 113, 9}, 443)
	peer := testRawIPv4Destination([4]byte{127, 0, 0, 1}, 41234)
	flowSource := netip.MustParseAddrPort("127.0.0.1:42001")
	flowRaw := testRawIPv4Destination([4]byte{198, 51, 100, 7}, 8080)
	if err := s.rememberSocketDestination(fd, raw, peer); err != nil {
		t.Fatal(err)
	}
	if err := s.rememberSocketFlow(fd, flowSource, flowRaw); err != nil {
		t.Fatal(err)
	}
	before, ok, err := s.socketReplyMapping(fd)
	if err != nil || !ok {
		t.Fatalf("socketReplyMapping() = %+v, %t, %v", before, ok, err)
	}
	dnsRaw := testRawIPv4Destination([4]byte{8, 8, 8, 8}, 53)
	if err := s.rememberDNSPacket(fd, dnsRaw, unix.AF_INET); err != nil {
		t.Fatal(err)
	}
	stubKey := loopbackAddrPort(unix.AF_INET, 53)
	if _, exists := before.flows[stubKey]; exists {
		t.Fatal("an earlier snapshot observed the DNS stub flow added later")
	}
	after, ok, err := s.socketReplyMapping(fd)
	if err != nil || !ok {
		t.Fatalf("socketReplyMapping() after DNS packet = %+v, %t, %v", after, ok, err)
	}
	if !bytes.Equal(after.flows[stubKey], dnsRaw) {
		t.Fatalf("DNS stub flow = %x, want %x", after.flows[stubKey], dnsRaw)
	}
	if !bytes.Equal(after.flows[flowSource], flowRaw) {
		t.Fatalf("rememberDNSPacket dropped the existing flow: %v", after.flows)
	}
	if !bytes.Equal(after.raw, raw) || !bytes.Equal(after.peer, peer) {
		t.Fatalf("rememberDNSPacket changed the primary mapping: %x/%x", after.raw, after.peer)
	}
}

func TestSocketReplyMappingConcurrentFlowUpdates(t *testing.T) {
	s := &egressSupervisor{dnsSockets: make(map[uint64]dnsSocketDestination)}
	fd := boundDNSReviewSocket(t)
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		t.Fatal(err)
	}
	raw := testRawIPv4Destination([4]byte{203, 0, 113, 9}, 443)
	actual := testRawIPv4Destination([4]byte{127, 0, 0, 1}, 42000)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for index := 0; index < 200; index++ {
			source := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(42000+index%7))
			if err := s.rememberSocketFlow(fd, source, raw); err != nil {
				t.Errorf("rememberSocketFlow() error = %v", err)
				return
			}
			s.forgetSocketFlowSource(inode, cookie, source)
		}
	}()
	go func() {
		defer wg.Done()
		for index := 0; index < 200; index++ {
			mapping, ok, err := s.socketReplyMapping(fd)
			if err != nil {
				t.Errorf("socketReplyMapping() error = %v", err)
				return
			}
			if !ok {
				continue
			}
			for _, destination := range mapping.flows {
				if len(destination) == 0 {
					t.Error("snapshot contained an empty flow destination")
				}
			}
			_ = restoreReplySource(mapping.raw, mapping.peer, mapping.flows, actual)
		}
	}()
	wg.Wait()
}
