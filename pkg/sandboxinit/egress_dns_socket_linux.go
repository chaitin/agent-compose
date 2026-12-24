//go:build linux

package sandboxinit

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	dnsSocketCacheLimit = 4096
	// Reclaiming closed sockets is an optimization, not a requirement for
	// progress. Rate-limit the /proc scan so a workload that fills every slot
	// cannot force one scan per DNS redirect on the notification goroutine.
	dnsSocketPruneInterval = time.Second
)

// Inodes provide the cheap prefilter; the kernel cookie validates the actual
// socket after duplication, including across fork and descriptor reuse.
//
// raw is the destination the workload originally supplied and expects to see
// from getpeername/recvfrom/recvmsg. peer, when set, is the loopback relay
// address the socket is actually connected to for a mediated UDP tunnel. A nil
// peer denotes the policy DNS resolver mapping, which matches the historical
// DNS stub source. Source restoration only applies when the actual peer/source
// matches, so a later reconnect cannot get a stale spoof.
type dnsSocketDestination struct {
	raw  []byte
	peer []byte
	// flows maps an actual reply source to the original destination that source
	// represents. It lets one unconnected UDP socket carry several relay flows
	// without attributing a reply to another flow's destination. raw/peer keep
	// the connected-relay or DNS mapping used by getpeername and existing DNS
	// replies.
	//
	// raw, peer, and the flows map are immutable once stored: mutations replace
	// the slices and copy the map under dnsMu, so reply snapshots can share them
	// without copying or holding the lock after the snapshot is taken.
	flows    map[netip.AddrPort][]byte
	cookie   uint64
	lastUsed uint64
}

// dnsSocketSnapshot fingerprints one mapping so a first-time prune cannot
// delete an entry that another notification refreshed while /proc was scanned.
type dnsSocketSnapshot struct {
	cookie   uint64
	lastUsed uint64
}

func dnsSocketIdentity(fd int) (uint64, uint64, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return 0, 0, err
	}
	domain, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil {
		return stat.Ino, 0, err
	}
	if domain != unix.AF_INET && domain != unix.AF_INET6 {
		return stat.Ino, 0, unix.EAFNOSUPPORT
	}
	cookie, err := unix.GetsockoptUint64(fd, unix.SOL_SOCKET, unix.SO_COOKIE)
	return stat.Ino, cookie, err
}

// Live mappings never expire: a connected resolver may send without a name and
// remain idle indefinitely. The cache stays bounded instead of expiring active
// sockets. When every slot is live, the least recently used mapping is evicted
// and the new redirect proceeds. Refusing the redirect would turn cache
// pressure into a sandbox-wide DNS outage; an evicted socket only loses source
// restoration until a later redirect records it again.
func (s *egressSupervisor) rememberDNSSocket(fd int, raw []byte) error {
	return s.rememberSocketDestination(fd, raw, nil)
}

// rememberSocketDestination records or refreshes the original destination for
// a socket. peer is the loopback relay address for a mediated UDP tunnel, or
// nil for a policy DNS resolver mapping.
func (s *egressSupervisor) rememberSocketDestination(fd int, raw, peer []byte) error {
	return s.updateSocketDestination(fd, func(entry *dnsSocketDestination) error {
		entry.raw = bytes.Clone(raw)
		entry.peer = bytes.Clone(peer)
		return nil
	})
}

// rememberDNSPacket records the original destination of an unconnected DNS
// datagram sent through the policy resolver. On a socket already connected to a
// UDP relay the primary mapping is preserved and the DNS stub source is added as
// a flow entry, so neither source restoration path loses its mapping.
func (s *egressSupervisor) rememberDNSPacket(fd int, raw []byte, domain int) error {
	stubKey := loopbackAddrPort(unix.AF_INET, 53)
	if domain == unix.AF_INET6 {
		stubKey = loopbackAddrPort(unix.AF_INET6, 53)
	}
	return s.updateSocketDestination(fd, func(entry *dnsSocketDestination) error {
		if len(entry.peer) > 0 {
			flows := make(map[netip.AddrPort][]byte, len(entry.flows)+1)
			for source, destination := range entry.flows {
				flows[source] = destination
			}
			flows[stubKey] = bytes.Clone(raw)
			entry.flows = flows
			return nil
		}
		entry.raw = bytes.Clone(raw)
		entry.peer = nil
		return nil
	})
}

