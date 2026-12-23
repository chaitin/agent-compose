//go:build linux

package sandboxinit

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
	"github.com/chaitin/agent-compose/pkg/sandboxsupervisor"
	"golang.org/x/sys/unix"
)

const (
	// egressUDPFrameHeaderSize and egressUDPDatagramLimit mirror the daemon
	// proxy's UDP-over-CONNECT frame protocol. A frame is a 4-byte big-endian
	// payload length followed by one UDP datagram. The daemon owns the shared
	// definition; init repeats the constants because the daemon proxy package
	// is not importable from the guest init binary.
	egressUDPFrameHeaderSize = 4
	egressUDPDatagramLimit   = 65507
	// egressUDPStreamLimit bounds concurrent UDP relays: connected streams and
	// unconnected per-destination flows share the budget. Each owns a local UDP
	// socket, a daemon tunnel, and a watchdog.
	egressUDPStreamLimit = 256
	// egressUDPIdleTimeout closes a stream with no datagram activity in either
	// direction. The daemon's UDP tunnel enforces its own idle bound as well;
	// keeping the init bound aligned makes abandoned workload sockets release
	// their loopback socket and tunnel without relying on the daemon.
	egressUDPIdleTimeout = 2 * time.Minute
)

var (
	errUDPRelayLimit  = errors.New("sandbox UDP relay stream limit reached")
	errUDPRelayClosed = errors.New("sandbox UDP relay is shut down")
)

// udpTunnel is one authenticated daemon proxy CONNECT stream carrying framed
// UDP datagrams. reader keeps any bytes buffered past the response header.
type udpTunnel struct {
	conn   net.Conn
	reader io.Reader
}

// udpRelayStream bridges one workload UDP socket, connected to a loopback
// relay socket, and one daemon UDP tunnel. An unconnected flow uses the same
// stream for its reply direction and feeds sends directly with send(); it sets
// relayToTunnel=false because the workload socket is not connected to relay. Its
// goroutines end when either side fails, the tunnel/relay is closed, or
// idleTimeout passes without activity.
type udpRelayStream struct {
	inode         uint64
	idleTimeout   time.Duration
	tunnel        *udpTunnel
	relay         *net.UDPConn
	relayToTunnel bool
	writeMu       sync.Mutex
	// frameBuf is reused by send under writeMu to encode the header and
	// payload into one Write call instead of two.
	frameBuf     []byte
	lastActivity atomic.Int64
	stopOnce     sync.Once
	stopped      chan struct{}
	done         chan struct{}
	onClose      func(*udpRelayStream)
}

