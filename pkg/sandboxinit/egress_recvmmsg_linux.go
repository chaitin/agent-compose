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
	packet *recvPacket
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
	packetSlots []recvPacket
	packetNext  int
}

func (r *recvmmsgRequest) expired(now time.Time) bool {
	return !now.Before(r.deadline)
}

// canWait reports whether the next message may still block until the batch
// deadline. Without MSG_WAITFORONE every message waits like the kernel call;
// MSG_WAITFORONE makes only the first message wait.
func (r *recvmmsgRequest) canWait() bool {
	return !r.nonblocking && (r.next == 0 || !r.waitForOne)
}

func (r *recvmmsgRequest) recvInode() uint64     { return r.inode }
func (r *recvmmsgRequest) recvFD() int           { return r.fd }
func (r *recvmmsgRequest) recvListenerFD() int   { return r.listenerFD }
func (r *recvmmsgRequest) recvNotifID() uint64   { return r.request.ID }
func (r *recvmmsgRequest) recvNonblocking() bool { return r.nonblocking }

func (r *recvmmsgRequest) recvExpired(now time.Time) bool { return r.expired(now) }

func (r *recvmmsgRequest) recvPollWait(now time.Time) time.Duration {
	if r.nonblocking || r.expired(now) {
		return 0
	}
	return max(0, r.deadline.Sub(now))
}

func (r *recvmmsgRequest) recvAttempt(w *recvWorker, now time.Time) bool {
	return w.serviceRecvmmsg(r, now)
}

// recvAbandon retains every datagram already consumed by the batch for replay.
func (r *recvmmsgRequest) recvAbandon(w *recvWorker) {
	w.retainTaken(r, 0)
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
// it to the shared receive worker. The serving loop never waits for batch data
// or its timeout, so a blocking recvmmsg cannot stall other notifications.
// Shapes that cannot be emulated safely are handed to the kernel unchanged,
// preserving normal receive semantics (with the historical limitation that
// such a batch sees the loopback relay source).
func (s *egressSupervisor) handleEnforceRecvmmsg(listenerFD int, request *seccompNotif, sessionID, marker string) {
	if !notificationIDValid(listenerFD, request.ID) {
		return
	}
	receive := s.prepareRecvmmsg(listenerFD, request)
	if receive == nil {
		return
	}
	if s.receives == nil {
		receive.close()
		replyContinue(listenerFD, request.ID)
		return
	}
	s.receives.submit(receive)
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
		packetSlots: make([]recvPacket, int(count)),
	}
}

// serviceRecvmmsg advances one request until it finishes (returning true) or
// must wait for more data (returning false). It never blocks; readiness comes
// from the worker's poll loop.
func (w *recvWorker) serviceRecvmmsg(r *recvmmsgRequest, now time.Time) bool {
	w.arena = w.arena[:0]
	for {
		if r.next >= len(r.messages) {
			return w.completeRecvmmsg(r, seccompNotifResp{Val: int64(r.received)})
		}
		if r.flags&unix.MSG_PEEK != 0 {
			return w.serviceRecvmmsgPeek(r, now)
		}
		if !notificationIDValid(r.listenerFD, r.request.ID) {
			w.retainTaken(r, 0)
			return true
		}
		packet := w.retained.take(r.inode, &r.pinFD)
		owned := packet != nil
		if packet == nil {
			var errno unix.Errno
			packet, errno = w.receivePacket(r, false)
			if errno != 0 {
				return w.receiveRecvmmsgError(r, errno, now)
			}
		}
		r.taken = append(r.taken, recvmmsgTaken{packet: packet, owned: owned})
		if !notificationIDValid(r.listenerFD, r.request.ID) {
			w.retainTaken(r, 0)
			return true
		}
		if errno := w.deliver(r, &r.messages[r.next], packet); errno != 0 {
			return w.finishRecvmmsgError(r, errno)
		}
		r.received++
		r.next++
	}
}

// serviceRecvmmsgPeek fills the rest of a MSG_PEEK batch from the retained head
// if one exists, otherwise from a non-consuming kernel peek. Peeked data is
// never removed from either queue.
func (w *recvWorker) serviceRecvmmsgPeek(r *recvmmsgRequest, now time.Time) bool {
	packet := w.retained.peek(r.inode)
	if packet == nil {
		var errno unix.Errno
		packet, errno = w.receivePacket(r, true)
		if errno != 0 {
			return w.receiveRecvmmsgError(r, errno, now)
		}
	}
	for r.next < len(r.messages) {
		if !notificationIDValid(r.listenerFD, r.request.ID) {
			w.retainTaken(r, 0)
			return true
		}
		if errno := w.deliver(r, &r.messages[r.next], packet); errno != 0 {
			return w.finishRecvmmsgError(r, errno)
		}
		r.received++
		r.next++
	}
	return w.completeRecvmmsg(r, seccompNotifResp{Val: int64(r.received)})
}

