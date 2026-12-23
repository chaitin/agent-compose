//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

const (
	// egressSendmmsgLimit is Linux's UIO_MAXIOV. __sys_sendmmsg clamps the
	// unsigned int vlen argument to this many messages, so inspecting that
	// prefix covers every message the kernel can act on.
	egressSendmmsgLimit = 1024
	// egressMmsghdrSize is the 64-bit Linux struct mmsghdr: struct msghdr plus
	// unsigned int msg_len and padding.
	egressMmsghdrSize = 64
	// egressMmsghdrMsgLenOffset is the offset of struct mmsghdr.msg_len on
	// 64-bit Linux: struct msghdr occupies 56 bytes.
	egressMmsghdrMsgLenOffset = 56
)

// sendmmsgExternal is one named external message in an all-external sendmmsg
// batch. Its payload is read only after every destination is accepted, so a
// refusal sends nothing.
type sendmmsgExternal struct {
	index          int
	rawDestination []byte
	destination    EgressAuditEvent
	addressKey     udpDestinationKey
	control        udpControl
	flow           *udpFlow
}

// handleEnforceSendmmsg keeps sendmmsg from bypassing datagram mediation. A
// sendmmsg call may carry a different destination in every message, so every
// message the kernel would act on is inspected:
//
//   - A batch with no named external destination is continued unchanged: an
//     unnamed message uses the socket's connected peer, which connect already
//     mediated, and a named destination in the sandbox or Unix namespace stays
//     local.
//   - A batch where all messages name external destinations is mediated through
//     one flow per destination; message lengths and the sent count are written
//     back exactly as the kernel would. Per-message ECN and UDP GSO control
//     messages follow the sendmsg rules (ECN dropped, GSO split).
//   - A batch mixing external destinations with unnamed or local messages, a
//     named DNS (port 53) destination, unsupported ancillary data, or
//     MSG_FASTOPEN has no safe all-or-nothing emulation and is refused
//     fail-closed.
//
// The reply either continues the original call unchanged, spoofs ECONNREFUSED
// for the whole call, or reports the mediated sent count.
//
//nolint:funlen // syscall classification and mediation are clearer as one sequence
func (s *egressSupervisor) handleEnforceSendmmsg(listenerFD int, request *seccompNotif, sessionID, marker string) {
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
	pid := int(request.PID)
	count := uint32(request.Data.Args[2])
	if count > egressSendmmsgLimit {
		count = egressSendmmsgLimit
	}
	if count == 0 {
		replyContinue(listenerFD, request.ID)
		return
	}
	base := request.Data.Args[1]
	if base == 0 {
		s.denyDatagram(listenerFD, request.ID, event, "cannot read the sendmmsg headers")
		return
	}
	flags := int(request.Data.Args[3])
	hasUnnamed, hasLocal := false, false
	var firstExternal EgressAuditEvent
	var external []*sendmmsgExternal
	for index := uint32(0); index < count; index++ {
		message, err := readTargetMsghdr(pid, base+uint64(index)*egressMmsghdrSize)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot read the sendmmsg header")
			return
		}
		if message.Name == 0 {
			// Connected messages use the peer that connect already mediated.
			hasUnnamed = true
			continue
		}
		rawDestination, err := readConnectAddress(pid, message.Name, message.Namelen)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot read the sendmmsg destination")
			return
		}
		destination, err := decodeConnectAddress(rawDestination)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot decode the sendmmsg destination")
			return
		}
		destination = withEgressAttribution(destination, event)
		if flags&unix.MSG_FASTOPEN != 0 {
			s.denyDatagram(listenerFD, request.ID, destination, "MSG_FASTOPEN is not mediated")
			return
		}
		var control udpControl
		if message.Controllen > 0 {
			controlBytes, err := readSendmsgControl(pid, message.Control, message.Controllen)
			if err != nil {
				s.denyDatagram(listenerFD, request.ID, destination, controlDenialReason(err))
				return
			}
			control, err = parseUDPControl(controlBytes)
			if err != nil {
				s.denyDatagram(listenerFD, request.ID, destination, controlDenialReason(err))
				return
			}
		}
		if destination.Family == "unix" || s.isLocalDestination(destination) {
			hasLocal = true
			continue
		}
		if firstExternal.Host == "" {
			firstExternal = destination
		}
		external = append(external, &sendmmsgExternal{
			index:          int(index),
			rawDestination: rawDestination,
			destination:    destination,
			control:        control,
		})
	}
	if len(external) == 0 {
		// Every message is either unnamed (connected peer) or local.
		replyContinue(listenerFD, request.ID)
		return
	}
	if hasUnnamed || hasLocal || len(external) != int(count) {
		s.denyDatagram(listenerFD, request.ID, firstExternal, "mixed or unsupported sendmmsg destinations are not mediated")
		return
	}
	s.mediateExternalSendmmsg(listenerFD, request.ID, pid, int(request.Data.Args[0]), base, event, external)
}

