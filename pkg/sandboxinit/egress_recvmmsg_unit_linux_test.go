//go:build linux

package sandboxinit

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

type recvmmsgTestLayout struct {
	names    [][]byte
	payloads [][]byte
	controls [][]byte
	iovs     []unix.Iovec
	headers  []rawMmsghdr
}

// newRecvmmsgTestLayout builds a one-iovec-per-message batch in this process's
// memory. Pointer fields are valid while the returned layout is reachable.
func newRecvmmsgTestLayout(count, payloadCap, nameCap, controlCap int) *recvmmsgTestLayout {
	layout := &recvmmsgTestLayout{
		names:    make([][]byte, count),
		payloads: make([][]byte, count),
		controls: make([][]byte, count),
		iovs:     make([]unix.Iovec, count),
		headers:  make([]rawMmsghdr, count),
	}
	for index := 0; index < count; index++ {
		layout.names[index] = make([]byte, max(nameCap, 1))
		layout.payloads[index] = make([]byte, max(payloadCap, 1))
		layout.controls[index] = make([]byte, max(controlCap, 1))
		layout.iovs[index] = unix.Iovec{Base: &layout.payloads[index][0], Len: uint64(payloadCap)}
		layout.headers[index] = rawMmsghdr{Msg: rawMsghdr{
			Iov:     uint64(uintptr(unsafe.Pointer(&layout.iovs[index]))),
			Iovlen:  1,
			Control: uint64(uintptr(unsafe.Pointer(&layout.controls[index][0]))),
		}}
		if nameCap > 0 {
			layout.headers[index].Msg.Name = uint64(uintptr(unsafe.Pointer(&layout.names[index][0])))
			layout.headers[index].Msg.Namelen = uint32(nameCap)
		}
		if controlCap > 0 {
			layout.headers[index].Msg.Controllen = uint64(controlCap)
		} else {
			layout.headers[index].Msg.Control = 0
		}
	}
	return layout
}

func (l *recvmmsgTestLayout) base() uint64 {
	return uint64(uintptr(unsafe.Pointer(&l.headers[0])))
}

func TestRecvmmsgLayoutLimits(t *testing.T) {
	pid := os.Getpid()
	valid := newRecvmmsgTestLayout(2, 32, 28, 0)
	messages, ok := readRecvmmsgLayout(pid, valid.base(), 2)
	runtime.KeepAlive(valid)
	if !ok || len(messages) != 2 {
		t.Fatalf("valid layout rejected: ok=%t len=%d", ok, len(messages))
	}
	if messages[1].index != 1 || messages[1].capacity != 32 || len(messages[1].descriptors) != 16 {
		t.Fatalf("unexpected parsed message: %+v", messages[1])
	}

	cases := []struct {
		name   string
		adjust func(*recvmmsgTestLayout)
	}{
		{"zero iovecs", func(l *recvmmsgTestLayout) { l.headers[0].Msg.Iovlen = 0 }},
		{"too many iovecs", func(l *recvmmsgTestLayout) {
			iovs := make([]unix.Iovec, egressRecvmmsgIovLimit+1)
			payload := make([]byte, 8)
			for i := range iovs {
				iovs[i] = unix.Iovec{Base: &payload[0], Len: 1}
			}
			l.headers[0].Msg.Iov = uint64(uintptr(unsafe.Pointer(&iovs[0])))
			l.headers[0].Msg.Iovlen = uint64(len(iovs))
			// Keep the backing array alive after adjust returns.
			l.payloads = append(l.payloads, payload)
			l.iovs = append(l.iovs, iovs...)
			l.headers[0].Msg.Iov = uint64(uintptr(unsafe.Pointer(&l.iovs[len(l.iovs)-len(iovs)])))
		}},
		{"zero capacity", func(l *recvmmsgTestLayout) {
			l.iovs[0].Len = 0
		}},
		{"control without pointer", func(l *recvmmsgTestLayout) {
			l.headers[0].Msg.Control = 0
			l.headers[0].Msg.Controllen = 8
		}},
		{"control over limit", func(l *recvmmsgTestLayout) {
			l.headers[0].Msg.Controllen = egressControlDataLimit + 1
		}},
		{"name without pointer", func(l *recvmmsgTestLayout) {
			l.headers[0].Msg.Name = 0
			l.headers[0].Msg.Namelen = 8
		}},
		{"unreadable header", func(l *recvmmsgTestLayout) {
			l.headers[0].Msg.Iov = 1 << 40
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layout := newRecvmmsgTestLayout(1, 16, 28, 0)
			tc.adjust(layout)
			if _, ok := readRecvmmsgLayout(pid, layout.base(), 1); ok {
				t.Fatal("unsupported layout accepted")
			}
			runtime.KeepAlive(layout)
		})
	}

	// Multiple iovecs sum to the bounded capacity.
	layout := newRecvmmsgTestLayout(1, 16, 28, 0)
	payload := make([]byte, 1024)
	iovs := []unix.Iovec{{Base: &payload[0], Len: 16}, {Base: &payload[16], Len: 8}}
	layout.headers[0].Msg.Iov = uint64(uintptr(unsafe.Pointer(&iovs[0])))
	layout.headers[0].Msg.Iovlen = 2
	messages, ok = readRecvmmsgLayout(pid, layout.base(), 1)
	runtime.KeepAlive(layout)
	runtime.KeepAlive(iovs)
	runtime.KeepAlive(payload)
	if !ok || messages[0].capacity != 24 {
		t.Fatalf("scatter capacity = %d ok=%t, want 24", messages[0].capacity, ok)
	}
}

