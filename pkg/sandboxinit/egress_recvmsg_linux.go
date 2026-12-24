//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

type dnsRecvmsg struct {
	request     seccompNotif
	listenerFD  int
	inode       uint64
	fd          int
	original    []byte
	peer        []byte
	flows       map[netip.AddrPort][]byte
	source      []byte
	message     targetMsghdr
	descriptors []byte
	size        int
	started     time.Time
	timeout     unix.Timeval
	nonblocking bool
}

// prepareDNSRecvmsg snapshots the receive layout, without consuming a packet.
// Sockets without a destination mapping (DNS stub or UDP relay) retain the
// kernel path, including Unix descriptor passing.
func (s *egressSupervisor) prepareDNSRecvmsg(listenerFD int, request *seccompNotif) *dnsRecvmsg {
	if int(request.Data.Args[2])&unix.MSG_ERRQUEUE != 0 || !s.isDNSTargetSocket(int(request.PID), int(request.Data.Args[0])) {
		replyContinue(listenerFD, request.ID)
		return nil
	}
	fd, err := duplicateTargetFD(int(request.PID), int(request.Data.Args[0]))
	if err != nil {
		replyConnect(listenerFD, request.ID, errnoFromError(err))
		return nil
	}
	mapping, ok, err := s.socketReplyMapping(fd)
	if err != nil {
		_ = unix.Close(fd)
		replyConnect(listenerFD, request.ID, errnoFromError(err))
		return nil
	}
	if ok {
		socketType, socketErr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
		ok = socketErr == nil && socketType == unix.SOCK_DGRAM && !mapping.empty()
	}
	if !ok {
		_ = unix.Close(fd)
		replyContinue(listenerFD, request.ID)
		return nil
	}
	ownedListener, err := unix.FcntlInt(uintptr(listenerFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(fd)
		replyConnect(listenerFD, request.ID, errnoFromError(err))
		return nil
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = unix.Close(fd)
		_ = unix.Close(ownedListener)
		replyConnect(listenerFD, request.ID, errnoFromError(err))
		return nil
	}
	receive := &dnsRecvmsg{
		request:    *request,
		listenerFD: ownedListener,
		fd:         fd,
		inode:      stat.Ino,
		original:   mapping.raw,
		peer:       mapping.peer,
		flows:      mapping.flows,
	}
	if errno := receive.readLayout(); errno != 0 {
		receive.close()
		replyConnect(listenerFD, request.ID, errno)
		return nil
	}
	return receive
}

func (r *dnsRecvmsg) readLayout() unix.Errno {
	message, err := readTargetMsghdr(int(r.request.PID), r.request.Data.Args[1])
	if err != nil {
		return unix.EFAULT
	}
	if message.Name != 0 && int32(message.Namelen) < 0 {
		return unix.EINVAL
	}
	// Linux UIO_MAXIOV; sendmsg's smaller policy limit is not a recvmsg ABI limit.
	if message.Iovlen > 1024 {
		return unix.EMSGSIZE
	}
	descriptors, err := readTargetMemoryBytes(int(r.request.PID), message.Iov, int(message.Iovlen)*16)
	if err != nil {
		return unix.EFAULT
	}
	var total uint64
	for offset := 0; offset < len(descriptors); offset += 16 {
		length := binary.NativeEndian.Uint64(descriptors[offset+8 : offset+16])
		if length > uint64(1<<63-1) {
			return unix.EINVAL
		}
		total += min(length, uint64(egressDatagramLimit)-total)
	}
	r.message, r.descriptors, r.size = message, descriptors, int(total)
	r.nonblocking = isNonblocking(r.fd) || int(r.request.Data.Args[2])&(unix.MSG_DONTWAIT|unix.MSG_ERRQUEUE) != 0
	if r.nonblocking {
		return 0
	}
	timeout, err := unix.GetsockoptTimeval(r.fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO)
	if err != nil {
		return errnoFromError(err)
	}
	r.started, r.timeout = time.Now(), *timeout
	return 0
}

// Compare seconds separately: a valid SO_RCVTIMEO can exceed time.Duration.
func (r *dnsRecvmsg) expired(now time.Time) bool {
	if r.timeout.Sec == 0 && r.timeout.Usec == 0 {
		return false
	}
	elapsed := now.Sub(r.started)
	seconds := int64(elapsed / time.Second)
	return seconds > r.timeout.Sec || seconds == r.timeout.Sec && int64(elapsed%time.Second/time.Microsecond) >= r.timeout.Usec
}

// waitTime clamps before converting the timeval to Duration so huge socket
// timeouts cannot overflow. The periodic bound is for cancellation checks, not
// receive expiry.
func (r *dnsRecvmsg) waitTime(now time.Time) time.Duration {
	if r.nonblocking || r.expired(now) {
		return 0
	}
	if r.timeout.Sec == 0 && r.timeout.Usec == 0 {
		return 100 * time.Millisecond
	}
	elapsed := now.Sub(r.started)
	seconds := r.timeout.Sec - int64(elapsed/time.Second)
	if seconds > 1 {
		return 100 * time.Millisecond
	}
	return min(100*time.Millisecond, time.Duration(seconds)*time.Second+time.Duration(r.timeout.Usec)*time.Microsecond-elapsed%time.Second)
}

func (r *dnsRecvmsg) recvInode() uint64     { return r.inode }
func (r *dnsRecvmsg) recvFD() int           { return r.fd }
func (r *dnsRecvmsg) recvListenerFD() int   { return r.listenerFD }
func (r *dnsRecvmsg) recvNotifID() uint64   { return r.request.ID }
func (r *dnsRecvmsg) recvNonblocking() bool { return r.nonblocking }

func (r *dnsRecvmsg) recvExpired(now time.Time) bool { return r.expired(now) }

func (r *dnsRecvmsg) recvPollWait(now time.Time) time.Duration { return r.waitTime(now) }

// recvAbandon drops a pending recvmsg that never consumed a datagram. Any
// packet it may have consumed is retained by recvAttempt before it finishes.
func (r *dnsRecvmsg) recvAbandon(*recvWorker) {}

// recvAttempt advances one recvmsg using the shared retained-packet cache. The
// cache holds the stream head for the socket; a committed non-peek receive
// removes it, while peek or a canceled/failed reply leaves it at the head.
func (r *dnsRecvmsg) recvAttempt(w *recvWorker, now time.Time) bool {
	cached := w.retained.peek(r.inode)
	done, retained := r.try(cached, now)
	switch {
	case !done:
		return false
	case retained == nil:
		if cached != nil {
			w.retained.discardHead(r.inode)
		}
	case cached == nil:
		r.retainPacket(w, retained)
	}
	return true
}

// retainPacket puts a datagram consumed by a canceled or failed reply into the
// shared recovery cache, transferring this request's socket duplicate to pin
// the inode until replay.
func (r *dnsRecvmsg) retainPacket(w *recvWorker, packet *recvPacket) {
	w.retained.restore(r.inode, nil, &r.fd, []*recvPacket{packet})
}

// isDNSTargetSocket uses the existing inode cache before the expensive pidfd
// duplication. Despite the historical name it matches every mapped socket,
// including connected and unconnected UDP relay sockets awaiting source
// restoration.
// Re-reading the fd symlink handles dup, fork and fd-number reuse; the
// duplicated descriptor is checked again before any emulation takes place.
func (s *egressSupervisor) isDNSTargetSocket(pid, fd int) bool {
	link, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%d", pid, fd))
	if err != nil {
		return false
	}
	inode, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]"), 10, 64)
	if err != nil {
		return false
	}
	s.dnsMu.Lock()
	_, ok := s.dnsSockets[inode]
	s.dnsMu.Unlock()
	return ok
}