// mediateExternalSendmmsg establishes every flow before reading payloads, then
// sends messages in order and reports the kernel-shaped result.
//
//nolint:revive,funlen // the notification, socket and message-vector arguments are positional, and classification, prevalidation and partial-result reporting share one call contract
func (s *egressSupervisor) mediateExternalSendmmsg(listenerFD int, id uint64, pid, workloadFD int, base uint64, baseEvent EgressAuditEvent, messages []*sendmmsgExternal) {
	targetFD, err := duplicateTargetFD(pid, workloadFD)
	if err != nil {
		s.denyDatagram(listenerFD, id, baseEvent, "cannot duplicate the workload socket")
		return
	}
	defer func() { _ = unix.Close(targetFD) }()
	socketType, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		s.denyDatagram(listenerFD, id, baseEvent, "cannot read the workload socket type")
		return
	}
	if socketType != unix.SOCK_DGRAM {
		s.denyDatagram(listenerFD, id, baseEvent, "unconnected sendmmsg UDP L4 egress requires a UDP socket")
		return
	}
	domain, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil {
		s.denyDatagram(listenerFD, id, baseEvent, "cannot read the workload socket family")
		return
	}
	if domain != unix.AF_INET && domain != unix.AF_INET6 {
		s.denyDatagram(listenerFD, id, baseEvent, "unconnected sendmmsg UDP L4 egress requires an IPv4 or IPv6 socket")
		return
	}
	protocol, err := unix.GetsockoptInt(targetFD, unix.SOL_SOCKET, unix.SO_PROTOCOL)
	if err != nil || protocol != unix.IPPROTO_UDP {
		s.denyDatagram(listenerFD, id, baseEvent, "unconnected sendmmsg UDP L4 egress requires a UDP socket")
		return
	}
	// Validate every destination and map synthetic DNS answers before opening a
	// single tunnel; a refusal must not leave earlier datagrams sent.
	for _, message := range messages {
		target := message.destination
		if (target.Family == "inet") != (domain == unix.AF_INET) {
			s.denyDatagram(listenerFD, id, target, "UDP destination address family does not match the socket")
			return
		}
		if err := validateUDPControlForDestination(message.control, domain, target); err != nil {
			s.denyDatagram(listenerFD, id, target, controlDenialReason(err))
			return
		}
		if message.control.hasGSO() {
			payloadLength, err := readSendmmsgPayloadLength(pid, base, message.index)
			if err != nil {
				s.denyDatagram(listenerFD, id, target, "cannot read the sendmmsg payload")
				return
			}
			if err := validateUDPGSO(payloadLength, message.control.gsoSize); err != nil {
				s.denyDatagram(listenerFD, id, target, controlDenialReason(err))
				return
			}
		}
		if target.Port == 53 {
			s.denyDatagram(listenerFD, id, target, "unconnected sendmmsg DNS egress is not mediated")
			return
		}
		if s.dns != nil {
			if ip := net.ParseIP(target.Host); ip != nil {
				if hostname, ok := s.dns.hostnameForIP(ip); ok {
					message.destination.Host = hostname
				} else if s.dns.syntheticIP(ip) {
					s.denyDatagram(listenerFD, id, target, "synthetic DNS address is not mapped to a name")
					return
				}
			}
		}
		if s.isBypassed(message.destination) {
			s.denyDatagram(listenerFD, id, message.destination, "UDP L4 egress to a bypassed endpoint is not mediated")
			return
		}
		key, ok := udpFlowDestinationKey(domain, target)
		if !ok {
			s.denyDatagram(listenerFD, id, message.destination, "UDP destination is not a usable IPv4 or IPv6 endpoint")
			return
		}
		message.addressKey = key
	}
	inode, cookie, err := dnsSocketIdentity(targetFD)
	if err != nil {
		s.denyDatagram(listenerFD, id, baseEvent, "cannot identify the workload UDP socket")
		return
	}
	flows, created, failed, reason := s.acquireSendmmsgFlows(targetFD, domain, messages, inode, cookie)
	_ = flows
	if failed != nil {
		s.denyDatagram(listenerFD, id, failed.destination, reason)
		return
	}
	// An allow audit record is written only once a message on that flow has
	// actually been delivered (or partially delivered). A batch refused while
	// acquiring flows has sent nothing, so it records only the denial and rolls
	// back every flow it opened.
	createdSet := make(map[*udpFlow]struct{}, len(created))
	for _, flow := range created {
		createdSet[flow] = struct{}{}
	}
	delivered := make(map[*udpFlow]struct{}, len(created))
	audited := make(map[*udpFlow]struct{}, len(created))
	markDelivered := func(flow *udpFlow) {
		delivered[flow] = struct{}{}
		if _, ok := createdSet[flow]; !ok {
			return
		}
		if _, ok := audited[flow]; ok {
			return
		}
		audited[flow] = struct{}{}
		allowed := flow.destination
		allowed.Decision = "allow"
		allowed.Reason = "udp-l4-proxy"
		s.record(allowed)
	}
	rollbackUnused := func() {
		for _, flow := range created {
			if _, ok := delivered[flow]; ok {
				continue
			}
			flow.stream.stop()
			s.removeUDPFlow(flow)
		}
	}
	timeout := s.connectTimeout
	if timeout <= 0 {
		timeout = egressConnectTimeout
	}
	sent := 0
	for _, message := range messages {
		messageHeader, err := readTargetMsghdr(pid, base+uint64(message.index)*egressMmsghdrSize)
		if err != nil {
			s.denyDatagram(listenerFD, id, message.destination, "cannot read the sendmmsg header")
			rollbackUnused()
			return
		}
		payload, err := readTargetIovecs(pid, messageHeader.Iov, messageHeader.Iovlen)
		if err != nil {
			if sent == 0 {
				s.denyDatagram(listenerFD, id, message.destination, "cannot read the sendmmsg payload")
				rollbackUnused()
				return
			}
			s.recordSendmmsgPartial(message.destination, "cannot read a later sendmmsg payload")
			rollbackUnused()
			break
		}
		sentBytes, sendErr := sendUDPControlPayload(message.flow, payload, message.control, timeout)
		if errors.Is(sendErr, errUDPControlInvalidGSO) {
			if sent == 0 {
				s.denyDatagram(listenerFD, id, message.destination, controlDenialReason(sendErr))
				rollbackUnused()
				return
			}
			s.recordSendmmsgPartial(message.destination, controlDenialReason(sendErr))
			rollbackUnused()
			break
		}
		if sendErr != nil {
			if sentBytes == 0 {
				message.flow.stream.stop()
				if sent == 0 {
					s.denyDatagram(listenerFD, id, message.destination, "sandbox UDP relay tunnel send failed")
					rollbackUnused()
					return
				}
				s.recordSendmmsgPartial(message.destination, "sandbox UDP relay tunnel send failed after partial send")
				rollbackUnused()
				break
			}
			markDelivered(message.flow)
			if err := writeSendmmsgLength(pid, base, message.index, sentBytes); err != nil {
				if sent == 0 {
					s.denyDatagram(listenerFD, id, message.destination, "cannot write the sendmmsg message length")
					rollbackUnused()
					return
				}
				s.recordSendmmsgPartial(message.destination, "cannot write a later sendmmsg message length")
				rollbackUnused()
				break
			}
			sent++
			s.recordSendmmsgPartial(message.destination, "sandbox UDP relay tunnel send failed after partial send")
			rollbackUnused()
			break
		}
		markDelivered(message.flow)
		if err := writeSendmmsgLength(pid, base, message.index, sentBytes); err != nil {
			if sent == 0 {
				s.denyDatagram(listenerFD, id, message.destination, "cannot write the sendmmsg message length")
				rollbackUnused()
				return
			}
			s.recordSendmmsgPartial(message.destination, "cannot write a later sendmmsg message length")
			rollbackUnused()
			break
		}
		sent++
	}
	_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: id, Val: int64(sent)})
}

