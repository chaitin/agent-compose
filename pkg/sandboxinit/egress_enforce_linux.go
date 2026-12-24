//go:build linux

package sandboxinit

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/chaitin/agent-compose/pkg/egress"
	"golang.org/x/sys/unix"
)

const (
	// egressConnectTimeout bounds the connect and CONNECT handshake init
	// performs for one mediated connection. The target thread stays blocked in
	// the seccomp notification for that long, so it must stay small.
	egressConnectTimeout = 10 * time.Second
	// egressProxyHeaderLimit bounds the CONNECT response header.
	egressProxyHeaderLimit = 4096
	// egressProxyEnvNames are removed from init's environment in enforce mode
	// after the credential is read, so a workload started later does not inherit
	// the proxy credential.
	egressProxyEnvNames = 6
)

// proxyEnvNames lists the proxy variables in both cases.
var proxyEnvNames = [egressProxyEnvNames]string{
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "no_proxy",
}

// egressProxyTarget is the daemon egress proxy init connects to. The address is
// resolved once at init startup; the credential is held only in this process.
type egressProxyTarget struct {
	rawAddr    []byte
	authority  string
	authHeader string
}

// egressDenied reports a proxy refusal rather than a transport failure.
var errEgressDenied = errors.New("sandbox init egress proxy denied the destination")

// denyErrno is the error a workload sees for a refused mediated connect.
const denyErrno = unix.ECONNREFUSED

func loadEgressProxyTarget() (*egressProxyTarget, error) {
	raw := firstProxyEnv()
	if raw == "" {
		return nil, errors.New("no sandbox proxy credential is present; the daemon did not install the egress proxy for this sandbox")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse sandbox proxy url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("sandbox proxy url has unsupported scheme %q", parsed.Scheme)
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, errors.New("sandbox proxy url has no host")
	}
	port := parsed.Port()
	if port == "" {
		if parsed.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	address, err := net.ResolveTCPAddr("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, fmt.Errorf("resolve sandbox proxy %s: %w", net.JoinHostPort(host, port), err)
	}
	rawAddr, err := sockaddrFromTCPAddr(address)
	if err != nil {
		return nil, err
	}
	authHeader := ""
	if parsed.User != nil {
		password, _ := parsed.User.Password()
		authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(parsed.User.Username()+":"+password))
	}
	target := &egressProxyTarget{
		rawAddr:    rawAddr,
		authority:  net.JoinHostPort(host, port),
		authHeader: authHeader,
	}
	for _, name := range proxyEnvNames {
		_ = os.Unsetenv(name)
	}
	return target, nil
}

func firstProxyEnv() string {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

// buildAddressSets separates sandbox-local addresses (local services, safe to
// reach directly for any socket type) from the daemon network addresses that
// must not be proxied twice. The proxy endpoint itself is matched by host and
// port in isBypassed; an IP-wide bypass here would expose every other service
// on the daemon host to the workload, which is exactly what the outer default
// deny exists to prevent.
func buildAddressSets(proxy *egressProxyTarget) (map[string]struct{}, map[string]struct{}) {
	local := make(map[string]struct{})
	bypass := make(map[string]struct{})
	_ = proxy
	addresses, err := net.InterfaceAddrs()
	if err == nil {
		for _, address := range addresses {
			if ip, _, err := net.ParseCIDR(address.String()); err == nil {
				local[ip.String()] = struct{}{}
				bypass[ip.String()] = struct{}{}
			}
		}
	}
	return local, bypass
}

// handleEnforce is the mediated path: duplicate the target socket, connect it
// to the proxy, perform the CONNECT handshake, and spoof the outcome.
func (s *egressSupervisor) handleEnforce(listenerFD int, request *seccompNotif, sessionID, marker string) {
	event := EgressAuditEvent{
		SandboxID: s.sandboxID,
		SessionID: sessionID,
		Marker:    marker,
		PID:       int(request.PID),
		Binary:    processBinary(int(request.PID)),
	}
	if !notificationIDValid(listenerFD, request.ID) {
		return
	}
	rawAddress, err := readConnectAddress(int(request.PID), request.Data.Args[1], uint32(request.Data.Args[2]))
	if err != nil {
		s.denyConnect(listenerFD, request.ID, event, "cannot read the connect address")
		return
	}
	destination, err := decodeConnectAddress(rawAddress)
	if err != nil {
		s.denyConnect(listenerFD, request.ID, event, "cannot decode the connect address")
		return
	}
	destination.SandboxID = event.SandboxID
	destination.SessionID = event.SessionID
	destination.Marker = event.Marker
	destination.PID = event.PID
	destination.Binary = event.Binary
	event = destination

	targetFD, err := duplicateTargetFD(int(request.PID), int(request.Data.Args[0]))
	if err != nil {
		s.denyConnect(listenerFD, request.ID, event, "cannot duplicate the workload socket")
		return
	}
	defer func() { _ = unix.Close(targetFD) }()

	socketType, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		s.denyConnect(listenerFD, request.ID, event, "cannot read the workload socket type")
		return
	}
	domain, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil {
		s.denyConnect(listenerFD, request.ID, event, "cannot read the workload socket family")
		return
	}
	// reconnect with AF_UNSPEC disconnects a UDP socket (and is rejected by TCP
	// itself). It cannot carry egress, so let the kernel apply its normal
	// semantics, dropping any restoration mapping and relay stream for the
	// socket first.
	if len(rawAddress) >= 2 && binary.NativeEndian.Uint16(rawAddress[:2]) == unix.AF_UNSPEC {
		s.forgetSocketDestination(targetFD)
		replyContinue(listenerFD, request.ID)
		return
	}
	// Every DNS query goes to the sandbox's policy resolver, whatever address
	// the workload was configured with.
	if destination.Port == 53 && s.dns != nil {
		s.redirectToDNS(dnsRedirect{
			listenerFD:     listenerFD,
			id:             request.ID,
			targetFD:       targetFD,
			domain:         domain,
			rawDestination: rawAddress,
			event:          event,
		})
		return
	}
	// Local IPC and sandbox-local services are not egress; they keep working
	// for stream, datagram, and Unix sockets alike. This check runs before the
	// DNS name mapping below so local traffic stays on its direct path.
	if destination.Family == "unix" || s.isLocalDestination(destination) {
		s.connectDirect(listenerFD, request.ID, targetFD, rawAddress, event)
		return
	}
	// A synthetic answer is only meaningful as the name the workload asked
	// for; map it back so the daemon policy is evaluated against the name. An
	// unmapped synthetic address is refused rather than sent anywhere.
	if s.dns != nil {
		if ip := net.ParseIP(destination.Host); ip != nil {
			if hostname, ok := s.dns.hostnameForIP(ip); ok {
				destination.Host = hostname
				event = destination
			} else if s.dns.syntheticIP(ip) {
				s.denyConnect(listenerFD, request.ID, event, "synthetic DNS address is not mapped to a name")
				return
			}
		}
	}
	if socketType == unix.SOCK_DGRAM {
		// Connected UDP is mediated through a daemon UDP tunnel; the daemon
		// still makes the policy decision. A bypassed endpoint other than a
		// local destination keeps its previous refusal.
		if s.isBypassed(destination) {
			s.denyConnect(listenerFD, request.ID, event, "UDP L4 egress to a bypassed endpoint is not mediated")
			return
		}
		s.mediateUDPConnect(listenerFD, request.ID, targetFD, domain, rawAddress, destination, event)
		return
	}
	if socketType != unix.SOCK_STREAM {
		s.denyConnect(listenerFD, request.ID, event, "datagram egress is not mediated")
		return
	}
	// The proxy itself is reached directly by its configured address, not by
	// the synthetic address the workload resolved for its hostname.
	if s.proxy != nil && s.isProxyEndpoint(destination) {
		s.connectDirect(listenerFD, request.ID, targetFD, s.proxy.rawAddr, event)
		return
	}
	if s.isBypassed(destination) {
		s.connectDirect(listenerFD, request.ID, targetFD, rawAddress, event)
		return
	}
	s.mediateConnect(listenerFD, request.ID, targetFD, domain, destination, event)
}