// rememberSocketFlow records one unconnected flow's reply source on the
// workload socket. It never replaces the primary connected/DNS mapping.
func (s *egressSupervisor) rememberSocketFlow(fd int, source netip.AddrPort, raw []byte) error {
	return s.updateSocketDestination(fd, func(entry *dnsSocketDestination) error {
		if existing, ok := entry.flows[source]; ok {
			if !bytes.Equal(existing, raw) {
				return errUDPFlowSourceCollision
			}
			return nil
		}
		flows := make(map[netip.AddrPort][]byte, len(entry.flows)+1)
		for existingSource, destination := range entry.flows {
			flows[existingSource] = destination
		}
		flows[source] = bytes.Clone(raw)
		entry.flows = flows
		return nil
	})
}

// updateSocketDestination applies one mapping mutation to the socket's entry,
// admitting it through the bounded cache exactly like a DNS mapping.
func (s *egressSupervisor) updateSocketDestination(fd int, apply func(entry *dnsSocketDestination) error) error {
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		return err
	}
	s.dnsMu.Lock()
	if s.dnsSockets == nil {
		s.dnsSockets = make(map[uint64]dnsSocketDestination)
	}
	entry, exists := s.dnsSockets[inode]
	if exists || len(s.dnsSockets) < dnsSocketCacheLimit {
		if exists && entry.cookie != cookie {
			// The inode was reused by a different socket; a new mapping must not
			// inherit the previous socket's destinations or flow sources.
			entry = dnsSocketDestination{}
		}
		s.dnsSocketClock++
		entry.cookie = cookie
		entry.lastUsed = s.dnsSocketClock
		if err := apply(&entry); err != nil {
			s.dnsMu.Unlock()
			return err
		}
		s.dnsSockets[inode] = entry
		s.dnsMu.Unlock()
		return nil
	}
	prune := time.Since(s.dnsLastPrune) >= dnsSocketPruneInterval
	if prune {
		s.dnsLastPrune = time.Now()
	}
	s.dnsMu.Unlock()

	// Reclaim closed sockets before giving up a live mapping. Scanning /proc
	// opens files, so it runs outside dnsMu; concurrent inserts are rechecked.
	if prune {
		if err := s.pruneDNSSockets(); err != nil && s.logger != nil {
			s.logger.Debug("sandbox init could not reclaim closed DNS sockets",
				"sandbox_id", s.sandboxID, "error", err)
		}
	}
	var evicted bool
	s.dnsMu.Lock()
	entry, exists = s.dnsSockets[inode]
	if !exists && len(s.dnsSockets) >= dnsSocketCacheLimit {
		evicted = s.evictOldestDNSSocketLocked()
	}
	if exists && entry.cookie != cookie {
		entry = dnsSocketDestination{}
	}
	s.dnsSocketClock++
	entry.cookie = cookie
	entry.lastUsed = s.dnsSocketClock
	if err := apply(&entry); err != nil {
		s.dnsMu.Unlock()
		return err
	}
	s.dnsSockets[inode] = entry
	s.dnsMu.Unlock()
	if evicted {
		s.warnDNSSocketCapacity()
	}
	return nil
}

