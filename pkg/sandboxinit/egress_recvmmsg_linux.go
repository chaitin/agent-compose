//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// egressRecvmmsgBatchLimit bounds the batch layout init reads and emulates.
	// Larger batches fall back to the kernel path; QUIC uses batches of eight.
	egressRecvmmsgBatchLimit = 64
	// egressRecvmmsgIovLimit bounds the iovecs read per message.
	egressRecvmmsgIovLimit = 64
)

type recvmmsgMessage struct {
	index       int
	header      targetMsghdr
	descriptors []byte
	capacity    int
}

// recvmmsgTaken is one datagram removed from the socket or from the retained
// recovery cache while a batch is serviced. owned marks packet memory that does
// not point into the worker's per-batch arena and can be retained directly.
type recvmmsgTaken struct {
	packet *recvmmsgPacket
	owned  bool
}

// recvmmsgRequest is one emulated recvmmsg call. Preparation snapshots the
// layout, socket mapping and timeout without waiting; the worker owns all waits
// and socket I/O afterwards.
type recvmmsgRequest struct {
	request     seccompNotif
	listenerFD  int
	fd          int
	pinFD       int
	inode       uint64
	original    []byte
	peer        []byte
	flows       map[netip.AddrPort][]byte
	messages    []recvmmsgMessage
	flags       int
	waitForOne  bool
	nonblocking bool
	deadline    time.Time
	next        int
	received    int
	taken       []recvmmsgTaken
	packetSlots []recvmmsgPacket
	packetNext  int
}

func (r *recvmmsgRequest) expired() bool {
	return !time.Now().Before(r.deadline)
}

// canWait reports whether the next message may still block until the batch
// deadline. Without MSG_WAITFORONE every message waits like the kernel call;
// MSG_WAITFORONE makes only the first message wait.
func (r *recvmmsgRequest) canWait() bool {
	return !r.nonblocking && (r.next == 0 || !r.waitForOne)
}

func (r *recvmmsgRequest) close() {
	if r.listenerFD >= 0 {
		_ = unix.Close(r.listenerFD)
		r.listenerFD = -1
	}
	if r.fd >= 0 {
		_ = unix.Close(r.fd)
		r.fd = -1
	}
	if r.pinFD >= 0 {
		_ = unix.Close(r.pinFD)
		r.pinFD = -1
	}
}

// handleEnforceRecvmmsg validates and snapshots one receive batch and submits
// it to the recvmmsg worker. The serving loop never waits for batch data or its
// timeout, so a blocking recvmmsg cannot stall other notifications. Shapes that
// cannot be emulated safely are handed to the kernel unchanged, preserving
// normal receive semantics (with the historical limitation that such a batch
// sees the loopback relay source).
func (s *egressSupervisor) handleEnforceRecvmmsg(listenerFD int, request *seccompNotif, sessionID, marker string) {
	if !notificationIDValid(listenerFD, request.ID) {
		return
	}
	receive := s.prepareRecvmmsg(listenerFD, request)
	if receive == nil {
		return
	}
	if s.recvmmsgs == nil {
		receive.close()
		replyContinue(listenerFD, request.ID)
		return
	}
	s.recvmmsgs.submit(receive)
}