func (r *dnsRecvmsg) close() {
	if r.fd >= 0 {
		_ = unix.Close(r.fd)
	}
	_ = unix.Close(r.listenerFD)
}

// try first peeks through the original layout to retain kernel validation.
// A complete consumed packet remains owned by the worker until NOTIF_SEND
// commits the result. If the notification disappears it is replayed on the
// next receive of the same socket, including across different exec listeners
// and recvmmsg calls.
func (r *dnsRecvmsg) try(cached *recvPacket, now time.Time) (bool, *recvPacket) {
	if !notificationIDValid(r.listenerFD, r.request.ID) {
		return true, cached
	}
	buffer := make([]byte, r.size)
	var control []byte
	if r.message.Control != 0 {
		control = make([]byte, int(min(r.message.Controllen, uint64(egressDatagramLimit))))
	}
	n, controlSize, flags, err := r.receive(buffer, control, unix.MSG_PEEK)
	if cached != nil && errors.Is(err, unix.EAGAIN) {
		// The retained packet was consumed before this notification arrived;
		// UDP ignores MSG_OOB, so an empty kernel queue must still replay it.
		err = nil
	}
	if errors.Is(err, unix.EAGAIN) && !r.nonblocking && !r.expired(now) {
		return false, cached
	}
	if err != nil {
		replyConnect(r.listenerFD, r.request.ID, errnoFromError(err))
		return true, cached
	}
	if !notificationIDValid(r.listenerFD, r.request.ID) {
		return true, cached
	}
	peek := int(r.request.Data.Args[2])&unix.MSG_PEEK != 0
	packet := cached
	if packet == nil && !peek {
		packet, err = readDNSRecvmsgPacket(r.fd, int(r.request.Data.Args[2]))
		if err != nil {
			if errors.Is(err, unix.EAGAIN) && !r.nonblocking && !r.expired(now) {
				return false, nil
			}
			replyConnect(r.listenerFD, r.request.ID, errnoFromError(err))
			return true, nil
		}
	}
	if packet != nil {
		buffer, control, n, flags = packet.message(r)
		r.source = packet.source
	} else {
		buffer, control = buffer[:min(n, len(buffer))], control[:controlSize]
	}
	return true, r.complete(packet, buffer, control, n, flags)
}