// establishUDPRelay creates the daemon tunnel, redirects the duplicated
// workload socket to a loopback relay, records the original destination for
// source restoration, and starts forwarding. It returns a reason suitable for
// the audit record on failure; fail-closed callers reply with ECONNREFUSED.
func (s *egressSupervisor) establishUDPRelay(targetFD, domain int, rawDestination []byte, destination EgressAuditEvent) (*udpRelayStream, string, error) {
	if destination.Family != "inet" && destination.Family != "inet6" {
		return nil, "UDP L4 egress supports only IPv4 and IPv6 destinations", nil
	}
	if destination.Host == "" || destination.Port <= 0 || destination.Port > 65535 {
		return nil, "UDP L4 egress destination has an invalid host or port", nil
	}
	if domain != unix.AF_INET && domain != unix.AF_INET6 {
		return nil, "UDP L4 egress requires an IPv4 or IPv6 socket", nil
	}
	if (destination.Family == "inet") != (domain == unix.AF_INET) {
		return nil, "UDP destination address family does not match the socket", nil
	}
	protocol, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_PROTOCOL)
	if err != nil || protocol != unix.IPPROTO_UDP {
		return nil, "UDP L4 egress requires a UDP socket", err
	}
	boundOffLoopback, err := udpSocketBoundOffLoopback(targetFD)
	if err != nil {
		return nil, "cannot inspect the workload UDP socket binding", err
	}
	if boundOffLoopback {
		return nil, "UDP L4 egress cannot relay a socket bound to a non-loopback address", nil
	}
	var stat unix.Stat_t
	if err := unix.Fstat(targetFD, &stat); err != nil {
		return nil, "cannot identify the workload UDP socket", err
	}
	inode := stat.Ino
	release, err := s.reserveUDPStream(inode)
	if err != nil {
		if errors.Is(err, errUDPRelayClosed) {
			return nil, "sandbox UDP relay is shutting down", err
		}
		return nil, "sandbox UDP relay stream limit reached", err
	}
	defer release()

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
	relay, err := listenLoopbackUDP(domain)
	if err != nil {
		_ = tunnel.conn.Close()
		return nil, "sandbox UDP relay could not listen on loopback", err
	}
	relayAddress, ok := relay.LocalAddr().(*net.UDPAddr)
	if !ok {
		_ = relay.Close()
		_ = tunnel.conn.Close()
		return nil, "sandbox UDP relay has no usable loopback address", nil
	}
	rawRelay, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: relayAddress.IP, Port: relayAddress.Port})
	if err != nil {
		_ = relay.Close()
		_ = tunnel.conn.Close()
		return nil, "sandbox UDP relay has no usable loopback address", err
	}

	redirected := false
	fail := func(reason string, cause error) (*udpRelayStream, string, error) {
		_ = relay.Close()
		_ = tunnel.conn.Close()
		if redirected {
			// The duplicated socket was reconnected even though connect will be
			// refused. Drop any previous mapping and stream so source restoration
			// cannot point at the old relay while the socket faces the closed one.
			s.forgetSocketDestination(targetFD)
		}
		return nil, reason, cause
	}
	if errno := connectSockaddr(targetFD, rawRelay, timeout); errno != 0 {
		return fail("connect the workload UDP socket to the sandbox relay failed", fmt.Errorf("connect address: %w", errno))
	}
	redirected = true
	localAddress, err := unix.Getsockname(targetFD)
	if err != nil {
		return fail("cannot read the redirected UDP socket address", err)
	}
	source, ok := udpAddrFromSockaddr(localAddress)
	if !ok || source.Port <= 0 || !source.IP.IsLoopback() {
		return fail("redirected UDP socket is not bound to a loopback address", errors.New("non-loopback UDP source"))
	}
	if err := connectRelayUDP(relay, source); err != nil {
		return fail("connect the sandbox UDP relay to the workload socket failed", err)
	}
	if err := s.rememberSocketDestination(targetFD, rawDestination, rawRelay); err != nil {
		return fail("cannot retain the UDP socket destination mapping", err)
	}
	// A connect replaces the unconnected flows the socket may have owned; stop
	// them and drop their reply mappings while keeping the new primary one.
	s.clearUDPFlowsForFD(targetFD)
	idle := s.udpIdleTimeout
	if idle <= 0 {
		idle = egressUDPIdleTimeout
	}
	stream := newUDPRelayStream(inode, relay, tunnel, idle, true, func(closed *udpRelayStream) {
		s.removeUDPStream(closed.inode, closed)
	})
	old, installed := s.installUDPStream(stream)
	if !installed {
		return fail("sandbox UDP relay is shutting down", errUDPRelayClosed)
	}
	stream.start()
	if old != nil {
		old.stop()
	}
	return stream, "", nil
}