// acquireSendmmsgFlows opens one flow per distinct destination before any
// payload is read. On failure it rolls back every flow this call created so a
// refused batch leaves no tunnel, reply mapping or stream slot behind; the
// caller records no allow audit for a batch that sent nothing.
func (s *egressSupervisor) acquireSendmmsgFlows(targetFD, domain int, messages []*sendmmsgExternal, inode, cookie uint64) (map[udpDestinationKey]*udpFlow, []*udpFlow, *sendmmsgExternal, string) {
	flows := make(map[udpDestinationKey]*udpFlow, len(messages))
	created := make([]*udpFlow, 0, len(messages))
	rollback := func() {
		for _, flow := range created {
			flow.stream.stop()
			s.removeUDPFlow(flow)
		}
	}
	for _, message := range messages {
		if flow := flows[message.addressKey]; flow != nil {
			message.flow = flow
			continue
		}
		key := udpFlowKey{inode: inode, destination: message.addressKey}
		flow, isCreated, reason, _ := s.acquireUDPFlow(targetFD, domain, message.rawDestination, message.destination, key, inode, cookie)
		if flow == nil {
			message.flow = nil
			rollback()
			return nil, nil, message, reason
		}
		if isCreated {
			created = append(created, flow)
		}
		flows[message.addressKey] = flow
		message.flow = flow
	}
	return flows, created, nil, ""
}