func (s *egressSupervisor) isBypassed(destination EgressAuditEvent) bool {
	if s.isLocalDestination(destination) {
		return true
	}
	if s.isProxyEndpoint(destination) {
		return true
	}
	return s.ipInSet(destination.Host, s.bypassIPs)
}

// isProxyEndpoint reports whether destination names the daemon proxy itself,
// either by its resolved address or by the hostname it was configured with.
func (s *egressSupervisor) isProxyEndpoint(destination EgressAuditEvent) bool {
	if s.proxyHost != "" && destination.Host == s.proxyHost && destination.Port == s.proxyPort {
		return true
	}
	return s.proxy != nil && s.proxy.authority != "" &&
		strings.EqualFold(net.JoinHostPort(destination.Host, strconv.Itoa(destination.Port)), s.proxy.authority)
}

// isLocalDestination reports a sandbox-local address: loopback or one of the
// sandbox's own interfaces. Local traffic never leaves the sandbox, so it is
// not subject to egress policy.
func (s *egressSupervisor) isLocalDestination(destination EgressAuditEvent) bool {
	if destination.Family == "unix" {
		return true
	}
	if ip := net.ParseIP(destination.Host); ip != nil && ip.IsLoopback() {
		return true
	}
	return s.ipInSet(destination.Host, s.localIPs)
}

func (s *egressSupervisor) ipInSet(host string, set map[string]struct{}) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	_, ok := set[ip.String()]
	return ok
}

// connectDirect connects the duplicated socket to the address the workload
// supplied. It is used for local destinations and the proxy itself.
func (s *egressSupervisor) connectDirect(listenerFD int, id uint64, targetFD int, rawAddress []byte, event EgressAuditEvent) {
	if errno := connectSockaddr(targetFD, rawAddress, s.connectTimeout); errno != 0 {
		event.Decision = "deny"
		event.Reason = fmt.Sprintf("direct connect failed: %v", errno)
		s.recordAudit(event)
		replyConnect(listenerFD, id, errno)
		return
	}
	s.forgetSocketDestination(targetFD)
	event.Decision = "allow"
	event.Reason = "bypass"
	s.recordAudit(event)
	replyConnect(listenerFD, id, 0)
}

// redirectToDNS connects the duplicated socket to the local policy resolver,
// keeping the workload's own DNS wire format intact for UDP and TCP alike.
type dnsRedirect struct {
	listenerFD     int
	id             uint64
	targetFD       int
	domain         int
	rawDestination []byte
	event          EgressAuditEvent
}

func (s *egressSupervisor) redirectToDNS(redirect dnsRedirect) {
	listenerFD := redirect.listenerFD
	id := redirect.id
	targetFD := redirect.targetFD
	event := redirect.event
	rawAddress := s.dns.rawAddrForDomain(redirect.domain)
	if rawAddress == nil {
		s.denyConnect(listenerFD, id, event, "no sandbox DNS resolver for this address family")
		return
	}
	if err := s.rememberDNSSocket(targetFD, redirect.rawDestination); err != nil {
		s.denyConnect(listenerFD, id, event, fmt.Sprintf("cannot retain the DNS socket identity: %v", err))
		return
	}
	if errno := connectSockaddr(targetFD, rawAddress, s.connectTimeout); errno != 0 {
		event.Decision = "deny"
		event.Reason = fmt.Sprintf("connect to the sandbox DNS resolver failed: %v", errno)
		s.recordAudit(event)
		replyConnect(listenerFD, id, errno)
		return
	}
	// A socket reconnecting from a UDP relay to the policy resolver keeps the
	// new DNS mapping but must stop its previous relay stream.
	s.stopUDPStreamForFD(targetFD)
	s.clearUDPFlowsForFD(targetFD)
	event.Decision = "allow"
	event.Reason = "dns-stub"
	s.recordAudit(event)
	replyConnect(listenerFD, id, 0)
}

// mediateConnect redirects one TCP connection either to the independent
// supervisor (when the workload has no external interface) or through the
// daemon egress proxy directly (legacy strict-network mode).
//
//nolint:revive // the seccomp notification payload is intentionally positional
func (s *egressSupervisor) mediateConnect(listenerFD int, id uint64, targetFD, domain int, destination EgressAuditEvent, event EgressAuditEvent) {
	if s.relay != nil {
		s.relayConnect(listenerFD, id, targetFD, domain, destination, event)
		return
	}
	if s.proxy == nil {
		s.denyConnect(listenerFD, id, event, "no sandbox egress proxy is configured")
		return
	}
	if errno := connectSockaddr(targetFD, s.proxy.rawAddr, s.connectTimeout); errno != 0 {
		s.denyConnect(listenerFD, id, event, "sandbox egress proxy is unreachable")
		return
	}
	if err := s.proxy.handshake(targetFD, destination, s.connectTimeout); err != nil {
		reason := "sandbox egress proxy handshake failed"
		if errors.Is(err, errEgressDenied) {
			reason = "sandbox egress proxy denied the destination"
		}
		s.denyConnect(listenerFD, id, event, reason)
		return
	}
	event.Decision = "allow"
	event.Reason = "proxied"
	s.recordAudit(event)
	replyConnect(listenerFD, id, 0)
}