func TestRecvmmsgTimeoutParsing(t *testing.T) {
	pid := os.Getpid()
	read := func(ts *unix.Timespec) (time.Duration, bool, bool) {
		var pointer uint64
		if ts != nil {
			pointer = uint64(uintptr(unsafe.Pointer(ts)))
		}
		got, specified, ok := readRecvmmsgTimeout(pid, pointer)
		runtime.KeepAlive(ts)
		return got, specified, ok
	}
	if _, specified, ok := read(nil); !ok || specified {
		t.Fatalf("nil timeout = specified=%t ok=%t", specified, ok)
	}
	if got, specified, ok := read(&unix.Timespec{Sec: 1, Nsec: 500}); !ok || !specified || got != time.Second+500*time.Nanosecond {
		t.Fatalf("valid timeout = %v specified=%t ok=%t", got, specified, ok)
	}
	if got, specified, ok := read(&unix.Timespec{}); !ok || !specified || got != 0 {
		t.Fatalf("zero timeout = %v specified=%t ok=%t", got, specified, ok)
	}
	for _, invalid := range []unix.Timespec{{Sec: -1}, {Nsec: -1}, {Nsec: int64(time.Second)}} {
		ts := invalid
		if _, _, ok := read(&ts); ok {
			t.Fatalf("invalid timeout %+v accepted", invalid)
		}
	}
	huge := unix.Timespec{Sec: 1 << 40}
	if got, specified, ok := read(&huge); !ok || !specified || got != time.Duration(1<<62) {
		t.Fatalf("huge timeout = %v specified=%t ok=%t", got, specified, ok)
	}
}

