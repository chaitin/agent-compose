//go:build linux

package sandboxinit

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"golang.org/x/sys/unix"
)

const (
	// egressUDPFlowSocketLimit bounds concurrent unconnected UDP flows owned by
	// one workload socket. It matches the global relay budget by default; a
	// lower configured value keeps one socket from consuming every tunnel while
	// still letting a QUIC client open flows to several servers.
	egressUDPFlowSocketLimit = egressUDPStreamLimit
)

var (
	errUDPFlowLimit           = errors.New("sandbox UDP flow limit reached")
	errUDPFlowSourceCollision = errors.New("UDP flow reply source collides with another destination")
)

// udpDestinationKey identifies one original workload destination independently
// of sockaddr padding. The raw destination is the key, not the DNS-mapped
// hostname, so replies always restore the address the workload itself supplied.
type udpDestinationKey struct {
	family  int
	address [16]byte
	port    int
}

type udpFlowKey struct {
	inode       uint64
	destination udpDestinationKey
}

// udpFlow is one unconnected (workload socket, original destination) L4 flow.
// Its stream writes tunnel replies through a per-flow local UDP relay socket
// connected to the workload's bound address; the relay's local address is the
// source the workload sees and the key used for source restoration.
type udpFlow struct {
	key            udpFlowKey
	inode          uint64
	cookie         uint64
	rawDestination []byte
	destination    EgressAuditEvent
	source         netip.AddrPort
	stream         *udpRelayStream
}

// udpFlowSlot is the admission reservation for one flow. ready is closed once
// the creator finishes setup (success or failure); concurrent senders to the
// same destination wait on it instead of opening a duplicate tunnel.
type udpFlowSlot struct {
	key    udpFlowKey
	cookie uint64
	ready  chan struct{}
	flow   *udpFlow
	reason string
	err    error
}

func udpFlowDestinationKey(domain int, destination EgressAuditEvent) (udpDestinationKey, bool) {
	ip := net.ParseIP(destination.Host)
	if ip == nil || destination.Port <= 0 || destination.Port > 65535 {
		return udpDestinationKey{}, false
	}
	var key udpDestinationKey
	key.family, key.port = domain, destination.Port
	switch domain {
	case unix.AF_INET:
		ip4 := ip.To4()
		if ip4 == nil {
			return udpDestinationKey{}, false
		}
		copy(key.address[:4], ip4)
		return key, true
	case unix.AF_INET6:
		ip16 := ip.To16()
		if ip16 == nil {
			return udpDestinationKey{}, false
		}
		copy(key.address[:], ip16)
		return key, true
	default:
		return udpDestinationKey{}, false
	}
}

func localUDPAddress(fd int) (*net.UDPAddr, bool, error) {
	raw, err := unix.Getsockname(fd)
	if err != nil {
		return nil, false, err
	}
	address, ok := udpAddrFromSockaddr(raw)
	if !ok {
		return nil, false, nil
	}
	return address, true, nil
}

// workloadUDPReplyTarget returns the address a per-flow reply relay should send
// to so the kernel queues the datagram on the workload socket. An unbound
// socket is first bound to a wildcard ephemeral port; a wildcard-bound socket
// receives replies on loopback, while an explicitly bound loopback or
// sandbox-local address keeps its own address.
func (s *egressSupervisor) workloadUDPReplyTarget(fd, domain int) (*net.UDPAddr, error) {
	local, ok, err := localUDPAddress(fd)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("workload UDP socket has no IPv4 or IPv6 address")
	}
	if local.Port == 0 {
		var wildcard unix.Sockaddr
		if domain == unix.AF_INET6 {
			wildcard = &unix.SockaddrInet6{}
		} else {
			wildcard = &unix.SockaddrInet4{}
		}
		bindErr := unix.Bind(fd, wildcard)
		if bindErr != nil && !errors.Is(bindErr, unix.EINVAL) {
			return nil, fmt.Errorf("bind the unconnected UDP socket: %w", bindErr)
		}
		local, ok, err = localUDPAddress(fd)
		if err != nil {
			return nil, err
		}
		if !ok || local.Port == 0 {
			if bindErr != nil {
				return nil, fmt.Errorf("bind the unconnected UDP socket: %w", bindErr)
			}
			return nil, errors.New("unconnected UDP socket has no local port after bind")
		}
	}
	replyIP := local.IP
	if replyIP == nil || replyIP.IsUnspecified() {
		if domain == unix.AF_INET6 {
			replyIP = net.IPv6loopback
		} else {
			replyIP = net.IPv4(127, 0, 0, 1)
		}
	} else if !replyIP.IsLoopback() && !s.ipInSet(replyIP.String(), s.localIPs) {
		return nil, fmt.Errorf("unconnected UDP socket is bound to non-local address %s", replyIP)
	}
	return &net.UDPAddr{IP: replyIP, Port: local.Port}, nil
}