// openUDPRelayTunnel opens one authenticated UDP-over-TCP tunnel. The
// independent supervisor is used when it is configured (no-NIC sandboxes);
// otherwise init connects to the daemon proxy directly. The daemon proxy still
// owns policy, resolution, SSRF checks, and the real UDP upstream.
func (s *egressSupervisor) openUDPRelayTunnel(destination EgressAuditEvent, timeout time.Duration) (*udpTunnel, string, error) {
	if s.relay != nil {
		token := s.relayToken()
		if token == "" {
			return nil, "sandbox supervisor relay is not configured", errors.New("sandbox supervisor UDP relay token is not configured")
		}
		if timeout <= 0 {
			timeout = egressConnectTimeout
		}
		client := &sandboxsupervisor.Client{
			SocketPath: s.relay.socketPath,
			Token:      token,
			SandboxID:  s.relay.sandboxID,
			Timeout:    timeout,
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		conn, err := client.ConnectUDP(ctx,
			net.JoinHostPort(destination.Host, strconv.Itoa(destination.Port)),
			sandboxsupervisor.Identity{
				SessionID: destination.SessionID,
				Marker:    destination.Marker,
				PID:       destination.PID,
				Binary:    destination.Binary,
			})
		if err != nil {
			return nil, "sandbox supervisor UDP tunnel failed", err
		}
		return &udpTunnel{conn: conn, reader: conn}, "", nil
	}
	if s.proxy == nil {
		return nil, "UDP L4 egress requires the daemon egress proxy; no proxy or supervisor relay is configured", errors.New("no daemon proxy for UDP")
	}
	if timeout <= 0 {
		timeout = egressConnectTimeout
	}
	tunnel, err := s.proxy.openUDPTunnel(destination, timeout)
	if err != nil {
		if errors.Is(err, errEgressDenied) {
			return nil, "sandbox egress proxy denied the UDP destination", err
		}
		return nil, "sandbox egress proxy UDP tunnel handshake failed", err
	}
	return tunnel, "", nil
}

// mediateUDPConnect replies to the intercepted connect after establishing the
// UDP relay. Policy remains the daemon proxy's decision: a refusal or any
// transport failure is returned to the workload as ECONNREFUSED.
//
//nolint:revive // the seccomp notification payload is intentionally positional
func (s *egressSupervisor) mediateUDPConnect(listenerFD int, id uint64, targetFD, domain int, rawAddress []byte, destination, event EgressAuditEvent) {
	stream, reason, err := s.establishUDPRelay(targetFD, domain, rawAddress, destination)
	if stream == nil {
		if s.logger != nil && err != nil {
			s.logger.Debug("sandbox init UDP egress relay failed",
				"sandbox_id", s.sandboxID, "host", destination.Host, "port", destination.Port, "reason", reason, "error", err)
		}
		s.denyConnect(listenerFD, id, event, reason)
		return
	}
	event.Decision = "allow"
	event.Reason = "udp-l4-proxy"
	s.recordAudit(event)
	replyConnect(listenerFD, id, 0)
}

// openUDPTunnel connects to the daemon egress proxy and negotiates one UDP
// CONNECT tunnel. It returns errEgressDenied for a policy refusal and another
// error for transport or protocol failures.
func (p *egressProxyTarget) openUDPTunnel(destination EgressAuditEvent, timeout time.Duration) (*udpTunnel, error) {
	if p == nil {
		return nil, errors.New("sandbox egress proxy is not configured")
	}
	if timeout <= 0 {
		timeout = egressConnectTimeout
	}
	family, err := rawSockaddrFamily(p.rawAddr)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Socket(family, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open sandbox egress proxy socket: %w", err)
	}
	if errno := connectSockaddr(fd, p.rawAddr, timeout); errno != 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("connect sandbox egress proxy: %w", errno)
	}
	file := os.NewFile(uintptr(fd), "sandbox-init-udp-tunnel")
	conn, err := net.FileConn(file)
	_ = file.Close()
	if err != nil {
		return nil, fmt.Errorf("wrap sandbox egress proxy socket: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := writeStreamAll(conn, p.udpConnectRequest(destination)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write UDP CONNECT request: %w", err)
	}
	reader := bufio.NewReader(conn)
	if err := egress.ReadConnectResponse(reader, egressProxyHeaderLimit); err != nil {
		_ = conn.Close()
		if errors.Is(err, egress.ErrConnectDenied) {
			return nil, errEgressDenied
		}
		return nil, fmt.Errorf("read UDP CONNECT response: %w", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &udpTunnel{conn: conn, reader: reader}, nil
}

// udpConnectRequest renders the proxy CONNECT request for a UDP tunnel. The
// shared request builder supplies the destination, credential, and attribution
// headers; the transport negotiation header is appended before the final
// blank line because the shared builder predates the transport dimension.
func (p *egressProxyTarget) udpConnectRequest(destination EgressAuditEvent) []byte {
	request := string(p.connectRequest(destination))
	if len(request) < 2 || request[len(request)-2:] != "\r\n" {
		return []byte(request)
	}
	// Drop the terminating empty line; the last header line already ends in
	// CRLF, so appending the transport header and a new empty line is well formed.
	request = request[:len(request)-2] +
		egress.TransportHeader + ": " + egress.TransportHeaderUDP + "\r\n\r\n"
	return []byte(request)
}

func rawSockaddrFamily(raw []byte) (int, error) {
	if len(raw) < 2 {
		return 0, errors.New("sockaddr is shorter than a family field")
	}
	family := int(binary.NativeEndian.Uint16(raw[:2]))
	if family != unix.AF_INET && family != unix.AF_INET6 {
		return 0, fmt.Errorf("sockaddr family %d is not supported", family)
	}
	return family, nil
}

func listenLoopbackUDP(domain int) (*net.UDPConn, error) {
	switch domain {
	case unix.AF_INET:
		return net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	case unix.AF_INET6:
		return net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	default:
		return nil, fmt.Errorf("UDP relay does not support address family %d", domain)
	}
}

// connectRelayUDP pins a loopback UDP socket to the workload socket's source
// address. The kernel then drops datagrams from any other process, so another
// workload socket cannot inject frames into this relay.
func connectRelayUDP(relay *net.UDPConn, source *net.UDPAddr) error {
	unixAddress, err := unixSockaddrFromUDPAddr(source)
	if err != nil {
		return err
	}
	rawConn, err := relay.SyscallConn()
	if err != nil {
		return err
	}
	var connectErr error
	if err := rawConn.Control(func(fd uintptr) {
		connectErr = unix.Connect(int(fd), unixAddress)
	}); err != nil {
		return err
	}
	return connectErr
}

func unixSockaddrFromUDPAddr(address *net.UDPAddr) (unix.Sockaddr, error) {
	if address == nil {
		return nil, errors.New("UDP address is nil")
	}
	if ip4 := address.IP.To4(); ip4 != nil {
		var raw [4]byte
		copy(raw[:], ip4)
		return &unix.SockaddrInet4{Addr: raw, Port: address.Port}, nil
	}
	if ip16 := address.IP.To16(); ip16 != nil {
		var raw [16]byte
		copy(raw[:], ip16)
		return &unix.SockaddrInet6{Addr: raw, Port: address.Port}, nil
	}
	return nil, errors.New("UDP address is not an IP address")
}

func udpAddrFromSockaddr(address unix.Sockaddr) (*net.UDPAddr, bool) {
	switch value := address.(type) {
	case *unix.SockaddrInet4:
		return &net.UDPAddr{IP: net.IP(append([]byte(nil), value.Addr[:]...)), Port: value.Port}, true
	case *unix.SockaddrInet6:
		// Loopback sockets have no scope id; scoped link-local sources are not
		// produced by the redirect and are not supported by the relay.
		return &net.UDPAddr{IP: net.IP(append([]byte(nil), value.Addr[:]...)), Port: value.Port}, true
	default:
		return nil, false
	}
}

// udpSocketBoundOffLoopback reports a socket explicitly bound to a concrete
// non-loopback address. The relay only listens on loopback, so such a socket
// cannot be redirected safely and is refused instead of being rebound.
func udpSocketBoundOffLoopback(fd int) (bool, error) {
	address, err := unix.Getsockname(fd)
	if err != nil {
		return false, err
	}
	local, ok := udpAddrFromSockaddr(address)
	if !ok || local.Port == 0 {
		return false, nil
	}
	if local.IP == nil || local.IP.IsUnspecified() || local.IP.IsLoopback() {
		return false, nil
	}
	return true, nil
}

//nolint:revive // the stream identity, relay and lifecycle hooks are positional at the relay boundary
func newUDPRelayStream(inode uint64, relay *net.UDPConn, tunnel *udpTunnel, idleTimeout time.Duration, relayToTunnel bool, onClose func(*udpRelayStream)) *udpRelayStream {
	stream := &udpRelayStream{
		inode:         inode,
		idleTimeout:   idleTimeout,
		tunnel:        tunnel,
		relay:         relay,
		relayToTunnel: relayToTunnel,
		stopped:       make(chan struct{}),
		done:          make(chan struct{}),
		onClose:       onClose,
	}
	stream.lastActivity.Store(time.Now().UnixNano())
	return stream
}

func (st *udpRelayStream) start() {
	go st.run()
}

func (st *udpRelayStream) run() {
	defer close(st.done)
	results := make(chan struct{}, 2)
	directions := 1
	if st.relayToTunnel {
		directions = 2
		go func() {
			st.workloadToTunnel()
			results <- struct{}{}
		}()
	}
	go func() {
		st.tunnelToWorkload()
		results <- struct{}{}
	}()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		st.watchIdle()
	}()
	// Stop both directions as soon as either side finishes; otherwise the
	// remaining reader would stay blocked until the idle watchdog fires.
	<-results
	st.stop()
	for index := 1; index < directions; index++ {
		<-results
	}
	<-watchDone
	if st.onClose != nil {
		st.onClose(st)
	}
}

func (st *udpRelayStream) stop() {
	st.stopOnce.Do(func() {
		close(st.stopped)
		_ = st.relay.Close()
		_ = st.tunnel.conn.Close()
	})
}

func (st *udpRelayStream) touch() {
	st.lastActivity.Store(time.Now().UnixNano())
}

func (st *udpRelayStream) stoppedClosed() bool {
	select {
	case <-st.stopped:
		return true
	default:
		return false
	}
}

// send writes one framed datagram to the tunnel for an unconnected flow. The
// write is serialized so concurrent senders cannot interleave frame boundaries,
// and a failed write stops the stream so later sends do not reuse a dead tunnel.
func (st *udpRelayStream) send(payload []byte, timeout time.Duration) error {
	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	if st.stoppedClosed() {
		return errUDPRelayClosed
	}
	if err := st.tunnel.conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		st.stop()
		return err
	}
	frame, err := encodeUDPFrame(st.frameBuf, payload)
	if err != nil {
		st.stop()
		return err
	}
	st.frameBuf = frame
	if err := writeStreamAll(st.tunnel.conn, frame); err != nil {
		st.stop()
		return err
	}
	st.touch()
	return nil
}

