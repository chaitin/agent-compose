//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"errors"
	"os"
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

// handleEnforceRecvmmsg restores reply source addresses for receive batches on
// mapped sockets. Any layout or timeout shape it cannot emulate safely is
// handed to the kernel unchanged, preserving normal receive semantics (with
// the historical limitation that such a batch sees the loopback relay source).
func (s *egressSupervisor) handleEnforceRecvmmsg(listenerFD int, request *seccompNotif, sessionID, marker string) {
	pid := int(request.PID)
	fd := int(request.Data.Args[0])
	flags := int(request.Data.Args[3])
	if flags&unix.MSG_ERRQUEUE != 0 || !s.isDNSTargetSocket(pid, fd) {
		replyContinue(listenerFD, request.ID)
		return
	}
	duplicate, err := duplicateTargetFD(pid, fd)
	if err != nil {
		replyContinue(listenerFD, request.ID)
		return
	}
	defer func() { _ = unix.Close(duplicate) }()
	mapping, ok, err := s.socketReplyMapping(duplicate)
	if err != nil || !ok || mapping.empty() {
		replyContinue(listenerFD, request.ID)
		return
	}
	socketType, err := unix.GetsockoptInt(duplicate, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || socketType != unix.SOCK_DGRAM {
		replyContinue(listenerFD, request.ID)
		return
	}
	count := uint32(request.Data.Args[2])
	base := request.Data.Args[1]
	if count == 0 || count > egressRecvmmsgBatchLimit || base == 0 {
		replyContinue(listenerFD, request.ID)
		return
	}
	messages, ok := readRecvmmsgLayout(pid, base, int(count))
	if !ok {
		replyContinue(listenerFD, request.ID)
		return
	}
	timeout, timeoutSpecified, ok := readRecvmmsgTimeout(pid, request.Data.Args[4])
	if !ok {
		replyContinue(listenerFD, request.ID)
		return
	}
	nonblocking := isNonblocking(duplicate) || flags&unix.MSG_DONTWAIT != 0
	var waitBudget time.Duration
	if !nonblocking {
		waitBudget = recvmmsgWaitBudget(duplicate, timeout, timeoutSpecified, s.connectTimeout)
		if waitBudget <= 0 {
			nonblocking = true
		}
	}
	deadline := time.Now().Add(waitBudget)
	waitForOne := flags&unix.MSG_WAITFORONE != 0
	received := 0
	for index := range messages {
		message := &messages[index]
		wait := !nonblocking && (index == 0 || !waitForOne)
		payload, control, n, recvFlags, from, errno := receiveRecvmmsgOne(duplicate, message, flags, wait, deadline)
		if errno != 0 {
			if errno == unix.EAGAIN || errno == unix.EWOULDBLOCK {
				if received == 0 {
					replyConnect(listenerFD, request.ID, unix.EAGAIN)
					return
				}
				break
			}
			if received == 0 {
				replyConnect(listenerFD, request.ID, errno)
				return
			}
			break
		}
		actual := rawDNSReplySource(from)
		restored := restoreReplySource(mapping.raw, mapping.peer, mapping.flows, actual)
		if len(restored) == 0 {
			restored = actual
		}
		if err := writeRecvmmsgMessage(pid, base, message, payload, control, restored, n, recvFlags); err != nil {
			if received == 0 {
				replyConnect(listenerFD, request.ID, unix.EFAULT)
				return
			}
			break
		}
		received++
	}
	_ = ioctlNotifSend(listenerFD, &seccompNotifResp{ID: request.ID, Val: int64(received)})
}

// readRecvmmsgLayout snapshots every target mmsghdr and iovec before any
// datagram is consumed, so an unsupported shape can fall back without partial
// emulation.
func readRecvmmsgLayout(pid int, base uint64, count int) ([]recvmmsgMessage, bool) {
	messages := make([]recvmmsgMessage, count)
	for index := 0; index < count; index++ {
		header, err := readTargetMsghdr(pid, base+uint64(index)*egressMmsghdrSize)
		if err != nil {
			return nil, false
		}
		if header.Iovlen == 0 || header.Iovlen > egressRecvmmsgIovLimit ||
			header.Controllen > egressControlDataLimit ||
			header.Control == 0 && header.Controllen != 0 ||
			header.Name == 0 && header.Namelen != 0 {
			return nil, false
		}
		descriptors := make([]byte, int(header.Iovlen)*16)
		if err := readTargetMemory(pid, header.Iov, descriptors); err != nil {
			return nil, false
		}
		capacity := 0
		for offset := 0; offset+16 <= len(descriptors); offset += 16 {
			length := binary.NativeEndian.Uint64(descriptors[offset+8 : offset+16])
			if length > uint64(egressDatagramLimit) {
				length = uint64(egressDatagramLimit)
			}
			if int(length) > egressDatagramLimit-capacity {
				length = uint64(egressDatagramLimit - capacity)
			}
			capacity += int(length)
			if capacity == egressDatagramLimit {
				break
			}
		}
		if capacity == 0 {
			return nil, false
		}
		messages[index] = recvmmsgMessage{
			index:       index,
			header:      header,
			descriptors: descriptors,
			capacity:    capacity,
		}
	}
	return messages, true
}

func readRecvmmsgTimeout(pid int, pointer uint64) (time.Duration, bool, bool) {
	if pointer == 0 {
		return 0, false, true
	}
	buffer := make([]byte, 16)
	if err := readTargetMemory(pid, pointer, buffer); err != nil {
		return 0, false, false
	}
	seconds := int64(binary.NativeEndian.Uint64(buffer[0:8]))
	nanoseconds := int64(binary.NativeEndian.Uint64(buffer[8:16]))
	if seconds < 0 || nanoseconds < 0 || nanoseconds >= int64(time.Second) {
		return 0, false, false
	}
	if seconds > int64((1<<62)/int64(time.Second)) {
		return time.Duration(1 << 62), true, true
	}
	return time.Duration(seconds)*time.Second + time.Duration(nanoseconds), true, true
}

// recvmmsgWaitBudget mirrors the wait bound a blocking call would observe:
// explicit timeout, then SO_RCVTIMEO, then init's bounded connect timeout so a
// blocking workload cannot stall the notification loop indefinitely.
func recvmmsgWaitBudget(fd int, timeout time.Duration, specified bool, fallback time.Duration) time.Duration {
	if specified {
		return timeout
	}
	if value, err := unix.GetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO); err == nil && (value.Sec != 0 || value.Usec != 0) {
		if value.Sec > int64((1<<62)/int64(time.Second)) {
			return time.Duration(1 << 62)
		}
		return time.Duration(value.Sec)*time.Second + time.Duration(value.Usec)*time.Microsecond
	}
	if fallback <= 0 {
		fallback = egressConnectTimeout
	}
	return fallback
}