func (s *egressSupervisor) denyConnect(listenerFD int, id uint64, event EgressAuditEvent, reason string) {
	event.Decision = "deny"
	event.Reason = reason
	s.recordAudit(event)
	replyConnect(listenerFD, id, denyErrno)
}

// handshake writes the CONNECT request and classifies the proxy response.
func (p *egressProxyTarget) handshake(fd int, destination EgressAuditEvent, timeout time.Duration) error {
	request := p.connectRequest(destination, egress.TransportTCP)
	if err := writeAll(fd, request, timeout); err != nil {
		return fmt.Errorf("write CONNECT request: %w", err)
	}
	header, err := readHeader(fd, timeout)
	if err != nil {
		return fmt.Errorf("read CONNECT response: %w", err)
	}
	if err := egress.ClassifyConnectResponse(string(header)); err != nil {
		if errors.Is(err, egress.ErrConnectDenied) {
			return errEgressDenied
		}
		return err
	}
	return nil
}

func (p *egressProxyTarget) connectRequest(destination EgressAuditEvent, transport egress.Transport) []byte {
	return egress.BuildConnectRequest(egress.ConnectRequest{
		Authority:  net.JoinHostPort(destination.Host, strconv.Itoa(destination.Port)),
		AuthHeader: p.authHeader,
		SandboxID:  destination.SandboxID,
		SessionID:  destination.SessionID,
		Marker:     destination.Marker,
		PID:        destination.PID,
		Binary:     destination.Binary,
		Transport:  transport,
	})
}

// duplicateTargetFD duplicates the workload's socket with pidfd_getfd, which is
// why init needs CAP_SYS_PTRACE inside Docker and Kubernetes sandboxes.
func duplicateTargetFD(pid, targetFD int) (int, error) {
	if pid <= 0 || targetFD < 0 {
		return -1, errors.New("invalid pid or file descriptor")
	}
	tgid := threadGroupID(pid)
	pidfd, err := unix.PidfdOpen(tgid, 0)
	if err != nil {
		return -1, fmt.Errorf("open pidfd for %d (thread %d): %w", tgid, pid, err)
	}
	defer func() { _ = unix.Close(pidfd) }()
	fd, err := unix.PidfdGetfd(pidfd, targetFD, 0)
	if err != nil {
		return -1, fmt.Errorf("pidfd_getfd(%d, %d): %w", tgid, targetFD, err)
	}
	unix.CloseOnExec(fd)
	return fd, nil
}

// processBinary returns the absolute executable path of a process, read from
// /proc/<pid>/exe. The kernel appends " (deleted)" when the executable was
// replaced after the process started; the suffix is stripped so the reported
// path is the one the process is actually running. A path that cannot be read,
// is not absolute, or contains a line break is reported as empty: a binary
// policy must fail closed for an attribution init could not establish.
func processBinary(pid int) string {
	if pid <= 0 {
		return ""
	}
	target, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return ""
	}
	target = strings.TrimSuffix(target, " (deleted)")
	if target == "" || !strings.HasPrefix(target, "/") || strings.ContainsAny(target, "\r\n") {
		return ""
	}
	return target
}

// attributeBinary fills the executable attribution for a decision or tunnel
// handshake that needs it. It is lazy so datagram hot paths that only continue
// the kernel call or reuse an established flow never read /proc/<pid>/exe.
func (s *egressSupervisor) attributeBinary(event *EgressAuditEvent) {
	if event.Binary == "" && event.PID > 0 {
		event.Binary = processBinary(event.PID)
	}
}

// recordAudit records one audit event after resolving the process binary on
// demand. Callers on per-datagram paths invoke it only for denials, partial
// sends, errors, or new-flow decisions rather than every datagram.
func (s *egressSupervisor) recordAudit(event EgressAuditEvent) {
	s.attributeBinary(&event)
	s.record(event)
}

// threadGroupID maps a seccomp notification's thread ID to its thread-group
// leader. The notification reports the thread that executed connect, which for
// pooled runtimes is usually not the leader, and pidfd_open only accepts the
// leader unless the newer PIDFD_THREAD flag is supported. The fd table is
// shared by the whole thread group, so any live thread resolves the same file
// description.
func threadGroupID(pid int) int {
	if pid <= 0 {
		return pid
	}
	status, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return pid
	}
	for _, line := range strings.Split(string(status), "\n") {
		if !strings.HasPrefix(line, "Tgid:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return pid
		}
		tgid, err := strconv.Atoi(fields[1])
		if err != nil || tgid <= 0 {
			return pid
		}
		return tgid
	}
	return pid
}

// connectSockaddr connects fd to a raw sockaddr. A non-blocking socket returns
// EINPROGRESS; the final result is read from SO_ERROR after polling.
func connectSockaddr(fd int, address []byte, timeout time.Duration) unix.Errno {
	if len(address) < 2 {
		return unix.EINVAL
	}
	errno := rawConnect(fd, address)
	if errno == 0 {
		return 0
	}
	if errno != unix.EINPROGRESS {
		return errno
	}
	if err := waitFD(fd, unix.POLLOUT, timeout); err != nil {
		return unix.ETIMEDOUT
	}
	soError, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
	if err != nil {
		return unix.EIO
	}
	return unix.Errno(soError)
}

func rawConnect(fd int, address []byte) unix.Errno {
	if len(address) == 0 {
		return unix.EINVAL
	}
	_, _, errno := unix.Syscall(unix.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&address[0])), uintptr(len(address)))
	return unix.Errno(errno)
}

// replyConnect spoofs the result of the intercepted connect. A zero errno is a
// successful connect; a non-zero one becomes -errno in the target.
func replyConnect(listenerFD int, id uint64, errno unix.Errno) {
	response := seccompNotifResp{ID: id}
	if errno != 0 {
		response.Error = -int32(errno)
	}
	_ = ioctlNotifSend(listenerFD, &response)
}