func writeSendmmsgLength(pid int, base uint64, index, length int) error {
	var lengthBytes [4]byte
	binary.NativeEndian.PutUint32(lengthBytes[:], uint32(length))
	lengthAddress := base + uint64(index)*egressMmsghdrSize + egressMmsghdrMsgLenOffset
	return writeTargetMemory(pid, lengthAddress, lengthBytes[:])
}

// readSendmmsgPayloadLength validates one message's iovec lengths without
// reading the payload, so GSO segment bounds are checked before any tunnel is
// opened.
func readSendmmsgPayloadLength(pid int, base uint64, index int) (int, error) {
	header, err := readTargetMsghdr(pid, base+uint64(index)*egressMmsghdrSize)
	if err != nil {
		return 0, err
	}
	if header.Iovlen == 0 || header.Iovlen > 64 {
		return 0, errors.New("sendmmsg iovec count is out of range")
	}
	descriptors := make([]byte, int(header.Iovlen)*16)
	if err := readTargetMemory(pid, header.Iov, descriptors); err != nil {
		return 0, err
	}
	total := 0
	for offset := 0; offset < len(descriptors); offset += 16 {
		length := binary.NativeEndian.Uint64(descriptors[offset+8 : offset+16])
		if length > egressDatagramLimit || total+int(length) > egressDatagramLimit {
			return 0, errors.New("sendmmsg payload exceeds the datagram limit")
		}
		total += int(length)
	}
	return total, nil
}

func (s *egressSupervisor) recordSendmmsgPartial(event EgressAuditEvent, reason string) {
	event.Decision = "deny"
	event.Reason = reason
	s.record(event)
}