func receiveRecvmmsgOne(fd int, message *recvmmsgMessage, flags int, wait bool, deadline time.Time) ([]byte, []byte, int, int, unix.Sockaddr, unix.Errno) {
	buffer := make([]byte, message.capacity)
	var controlBuffer []byte
	if message.header.Control != 0 && message.header.Controllen > 0 {
		controlBuffer = make([]byte, int(message.header.Controllen))
	}
	recvFlags := flags &^ unix.MSG_WAITFORONE
	for {
		if wait {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return nil, nil, 0, 0, nil, unix.EAGAIN
			}
			if err := waitFD(fd, unix.POLLIN, remaining); err != nil {
				if errors.Is(err, os.ErrDeadlineExceeded) {
					return nil, nil, 0, 0, nil, unix.EAGAIN
				}
				return nil, nil, 0, 0, nil, errnoFromError(err)
			}
		}
		n, oobn, returnedFlags, from, err := unix.Recvmsg(fd, buffer, controlBuffer, recvFlags|unix.MSG_DONTWAIT)
		if err == nil {
			payload := buffer[:min(n, len(buffer))]
			var control []byte
			if controlBuffer != nil && oobn > 0 {
				control = controlBuffer[:min(oobn, len(controlBuffer))]
			}
			return payload, control, n, returnedFlags, from, 0
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			if wait {
				continue
			}
			return nil, nil, 0, 0, nil, unix.EAGAIN
		}
		return nil, nil, 0, 0, nil, errnoFromError(err)
	}
}

//nolint:revive // the target address, layout snapshot and kernel-shaped result fields are positional
func writeRecvmmsgMessage(pid int, base uint64, message *recvmmsgMessage, payload, control, restored []byte, n, recvFlags int) error {
	if err := writeTargetIovecPayload(pid, message.descriptors, payload); err != nil {
		return err
	}
	address := base + uint64(message.index)*egressMmsghdrSize
	var nameLength [4]byte
	if message.header.Name != 0 {
		copyLen := min(int(message.header.Namelen), len(restored))
		if copyLen > 0 {
			if err := writeTargetMemory(pid, message.header.Name, restored[:copyLen]); err != nil {
				return err
			}
		}
		binary.NativeEndian.PutUint32(nameLength[:], uint32(len(restored)))
	}
	if err := writeTargetMemory(pid, address+8, nameLength[:]); err != nil {
		return err
	}
	controlWritten := 0
	if message.header.Control != 0 && len(control) > 0 {
		controlWritten = len(control)
		if err := writeTargetMemory(pid, message.header.Control, control); err != nil {
			return err
		}
	}
	var controlLength [8]byte
	binary.NativeEndian.PutUint64(controlLength[:], uint64(controlWritten))
	if err := writeTargetMemory(pid, address+40, controlLength[:]); err != nil {
		return err
	}
	var returnedFlags [4]byte
	binary.NativeEndian.PutUint32(returnedFlags[:], uint32(recvFlags))
	if err := writeTargetMemory(pid, address+48, returnedFlags[:]); err != nil {
		return err
	}
	var messageLength [4]byte
	binary.NativeEndian.PutUint32(messageLength[:], uint32(n))
	return writeTargetMemory(pid, address+egressMmsghdrMsgLenOffset, messageLength[:])
}

func writeTargetIovecPayload(pid int, descriptors, payload []byte) error {
	for offset := 0; offset+16 <= len(descriptors) && len(payload) > 0; offset += 16 {
		base := binary.NativeEndian.Uint64(descriptors[offset : offset+8])
		length := binary.NativeEndian.Uint64(descriptors[offset+8 : offset+16])
		if length == 0 {
			continue
		}
		copyLen := len(payload)
		if length < uint64(copyLen) {
			copyLen = int(length)
		}
		if err := writeTargetMemory(pid, base, payload[:copyLen]); err != nil {
			return err
		}
		payload = payload[copyLen:]
	}
	return nil
}