// evictOldestDNSSocketLocked frees one slot for a new redirect after closed
// sockets have been reclaimed. Policy DNS mappings with no relay state (nil
// peer, no flows) are evicted before any connected or unconnected UDP relay
// mapping, so cache pressure cannot make a relayed socket lose or expose its
// loopback peer; if every entry is a relay mapping the fallback still makes
// progress. The caller must hold dnsMu.
func (s *egressSupervisor) evictOldestDNSSocketLocked() bool {
	var (
		oldestInode   uint64
		oldestUsed    uint64
		found         bool
		fallbackInode uint64
		fallbackUsed  uint64
		fallbackFound bool
	)
	for inode, entry := range s.dnsSockets {
		if len(entry.peer) > 0 || len(entry.flows) > 0 {
			if !fallbackFound || entry.lastUsed < fallbackUsed || entry.lastUsed == fallbackUsed && inode < fallbackInode {
				fallbackInode, fallbackUsed, fallbackFound = inode, entry.lastUsed, true
			}
			continue
		}
		if !found || entry.lastUsed < oldestUsed || entry.lastUsed == oldestUsed && inode < oldestInode {
			oldestInode, oldestUsed, found = inode, entry.lastUsed, true
		}
	}
	if found {
		delete(s.dnsSockets, oldestInode)
		return true
	}
	if fallbackFound {
		delete(s.dnsSockets, fallbackInode)
		return true
	}
	return false
}

// warnDNSSocketCapacity reports the first live eviction for one supervisor.
// Repeating the warning for every eviction would let a workload flood the log.
func (s *egressSupervisor) warnDNSSocketCapacity() {
	s.dnsMu.Lock()
	warned := s.dnsCapacityWarned
	s.dnsCapacityWarned = true
	s.dnsMu.Unlock()
	if warned || s.logger == nil {
		return
	}
	s.logger.Warn("sandbox init DNS socket cache is full; evicting the least recently used mapping",
		"sandbox_id", s.sandboxID, "limit", dnsSocketCacheLimit)
}

// The workload cannot change network namespaces (the filter denies setns and
// unshare). Kernel inet tables retain live bound sockets regardless of which
// process owns their fd. Init's own fds also cover redirects not yet connected
// and canceled receives. Scans run outside dnsMu because they open /proc files.
func (s *egressSupervisor) pruneDNSSockets() error {
	s.dnsMu.Lock()
	cached := make(map[uint64]dnsSocketSnapshot, len(s.dnsSockets))
	wanted := make(map[uint64]struct{}, len(s.dnsSockets))
	for inode, entry := range s.dnsSockets {
		cached[inode] = dnsSocketSnapshot{cookie: entry.cookie, lastUsed: entry.lastUsed}
		wanted[inode] = struct{}{}
	}
	s.dnsMu.Unlock()
	if len(cached) == 0 {
		return nil
	}

	live, err := liveSocketInodes(wanted)
	if err != nil {
		return err
	}
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	for inode, snapshot := range cached {
		entry, ok := s.dnsSockets[inode]
		if !ok || entry.cookie != snapshot.cookie || entry.lastUsed != snapshot.lastUsed {
			// A concurrent redirect refreshed or replaced this mapping.
			continue
		}
		if _, ok := live[inode]; !ok {
			delete(s.dnsSockets, inode)
		}
	}
	return nil
}

// liveSocketInodes records only the wanted inodes that are still live, so its
// allocation is bounded by the caller's set rather than by the socket table.
func liveSocketInodes(wanted map[uint64]struct{}) (map[uint64]struct{}, error) {
	live := make(map[uint64]struct{}, len(wanted))
	for _, protocol := range []string{"udp", "udp6", "tcp", "tcp6"} {
		file, err := os.Open("/proc/self/net/" + protocol)
		if os.IsNotExist(err) && strings.HasSuffix(protocol, "6") {
			continue
		}
		if err != nil {
			return nil, err
		}
		scanner := bufio.NewScanner(file)
		scanner.Scan() // header
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 10 {
				_ = file.Close()
				return nil, fmt.Errorf("invalid %s socket table", protocol)
			}
			inode, err := strconv.ParseUint(fields[9], 10, 64)
			if err != nil {
				_ = file.Close()
				return nil, err
			}
			if _, ok := wanted[inode]; ok {
				live[inode] = struct{}{}
			}
		}
		err = scanner.Err()
		_ = file.Close()
		if err != nil {
			return nil, err
		}
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return nil, err
	}
	for _, fd := range fds {
		link, err := os.Readlink("/proc/self/fd/" + fd.Name())
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		inode, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]"), 10, 64)
		if err == nil {
			if _, ok := wanted[inode]; ok {
				live[inode] = struct{}{}
			}
		}
	}
	return live, nil
}

