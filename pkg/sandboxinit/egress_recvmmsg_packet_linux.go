//go:build linux

package sandboxinit

import (
	"time"

	"golang.org/x/sys/unix"
)

const (
	// recvmmsgRetainedPacketLimit and recvmmsgRetainedSocketLimit bound the
	// recovery cache's memory and pinned socket descriptors. When the cache is
	// full, the oldest retained socket (or the tail of the only socket) is
	// evicted; a live receive is never refused because of retained data.
	recvmmsgRetainedPacketLimit = 1024
	recvmmsgRetainedSocketLimit = 256
	// recvmmsgRetainedLifetime drops abandoned data whose socket never receives
	// again, so its pin descriptor cannot be held forever.
	recvmmsgRetainedLifetime = 5 * time.Minute
)

// recvmmsgPacket is one complete datagram retained for replay after its reply
// was canceled or NOTIF_SEND failed.
type recvmmsgPacket struct {
	payload []byte
	control []byte
	source  []byte
	flags   int
	length  int
}

func (p *recvmmsgPacket) clone() *recvmmsgPacket {
	return &recvmmsgPacket{
		payload: append([]byte(nil), p.payload...),
		control: append([]byte(nil), p.control...),
		source:  append([]byte(nil), p.source...),
		flags:   p.flags,
		length:  p.length,
	}
}

// recvmmsgRetainedSocket holds the datagrams retained for one socket and one
// descriptor that pins its inode while they wait. The retained data is only
// accessed by the single recvmmsg worker.
type recvmmsgRetainedSocket struct {
	fd      int
	packets []*recvmmsgPacket
	expires time.Time
}

type recvmmsgRetained struct {
	sockets map[uint64]*recvmmsgRetainedSocket
	packets int
}

func newRecvmmsgRetained() recvmmsgRetained {
	return recvmmsgRetained{sockets: make(map[uint64]*recvmmsgRetainedSocket)}
}

func (m *recvmmsgRetained) peek(inode uint64) *recvmmsgPacket {
	entry := m.sockets[inode]
	if entry == nil || len(entry.packets) == 0 {
		return nil
	}
	return entry.packets[0]
}

// take pops the oldest retained datagram. Emptying an entry transfers its
// inode-pin descriptor to the request so a failed reply can restore the queue
// without reopening the socket.
func (m *recvmmsgRetained) take(inode uint64, pinFD *int) *recvmmsgPacket {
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

// restore puts consumed packets back ahead of anything retained by another
// request later. packets is in stream order: the first consumed packet is
// replayed first. The caller's pin or request descriptor supplies the inode pin
// when no retained entry for the socket remains.
func (m *recvmmsgRetained) restore(inode uint64, pinFD, requestFD *int, packets []*recvmmsgPacket) {
	if len(packets) == 0 {
		if pinFD != nil && *pinFD >= 0 {
			_ = unix.Close(*pinFD)
			*pinFD = -1
		}
		return
	}
	if m.sockets == nil {
		m.sockets = make(map[uint64]*recvmmsgRetainedSocket)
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
		entry = &recvmmsgRetainedSocket{fd: fd, expires: time.Now().Add(recvmmsgRetainedLifetime)}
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
		entry.expires = time.Now().Add(recvmmsgRetainedLifetime)
	}
	entry.packets = append(packets, entry.packets...)
	m.packets += len(packets)
	m.enforceLimits(inode)
}

// enforceLimits evicts the oldest other socket first. If only keep's socket is
// present and it alone exceeds the packet bound, its tail (latest stream
// position) is dropped so the stream head stays available for replay.
func (m *recvmmsgRetained) enforceLimits(keep uint64) {
	for m.packets > recvmmsgRetainedPacketLimit || len(m.sockets) > recvmmsgRetainedSocketLimit {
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
			excess := m.packets - recvmmsgRetainedPacketLimit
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

func (m *recvmmsgRetained) expire(now time.Time) {
	for inode, entry := range m.sockets {
		if now.After(entry.expires) {
			_ = unix.Close(entry.fd)
			m.packets -= len(entry.packets)
			delete(m.sockets, inode)
		}
	}
}

func (m *recvmmsgRetained) close() {
	for inode, entry := range m.sockets {
		_ = unix.Close(entry.fd)
		delete(m.sockets, inode)
	}
	m.packets = 0
}