func addrPortFromUDPAddr(address *net.UDPAddr) (netip.AddrPort, bool) {
	if address == nil || address.Port <= 0 || address.Port > 65535 {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(address.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(address.Port)), true
}

// createUDPReplyRelay connects a per-flow local UDP socket to the workload's
// bound address. Connecting fixes the source address the workload observes and
// reserves its port; the source is never port 53 on loopback so it cannot be
// confused with the policy DNS stub.
func createUDPReplyRelay(domain int, target *net.UDPAddr) (*net.UDPConn, netip.AddrPort, error) {
	network := "udp4"
	if domain == unix.AF_INET6 {
		network = "udp6"
	}
	for attempt := 0; attempt < 3; attempt++ {
		relay, err := net.DialUDP(network, nil, target)
		if err != nil {
			return nil, netip.AddrPort{}, err
		}
		local, ok := relay.LocalAddr().(*net.UDPAddr)
		if !ok {
			_ = relay.Close()
			return nil, netip.AddrPort{}, errors.New("UDP reply relay has no IPv4 or IPv6 source")
		}
		source, ok := addrPortFromUDPAddr(local)
		if !ok {
			_ = relay.Close()
			return nil, netip.AddrPort{}, errors.New("UDP reply relay has no usable source address")
		}
		if source.Addr().IsLoopback() && source.Port() == 53 {
			_ = relay.Close()
			continue
		}
		return relay, source, nil
	}
	return nil, netip.AddrPort{}, errors.New("could not allocate a UDP reply relay source")
}

// acquireUDPFlow reuses a live flow for key or establishes one. Slot creation
// and waiting are separated so tunnel handshakes never hold udpMu.
//
//nolint:revive // the socket identity and destination tuple are positional at the flow boundary
func (s *egressSupervisor) acquireUDPFlow(targetFD, domain int, rawDestination []byte, destination EgressAuditEvent, key udpFlowKey, inode, cookie uint64) (*udpFlow, bool, string, error) {
	pruned := false
	for {
		var stale []*udpFlow
		s.udpMu.Lock()
		if s.udpClosed {
			s.udpMu.Unlock()
			return nil, false, "sandbox UDP relay is shutting down", errUDPRelayClosed
		}
		s.ensureUDPStateLocked()
		// A closed socket can have its inode reused by a new workload socket.
		// Flows from the previous cookie cannot deliver replies to the new one.
		for otherKey, slot := range s.udpFlows {
			if otherKey.inode == inode && slot.cookie != cookie {
				delete(s.udpFlows, otherKey)
				if slot.flow != nil {
					stale = append(stale, slot.flow)
				}
			}
		}
		if len(stale) > 0 {
			s.udpMu.Unlock()
			for _, flow := range stale {
				flow.stream.stop()
			}
			continue
		}
		if slot, ok := s.udpFlows[key]; ok {
			if slot.flow != nil && slot.flow.stream.stoppedClosed() {
				delete(s.udpFlows, key)
				s.udpMu.Unlock()
				continue
			}
			s.udpMu.Unlock()
			<-slot.ready
			if slot.flow != nil {
				return slot.flow, false, "", nil
			}
			return nil, false, slot.reason, slot.err
		}
		perSocketLimit := s.udpFlowSocketLimit
		if perSocketLimit <= 0 {
			perSocketLimit = egressUDPFlowSocketLimit
		}
		perSocket := 0
		for otherKey := range s.udpFlows {
			if otherKey.inode == inode {
				perSocket++
			}
		}
		if perSocket >= perSocketLimit {
			s.udpMu.Unlock()
			if !pruned {
				pruned = true
				if err := s.pruneUDPFlows(); err != nil && s.logger != nil {
					s.logger.Debug("sandbox init could not prune UDP flows", "sandbox_id", s.sandboxID, "error", err)
				}
				continue
			}
			return nil, false, "sandbox UDP flow limit for this socket reached", errUDPFlowLimit
		}
		limit := s.udpStreamLimit
		if limit <= 0 {
			limit = egressUDPStreamLimit
		}
		if len(s.udpStreams)+len(s.udpFlows)+s.udpStartingTotal >= limit {
			s.udpMu.Unlock()
			if !pruned {
				pruned = true
				_ = s.pruneUDPStreams()
				_ = s.pruneUDPFlows()
				continue
			}
			return nil, false, "sandbox UDP relay stream limit reached", errUDPRelayLimit
		}
		slot := &udpFlowSlot{key: key, cookie: cookie, ready: make(chan struct{})}
		s.udpFlows[key] = slot
		s.udpMu.Unlock()

		flow, reason, err := s.setupUDPFlow(targetFD, domain, rawDestination, destination, key, inode, cookie)
		s.udpMu.Lock()
		current, still := s.udpFlows[key]
		if s.udpClosed || !still || current != slot {
			if still && current == slot {
				delete(s.udpFlows, key)
			}
			slot.reason, slot.err = "sandbox UDP relay is shutting down", errUDPRelayClosed
			if err != nil {
				slot.reason, slot.err = reason, err
			}
			close(slot.ready)
			s.udpMu.Unlock()
			if flow != nil {
				flow.stream.stop()
				s.removeUDPFlow(flow)
			}
			return nil, false, slot.reason, slot.err
		}
		if flow == nil {
			if err == nil {
				err = errors.New("UDP flow setup failed")
			}
			delete(s.udpFlows, key)
			slot.reason, slot.err = reason, err
			close(slot.ready)
			s.udpMu.Unlock()
			return nil, false, reason, err
		}
		slot.flow = flow
		close(slot.ready)
		s.udpMu.Unlock()
		flow.stream.start()
		return flow, true, "", nil
	}
}

//nolint:revive // the socket identity and destination tuple are positional at the flow boundary
func (s *egressSupervisor) setupUDPFlow(targetFD, domain int, rawDestination []byte, destination EgressAuditEvent, key udpFlowKey, inode, cookie uint64) (*udpFlow, string, error) {
	replyTarget, err := s.workloadUDPReplyTarget(targetFD, domain)
	if err != nil {
		return nil, "cannot bind the workload UDP socket for UDP L4 egress", err
	}
	// A new flow carries its attribution to the tunnel handshake and its allow
	// audit record; reused flows never pay for this lookup.
	s.attributeBinary(&destination)
	timeout := s.connectTimeout
	if timeout <= 0 {
		timeout = egressConnectTimeout
	}
	tunnel, reason, err := s.openUDPRelayTunnel(destination, timeout)
	if tunnel == nil {
		if err == nil {
			err = errors.New("no UDP tunnel could be opened")
		}
		return nil, reason, err
	}
	var (
		relay  *net.UDPConn
		source netip.AddrPort
	)
	for attempt := 0; attempt < 3; attempt++ {
		relay, source, err = createUDPReplyRelay(domain, replyTarget)
		if err != nil {
			_ = tunnel.conn.Close()
			return nil, "cannot create the sandbox UDP reply relay", err
		}
		err = s.rememberSocketFlow(targetFD, source, rawDestination)
		if err == nil {
			break
		}
		_ = relay.Close()
		relay = nil
		if !errors.Is(err, errUDPFlowSourceCollision) {
			_ = tunnel.conn.Close()
			return nil, "cannot retain the UDP flow destination mapping", err
		}
	}
	if relay == nil {
		_ = tunnel.conn.Close()
		if err == nil {
			err = errors.New("no unique UDP reply source was available")
		}
		return nil, "cannot allocate a unique sandbox UDP reply source", err
	}
	idle := s.udpIdleTimeout
	if idle <= 0 {
		idle = egressUDPIdleTimeout
	}
	flow := &udpFlow{
		key:            key,
		inode:          inode,
		cookie:         cookie,
		rawDestination: bytes.Clone(rawDestination),
		destination:    destination,
		source:         source,
	}
	flow.stream = newUDPRelayStream(inode, relay, tunnel, idle, false, func(*udpRelayStream) {
		s.removeUDPFlow(flow)
	})
	return flow, "", nil
}

// removeUDPFlow releases a flow's admission slot and reply-source mapping. It
// is idempotent and safe to call after prune or shutdown already removed the
// slot.
func (s *egressSupervisor) removeUDPFlow(flow *udpFlow) {
	s.udpMu.Lock()
	if slot, ok := s.udpFlows[flow.key]; ok && slot.flow == flow {
		delete(s.udpFlows, flow.key)
	}
	s.udpMu.Unlock()
	s.forgetSocketFlowSource(flow.inode, flow.cookie, flow.source)
}

// clearUDPFlowsForFD stops every unconnected flow owned by fd and removes its
// reply mappings while keeping the primary connected/DNS mapping.
func (s *egressSupervisor) clearUDPFlowsForFD(fd int) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return
	}
	s.clearSocketFlowMappings(fd)
	s.stopUDPFlowsForInode(stat.Ino)
}