func waitFD(fd int, events int16, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return os.ErrDeadlineExceeded
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: events}}
		count, err := unix.Poll(fds, int(remaining/time.Millisecond)+1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return err
		}
		if count == 0 {
			return os.ErrDeadlineExceeded
		}
		if fds[0].Revents&(events|unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return nil
		}
	}
}

func writeAll(fd int, data []byte, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for len(data) > 0 {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return os.ErrDeadlineExceeded
		}
		if err := waitFD(fd, unix.POLLOUT, remaining); err != nil {
			return err
		}
		written, err := unix.Write(fd, data)
		if written > 0 {
			data = data[written:]
		}
		if err == nil || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
	return nil
}

func readHeader(fd int, timeout time.Duration) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	buffer := make([]byte, 0, 256)
	one := make([]byte, 1)
	for {
		if len(buffer) > egressProxyHeaderLimit {
			return nil, errors.New("CONNECT response header is too large")
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, os.ErrDeadlineExceeded
		}
		if err := waitFD(fd, unix.POLLIN, remaining); err != nil {
			return nil, err
		}
		read, err := unix.Read(fd, one)
		if read == 1 {
			buffer = append(buffer, one[0])
			if bytes.HasSuffix(buffer, []byte("\r\n\r\n")) {
				return buffer, nil
			}
			continue
		}
		if err == nil && read == 0 {
			return nil, errors.New("proxy closed the connection during CONNECT")
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
			continue
		}
		return nil, err
	}
}

func sockaddrFromTCPAddr(address *net.TCPAddr) ([]byte, error) {
	if ip4 := address.IP.To4(); ip4 != nil {
		buffer := make([]byte, 16)
		binary.NativeEndian.PutUint16(buffer[0:2], unix.AF_INET)
		binary.BigEndian.PutUint16(buffer[2:4], uint16(address.Port))
		copy(buffer[4:8], ip4)
		return buffer, nil
	}
	ip16 := address.IP.To16()
	if ip16 == nil {
		return nil, errors.New("sandbox proxy address is not an IP")
	}
	buffer := make([]byte, 28)
	binary.NativeEndian.PutUint16(buffer[0:2], unix.AF_INET6)
	binary.BigEndian.PutUint16(buffer[2:4], uint16(address.Port))
	copy(buffer[8:24], ip16)
	return buffer, nil
}

func tcpAddrFromSockaddr(raw []byte) (*net.TCPAddr, bool) {
	if len(raw) < 8 {
		return nil, false
	}
	switch binary.NativeEndian.Uint16(raw[0:2]) {
	case unix.AF_INET:
		return &net.TCPAddr{IP: net.IP(raw[4:8]), Port: int(binary.BigEndian.Uint16(raw[2:4]))}, true
	case unix.AF_INET6:
		if len(raw) < 24 {
			return nil, false
		}
		return &net.TCPAddr{IP: net.IP(raw[8:24]), Port: int(binary.BigEndian.Uint16(raw[2:4]))}, true
	default:
		return nil, false
	}
}

// egressDatagramLimit bounds one emulated datagram DNS message.
const egressDatagramLimit = 64 * 1024

// targetMsghdr mirrors the 64-bit Linux struct msghdr. Only the fields the
// supervisor needs to identify an unconnected datagram destination and its
// payload are read.
type targetMsghdr struct {
	Name       uint64
	Namelen    uint32
	_          uint32
	Iov        uint64
	Iovlen     uint64
	Control    uint64
	Controllen uint64
	Flags      int32
	_          int32
}

// handleEnforceDatagram mediates sendto/sendmsg. Messages without a destination
// and local destinations are continued unchanged; a datagram to port 53 is sent
// to the policy DNS from the duplicated workload socket, whose response arrives
// in the workload's own socket queue. An explicit external destination on a UDP
// socket instead feeds a per-(socket, destination) unconnected L4 flow through
// the daemon tunnel. Named sendmsg control data is limited to ECN (validated
// and dropped) and UDP GSO (split into datagrams over that same flow); every
// other ancillary message is refused fail-closed.
//
//nolint:funlen // syscall argument decoding is clearer in one dispatch
func (s *egressSupervisor) handleEnforceDatagram(listenerFD int, request *seccompNotif, sessionID, marker string) {
	event := EgressAuditEvent{
		SandboxID: s.sandboxID,
		SessionID: sessionID,
		Marker:    marker,
		PID:       int(request.PID),
	}
	if !notificationIDValid(listenerFD, request.ID) {
		return
	}
	pid := int(request.PID)
	nr := int32(request.Data.NR)
	var (
		destination    EgressAuditEvent
		rawDestination []byte
		payload        []byte
		control        udpControl
		flags          int
		spoofLen       int
	)
	switch nr {
	case int32(unix.SYS_SENDTO):
		flags = int(request.Data.Args[3])
		destPointer := request.Data.Args[4]
		destLength := uint32(request.Data.Args[5])
		if destPointer == 0 || destLength == 0 {
			// MSG_FASTOPEN without a complete destination cannot initiate a
			// stream connection, but refuse the ambiguous shape fail-closed.
			if flags&unix.MSG_FASTOPEN != 0 && destPointer != 0 {
				s.denyDatagram(listenerFD, request.ID, event, "MSG_FASTOPEN is not mediated")
				return
			}
			replyContinue(listenerFD, request.ID)
			return
		}
		var err error
		rawDestination, err = readConnectAddress(pid, destPointer, destLength)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot read the sendto destination")
			return
		}
		destination, err = decodeConnectAddress(rawDestination)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot decode the sendto destination")
			return
		}
		event = withEgressAttribution(destination, event)
		// MSG_FASTOPEN on a stream socket is a connect replacement: letting the
		// kernel run it would bypass connect mediation (notably to TCP port 53,
		// whose branch below would otherwise continue non-datagram sockets).
		if flags&unix.MSG_FASTOPEN != 0 {
			s.denyDatagram(listenerFD, request.ID, event, "MSG_FASTOPEN is not mediated")
			return
		}
		payload, err = readTargetMemoryBytes(pid, request.Data.Args[1], int(request.Data.Args[2]))
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot read the datagram payload")
			return
		}
		spoofLen = len(payload)
	case int32(unix.SYS_SENDMSG):
		flags = int(request.Data.Args[2])
		message, err := readTargetMsghdr(pid, request.Data.Args[1])
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot read the sendmsg header")
			return
		}
		if message.Name == 0 || message.Namelen == 0 {
			if message.Name != 0 && flags&unix.MSG_FASTOPEN != 0 {
				s.denyDatagram(listenerFD, request.ID, event, "MSG_FASTOPEN is not mediated")
				return
			}
			// A connected sendmsg is already pointed at the policy DNS or the
			// mediated relay by its connect, and intercepting every stream
			// sendmsg would add an upcall per write.
			replyContinue(listenerFD, request.ID)
			return
		}
		rawDestination, err = readConnectAddress(pid, message.Name, message.Namelen)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot read the sendmsg destination")
			return
		}
		destination, err = decodeConnectAddress(rawDestination)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot decode the sendmsg destination")
			return
		}
		event = withEgressAttribution(destination, event)
		if flags&unix.MSG_FASTOPEN != 0 {
			s.denyDatagram(listenerFD, request.ID, event, "MSG_FASTOPEN is not mediated")
			return
		}
		if message.Controllen > 0 {
			controlBytes, err := readSendmsgControl(pid, message.Control, message.Controllen)
			if err != nil {
				s.denyDatagram(listenerFD, request.ID, event, controlDenialReason(err))
				return
			}
			control, err = parseUDPControl(controlBytes)
			if err != nil {
				s.denyDatagram(listenerFD, request.ID, event, controlDenialReason(err))
				return
			}
		}
		payload, err = readTargetIovecs(pid, message.Iov, message.Iovlen)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot read the sendmsg payload")
			return
		}
		spoofLen = len(payload)
	default:
		replyContinue(listenerFD, request.ID)
		return
	}
	destination = event
	if destination.Family == "unix" || s.isLocalDestination(destination) {
		replyContinue(listenerFD, request.ID)
		return
	}
	s.mediateUnconnectedDatagram(listenerFD, request.ID, pid, int(request.Data.Args[0]), destination, rawDestination, payload, control, spoofLen)
}

