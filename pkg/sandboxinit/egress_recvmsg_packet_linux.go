//go:build linux

package sandboxinit

import (
	"bytes"
	"encoding/binary"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// recvRetainedPacketLimit and recvRetainedSocketLimit bound the shared
	// recovery cache's memory and pinned socket descriptors. When the cache is
	// full, the oldest retained socket (or the tail of the only socket) is
	// evicted; a live receive is never refused because of retained data.
	recvRetainedPacketLimit = 1024
	recvRetainedSocketLimit = 256
	// recvRetainedLifetime drops abandoned data whose socket never receives
	// again, so its pin descriptor cannot be held forever.
	recvRetainedLifetime = 5 * time.Minute
)

// recvPacket is one complete datagram captured from a mapped socket. It is both
// the in-flight unit of work and the retained replay entry, so a canceled
// recvmsg or recvmmsg delivery can be replayed by either syscall. Only the
// supervisor receive worker accesses retained packets.
type recvPacket struct {
	payload []byte
	control []byte
	source  []byte
	flags   int
	length  int
}

func (p *recvPacket) clone() *recvPacket {
	return &recvPacket{
		payload: append([]byte(nil), p.payload...),
		control: append([]byte(nil), p.control...),
		source:  append([]byte(nil), p.source...),
		flags:   p.flags,
		length:  p.length,
	}
}

// recvPacketEntry holds the datagrams retained for one socket and one
// descriptor that pins its inode while they wait. The retained data is only
// accessed by the single receive worker.
type recvPacketEntry struct {
	fd      int
	packets []*recvPacket
	expires time.Time
}

type recvPacketCache struct {
	sockets map[uint64]*recvPacketEntry
	packets int
}

func newRecvPacketCache() recvPacketCache {
	return recvPacketCache{sockets: make(map[uint64]*recvPacketEntry)}
}

func (m *recvPacketCache) empty() bool {
	return len(m.sockets) == 0
}

func (m *recvPacketCache) peek(inode uint64) *recvPacket {
	entry := m.sockets[inode]
	if entry == nil || len(entry.packets) == 0 {
		return nil
	}
	return entry.packets[0]
}

// take pops the oldest retained datagram. Emptying an entry transfers its
// inode-pin descriptor to the request so a failed reply can restore the queue
// without reopening the socket.
func (m *recvPacketCache) take(inode uint64, pinFD *int) *recvPacket {
	entry := m.sockets[inode]
	if entry == nil || len(entry.packets) == 0 {
		return nil
	}
	packet := entry.packets[0]
	entry.packets[0] = nil
	entry.packets = entry.packets[1:]
	m.packets--
	if len(entry.packets) == 0 {
		if *pinFD >= 0 {
			_ = unix.Close(*pinFD)
		}
		*pinFD = entry.fd
		delete(m.sockets, inode)
	}
	return packet
}

// discardHead drops the head datagram after it was committed to a recvmsg
// caller. The entry's pin closes when its last packet is consumed.
func (m *recvPacketCache) discardHead(inode uint64) {
	entry := m.sockets[inode]
	if entry == nil || len(entry.packets) == 0 {
		return
	}
	entry.packets[0] = nil
	entry.packets = entry.packets[1:]
	m.packets--
	if len(entry.packets) == 0 {
		_ = unix.Close(entry.fd)
		delete(m.sockets, inode)
	}
}

// restore puts consumed packets back ahead of anything retained by another
// request later. packets is in stream order: the first consumed packet is
// replayed first. The caller's pin or request descriptor supplies the inode pin
// when no retained entry for the socket remains.
func (m *recvPacketCache) restore(inode uint64, pinFD, requestFD *int, packets []*recvPacket) {
	if len(packets) == 0 {
		if pinFD != nil && *pinFD >= 0 {
			_ = unix.Close(*pinFD)
			*pinFD = -1
		}
		return
	}
	if m.sockets == nil {
		m.sockets = make(map[uint64]*recvPacketEntry)
	}
	entry := m.sockets[inode]
	if entry == nil {
		fd := -1
		if pinFD != nil && *pinFD >= 0 {
			fd = *pinFD
			*pinFD = -1
			if requestFD != nil && *requestFD >= 0 {
				_ = unix.Close(*requestFD)
				*requestFD = -1
			}
		} else if requestFD != nil && *requestFD >= 0 {
			fd = *requestFD
			*requestFD = -1
		}
		entry = &recvPacketEntry{fd: fd, expires: time.Now().Add(recvRetainedLifetime)}
		m.sockets[inode] = entry
	} else {
		if pinFD != nil && *pinFD >= 0 {
			_ = unix.Close(*pinFD)
			*pinFD = -1
		}
		if requestFD != nil && *requestFD >= 0 {
			_ = unix.Close(*requestFD)
			*requestFD = -1
		}
		entry.expires = time.Now().Add(recvRetainedLifetime)
	}
	entry.packets = append(packets, entry.packets...)
	m.packets += len(packets)
	m.enforceLimits(inode)
}