func (s *egressSupervisor) dnsSocketSource(fd int) ([]byte, error) {
	raw, _, err := s.socketDestination(fd)
	return raw, err
}

// socketReplyMapping is a consistent snapshot of one socket's reply-source
// mappings. It is taken before a receive blocks or writes to target memory so
// no lock is held across I/O.
type socketReplyMapping struct {
	raw   []byte
	peer  []byte
	flows map[netip.AddrPort][]byte
}

func (m socketReplyMapping) empty() bool {
	return len(m.raw) == 0 && len(m.peer) == 0 && len(m.flows) == 0
}

// socketReplyMapping snapshots every original destination recorded for fd:
// the primary connected/DNS mapping plus each unconnected flow's reply source.
func (s *egressSupervisor) socketReplyMapping(fd int) (socketReplyMapping, bool, error) {
	inode, cookie, err := dnsSocketIdentity(fd)
	if inode == 0 && err != nil {
		// dnsSocketIdentity only omits the inode when Fstat itself failed.
		return socketReplyMapping{}, false, err
	}
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	entry, ok := s.dnsSockets[inode]
	if !ok {
		return socketReplyMapping{}, false, nil
	}
	if errors.Is(err, unix.EAFNOSUPPORT) || err == nil && cookie != entry.cookie {
		delete(s.dnsSockets, inode)
		return socketReplyMapping{}, false, nil
	}
	if err != nil {
		return socketReplyMapping{}, false, err
	}
	s.dnsSocketClock++
	entry.lastUsed = s.dnsSocketClock
	s.dnsSockets[inode] = entry
	// The stored slices and flow map are immutable, so the snapshot can share
	// them safely after the lock is released.
	return socketReplyMapping{raw: entry.raw, peer: entry.peer, flows: entry.flows}, true, nil
}

// clearSocketFlowMappings drops the unconnected flow mappings for fd while
// leaving its primary connected/DNS mapping intact. Flow cleanup also removes
// stale entries by source; this makes connect changes immediately authoritative.
func (s *egressSupervisor) clearSocketFlowMappings(fd int) {
	inode, cookie, err := dnsSocketIdentity(fd)
	if err != nil {
		return
	}
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	entry, ok := s.dnsSockets[inode]
	if !ok || entry.cookie != cookie {
		return
	}
	entry.flows = nil
	if len(entry.raw) == 0 && len(entry.peer) == 0 {
		delete(s.dnsSockets, inode)
		return
	}
	s.dnsSockets[inode] = entry
}

// forgetSocketFlowSource removes one stopped flow's reply-source mapping. The
// cookie check keeps an inode reused by a later socket from losing its entry.
func (s *egressSupervisor) forgetSocketFlowSource(inode, cookie uint64, source netip.AddrPort) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	entry, ok := s.dnsSockets[inode]
	if !ok || entry.cookie != cookie {
		return
	}
	if _, exists := entry.flows[source]; exists {
		if len(entry.flows) <= 1 {
			entry.flows = nil
		} else {
			remaining := make(map[netip.AddrPort][]byte, len(entry.flows)-1)
			for key, value := range entry.flows {
				if key != source {
					remaining[key] = value
				}
			}
			entry.flows = remaining
		}
	}
	if len(entry.flows) == 0 && len(entry.raw) == 0 && len(entry.peer) == 0 {
		delete(s.dnsSockets, inode)
		return
	}
	s.dnsSockets[inode] = entry
}