func withEgressAttribution(destination, base EgressAuditEvent) EgressAuditEvent {
	destination.SandboxID = base.SandboxID
	destination.SessionID = base.SessionID
	destination.Marker = base.Marker
	destination.PID = base.PID
	destination.Binary = base.Binary
	return destination
}

// mediateUnconnectedDatagram decides one explicit-destination UDP datagram:
// port 53 keeps the policy DNS path, a bypassed endpoint stays refused, and
// every other external destination uses a flow through the daemon tunnel.
//
//nolint:revive // the notification, destination and datagram payload are positional at the syscall boundary
func (s *egressSupervisor) mediateUnconnectedDatagram(listenerFD int, id uint64, pid, workloadFD int, destination EgressAuditEvent, rawDestination, payload []byte, control udpControl, spoofLen int) {
	if destination.Port == 53 {
		if s.dns == nil {
			s.denyDatagram(listenerFD, id, destination, "unconnected UDP DNS egress is not mediated")
			return
		}
		s.mediateUnconnectedDNS(listenerFD, id, pid, workloadFD, destination, rawDestination, payload, control, spoofLen)
		return
	}
	target := destination
	if s.dns != nil {
		if ip := net.ParseIP(destination.Host); ip != nil {
			if hostname, ok := s.dns.hostnameForIP(ip); ok {
				destination.Host = hostname
			} else if s.dns.syntheticIP(ip) {
				s.denyDatagram(listenerFD, id, destination, "synthetic DNS address is not mapped to a name")
				return
			}
		}
	}
	if s.isBypassed(destination) {
		s.denyDatagram(listenerFD, id, destination, "UDP L4 egress to a bypassed endpoint is not mediated")
		return
	}
	targetFD, err := duplicateTargetFD(pid, workloadFD)
	if err != nil {
		s.denyDatagram(listenerFD, id, destination, "cannot duplicate the workload socket")
		return
	}
	defer func() { _ = unix.Close(targetFD) }()
	socketType, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		s.denyDatagram(listenerFD, id, destination, "cannot read the workload socket type")
		return
	}
	if socketType != unix.SOCK_DGRAM {
		// MSG_FASTOPEN was already refused above. Any other socket type with an
		// explicit external destination (raw sockets in particular) has no
		// mediated representation, so refuse it fail-closed instead of handing
		// the call to the kernel.
		s.denyDatagram(listenerFD, id, destination, "unconnected UDP L4 egress requires a UDP datagram socket")
		return
	}
	domain, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil {
		s.denyDatagram(listenerFD, id, destination, "cannot read the workload socket family")
		return
	}
	if domain != unix.AF_INET && domain != unix.AF_INET6 {
		s.denyDatagram(listenerFD, id, destination, "unconnected UDP L4 egress requires an IPv4 or IPv6 socket")
		return
	}
	if (target.Family == "inet") != (domain == unix.AF_INET) {
		s.denyDatagram(listenerFD, id, destination, "UDP destination address family does not match the socket")
		return
	}
	if err := validateUDPControlForDestination(control, domain, target); err != nil {
		s.denyDatagram(listenerFD, id, destination, controlDenialReason(err))
		return
	}
	if control.hasGSO() {
		if _, err := udpGSOSegments(payload, control.gsoSize); err != nil {
			s.denyDatagram(listenerFD, id, destination, controlDenialReason(err))
			return
		}
	}
	protocol, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_PROTOCOL)
	if err != nil || protocol != unix.IPPROTO_UDP {
		s.denyDatagram(listenerFD, id, destination, "unconnected UDP L4 egress requires a UDP socket")
		return
	}
	if s.mediateConnectedDatagram(listenerFD, id, targetFD, destination, rawDestination, payload, control, spoofLen) {
		return
	}
	keyDestination, ok := udpFlowDestinationKey(domain, target)
	if !ok {
		s.denyDatagram(listenerFD, id, destination, "UDP destination is not a usable IPv4 or IPv6 endpoint")
		return
	}
	inode, cookie, err := dnsSocketIdentity(targetFD)
	if err != nil {
		s.denyDatagram(listenerFD, id, destination, "cannot identify the workload UDP socket")
		return
	}
	key := udpFlowKey{inode: inode, destination: keyDestination}
	flow, created, reason, err := s.acquireUDPFlow(targetFD, domain, rawDestination, destination, key, inode, cookie)
	if flow == nil {
		if err == nil {
			err = errors.New("UDP flow setup failed")
		}
		if s.logger != nil {
			s.logger.Debug("sandbox init unconnected UDP flow failed",
				"sandbox_id", s.sandboxID, "host", destination.Host, "port", destination.Port, "reason", reason, "error", err)
		}
		s.denyDatagram(listenerFD, id, destination, reason)
		return
	}
	if created {
		allowed := flow.destination
		allowed.Decision = "allow"
		allowed.Reason = "udp-l4-proxy"
		s.recordAudit(allowed)
	}
	timeout := s.connectTimeout
	if timeout <= 0 {
		timeout = egressConnectTimeout
	}
	sent, err := sendUDPControlPayload(flow, payload, control, timeout)
	if err != nil {
		if errors.Is(err, errUDPControlInvalidGSO) {
			s.denyDatagram(listenerFD, id, destination, controlDenialReason(err))
			return
		}
		flow.stream.stop()
		if sent == 0 {
			s.denyDatagram(listenerFD, id, destination, "sandbox UDP relay tunnel send failed")
			return
		}
		partial := destination
		partial.Decision = "deny"
		partial.Reason = "sandbox UDP relay tunnel send failed after partial delivery"
		s.recordAudit(partial)
		_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: id, Val: int64(sent)})
		return
	}
	_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: id, Val: int64(spoofLen)})
}