func (st *udpRelayStream) watchIdle() {
	interval := st.idleTimeout / 4
	if interval > time.Second {
		interval = time.Second
	}
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-st.stopped:
			return
		case now := <-ticker.C:
			if now.Sub(time.Unix(0, st.lastActivity.Load())) >= st.idleTimeout {
				st.stop()
				return
			}
		}
	}
}

// workloadToTunnel forwards datagrams the workload sent to the connected relay
// socket into the daemon tunnel. A datagram larger than the frame protocol's
// limit ends the stream rather than being truncated or silently dropped.
func (st *udpRelayStream) workloadToTunnel() {
	// Keep the datagram buffer and its 4-byte frame header together so each
	// datagram is forwarded in a single tunnel Write.
	buffer := make([]byte, egressUDPFrameHeaderSize+egressUDPDatagramLimit+1)
	for {
		read, err := st.relay.Read(buffer[egressUDPFrameHeaderSize:])
		if err != nil {
			return
		}
		if read > egressUDPDatagramLimit {
			return
		}
		st.touch()
		binary.BigEndian.PutUint32(buffer[:egressUDPFrameHeaderSize], uint32(read))
		st.writeMu.Lock()
		err = st.tunnel.conn.SetWriteDeadline(time.Now().Add(st.idleTimeout))
		if err == nil {
			err = writeStreamAll(st.tunnel.conn, buffer[:egressUDPFrameHeaderSize+read])
		}
		st.writeMu.Unlock()
		if err != nil {
			return
		}
		st.touch()
	}
}