func (s *egressSupervisor) prepareRecvmmsg(listenerFD int, request *seccompNotif) *recvmmsgRequest {
	pid := int(request.PID)
	fd := int(request.Data.Args[0])
	flags := int(request.Data.Args[3])
	if flags&unix.MSG_ERRQUEUE != 0 || !s.isDNSTargetSocket(pid, fd) {
		replyContinue(listenerFD, request.ID)
		return nil
	}
	duplicate, err := duplicateTargetFD(pid, fd)
	if err != nil {
		replyContinue(listenerFD, request.ID)
		return nil
	}
	mapping, ok, err := s.socketReplyMapping(duplicate)
	if err != nil || !ok || mapping.empty() {
		_ = unix.Close(duplicate)
		replyContinue(listenerFD, request.ID)
		return nil
	}
	socketType, err := unix.GetsockoptInt(duplicate, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || socketType != unix.SOCK_DGRAM {
		_ = unix.Close(duplicate)
		replyContinue(listenerFD, request.ID)
		return nil
	}
	count := uint32(request.Data.Args[2])
	base := request.Data.Args[1]
	if count == 0 || count > egressRecvmmsgBatchLimit || base == 0 {
		_ = unix.Close(duplicate)
		replyContinue(listenerFD, request.ID)
		return nil
	}
	messages, ok := readRecvmmsgLayout(pid, base, int(count))
	if !ok {
		_ = unix.Close(duplicate)
		replyContinue(listenerFD, request.ID)
		return nil
	}
	timeout, timeoutSpecified, ok := readRecvmmsgTimeout(pid, request.Data.Args[4])
	if !ok {
		_ = unix.Close(duplicate)
		replyContinue(listenerFD, request.ID)
		return nil
	}
	var stat unix.Stat_t
	if err := unix.Fstat(duplicate, &stat); err != nil {
		_ = unix.Close(duplicate)
		replyConnect(listenerFD, request.ID, errnoFromError(err))
		return nil
	}
	ownedListener, err := unix.FcntlInt(uintptr(listenerFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(duplicate)
		replyConnect(listenerFD, request.ID, errnoFromError(err))
		return nil
	}
	nonblocking := isNonblocking(duplicate) || flags&unix.MSG_DONTWAIT != 0
	var deadline time.Time
	if !nonblocking {
		waitBudget := recvmmsgWaitBudget(duplicate, timeout, timeoutSpecified, s.connectTimeout)
		if waitBudget <= 0 {
			nonblocking = true
		} else {
			deadline = time.Now().Add(waitBudget)
		}
	}
	return &recvmmsgRequest{
		request:     *request,
		listenerFD:  ownedListener,
		fd:          duplicate,
		pinFD:       -1,
		inode:       stat.Ino,
		original:    mapping.raw,
		peer:        mapping.peer,
		flows:       mapping.flows,
		messages:    messages,
		flags:       flags,
		waitForOne:  flags&unix.MSG_WAITFORONE != 0,
		nonblocking: nonblocking,
		deadline:    deadline,
		taken:       make([]recvmmsgTaken, 0, int(count)),
		packetSlots: make([]recvmmsgPacket, int(count)),
	}
}

// service advances one request until it finishes (returning true) or must wait
// for more data (returning false). It never blocks; readiness comes from the
// worker's poll loop.
func (q *recvmmsgQueue) service(r *recvmmsgRequest) bool {
	q.arena = q.arena[:0]
	for {
		if r.next >= len(r.messages) {
			return q.complete(r, seccompNotifResp{Val: int64(r.received)})
		}
		if r.flags&unix.MSG_PEEK != 0 {
			return q.servicePeek(r)
		}
		if !notificationIDValid(r.listenerFD, r.request.ID) {
			return q.abandon(r)
		}
		packet := q.retained.take(r.inode, &r.pinFD)
		owned := packet != nil
		if packet == nil {
			var errno unix.Errno
			packet, errno = q.receivePacket(r, false)
			if errno != 0 {
				return q.receiveError(r, errno)
			}
		}
		r.taken = append(r.taken, recvmmsgTaken{packet: packet, owned: owned})
		if !notificationIDValid(r.listenerFD, r.request.ID) {
			return q.abandon(r)
		}
		if errno := q.deliver(r, &r.messages[r.next], packet); errno != 0 {
			return q.finishReceiveError(r, errno)
		}
		r.received++
		r.next++
	}
}

// servicePeek fills the rest of a MSG_PEEK batch from the retained head if one
// exists, otherwise from a non-consuming kernel peek. Peeked data is never
// removed from either queue.
func (q *recvmmsgQueue) servicePeek(r *recvmmsgRequest) bool {
	packet := q.retained.peek(r.inode)
	if packet == nil {
		var errno unix.Errno
		packet, errno = q.receivePacket(r, true)
		if errno != 0 {
			return q.receiveError(r, errno)
		}
	}
	for r.next < len(r.messages) {
		if !notificationIDValid(r.listenerFD, r.request.ID) {
			return q.abandon(r)
		}
		if errno := q.deliver(r, &r.messages[r.next], packet); errno != 0 {
			return q.finishReceiveError(r, errno)
		}
		r.received++
		r.next++
	}
	return q.complete(r, seccompNotifResp{Val: int64(r.received)})
}

// receiveError decides whether an empty receive is a wait point for this
// request or its final result.
func (q *recvmmsgQueue) receiveError(r *recvmmsgRequest, errno unix.Errno) bool {
	if (errno == unix.EAGAIN || errno == unix.EWOULDBLOCK) && r.canWait() && !r.expired() {
		q.ownTaken(r)
		return false
	}
	return q.finishReceiveError(r, errno)
}

func (q *recvmmsgQueue) finishReceiveError(r *recvmmsgRequest, errno unix.Errno) bool {
	if r.received > 0 {
		return q.complete(r, seccompNotifResp{Val: int64(r.received)})
	}
	return q.complete(r, seccompNotifResp{Error: -int32(errno)})
}

// receivePacket receives one complete datagram into the worker's reusable
// scratch buffers. Full datagrams are preserved for replay even when the
// caller's iovecs are smaller; truncation is reproduced at delivery.
func (q *recvmmsgQueue) receivePacket(r *recvmmsgRequest, peek bool) (*recvmmsgPacket, unix.Errno) {
	flags := r.flags &^ unix.MSG_WAITFORONE
	if peek {
		flags |= unix.MSG_PEEK
	}
	var (
		n, oobn, returned int
		from              unix.Sockaddr
		err               error
	)
	for {
		n, oobn, returned, from, err = unix.Recvmsg(r.fd, q.payload, q.control, flags|unix.MSG_DONTWAIT)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, errnoFromError(err)
	}
	payload := q.payload[:min(n, len(q.payload))]
	var control []byte
	if oobn > 0 {
		control = q.control[:min(oobn, len(q.control))]
	}
	source := q.appendReplySource(from)
	if !peek {
		payload = q.appendArena(payload)
		control = q.appendArena(control)
	}
	// Reuse a per-request packet slot or the worker's peek scratch so a batch
	// does not allocate metadata for every datagram.
	var packet *recvmmsgPacket
	switch {
	case peek:
		packet = &q.peekPacket
	case r.packetNext < len(r.packetSlots):
		packet = &r.packetSlots[r.packetNext]
		r.packetNext++
	default:
		packet = &recvmmsgPacket{}
	}
	*packet = recvmmsgPacket{
		payload: payload,
		control: control,
		source:  source,
		flags:   returned,
		length:  n,
	}
	return packet, 0
}

// appendReplySource encodes a datagram source like rawDNSReplySource directly
// into the per-batch arena, avoiding a per-message allocation.
func (q *recvmmsgQueue) appendReplySource(from unix.Sockaddr) []byte {
	start := len(q.arena)
	switch from := from.(type) {
	case *unix.SockaddrInet4:
		q.arena = append(q.arena, make([]byte, 16)...)
		raw := q.arena[start:]
		binary.NativeEndian.PutUint16(raw[0:2], unix.AF_INET)
		binary.BigEndian.PutUint16(raw[2:4], uint16(from.Port))
		copy(raw[4:8], from.Addr[:])
		return raw
	case *unix.SockaddrInet6:
		q.arena = append(q.arena, make([]byte, 28)...)
		raw := q.arena[start:]
		binary.NativeEndian.PutUint16(raw[0:2], unix.AF_INET6)
		binary.BigEndian.PutUint16(raw[2:4], uint16(from.Port))
		copy(raw[8:24], from.Addr[:])
		binary.NativeEndian.PutUint32(raw[24:28], from.ZoneId)
		return raw
	default:
		return nil
	}
}

func (q *recvmmsgQueue) appendArena(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	start := len(q.arena)
	q.arena = append(q.arena, data...)
	return q.arena[start:]
}

// ownTaken copies arena-backed packets out before a request yields to the poll
// loop, so the arena can be reused by the next request.
func (q *recvmmsgQueue) ownTaken(r *recvmmsgRequest) {
	for i := range r.taken {
		if r.taken[i].owned {
			continue
		}
		r.taken[i].packet = r.taken[i].packet.clone()
		r.taken[i].owned = true
	}
}

// deliver writes one received datagram into a target message using the
// caller's iovec, name, control, and result layout. The returned errno models a
// failure to write target memory.
func (q *recvmmsgQueue) deliver(r *recvmmsgRequest, message *recvmmsgMessage, packet *recvmmsgPacket) unix.Errno {
	copied := min(len(packet.payload), message.capacity)
	flags := packet.flags &^ (unix.MSG_TRUNC | unix.MSG_CMSG_CLOEXEC)
	if copied < packet.length || packet.flags&unix.MSG_TRUNC != 0 {
		flags |= unix.MSG_TRUNC
	}
	msgLen := copied
	if r.flags&unix.MSG_TRUNC != 0 {
		// With MSG_TRUNC the kernel reports the full datagram length even when
		// the caller's iovecs were shorter.
		msgLen = packet.length
	}
	control, controlFlags := q.truncateControl(message, packet.control)
	flags |= controlFlags
	restored := restoreReplySource(r.original, r.peer, r.flows, packet.source)
	if len(restored) == 0 {
		restored = packet.source
	}
	if err := writeRecvmmsgMessage(int(r.request.PID), r.request.Data.Args[1], message, packet.payload[:copied], control, restored, msgLen, flags); err != nil {
		return unix.EFAULT
	}
	return 0
}

// truncateControl rebuilds the target's control buffer from the complete
// datagram ancillary data, reproducing kernel cmsg truncation and MSG_CTRUNC.
func (q *recvmmsgQueue) truncateControl(message *recvmmsgMessage, stored []byte) ([]byte, int) {
	capacity := 0
	if message.header.Control != 0 {
		capacity = int(min(message.header.Controllen, uint64(egressControlDataLimit)))
	}
	out := q.controlOut[:0]
	flags := 0
	for offset := 0; offset < len(stored); {
		if offset+egressCmsgHeaderSize > len(stored) {
			flags |= unix.MSG_CTRUNC
			break
		}
		length := int(binary.NativeEndian.Uint64(stored[offset : offset+8]))
		if length < egressCmsgHeaderSize || length > len(stored)-offset {
			flags |= unix.MSG_CTRUNC
			break
		}
		available := capacity - len(out)
		if available < egressCmsgHeaderSize {
			flags |= unix.MSG_CTRUNC
			break
		}
		copied := min(length, available)
		start := len(out)
		size := min(unix.CmsgSpace(length-egressCmsgHeaderSize), min(available, len(stored)-offset))
		out = append(out, stored[offset:offset+size]...)
		binary.NativeEndian.PutUint64(out[start:start+8], uint64(copied))
		if copied < length {
			flags |= unix.MSG_CTRUNC
			break
		}
		offset += unix.CmsgSpace(length - egressCmsgHeaderSize)
	}
	q.controlOut = out
	return out, flags
}

// abandon drops a request whose notification has disappeared and retains every
// consumed datagram for the next receive on the same socket.
func (q *recvmmsgQueue) abandon(r *recvmmsgRequest) bool {
	q.retainTaken(r, 0)
	return true
}

// complete validates the notification, sends the syscall result, and releases
// delivered datagrams. Any datagram consumed but not delivered, or whose reply
// failed (including ENOENT), is retained for replay.
func (q *recvmmsgQueue) complete(r *recvmmsgRequest, response seccompNotifResp) bool {
	response.ID = r.request.ID
	if !notificationIDValid(r.listenerFD, r.request.ID) {
		q.retainTaken(r, 0)
		return true
	}
	if err := ioctlNotifSend(r.listenerFD, &response); err != nil {
		q.retainTaken(r, 0)
		return true
	}
	delivered := 0
	if response.Error == 0 {
		delivered = min(int(response.Val), len(r.taken))
	}
	q.retainTaken(r, delivered)
	return true
}

func (q *recvmmsgQueue) retainTaken(r *recvmmsgRequest, delivered int) {
	delivered = max(0, min(delivered, len(r.taken)))
	keep := r.taken[delivered:]
	if len(keep) == 0 {
		r.taken = nil
		return
	}
	packets := make([]*recvmmsgPacket, 0, len(keep))
	for i := range keep {
		packet := keep[i].packet
		if !keep[i].owned {
			packet = packet.clone()
		}
		packets = append(packets, packet)
	}
	r.taken = nil
	q.retained.restore(r.inode, &r.pinFD, &r.fd, packets)
}