// mediateConnectedDatagram handles sendto/sendmsg with an explicit destination
// on a socket already connected to a mediated UDP relay. Sending to the same
// original destination from a connected socket must still traverse the existing
// tunnel; continuing the syscall would override the connection and reach the
// external destination directly.
//
//nolint:revive // the notification, destination and datagram payload are positional at the syscall boundary
func (s *egressSupervisor) mediateConnectedDatagram(listenerFD int, id uint64, targetFD int, destination EgressAuditEvent, rawDestination, payload []byte, control udpControl, spoofLen int) bool {
	actualPeer, err := unix.Getpeername(targetFD)
	if err != nil {
		return false
	}
	original, expectedPeer, err := s.socketDestination(targetFD)
	if err != nil || len(original) == 0 || len(expectedPeer) == 0 {
		return false
	}
	if !matchesExpectedPeer(expectedPeer, rawDNSReplySource(actualPeer)) {
		return false
	}
	if !sameUDPDestinationBytes(original, rawDestination) {
		return false
	}
	timeout := s.connectTimeout
	if timeout <= 0 {
		timeout = egressConnectTimeout
	}
	sent, err := sendUDPControlToFD(targetFD, expectedPeer, payload, control, timeout)
	if err != nil {
		if errors.Is(err, errUDPControlInvalidGSO) {
			s.denyDatagram(listenerFD, id, destination, controlDenialReason(err))
			return true
		}
		if sent == 0 {
			s.denyDatagram(listenerFD, id, destination, fmt.Sprintf("send through the sandbox UDP relay failed: %v", err))
			return true
		}
		partial := destination
		partial.Decision = "deny"
		partial.Reason = "send through the sandbox UDP relay failed after partial delivery"
		s.recordAudit(partial)
		_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: id, Val: int64(sent)})
		return true
	}
	_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: id, Val: int64(spoofLen)})
	return true
}

func controlDenialReason(err error) string {
	switch {
	case errors.Is(err, errUDPControlUnknown):
		return "sendmsg with ancillary data is not mediated"
	case errors.Is(err, errUDPControlTooLarge):
		return "sendmsg control data is too large to mediate"
	case errors.Is(err, errUDPControlECNFamily):
		return "sendmsg ECN control data does not match the socket family"
	case errors.Is(err, errUDPControlInvalidGSO), errors.Is(err, errUDPControlMalformed):
		return "sendmsg control data is not mediated: " + err.Error()
	default:
		return "sendmsg control data is not mediated"
	}
}

func sameUDPDestinationBytes(first, second []byte) bool {
	firstAddress, firstErr := decodeConnectAddress(first)
	secondAddress, secondErr := decodeConnectAddress(second)
	if firstErr != nil || secondErr != nil {
		return false
	}
	if firstAddress.Family != secondAddress.Family || firstAddress.Port != secondAddress.Port {
		return false
	}
	firstIP := net.ParseIP(firstAddress.Host)
	secondIP := net.ParseIP(secondAddress.Host)
	return firstIP != nil && secondIP != nil && firstIP.Equal(secondIP)
}

// mediateUnconnectedDNS sends one unconnected DNS datagram from the duplicated
// workload socket to the policy resolver and leaves the reply in the socket's
// queue, where receive interception restores the original nameserver address.
//
//nolint:revive // the notification, destination and datagram payload are positional at the syscall boundary
func (s *egressSupervisor) mediateUnconnectedDNS(listenerFD int, id uint64, pid, workloadFD int, event EgressAuditEvent, rawDestination, payload []byte, control udpControl, spoofLen int) {
	targetFD, err := duplicateTargetFD(pid, workloadFD)
	if err != nil {
		s.denyDatagram(listenerFD, id, event, "cannot duplicate the workload socket")
		return
	}
	defer func() { _ = unix.Close(targetFD) }()
	socketType, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		s.denyDatagram(listenerFD, id, event, "cannot read the workload socket type")
		return
	}
	if socketType != unix.SOCK_DGRAM {
		// MSG_FASTOPEN was already refused above. An explicit external
		// destination on any other socket type has no mediated representation.
		s.denyDatagram(listenerFD, id, event, "unconnected UDP DNS egress requires a UDP datagram socket")
		return
	}
	domain, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil {
		s.denyDatagram(listenerFD, id, event, "cannot read the workload socket family")
		return
	}
	if err := validateUDPControlForDestination(control, domain, event); err != nil {
		s.denyDatagram(listenerFD, id, event, controlDenialReason(err))
		return
	}
	if control.hasGSO() {
		s.denyDatagram(listenerFD, id, event, "unconnected UDP GSO DNS egress is not mediated")
		return
	}
	stubAddress := s.dns.rawAddrForDomain(domain)
	if err := s.rememberDNSPacket(targetFD, rawDestination, domain); err != nil {
		s.denyDatagram(listenerFD, id, event, fmt.Sprintf("cannot retain the DNS socket identity: %v", err))
		return
	}
	if errno := sendDatagram(targetFD, payload, stubAddress, s.connectTimeout); errno != 0 {
		event.Decision = "deny"
		event.Reason = fmt.Sprintf("send to the sandbox DNS resolver failed: %v", errno)
		s.recordAudit(event)
		replyConnect(listenerFD, id, errno)
		return
	}
	event.Decision = "allow"
	event.Reason = "dns-stub-datagram"
	s.recordAudit(event)
	_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: id, Val: int64(spoofLen)})
}