// tunnelToWorkload delivers each framed datagram from the daemon tunnel to the
// connected workload socket through the loopback relay socket.
func (st *udpRelayStream) tunnelToWorkload() {
	scratch := make([]byte, egressUDPDatagramLimit)
	for {
		payload, err := readUDPFrame(st.tunnel.reader, scratch)
		if err != nil {
			return
		}
		st.touch()
		written, err := st.relay.Write(payload)
		if err != nil || written != len(payload) {
			return
		}
		st.touch()
	}
}

func readUDPFrame(reader io.Reader, scratch []byte) ([]byte, error) {
	var header [egressUDPFrameHeaderSize]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length > uint32(egressUDPDatagramLimit) {
		return nil, fmt.Errorf("UDP frame length %d exceeds the %d-byte limit", length, egressUDPDatagramLimit)
	}
	if int(length) > len(scratch) {
		return nil, fmt.Errorf("UDP frame length %d exceeds the %d-byte receive buffer", length, len(scratch))
	}
	if length > 0 {
		if _, err := io.ReadFull(reader, scratch[:length]); err != nil {
			return nil, fmt.Errorf("read a %d-byte UDP frame payload: %w", length, err)
		}
	}
	return scratch[:length], nil
}

func writeUDPFrame(writer io.Writer, payload []byte) error {
	if len(payload) > egressUDPDatagramLimit {
		return fmt.Errorf("UDP datagram of %d bytes exceeds the %d-byte frame limit", len(payload), egressUDPDatagramLimit)
	}
	var header [egressUDPFrameHeaderSize]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	if err := writeStreamAll(writer, header[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	return writeStreamAll(writer, payload)
}

// encodeUDPFrame writes the 4-byte big-endian length header and payload into
// buffer, reusing its capacity when possible. The returned slice aliases
// buffer, so a caller with a buffer capacity of header+datagram forwards one
// datagram in a single Write.
func encodeUDPFrame(buffer, payload []byte) ([]byte, error) {
	if len(payload) > egressUDPDatagramLimit {
		return nil, fmt.Errorf("UDP datagram of %d bytes exceeds the %d-byte frame limit", len(payload), egressUDPDatagramLimit)
	}
	need := egressUDPFrameHeaderSize + len(payload)
	if cap(buffer) < need {
		buffer = make([]byte, need)
	} else {
		buffer = buffer[:need]
	}
	binary.BigEndian.PutUint32(buffer[:egressUDPFrameHeaderSize], uint32(len(payload)))
	copy(buffer[egressUDPFrameHeaderSize:], payload)
	return buffer, nil
}

func writeStreamAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := writer.Write(data)
		if written > 0 {
			data = data[written:]
		}
		if err != nil {
			return err
		}
		if written <= 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func (s *egressSupervisor) ensureUDPStateLocked() {
	if s.udpStreams == nil {
		s.udpStreams = make(map[uint64]*udpRelayStream)
	}
	if s.udpFlows == nil {
		s.udpFlows = make(map[udpFlowKey]*udpFlowSlot)
	}
	if s.udpStarting == nil {
		s.udpStarting = make(map[uint64]int)
	}
}

// reserveUDPStream admits one stream attempt for inode. Reconnecting a socket
// that already owns a stream reuses its slot; a new stream must fit the limit.
// When the limit is reached, streams and unconnected flows whose workload
// socket is gone are pruned before giving up.
func (s *egressSupervisor) reserveUDPStream(inode uint64) (func(), error) {
	for attempt := 0; attempt < 2; attempt++ {
		s.udpMu.Lock()
		if s.udpClosed {
			s.udpMu.Unlock()
			return nil, errUDPRelayClosed
		}
		s.ensureUDPStateLocked()
		if s.udpStreams[inode] != nil {
			s.udpMu.Unlock()
			return func() {}, nil
		}
		limit := s.udpStreamLimit
		if limit <= 0 {
			limit = egressUDPStreamLimit
		}
		if len(s.udpStreams)+len(s.udpFlows)+s.udpStartingTotal < limit {
			s.udpStartingTotal++
			s.udpStarting[inode]++
			s.udpMu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() { s.finishUDPStreamAttempt(inode) })
			}, nil
		}
		s.udpMu.Unlock()
		if attempt == 0 {
			if err := s.pruneUDPStreams(); err != nil {
				return nil, fmt.Errorf("%w: %w", errUDPRelayLimit, err)
			}
			if err := s.pruneUDPFlows(); err != nil {
				return nil, fmt.Errorf("%w: %w", errUDPRelayLimit, err)
			}
		}
	}
	return nil, errUDPRelayLimit
}