// enforceLimits evicts the oldest other socket first. If only keep's socket is
// present and it alone exceeds the packet bound, its tail (latest stream
// position) is dropped so the stream head stays available for replay.
func (m *recvPacketCache) enforceLimits(keep uint64) {
	for m.packets > recvRetainedPacketLimit || len(m.sockets) > recvRetainedSocketLimit {
		var victim uint64
		found := false
		var expires time.Time
		for inode, entry := range m.sockets {
			if inode == keep {
				continue
			}
			if !found || entry.expires.Before(expires) {
				victim, expires, found = inode, entry.expires, true
			}
		}
		if !found {
			entry := m.sockets[keep]
			if entry == nil || len(entry.packets) <= 1 {
				return
			}
			excess := m.packets - recvRetainedPacketLimit
			if excess <= 0 {
				return
			}
			drop := min(excess, len(entry.packets)-1)
			tail := entry.packets[len(entry.packets)-drop:]
			clear(tail)
			entry.packets = entry.packets[:len(entry.packets)-drop]
			m.packets -= drop
			return
		}
		entry := m.sockets[victim]
		_ = unix.Close(entry.fd)
		m.packets -= len(entry.packets)
		delete(m.sockets, victim)
	}
}

func (m *recvPacketCache) expire(now time.Time) {
	for inode, entry := range m.sockets {
		if now.After(entry.expires) {
			_ = unix.Close(entry.fd)
			m.packets -= len(entry.packets)
			delete(m.sockets, inode)
		}
	}
}

func (m *recvPacketCache) close() {
	for inode, entry := range m.sockets {
		_ = unix.Close(entry.fd)
		delete(m.sockets, inode)
	}
	m.packets = 0
}

// readDNSRecvmsgPacket consumes one complete datagram. Probing with MSG_TRUNC
// learns the full datagram length even if the caller's buffer is short, and
// grows ancillary space only when the kernel says it is needed so a canceled
// reply can later be replayed for a caller with a different iovec or control
// layout.
func readDNSRecvmsgPacket(fd, flags int) (*recvPacket, error) {
	control := make([]byte, unix.CmsgSpace(int(unsafe.Sizeof(unix.Timeval{}))))
	var size int
	for {
		n, _, returned, _, err := unix.Recvmsg(fd, nil, control, flags|unix.MSG_PEEK|unix.MSG_TRUNC|unix.MSG_DONTWAIT)
		if err != nil {
			return nil, err
		}
		size = n
		if returned&unix.MSG_CTRUNC == 0 || len(control) >= egressDatagramLimit {
			break
		}
		control = make([]byte, min(len(control)*2, egressDatagramLimit))
	}
	payload := make([]byte, min(size, egressDatagramLimit))
	n, oobn, returned, from, err := unix.Recvmsg(fd, payload, control, flags|unix.MSG_DONTWAIT)
	if err != nil {
		return nil, err
	}
	if oobn == 0 {
		control = nil
	} else {
		control = bytes.Clone(control[:oobn])
	}
	return &recvPacket{
		payload: payload[:min(n, len(payload))],
		control: control,
		source:  rawDNSReplySource(from),
		flags:   returned,
		length:  size,
	}, nil
}

// message presents a captured datagram through one recvmsg caller's iovec,
// control, and flag layout. The caller's exact iovec lengths were already used
// for kernel validation; this reproduces kernel payload and ancillary
// truncation for the replay or peeked packet.
func (p *recvPacket) message(r *dnsRecvmsg) (payload, control []byte, n, flags int) {
	requestFlags := int(r.request.Data.Args[2])
	n = min(r.size, len(p.payload))
	payload = p.payload[:n]
	flags = p.flags &^ (unix.MSG_TRUNC | unix.MSG_CMSG_CLOEXEC)
	flags |= requestFlags & unix.MSG_CMSG_CLOEXEC
	if n < p.length {
		flags |= unix.MSG_TRUNC
		if requestFlags&unix.MSG_TRUNC != 0 {
			n = p.length
		}
	}
	capacity := 0
	if r.message.Control != 0 {
		capacity = int(min(r.message.Controllen, uint64(len(p.control))))
	}
	control, truncated := rebuildRecvControl(p.control, capacity, nil)
	if truncated {
		flags |= unix.MSG_CTRUNC
	}
	return payload, control, n, flags
}

// rebuildRecvControl rebuilds the target's control buffer from the complete
// datagram ancillary data, reproducing kernel cmsg truncation and MSG_CTRUNC.
// out may be reused scratch; the returned slice aliases it.
func rebuildRecvControl(stored []byte, capacity int, out []byte) ([]byte, bool) {
	out = out[:0]
	truncated := false
	for offset := 0; offset < len(stored); {
		if offset+egressCmsgHeaderSize > len(stored) {
			truncated = true
			break
		}
		length := int(binary.NativeEndian.Uint64(stored[offset : offset+8]))
		if length < egressCmsgHeaderSize || length > len(stored)-offset {
			truncated = true
			break
		}
		available := capacity - len(out)
		if available < egressCmsgHeaderSize {
			truncated = true
			break
		}
		copied := min(length, available)
		start := len(out)
		size := min(unix.CmsgSpace(length-egressCmsgHeaderSize), min(available, len(stored)-offset))
		out = append(out, stored[offset:offset+size]...)
		binary.NativeEndian.PutUint64(out[start:start+8], uint64(copied))
		if copied < length {
			truncated = true
			break
		}
		offset += unix.CmsgSpace(length - egressCmsgHeaderSize)
	}
	return out, truncated
}