func testSockaddr(t *testing.T, ip net.IP, port int) []byte {
	t.Helper()
	raw, err := sockaddrFromTCPAddr(&net.TCPAddr{IP: ip, Port: port})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// deliverRecvmmsgBatch builds a target batch in this process's memory and
// delivers packet through q.deliver, returning the updated headers.
func deliverRecvmmsgBatch(t *testing.T, q *recvmmsgQueue, layout *recvmmsgTestLayout, count int, flags int, packet *recvmmsgPacket, original, peer []byte) []rawMmsghdr {
	t.Helper()
	messages, ok := readRecvmmsgLayout(os.Getpid(), layout.base(), count)
	if !ok {
		t.Fatal("layout rejected")
	}
	request := &recvmmsgRequest{
		request:  seccompNotif{PID: uint32(os.Getpid()), Data: seccompData{Args: [6]uint64{0, layout.base(), uint64(count), uint64(flags)}}},
		original: original,
		peer:     peer,
		flags:    flags,
	}
	for index := range messages {
		if errno := q.deliver(request, &messages[index], packet); errno != 0 {
			t.Fatalf("deliver message %d: %v", index, errno)
		}
	}
	results := append([]rawMmsghdr(nil), layout.headers...)
	runtime.KeepAlive(layout)
	return results
}

func TestRecvmmsgDeliverySemantics(t *testing.T) {
	sender := testSockaddr(t, net.IPv4(127, 0, 0, 1), 44444)
	original := testSockaddr(t, net.IPv4(203, 0, 113, 9), 443)
	// A timestamp-like cmsg: header (16) + 4 payload bytes, padded to 24.
	control := make([]byte, 24)
	binary.NativeEndian.PutUint64(control[0:8], 20)
	binary.NativeEndian.PutUint32(control[8:12], unix.SOL_SOCKET)
	binary.NativeEndian.PutUint32(control[12:16], unix.SO_TIMESTAMP)
	copy(control[16:20], []byte{1, 2, 3, 4})
	packet := &recvmmsgPacket{
		payload: []byte("abcdefgh"),
		control: control,
		source:  append([]byte(nil), sender...),
		flags:   0,
		length:  8,
	}
	q := &recvmmsgQueue{}

	// Message 0 truncates both payload (4 < 8) and control (16 < 20 bytes of
	// the cmsg) so MSG_TRUNC and MSG_CTRUNC both appear.
	layout := newRecvmmsgTestLayout(1, 4, 28, 16)
	results := deliverRecvmmsgBatch(t, q, layout, 1, 0, packet, original, sender)
	msg := results[0].Msg
	if got := layout.payloads[0][:4]; string(got) != "abcd" {
		t.Fatalf("truncated payload = %q, want abcd", got)
	}
	if results[0].Msglen != 4 {
		t.Fatalf("msg_len = %d, want 4", results[0].Msglen)
	}
	if msg.Flags&unix.MSG_TRUNC == 0 || msg.Flags&unix.MSG_CTRUNC == 0 {
		t.Fatalf("flags = %#x, want MSG_TRUNC|MSG_CTRUNC", msg.Flags)
	}
	if msg.Namelen != uint32(len(original)) || !bytes.Equal(layout.names[0][:msg.Namelen], original) {
		t.Fatalf("restored name = %v len=%d, want %v", layout.names[0][:msg.Namelen], msg.Namelen, original)
	}
	if msg.Controllen != 16 {
		t.Fatalf("msg_controllen = %d, want 16", msg.Controllen)
	}
	if binary.NativeEndian.Uint64(layout.controls[0][0:8]) != 16 || !bytes.Equal(layout.controls[0][8:16], control[8:16]) {
		t.Fatalf("truncated cmsg = %x", layout.controls[0][:16])
	}

	// MSG_TRUNC asks the kernel to report the full datagram length while still
	// copying only what fits.
	layout = newRecvmmsgTestLayout(1, 4, 28, 0)
	results = deliverRecvmmsgBatch(t, q, layout, 1, unix.MSG_TRUNC, packet, original, sender)
	if results[0].Msglen != 8 || results[0].Msg.Flags&unix.MSG_TRUNC == 0 {
		t.Fatalf("MSG_TRUNC result len=%d flags=%#x, want 8 with MSG_TRUNC", results[0].Msglen, results[0].Msg.Flags)
	}
	if got := layout.payloads[0][:4]; string(got) != "abcd" {
		t.Fatalf("MSG_TRUNC payload = %q, want abcd", got)
	}

	// A large caller buffer receives the complete payload and ancillary data
	// with no truncation, and a matching peer restores the original source.
	layout = newRecvmmsgTestLayout(1, 16, 28, 24)
	results = deliverRecvmmsgBatch(t, q, layout, 1, 0, packet, original, sender)
	if results[0].Msglen != 8 || results[0].Msg.Flags != 0 {
		t.Fatalf("full receive len=%d flags=%#x, want 8 with no flags", results[0].Msglen, results[0].Msg.Flags)
	}
	if got := layout.payloads[0][:8]; string(got) != "abcdefgh" {
		t.Fatalf("full payload = %q", got)
	}
	if results[0].Msg.Controllen != 24 || !bytes.Equal(layout.controls[0][:24], control) {
		t.Fatalf("full control = %x len=%d", layout.controls[0][:24], results[0].Msg.Controllen)
	}

	// A source that does not match the expected peer stays unchanged rather
	// than being spoofed.
	other := testSockaddr(t, net.IPv4(127, 0, 0, 1), 55555)
	layout = newRecvmmsgTestLayout(1, 16, 28, 0)
	results = deliverRecvmmsgBatch(t, q, layout, 1, 0, packet, original, other)
	if !bytes.Equal(layout.names[0][:results[0].Msg.Namelen], sender) {
		t.Fatalf("unexpected source restore: %x", layout.names[0][:results[0].Msg.Namelen])
	}

	// Zero-length payload is a valid datagram; control is discarded with
	// MSG_CTRUNC when the caller supplies no control buffer.
	empty := &recvmmsgPacket{payload: nil, control: control, source: sender, length: 0}
	layout = newRecvmmsgTestLayout(1, 16, 28, 0)
	results = deliverRecvmmsgBatch(t, q, layout, 1, 0, empty, original, sender)
	if results[0].Msglen != 0 || results[0].Msg.Flags&unix.MSG_CTRUNC == 0 || results[0].Msg.Controllen != 0 {
		t.Fatalf("control-discard result = %+v", results[0])
	}

	// Repeated delivers of the same packet (MSG_PEEK replay) do not mutate it.
	payloadBefore := append([]byte(nil), packet.payload...)
	controlBefore := append([]byte(nil), packet.control...)
	layout = newRecvmmsgTestLayout(1, 16, 28, 24)
	for range 2 {
		deliverRecvmmsgBatch(t, q, layout, 1, unix.MSG_PEEK, packet, original, sender)
		if !bytes.Equal(layout.payloads[0][:8], payloadBefore) || !bytes.Equal(layout.controls[0][:24], controlBefore) {
			t.Fatal("delivery mutated the peeked packet")
		}
	}
}

// TestRecvmmsgReceiveAncillary covers the full receivePacket -> deliver path
// with a real timestamp control message: full ancillary data is captured even
// when the caller's control buffer is absent, then rebuilt per delivery.
func TestRecvmmsgReceiveAncillary(t *testing.T) {
	target, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(target) }()
	if err := unix.Bind(target, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	targetAddr, err := unix.Getsockname(target)
	if err != nil {
		t.Fatal(err)
	}
	sender, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(sender) }()
	if err := unix.Bind(sender, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	senderAddr, err := unix.Getsockname(sender)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.SetsockoptInt(target, unix.SOL_SOCKET, unix.SO_TIMESTAMP, 1); err != nil {
		t.Fatal(err)
	}
	q := &recvmmsgQueue{
		payload: make([]byte, egressDatagramLimit),
		control: make([]byte, egressControlDataLimit),
	}
	request := &recvmmsgRequest{
		fd:      target,
		request: seccompNotif{PID: uint32(os.Getpid())},
	}
	if err := unix.Sendto(sender, []byte("ancillary-data"), 0, targetAddr); err != nil {
		t.Fatal(err)
	}
	packet, errno := q.receivePacket(request, false)
	if errno != 0 {
		t.Fatalf("receivePacket: %v", errno)
	}
	if string(packet.payload) != "ancillary-data" || packet.length != len("ancillary-data") {
		t.Fatalf("received payload=%q length=%d", packet.payload, packet.length)
	}
	if len(packet.control) < egressCmsgHeaderSize ||
		binary.NativeEndian.Uint32(packet.control[8:12]) != uint32(unix.SOL_SOCKET) ||
		binary.NativeEndian.Uint32(packet.control[12:16]) != uint32(unix.SO_TIMESTAMP) {
		t.Fatalf("captured control = %x, want SO_TIMESTAMP", packet.control)
	}

	layout := newRecvmmsgTestLayout(1, 64, 28, 64)
	results := deliverRecvmmsgBatch(t, q, layout, 1, 0, packet, nil, nil)
	if got := string(layout.payloads[0][:results[0].Msglen]); got != "ancillary-data" {
		t.Fatalf("delivered payload = %q", got)
	}
	if results[0].Msg.Controllen != uint64(len(packet.control)) || results[0].Msg.Flags&unix.MSG_CTRUNC != 0 {
		t.Fatalf("delivered control length=%d flags=%#x, want %d and no MSG_CTRUNC", results[0].Msg.Controllen, results[0].Msg.Flags, len(packet.control))
	}
	deliveredSource, ok := tcpAddrFromSockaddr(layout.names[0][:results[0].Msg.Namelen])
	wantSource, _ := tcpAddrFromSockaddr(rawDNSReplySource(senderAddr))
	if !ok || wantSource == nil || deliveredSource.Port != wantSource.Port || !deliveredSource.IP.Equal(wantSource.IP) {
		t.Fatalf("delivered source = %v, want %v", deliveredSource, wantSource)
	}

	// A caller with a short control buffer sees a partial cmsg and MSG_CTRUNC.
	short := newRecvmmsgTestLayout(1, 64, 28, 8)
	results = deliverRecvmmsgBatch(t, q, short, 1, 0, packet, nil, nil)
	if results[0].Msg.Flags&unix.MSG_CTRUNC == 0 || results[0].Msg.Controllen != 0 {
		t.Fatalf("short control result length=%d flags=%#x, want 0 with MSG_CTRUNC", results[0].Msg.Controllen, results[0].Msg.Flags)
	}

	// The complete datagram was captured even though the caller's iovecs were
	// shorter, so delivery reproduces normal and MSG_TRUNC return lengths.
	truncated := newRecvmmsgTestLayout(1, 8, 28, 0)
	results = deliverRecvmmsgBatch(t, q, truncated, 1, 0, packet, nil, nil)
	if results[0].Msglen != 8 || results[0].Msg.Flags&unix.MSG_TRUNC == 0 || string(truncated.payloads[0][:8]) != "ancillar" {
		t.Fatalf("truncated delivery = len %d flags %#x payload %q", results[0].Msglen, results[0].Msg.Flags, truncated.payloads[0][:8])
	}
	results = deliverRecvmmsgBatch(t, q, truncated, 1, unix.MSG_TRUNC, packet, nil, nil)
	if results[0].Msglen != uint32(len("ancillary-data")) || results[0].Msg.Flags&unix.MSG_TRUNC == 0 {
		t.Fatalf("MSG_TRUNC delivery = len %d flags %#x, want %d", results[0].Msglen, results[0].Msg.Flags, len("ancillary-data"))
	}
}

func TestRecvmmsgRetainSelection(t *testing.T) {
	q := &recvmmsgQueue{retained: newRecvmmsgRetained()}
	delivered := &recvmmsgPacket{payload: []byte("delivered")}
	inFlight := &recvmmsgPacket{payload: []byte("in-flight")}
	request := &recvmmsgRequest{
		inode: 9,
		fd:    -1,
		pinFD: -1,
		taken: []recvmmsgTaken{
			{packet: delivered, owned: true},
			{packet: inFlight, owned: true},
		},
	}
	q.retainTaken(request, 1)
	if got := q.retained.peek(9); got != inFlight {
		t.Fatalf("retained head = %v, want the undelivered packet", got)
	}
	if len(q.retained.sockets[9].packets) != 1 {
		t.Fatalf("retained packets = %d, want only the undelivered one", len(q.retained.sockets[9].packets))
	}
	q.retained.close()

	// A reply that cannot be sent because the notification vanished retains
	// every consumed datagram, including those already written for the reply.
	q = &recvmmsgQueue{retained: newRecvmmsgRetained()}
	consumed := &recvmmsgPacket{payload: []byte("consumed")}
	request = &recvmmsgRequest{
		listenerFD: -1,
		fd:         -1,
		pinFD:      -1,
		inode:      10,
		taken:      []recvmmsgTaken{{packet: consumed, owned: true}},
	}
	if !q.complete(request, seccompNotifResp{Val: 1}) {
		t.Fatal("complete did not finish the request")
	}
	if got := q.retained.peek(10); got != consumed {
		t.Fatal("consumed datagram was not retained when the notification was gone")
	}
	q.retained.close()
}

func TestRecvmmsgRetainedCache(t *testing.T) {
	packet := func(name string) *recvmmsgPacket {
		return &recvmmsgPacket{payload: []byte(name), source: []byte{1}, length: len(name)}
	}
	fd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	m := newRecvmmsgRetained()
	p1, p2, p3 := packet("one"), packet("two"), packet("three")
	pinFD := -1
	m.restore(7, &pinFD, &fd, []*recvmmsgPacket{p1, p2})
	if fd != -1 || pinFD != -1 {
		t.Fatalf("restore consumed fds: request=%d pin=%d", fd, pinFD)
	}
	if got := m.peek(7); got != p1 {
		t.Fatal("peek did not return the stream head")
	}
	if len(m.sockets[7].packets) != 2 || m.packets != 2 {
		t.Fatalf("retained state = %d/%d, want 2/2", len(m.sockets[7].packets), m.packets)
	}
	if got := m.take(7, &pinFD); got != p1 {
		t.Fatal("take returned the wrong first packet")
	}
	if got := m.take(7, &pinFD); got != p2 {
		t.Fatal("take returned the wrong second packet")
	}
	if pinFD < 0 {
		t.Fatal("emptying the entry did not transfer its inode pin")
	}
	if _, ok := m.sockets[7]; ok {
		t.Fatal("empty retained entry remained")
	}
	// Restoring after the entry was emptied reuses the transferred pin rather
	// than requiring the socket again.
	fd = -1
	m.restore(7, &pinFD, &fd, []*recvmmsgPacket{p3})
	if pinFD != -1 || len(m.sockets[7].packets) != 1 {
		t.Fatalf("recreated entry state pin=%d packets=%d", pinFD, len(m.sockets[7].packets))
	}
	// Packets restored later for an existing socket precede older retained data.
	newer := packet("newer")
	m.restore(7, &pinFD, &fd, []*recvmmsgPacket{newer})
	if got := m.peek(7); got != newer {
		t.Fatal("restore did not prepend ahead of existing retained packets")
	}
	if len(m.sockets[7].packets) != 2 {
		t.Fatal("restore lost an existing packet")
	}
	m.close()
	if m.packets != 0 || len(m.sockets) != 0 {
		t.Fatal("close left retained state")
	}

	// Heap fd for a real pin: verify expiry and eviction close descriptors.
	m = newRecvmmsgRetained()
	openFD := func() int {
		fd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
		if err != nil {
			t.Fatal(err)
		}
		return fd
	}
	expiredFD := openFD()
	pinFD, reqFD := -1, expiredFD
	m.restore(1, &pinFD, &reqFD, []*recvmmsgPacket{packet("expire")})
	m.sockets[1].expires = time.Now().Add(-time.Second)
	m.expire(time.Now())
	if _, ok := m.sockets[1]; ok || m.packets != 0 {
		t.Fatal("expired entry survived")
	}
	if _, err := unix.FcntlInt(uintptr(expiredFD), unix.F_GETFD, 0); err == nil {
		t.Fatal("expired entry leaked its pin descriptor")
	}

	// A full recovery cache evicts the oldest socket, never refusing the new one.
	for inode := uint64(10); inode <= uint64(10+recvmmsgRetainedSocketLimit); inode++ {
		m.restore(inode, &pinFD, &reqFD, []*recvmmsgPacket{packet("x")})
	}
	if len(m.sockets) != recvmmsgRetainedSocketLimit || m.packets != recvmmsgRetainedSocketLimit {
		t.Fatalf("socket bound = %d/%d", len(m.sockets), m.packets)
	}
	m.close()

	// A single socket over the packet bound drops its tail while keeping the
	// stream head, so repeated cancellations cannot grow memory without bound.
	m = newRecvmmsgRetained()
	pinFD, reqFD = -1, -1
	head := packet("head")
	m.restore(2, &pinFD, &reqFD, []*recvmmsgPacket{head})
	for m.packets < recvmmsgRetainedPacketLimit {
		batch := make([]*recvmmsgPacket, 0, 64)
		for range 64 {
			batch = append(batch, packet("tail"))
		}
		m.restore(2, &pinFD, &reqFD, batch)
		if m.packets > recvmmsgRetainedPacketLimit {
			t.Fatalf("packet bound exceeded: %d", m.packets)
		}
	}
	if m.packets != recvmmsgRetainedPacketLimit {
		t.Fatalf("packet bound = %d, want %d", m.packets, recvmmsgRetainedPacketLimit)
	}
	// A new restore still lands at the stream head; the bound cuts the tail.
	newest := packet("newest")
	m.restore(2, &pinFD, &reqFD, []*recvmmsgPacket{newest})
	if m.peek(2) != newest || m.packets != recvmmsgRetainedPacketLimit {
		t.Fatalf("bounded restore head=%v packets=%d, want newest/%d", m.peek(2), m.packets, recvmmsgRetainedPacketLimit)
	}
	m.close()
}

func TestRecvmmsgQueueIntakeBound(t *testing.T) {
	wake, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(wake) }()
	// Leave the worker stopped to exercise admission while it cannot drain.
	q := &recvmmsgQueue{wake: wake, add: make(chan *recvmmsgRequest, recvmmsgPendingLimit), slots: make(chan struct{}, recvmmsgPendingLimit)}
	for i := 0; i < recvmmsgPendingLimit+1; i++ {
		q.submit(&recvmmsgRequest{listenerFD: -1, fd: -1, pinFD: -1})
	}
	if len(q.add) != recvmmsgPendingLimit || len(q.slots) != recvmmsgPendingLimit {
		t.Fatal("recvmmsg intake was not bounded")
	}
	for len(q.add) > 0 {
		q.release(<-q.add)
	}
}