// receiveRecvmmsgError decides whether an empty receive is a wait point for
// this request or its final result.
func (w *recvWorker) receiveRecvmmsgError(r *recvmmsgRequest, errno unix.Errno, now time.Time) bool {
	if (errno == unix.EAGAIN || errno == unix.EWOULDBLOCK) && r.canWait() && !r.expired(now) {
		w.ownTaken(r)
		return false
	}
	return w.finishRecvmmsgError(r, errno)
}

func (w *recvWorker) finishRecvmmsgError(r *recvmmsgRequest, errno unix.Errno) bool {
	if r.received > 0 {
		return w.completeRecvmmsg(r, seccompNotifResp{Val: int64(r.received)})
	}
	return w.completeRecvmmsg(r, seccompNotifResp{Error: -int32(errno)})
}

// receivePacket receives one complete datagram into the worker's reusable
// scratch buffers. Full datagrams are preserved for replay even when the
// caller's iovecs are smaller; truncation is reproduced at delivery.
func (w *recvWorker) receivePacket(r *recvmmsgRequest, peek bool) (*recvPacket, unix.Errno) {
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
		n, oobn, returned, from, err = unix.Recvmsg(r.fd, w.payload, w.control, flags|unix.MSG_DONTWAIT)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, errnoFromError(err)
	}
	payload := w.payload[:min(n, len(w.payload))]
	var control []byte
	if oobn > 0 {
		control = w.control[:min(oobn, len(w.control))]
	}
	source := w.appendReplySource(from)
	if !peek {
		payload = w.appendArena(payload)
		control = w.appendArena(control)
	}
	// Reuse a per-request packet slot or the worker's peek scratch so a batch
	// does not allocate metadata for every datagram.
	var packet *recvPacket
	switch {
	case peek:
		packet = &w.peekPacket
	case r.packetNext < len(r.packetSlots):
		packet = &r.packetSlots[r.packetNext]
		r.packetNext++
	default:
		packet = &recvPacket{}
	}
	*packet = recvPacket{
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
func (w *recvWorker) appendReplySource(from unix.Sockaddr) []byte {
	start := len(w.arena)
	switch from := from.(type) {
	case *unix.SockaddrInet4:
		w.arena = append(w.arena, make([]byte, 16)...)
		raw := w.arena[start:]
		binary.NativeEndian.PutUint16(raw[0:2], unix.AF_INET)
		binary.BigEndian.PutUint16(raw[2:4], uint16(from.Port))
		copy(raw[4:8], from.Addr[:])
		return raw
	case *unix.SockaddrInet6:
		w.arena = append(w.arena, make([]byte, 28)...)
		raw := w.arena[start:]
		binary.NativeEndian.PutUint16(raw[0:2], unix.AF_INET6)
		binary.BigEndian.PutUint16(raw[2:4], uint16(from.Port))
		copy(raw[8:24], from.Addr[:])
		binary.NativeEndian.PutUint32(raw[24:28], from.ZoneId)
		return raw
	default:
		return nil
	}
}

func (w *recvWorker) appendArena(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	start := len(w.arena)
	w.arena = append(w.arena, data...)
	return w.arena[start:]
}

// ownTaken copies arena-backed packets out before a request yields to the poll
// loop, so the arena can be reused by the next request.
func (w *recvWorker) ownTaken(r *recvmmsgRequest) {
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
func (w *recvWorker) deliver(r *recvmmsgRequest, message *recvmmsgMessage, packet *recvPacket) unix.Errno {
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
	control, controlFlags := w.truncateControl(message, packet.control)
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
func (w *recvWorker) truncateControl(message *recvmmsgMessage, stored []byte) ([]byte, int) {
	capacity := 0
	if message.header.Control != 0 {
		capacity = int(min(message.header.Controllen, uint64(egressControlDataLimit)))
	}
	control, truncated := rebuildRecvControl(stored, capacity, w.controlOut)
	w.controlOut = control
	if truncated {
		return control, unix.MSG_CTRUNC
	}
	return control, 0
}

// completeRecvmmsg validates the notification, sends the syscall result, and
// releases delivered datagrams. Any datagram consumed but not delivered, or
// whose reply failed (including ENOENT), is retained for replay.
func (w *recvWorker) completeRecvmmsg(r *recvmmsgRequest, response seccompNotifResp) bool {
	response.ID = r.request.ID
	if !notificationIDValid(r.listenerFD, r.request.ID) {
		w.retainTaken(r, 0)
		return true
	}
	if err := ioctlNotifSend(r.listenerFD, &response); err != nil {
		w.retainTaken(r, 0)
		return true
	}
	delivered := 0
	if response.Error == 0 {
		delivered = min(int(response.Val), len(r.taken))
	}
	w.retainTaken(r, delivered)
	return true
}

func (w *recvWorker) retainTaken(r *recvmmsgRequest, delivered int) {
	delivered = max(0, min(delivered, len(r.taken)))
	keep := r.taken[delivered:]
	if len(keep) == 0 {
		r.taken = nil
		return
	}
	packets := make([]*recvPacket, 0, len(keep))
	for i := range keep {
		packet := keep[i].packet
		if !keep[i].owned {
			packet = packet.clone()
		}
		packets = append(packets, packet)
	}
	r.taken = nil
	w.retained.restore(r.inode, &r.pinFD, &r.fd, packets)
}