func (s *egressSupervisor) denyDatagram(listenerFD int, id uint64, event EgressAuditEvent, reason string) {
	event.Decision = "deny"
	event.Reason = reason
	s.recordAudit(event)
	replyConnect(listenerFD, id, denyErrno)
}

func replyContinue(listenerFD int, id uint64) {
	_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: id, Flags: seccompUserNotifContinue})
}

func readTargetMemoryBytes(pid int, address uint64, length int) ([]byte, error) {
	if length < 0 || length > egressDatagramLimit {
		return nil, fmt.Errorf("datagram length %d is out of range", length)
	}
	if length == 0 {
		return nil, nil
	}
	buffer := make([]byte, length)
	if err := readTargetMemory(pid, address, buffer); err != nil {
		return nil, err
	}
	return buffer, nil
}

func readTargetMsghdr(pid int, address uint64) (targetMsghdr, error) {
	var message targetMsghdr
	buffer := make([]byte, unsafe.Sizeof(message))
	if err := readTargetMemory(pid, address, buffer); err != nil {
		return targetMsghdr{}, err
	}
	message.Name = binary.NativeEndian.Uint64(buffer[0:8])
	message.Namelen = binary.NativeEndian.Uint32(buffer[8:12])
	message.Iov = binary.NativeEndian.Uint64(buffer[16:24])
	message.Iovlen = binary.NativeEndian.Uint64(buffer[24:32])
	message.Control = binary.NativeEndian.Uint64(buffer[32:40])
	message.Controllen = binary.NativeEndian.Uint64(buffer[40:48])
	return message, nil
}

func readTargetIovecs(pid int, address uint64, count uint64) ([]byte, error) {
	if count == 0 || count > 64 {
		return nil, fmt.Errorf("datagram iovec count %d is out of range", count)
	}
	descriptors := make([]byte, int(count)*16)
	if err := readTargetMemory(pid, address, descriptors); err != nil {
		return nil, err
	}
	payload := make([]byte, 0, 512)
	for index := uint64(0); index < count; index++ {
		base := binary.NativeEndian.Uint64(descriptors[index*16 : index*16+8])
		length := binary.NativeEndian.Uint64(descriptors[index*16+8 : index*16+16])
		if length == 0 {
			continue
		}
		if length > egressDatagramLimit || len(payload)+int(length) > egressDatagramLimit {
			return nil, fmt.Errorf("datagram payload exceeds %d bytes", egressDatagramLimit)
		}
		part, err := readTargetMemoryBytes(pid, base, int(length))
		if err != nil {
			return nil, err
		}
		payload = append(payload, part...)
	}
	return payload, nil
}

// sendDatagram sends payload from fd to a raw sockaddr. A non-blocking socket
// may return EAGAIN before the resolver is writable.
func sendDatagram(fd int, payload, address []byte, timeout time.Duration) unix.Errno {
	if len(address) < 2 {
		return unix.EINVAL
	}
	if len(payload) == 0 {
		return 0
	}
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return unix.ETIMEDOUT
		}
		if err := waitFD(fd, unix.POLLOUT, remaining); err != nil {
			return unix.ETIMEDOUT
		}
		_, _, errno := unix.Syscall6(unix.SYS_SENDTO, uintptr(fd), uintptr(unsafe.Pointer(&payload[0])), uintptr(len(payload)), 0, uintptr(unsafe.Pointer(&address[0])), uintptr(len(address)))
		switch unix.Errno(errno) {
		case 0:
			return 0
		case unix.EAGAIN, unix.EINTR:
			continue
		default:
			return unix.Errno(errno)
		}
	}
}

// handleEnforceRecvfrom restores the original destination on a response
// delivered to a mapped connected UDP socket: the configured nameserver on a
// redirected DNS socket, or the tunnel destination on a relayed socket. A
// client such as c-ares verifies the response source and would otherwise reject
// every answer because the socket was redirected to the loopback stub/relay.
func (s *egressSupervisor) handleEnforceRecvfrom(listenerFD int, request *seccompNotif, sessionID, marker string) {
	pid := int(request.PID)
	targetFD := int(request.Data.Args[0])
	duplicate, err := duplicateTargetFD(pid, targetFD)
	if err != nil {
		replyContinue(listenerFD, request.ID)
		return
	}
	defer func() { _ = unix.Close(duplicate) }()
	mapping, ok, err := s.socketReplyMapping(duplicate)
	if err != nil {
		replyConnect(listenerFD, request.ID, errnoFromError(err))
		return
	}
	if !ok || mapping.empty() {
		replyContinue(listenerFD, request.ID)
		return
	}
	length := int(request.Data.Args[2])
	if length <= 0 {
		replyContinue(listenerFD, request.ID)
		return
	}
	// The client's buffer can be the full UDP datagram limit; the response is
	// bounded by what the resolver can return.
	if length > egressDatagramLimit {
		length = egressDatagramLimit
	}
	buffer := make([]byte, length)
	flags := int(request.Data.Args[3])
	read, from, errno := recvDatagram(duplicate, buffer, s.connectTimeout, isNonblocking(duplicate) || flags&unix.MSG_DONTWAIT != 0, flags)
	if errno != 0 {
		if errno == unix.EAGAIN || errno == unix.EWOULDBLOCK {
			// An empty non-blocking queue is normal operation, not a policy
			// denial; let the workload observe EAGAIN without an audit event.
			replyConnect(listenerFD, request.ID, errno)
			return
		}
		s.recordAudit(EgressAuditEvent{
			SandboxID: s.sandboxID,
			SessionID: sessionID,
			Marker:    marker,
			PID:       pid,
			Decision:  "deny",
			Reason:    fmt.Sprintf("receive from the sandbox mediated datagram socket failed: %v", errno),
		})
		replyConnect(listenerFD, request.ID, errno)
		return
	}
	if err := writeTargetMemory(pid, request.Data.Args[1], buffer[:read]); err != nil {
		s.recordAudit(EgressAuditEvent{
			SandboxID: s.sandboxID,
			SessionID: sessionID,
			Marker:    marker,
			PID:       pid,
			Decision:  "deny",
			Reason:    "cannot write the datagram response into the workload",
		})
		replyConnect(listenerFD, request.ID, unix.EIO)
		return
	}
	actual := rawDNSReplySource(from)
	restored := restoreReplySource(mapping.raw, mapping.peer, mapping.flows, actual)
	if len(restored) == 0 {
		restored = actual
	}
	if err := writeDatagramSource(pid, request.Data.Args[4], request.Data.Args[5], restored); err != nil {
		s.recordAudit(EgressAuditEvent{
			SandboxID: s.sandboxID,
			SessionID: sessionID,
			Marker:    marker,
			PID:       pid,
			Decision:  "deny",
			Reason:    "cannot restore the datagram source address",
		})
		replyConnect(listenerFD, request.ID, unix.EFAULT)
		return
	}
	// Source restoration itself is not a new policy decision: the connect,
	// flow creation, or DNS redirect that established this mapping was already
	// audited. Recording every restored datagram would log at line rate for
	// ordinary UDP/QUIC traffic.
	_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: request.ID, Val: int64(read)})
}