func (s *egressSupervisor) stopUDPFlowsForInode(inode uint64) {
	s.udpMu.Lock()
	streams := make([]*udpRelayStream, 0)
	for key, slot := range s.udpFlows {
		if key.inode != inode {
			continue
		}
		delete(s.udpFlows, key)
		if slot.flow != nil && slot.flow.stream != nil {
			streams = append(streams, slot.flow.stream)
		}
	}
	s.udpMu.Unlock()
	for _, stream := range streams {
		stream.stop()
	}
}

// pruneUDPFlows stops flows whose workload socket inode is gone. Starting
// flows are left for their creator, which aborts if its slot was removed.
func (s *egressSupervisor) pruneUDPFlows() error {
	s.udpMu.Lock()
	if s.udpClosed || len(s.udpFlows) == 0 {
		s.udpMu.Unlock()
		return nil
	}
	wanted := make(map[uint64]struct{}, len(s.udpFlows))
	slots := make(map[udpFlowKey]*udpFlowSlot, len(s.udpFlows))
	for key, slot := range s.udpFlows {
		if slot.flow == nil {
			continue
		}
		wanted[key.inode] = struct{}{}
		slots[key] = slot
	}
	s.udpMu.Unlock()
	if len(wanted) == 0 {
		return nil
	}
	live, err := liveSocketInodes(wanted)
	if err != nil {
		return err
	}
	var dead []*udpRelayStream
	s.udpMu.Lock()
	for key, slot := range slots {
		if _, ok := live[key.inode]; ok {
			continue
		}
		current, ok := s.udpFlows[key]
		if !ok || current != slot {
			continue
		}
		delete(s.udpFlows, key)
		if slot.flow != nil && slot.flow.stream != nil {
			dead = append(dead, slot.flow.stream)
		}
	}
	s.udpMu.Unlock()
	for _, stream := range dead {
		stream.stop()
	}
	return nil
}