func (s *egressSupervisor) finishUDPStreamAttempt(inode uint64) {
	s.udpMu.Lock()
	defer s.udpMu.Unlock()
	if s.udpStarting[inode] > 0 {
		s.udpStarting[inode]--
		if s.udpStarting[inode] == 0 {
			delete(s.udpStarting, inode)
		}
	}
	if s.udpStartingTotal > 0 {
		s.udpStartingTotal--
	}
}

func (s *egressSupervisor) installUDPStream(stream *udpRelayStream) (*udpRelayStream, bool) {
	s.udpMu.Lock()
	defer s.udpMu.Unlock()
	if s.udpClosed {
		return nil, false
	}
	s.ensureUDPStateLocked()
	old := s.udpStreams[stream.inode]
	s.udpStreams[stream.inode] = stream
	return old, true
}

func (s *egressSupervisor) removeUDPStream(inode uint64, stream *udpRelayStream) {
	s.udpMu.Lock()
	if s.udpStreams[inode] == stream {
		delete(s.udpStreams, inode)
	}
	s.udpMu.Unlock()
}

func (s *egressSupervisor) stopUDPStreamForInode(inode uint64) {
	s.udpMu.Lock()
	stream := s.udpStreams[inode]
	if stream != nil {
		delete(s.udpStreams, inode)
	}
	s.udpMu.Unlock()
	if stream != nil {
		stream.stop()
	}
}