func TestRecvmmsgQueueClosed(t *testing.T) {
	q, err := newRecvmmsgQueue()
	if err != nil {
		t.Fatal(err)
	}
	q.close()
	q.close()
	q.submit(&recvmmsgRequest{listenerFD: -1, fd: -1, pinFD: -1})
	if len(q.add) != 0 || len(q.slots) != 0 {
		t.Fatal("closed queue accepted work")
	}

	// Closing with a pending request must wake the poll, release the request
	// and close its owned socket descriptor.
	q, err = newRecvmmsgQueue()
	if err != nil {
		t.Fatal(err)
	}
	pipeFDs := make([]int, 2)
	if err := unix.Pipe2(pipeFDs, unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		q.close()
		t.Fatal(err)
	}
	_ = unix.Close(pipeFDs[1])
	request := &recvmmsgRequest{
		listenerFD: -1,
		fd:         pipeFDs[0],
		pinFD:      -1,
		deadline:   time.Now().Add(time.Hour),
		messages:   []recvmmsgMessage{{index: 0, capacity: 16}},
	}
	q.submit(request)
	done := make(chan struct{})
	go func() {
		q.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("queue close blocked with a pending request")
	}
	if _, err := unix.FcntlInt(uintptr(pipeFDs[0]), unix.F_GETFD, 0); err == nil {
		t.Fatal("pending request descriptor leaked across queue shutdown")
	}
	if len(q.slots) != 0 {
		t.Fatal("pending request slot leaked across queue shutdown")
	}
}
