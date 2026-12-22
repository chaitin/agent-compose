//go:build linux

package sandboxinit

const (
	// egressSendmmsgLimit is Linux's UIO_MAXIOV. __sys_sendmmsg clamps the
	// unsigned int vlen argument to this many messages, so inspecting that
	// prefix covers every message the kernel can act on.
	egressSendmmsgLimit = 1024
	// egressMmsghdrSize is the 64-bit Linux struct mmsghdr: struct msghdr plus
	// unsigned int msg_len and padding.
	egressMmsghdrSize = 64
)

// handleEnforceSendmmsg keeps sendmmsg from bypassing datagram mediation. A
// sendmmsg call may carry a different destination in every message, so every
// message the kernel would act on is inspected:
//
//   - A message without a destination (msg_name NULL) uses the socket's
//     connected peer. connect was already mediated, so the datagram goes to
//     the policy DNS stub, a local destination, or the mediated relay path.
//   - A named destination in the sandbox or Unix namespace stays local and is
//     continued.
//   - Any named external destination is refused, exactly like an unconnected
//     sendto or sendmsg. glibc's resolver connects its UDP socket before calling
//     sendmmsg with msg_name NULL, and musl uses sendto, so both keep working.
//   - Ancillary data on a named destination has no mediated representation and
//     is refused like sendmsg.
//
// The reply either continues the original call unchanged or spoofs
// ECONNREFUSED for the whole call; no payload is duplicated or replayed here.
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
	for index := uint32(0); index < count; index++ {
		message, err := readTargetMsghdr(pid, base+uint64(index)*egressMmsghdrSize)
		if err != nil {
			s.denyDatagram(listenerFD, request.ID, event, "cannot read the sendmmsg header")
			return
		}
		if message.Name == 0 {
			// Connected messages use the peer that connect already mediated.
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
		destination.SandboxID = event.SandboxID
		destination.SessionID = event.SessionID
		destination.Marker = event.Marker
		destination.PID = event.PID
		destination.Binary = event.Binary
		if message.Control != 0 && message.Controllen > 0 {
			s.denyDatagram(listenerFD, request.ID, destination, "sendmmsg with ancillary data is not mediated")
			return
		}
		if destination.Family == "unix" || s.isLocalDestination(destination) {
			continue
		}
		s.denyDatagram(listenerFD, request.ID, destination, "unconnected sendmmsg UDP L4 egress is not mediated")
		return
	}
	replyContinue(listenerFD, request.ID)
}