func (s *egressSupervisor) stopUDPStreamForFD(fd int) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return
	}
	s.stopUDPStreamForInode(stat.Ino)
}

// forgetSocketDestination removes a socket's source-restoration mapping and
// stops any UDP relay stream for it. Used when a connect is redirected to a
// local destination or after a late relay setup failure.
func (s *egressSupervisor) forgetSocketDestination(fd int) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return
	}
	s.dnsMu.Lock()
	delete(s.dnsSockets, stat.Ino)
	s.dnsMu.Unlock()
	s.stopUDPStreamForInode(stat.Ino)
	s.stopUDPFlowsForInode(stat.Ino)
}

// pruneUDPStreams stops relay streams whose workload socket inode is no longer
// live. It runs outside udpMu because scanning network tables and /proc opens
// files; map entries are rechecked under the lock before removal.
func (s *egressSupervisor) pruneUDPStreams() error {
	s.udpMu.Lock()
	if s.udpClosed || len(s.udpStreams) == 0 {
		s.udpMu.Unlock()
		return nil
	}
	wanted := make(map[uint64]struct{}, len(s.udpStreams))
	streams := make([]*udpRelayStream, 0, len(s.udpStreams))
	for inode, stream := range s.udpStreams {
		wanted[inode] = struct{}{}
		streams = append(streams, stream)
	}
	s.udpMu.Unlock()
	live, err := liveSocketInodes(wanted)
	if err != nil {
		return err
	}
	var dead []*udpRelayStream
	s.udpMu.Lock()
	for _, stream := range streams {
		if _, ok := live[stream.inode]; ok {
			continue
		}
		if s.udpStreams[stream.inode] == stream {
			delete(s.udpStreams, stream.inode)
			dead = append(dead, stream)
		}
	}
	s.udpMu.Unlock()
	for _, stream := range dead {
		stream.stop()
	}
	return nil
}

// closeUDPStreams stops every relay stream and waits for its goroutines. The
// closed flag keeps a concurrent connect handler from installing a stream once
// shutdown has begun; such an attempt fails closed.
func (s *egressSupervisor) closeUDPStreams() {
	s.udpMu.Lock()
	if s.udpClosed {
		s.udpMu.Unlock()
		return
	}
	s.udpClosed = true
	streams := make([]*udpRelayStream, 0, len(s.udpStreams))
	for _, stream := range s.udpStreams {
		streams = append(streams, stream)
	}
	for _, slot := range s.udpFlows {
		if slot.flow != nil && slot.flow.stream != nil {
			streams = append(streams, slot.flow.stream)
		}
	}
	s.udpStreams = make(map[uint64]*udpRelayStream)
	s.udpFlows = make(map[udpFlowKey]*udpFlowSlot)
	s.udpMu.Unlock()
	for _, stream := range streams {
		stream.stop()
	}
	for _, stream := range streams {
		<-stream.done
	}
}