// socketDestination returns the recorded original destination and expected
// actual peer for a mapped socket. The caller must treat a missing mapping as
// "leave the kernel path unchanged".
func (s *egressSupervisor) socketDestination(fd int) ([]byte, []byte, error) {
	inode, cookie, err := dnsSocketIdentity(fd)
	if inode == 0 && err != nil {
		// dnsSocketIdentity only omits the inode when Fstat itself failed.
		return nil, nil, err
	}
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	entry, ok := s.dnsSockets[inode]
	if !ok {
		return nil, nil, nil
	}
	if errors.Is(err, unix.EAFNOSUPPORT) || err == nil && cookie != entry.cookie {
		delete(s.dnsSockets, inode)
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	s.dnsSocketClock++
	entry.lastUsed = s.dnsSocketClock
	s.dnsSockets[inode] = entry
	return entry.raw, entry.peer, nil
}

func rawDNSReplySource(from unix.Sockaddr) []byte {
	switch from := from.(type) {
	case *unix.SockaddrInet4:
		raw, _ := sockaddrFromTCPAddr(&net.TCPAddr{IP: net.IP(from.Addr[:]), Port: from.Port})
		return raw
	case *unix.SockaddrInet6:
		raw := make([]byte, 28)
		binary.NativeEndian.PutUint16(raw, unix.AF_INET6)
		binary.BigEndian.PutUint16(raw[2:], uint16(from.Port))
		copy(raw[8:24], from.Addr[:])
		binary.NativeEndian.PutUint32(raw[24:], from.ZoneId)
		return raw
	default:
		return nil
	}
}

func isDNSStubSource(actual []byte) bool {
	peer, ok := tcpAddrFromSockaddr(actual)
	return ok && peer.Port == 53 && (peer.IP.Equal(net.IPv4(127, 0, 0, 1)) || peer.IP.Equal(net.IPv6loopback))
}

func restoreDNSReplySource(original, actual []byte) []byte {
	if isDNSStubSource(actual) {
		return original
	}
	return actual
}

// restoreSocketReplySource restores the original destination when the actual
// source matches the mapping's expected peer. A DNS mapping (empty peer) keeps
// the historical DNS stub check; a UDP relay mapping requires the actual source
// to be that relay address.
func restoreSocketReplySource(original, peer, actual []byte) []byte {
	if len(peer) == 0 {
		return restoreDNSReplySource(original, actual)
	}
	if matchesExpectedPeer(peer, actual) {
		return original
	}
	return actual
}

// restoreReplySource maps an actual reply source to the original destination
// the workload expects. Per-flow relay sources are checked first so a connected
// socket or a socket with several unconnected flows never mixes attributes; the
// primary connected/DNS mapping remains the fallback.
func restoreReplySource(original, peer []byte, flows map[netip.AddrPort][]byte, actual []byte) []byte {
	if len(flows) > 0 {
		if key, ok := replySourceAddrPort(actual); ok {
			if flowOriginal, ok := flows[key]; ok {
				return flowOriginal
			}
		}
	}
	if len(original) == 0 {
		return actual
	}
	return restoreSocketReplySource(original, peer, actual)
}

func replySourceAddrPort(raw []byte) (netip.AddrPort, bool) {
	address, ok := tcpAddrFromSockaddr(raw)
	if !ok || address.Port <= 0 || address.Port > 65535 {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(address.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(address.Port)), true
}

func loopbackAddrPort(family int, port int) netip.AddrPort {
	if family == unix.AF_INET6 {
		return netip.AddrPortFrom(netip.AddrFrom16([16]byte{15: 1}), uint16(port))
	}
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(port))
}

func matchesExpectedPeer(expected, actual []byte) bool {
	expectedAddr, ok := tcpAddrFromSockaddr(expected)
	if !ok {
		return false
	}
	actualAddr, ok := tcpAddrFromSockaddr(actual)
	if !ok {
		return false
	}
	return expectedAddr.Port == actualAddr.Port && expectedAddr.IP.Equal(actualAddr.IP)
}
