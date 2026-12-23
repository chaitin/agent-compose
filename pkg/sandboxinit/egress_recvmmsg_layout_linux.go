//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"time"

	"golang.org/x/sys/unix"
)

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