// complete validates the notification, sends the syscall result, and returns
// the packet that must remain retained. A nil result means the caller consumed
// the packet (or none was involved).
func (r *dnsRecvmsg) complete(packet *recvPacket, payload, control []byte, n, flags int) *recvPacket {
	if !notificationIDValid(r.listenerFD, r.request.ID) {
		return packet
	}
	response := seccompNotifResp{ID: r.request.ID, Val: int64(n)}
	if err := r.writeMessage(payload, control, flags); err != nil {
		response.Val = 0
		response.Error = -int32(unix.EFAULT)
	}
	if err := ioctlNotifSend(r.listenerFD, &response); err != nil {
		return packet
	}
	if int(r.request.Data.Args[2])&unix.MSG_PEEK == 0 && packet != nil {
		return nil
	}
	return packet
}

func (r *dnsRecvmsg) writeMessage(payload, control []byte, flags int) error {
	pid, address := int(r.request.PID), r.request.Data.Args[1]
	message, descriptors := r.message, r.descriptors
	original := restoreReplySource(r.original, r.peer, r.flows, r.source)
	for offset := 0; offset < len(descriptors) && len(payload) > 0; offset += 16 {
		base := binary.NativeEndian.Uint64(descriptors[offset : offset+8])
		length := int(min(binary.NativeEndian.Uint64(descriptors[offset+8:offset+16]), uint64(len(payload))))
		if err := writeTargetMemory(pid, base, payload[:length]); err != nil {
			return err
		}
		payload = payload[length:]
	}
	var nameLength [4]byte
	if message.Name != 0 {
		if err := writeTargetMemory(pid, message.Name, original[:min(int(message.Namelen), len(original))]); err != nil {
			return err
		}
		binary.NativeEndian.PutUint32(nameLength[:], uint32(len(original)))
		if err := writeTargetMemory(pid, address+8, nameLength[:]); err != nil {
			return err
		}
	}
	if err := writeTargetMemory(pid, message.Control, control); err != nil {
		return err
	}
	var controlLength [8]byte
	binary.NativeEndian.PutUint64(controlLength[:], uint64(len(control)))
	if err := writeTargetMemory(pid, address+40, controlLength[:]); err != nil {
		return err
	}
	var returnedFlags [4]byte
	binary.NativeEndian.PutUint32(returnedFlags[:], uint32(flags))
	return writeTargetMemory(pid, address+48, returnedFlags[:])
}

// Keep the original iovec lengths when asking the kernel to receive. Besides
// scatter placement, Linux validates the complete vector's address ranges even
// when the packet would fit into its first bytes. UDP bounds the copied payload.
func (r *dnsRecvmsg) receive(buffer, control []byte, extraFlags int) (int, int, int, error) {
	vectors := make([]unix.Iovec, len(r.descriptors)/16)
	offset := 0
	for index := range vectors {
		length := binary.NativeEndian.Uint64(r.descriptors[index*16+8 : index*16+16])
		if offset < len(buffer) {
			vectors[index].Base = &buffer[offset]
		}
		vectors[index].Len = length
		offset += int(min(length, uint64(len(buffer)-offset)))
	}
	var name unix.RawSockaddrAny
	message := unix.Msghdr{Name: (*byte)(unsafe.Pointer(&name)), Namelen: uint32(unsafe.Sizeof(name))}
	if len(vectors) > 0 {
		message.Iov = &vectors[0]
		message.Iovlen = uint64(len(vectors))
	}
	if len(control) > 0 {
		message.Control = &control[0]
		message.Controllen = uint64(len(control))
	}
	n, _, errno := unix.Syscall(unix.SYS_RECVMSG, uintptr(r.fd), uintptr(unsafe.Pointer(&message)), uintptr(int(r.request.Data.Args[2])|unix.MSG_DONTWAIT|extraFlags))
	if errno != 0 {
		return 0, 0, 0, errno
	}
	r.source = append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(&name)), min(int(message.Namelen), int(unsafe.Sizeof(name))))...)
	return int(n), int(message.Controllen), int(message.Flags), nil
}