// writeDatagramSource mirrors recvfrom's address output: the kernel copies
// min(*addrlen, len(source)), then reports the full source length. Writing the
// full source regardless of the caller's capacity would overwrite target
// memory past a short sockaddr buffer.
func writeDatagramSource(pid int, sourceAddress, lengthPointer uint64, source []byte) error {
	if sourceAddress == 0 {
		return nil
	}
	if lengthPointer == 0 {
		return unix.EFAULT
	}
	var encoded [4]byte
	if err := readTargetMemory(pid, lengthPointer, encoded[:]); err != nil {
		return err
	}
	available := int(binary.NativeEndian.Uint32(encoded[:]))
	written := min(available, len(source))
	if written > 0 {
		if err := writeTargetMemory(pid, sourceAddress, source[:written]); err != nil {
			return err
		}
	}
	binary.NativeEndian.PutUint32(encoded[:], uint32(len(source)))
	return writeTargetMemory(pid, lengthPointer, encoded[:])
}

func recvDatagram(fd int, buffer []byte, timeout time.Duration, nonblocking bool, flags int) (int, unix.Sockaddr, unix.Errno) {
	recvFlags := flags & unix.MSG_PEEK
	if nonblocking {
		// A non-blocking client polls before receiving; blocking here would
		// delay its event loop instead of letting it observe EAGAIN.
		read, from, err := unix.Recvfrom(fd, buffer, recvFlags|unix.MSG_DONTWAIT)
		if read >= 0 {
			return read, from, 0
		}
		return 0, nil, errnoFromError(err)
	}
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, nil, unix.EAGAIN
		}
		if err := waitFD(fd, unix.POLLIN, remaining); err != nil {
			return 0, nil, unix.EAGAIN
		}
		read, from, err := unix.Recvfrom(fd, buffer, recvFlags|unix.MSG_DONTWAIT)
		if read >= 0 {
			return read, from, 0
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
			continue
		}
		return 0, nil, errnoFromError(err)
	}
}

func isNonblocking(fd int) bool {
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	return err == nil && flags&unix.O_NONBLOCK != 0
}

func errnoFromError(err error) unix.Errno {
	var errno unix.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return unix.EIO
}

func writeTargetMemory(pid int, address uint64, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	local := []unix.Iovec{{Base: &data[0], Len: uint64(len(data))}}
	remote := []unix.RemoteIovec{{Base: uintptr(address), Len: len(data)}}
	written, err := unix.ProcessVMWritev(pid, local, remote, 0)
	if err != nil {
		return fmt.Errorf("write target memory: %w", err)
	}
	if written != len(data) {
		return fmt.Errorf("write target memory: wrote %d of %d bytes", written, len(data))
	}
	return nil
}

// handleEnforceGetpeername restores the configured nameserver on a redirected
// DNS socket and the original destination on a connected UDP relay socket.
// Clients that compare the peer address to their target would otherwise report
// the loopback stub/relay address or abandon every redirected query.
func (s *egressSupervisor) handleEnforceGetpeername(listenerFD int, request *seccompNotif) {
	pid := int(request.PID)
	targetFD := int(request.Data.Args[0])
	duplicate, err := duplicateTargetFD(pid, targetFD)
	if err != nil {
		replyContinue(listenerFD, request.ID)
		return
	}
	defer func() { _ = unix.Close(duplicate) }()
	// Only a socket whose actual peer matches its recorded mapping may report
	// the original destination. An unconnected sendto socket must still return
	// ENOTCONN, and a socket reconnected elsewhere must report its real peer.
	peer, err := unix.Getpeername(duplicate)
	if err != nil {
		replyContinue(listenerFD, request.ID)
		return
	}
	original, expectedPeer, err := s.socketDestination(duplicate)
	if err != nil {
		replyConnect(listenerFD, request.ID, errnoFromError(err))
		return
	}
	if original == nil {
		replyContinue(listenerFD, request.ID)
		return
	}
	actual := rawDNSReplySource(peer)
	if len(expectedPeer) > 0 {
		if !matchesExpectedPeer(expectedPeer, actual) {
			replyContinue(listenerFD, request.ID)
			return
		}
	} else if !isDNSStubSource(actual) {
		replyContinue(listenerFD, request.ID)
		return
	}
	addressPointer := request.Data.Args[1]
	lengthPointer := request.Data.Args[2]
	if addressPointer == 0 || lengthPointer == 0 {
		replyContinue(listenerFD, request.ID)
		return
	}
	var encodedLength [4]byte
	if err := readTargetMemory(pid, lengthPointer, encodedLength[:]); err != nil {
		replyContinue(listenerFD, request.ID)
		return
	}
	available := int(binary.NativeEndian.Uint32(encodedLength[:]))
	written := len(original)
	if available < written {
		written = available
	}
	if written > 0 {
		if err := writeTargetMemory(pid, addressPointer, original[:written]); err != nil {
			replyContinue(listenerFD, request.ID)
			return
		}
	}
	binary.NativeEndian.PutUint32(encodedLength[:], uint32(len(original)))
	if err := writeTargetMemory(pid, lengthPointer, encodedLength[:]); err != nil {
		replyContinue(listenerFD, request.ID)
		return
	}
	_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: request.ID})
}
