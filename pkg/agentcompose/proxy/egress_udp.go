package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
)

// UDP over the forward proxy.
//
// A UDP client negotiates the tunnel with `CONNECT host:port HTTP/1.1` and the
// request header `X-Agent-Compose-Transport: udp`. The destination is decided
// as a UDP L4 endpoint: the proxy authenticates it like any other request and
// reuses the same resolution, blocked-address, blocked-port, and policy
// decision, but performs no L7 matching and injects no headers.
//
// After a `200 Connection Established` response, both directions of the TCP
// connection carry a sequence of datagram frames. Each frame is a 4-byte
// big-endian unsigned length followed by exactly that many payload bytes, which
// are one UDP datagram. A zero length is a zero-length datagram. The maximum
// payload is 65507 bytes, the largest IPv4 UDP payload. A frame over the limit
// is a protocol error that closes the tunnel; datagram boundaries are never
// merged or split.
const (
	udpFrameHeaderSize = 4
	udpMaxDatagramSize = 65507
	udpConnectResponse = "HTTP/1.1 200 Connection Established\r\n\r\n"
	// maxUDPIdleRefreshInterval caps how often an active tunnel extends its
	// read deadline so the default two-minute idle timeout does not require a
	// timer update per datagram.
	maxUDPIdleRefreshInterval = time.Second
	// minUDPIdleRefreshInterval keeps a very short idle timeout from refreshing
	// its deadlines on every datagram while remaining well below the timeout.
	minUDPIdleRefreshInterval = time.Millisecond
)

// egressTransportFromRequest reads the transport negotiation header. An absent
// header preserves the existing TCP behavior. CONNECT with "udp" selects the
// UDP tunnel; a transport the proxy cannot forward is refused instead of being
// silently downgraded to TCP.
func egressTransportFromRequest(r *http.Request) (egress.Transport, error) {
	value := strings.TrimSpace(r.Header.Get(egress.TransportHeader))
	if value == "" {
		return egress.TransportTCP, nil
	}
	transport, err := egress.ParseTransport(value)
	if err != nil {
		return "", fmt.Errorf("invalid %s header: %w", egress.TransportHeader, err)
	}
	switch transport {
	case egress.TransportTCP:
		return transport, nil
	case egress.TransportUDP:
		if r.Method != http.MethodConnect {
			return "", fmt.Errorf("%s: %s is only supported with CONNECT", egress.TransportHeader, egress.TransportHeaderUDP)
		}
		return transport, nil
	default:
		return "", fmt.Errorf("%s: transport %q is not supported by the forward proxy", egress.TransportHeader, value)
	}
}

// forwardUDP opens the pinned upstream UDP socket and relays framed datagrams.
// The socket is connected to the resolved and already-decided address, and it
// is opened before hijacking the client connection so a dial failure can still
// be answered with a 502 instead of a tunnel that immediately dies. The relay
// enforces the tunnel's own datagram and byte budgets and reports any dropped
// excess once, because the tunnel was already allowed and recorded as one
// decision.
func (p *EgressProxy) forwardUDP(w http.ResponseWriter, r *http.Request, sandboxID string, destination egressDestination, target net.IP) error {
	if r.ProtoMajor != 1 {
		http.Error(w, "agent-compose egress proxy: CONNECT requires HTTP/1.1", http.StatusHTTPVersionNotSupported)
		return nil
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "agent-compose egress proxy: this listener cannot tunnel", http.StatusInternalServerError)
		return errors.New("response writer does not support hijacking")
	}
	address := net.JoinHostPort(target.String(), strconv.Itoa(destination.port))
	upstream, err := p.dial(r.Context(), "udp", address)
	if err != nil {
		http.Error(w, "agent-compose egress proxy: upstream UDP connection failed", http.StatusBadGateway)
		return err
	}
	client, buffer, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return fmt.Errorf("hijack client connection for a UDP tunnel: %w", err)
	}
	defer func() { _ = client.Close() }()
	defer func() { _ = upstream.Close() }()
	// Build the limiter before the 200 response is flushed so the tunnel starts
	// with full buckets and a test clock injected before the response cannot
	// race the limiter's initial timestamp.
	limiter := newUDPTunnelRateLimiter(p.udpNow, p.udpLimits)
	if _, err := buffer.WriteString(udpConnectResponse); err != nil {
		return fmt.Errorf("write UDP tunnel response: %w", err)
	}
	if err := buffer.Flush(); err != nil {
		return fmt.Errorf("flush UDP tunnel response: %w", err)
	}
	// Read through the hijacked buffer for the same reason the TCP tunnel does:
	// a client may pipeline its first datagram frame with the CONNECT request,
	// and those bytes would otherwise remain in the server's bufio reader.
	err = relayUDPFrames(r.Context(), client, buffer.Reader, upstream, udpRelayConfig{
		idleTimeout: p.udpIdleTimeout,
		limiter:     limiter,
	})
	if dropped := limiter.dropped(); dropped.datagrams > 0 {
		// One warning per tunnel keeps a flooding sandbox from turning its own
		// overflow into log amplification while still making the enforcement
		// observable. The count is bounded by what the relay read.
		p.logger.WarnContext(r.Context(), "egress proxy dropped UDP datagrams beyond the per-tunnel rate limit",
			"sandbox_id", sandboxID, "host", destination.host, "port", destination.port,
			"dropped_datagrams", dropped.datagrams, "dropped_bytes", dropped.bytes)
	}
	return err
}

// udpRelayConfig bounds one relayed tunnel: idleTimeout closes an inactive
// tunnel, and limiter (when non-nil) enforces its datagram and byte budgets.
type udpRelayConfig struct {
	idleTimeout time.Duration
	limiter     *udpTunnelRateLimiter
	// now is the timestamp source for idle deadline refreshes. nil uses
	// time.Now; tests inject a clock to observe throttling deterministically.
	now func() time.Time
}

// udpIdleRefreshInterval returns the shortest interval between idle-deadline
// extensions for a tunnel with idleTimeout. Extending at most every quarter of
// the timeout still moves both read deadlines before either can fire while
// traffic flows. The one-second cap bounds timer churn for the default
// multi-minute timeout, and the floor prevents a sub-second timeout from
// refreshing on every packet; the floor is relaxed for tiny timeouts so it
// cannot let an active tunnel reach its read deadline.
func udpIdleRefreshInterval(idleTimeout time.Duration) time.Duration {
	if idleTimeout <= 0 {
		return 0
	}
	interval := idleTimeout / 4
	if interval > maxUDPIdleRefreshInterval {
		interval = maxUDPIdleRefreshInterval
	}
	if interval < minUDPIdleRefreshInterval {
		interval = minUDPIdleRefreshInterval
	}
	if interval >= idleTimeout/2 {
		interval = idleTimeout / 4
	}
	if interval <= 0 {
		return time.Nanosecond
	}
	return interval
}

// relayUDPFrames copies datagrams in both directions until one side ends, the
// context is done, the tunnel is idle for idleTimeout, or either side fails. It
// closes both connections, waits for both forwarding goroutines, and returns
// the first meaningful error. A clean EOF on either connection, the resulting
// closed-connection errors, and an ordinary context cancellation are not
// failures.
func relayUDPFrames(ctx context.Context, client net.Conn, clientFrames io.Reader, upstream net.Conn, config udpRelayConfig) error {
	idleTimeout := config.idleTimeout
	now := config.now
	if now == nil {
		now = time.Now
	}
	relayCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			_ = client.Close()
			_ = upstream.Close()
		})
	}
	defer closeBoth()

	// A single idle deadline covers the whole flow: moving a datagram in either
	// direction extends it on both connections, so an active one-way flow is
	// not cut off by the silent direction. Zero disables the idle bound.
	refreshIdle := func() {}
	if idleTimeout > 0 {
		interval := udpIdleRefreshInterval(idleTimeout)
		started := now()
		var lastRefresh atomic.Int64
		setIdleDeadline := func(at time.Time) {
			// A throttled refresh happens at most once per interval. Keep the
			// deadline valid through the next possible refresh plus the idle
			// timeout, so activity that is throttled cannot let the deadline
			// expire early.
			deadline := at.Add(idleTimeout).Add(interval)
			_ = client.SetReadDeadline(deadline)
			_ = upstream.SetReadDeadline(deadline)
		}
		setIdleDeadline(started)
		refreshIdle = func() {
			at := now()
			elapsed := at.Sub(started).Nanoseconds()
			for {
				last := lastRefresh.Load()
				if elapsed-last < int64(interval) {
					return
				}
				if lastRefresh.CompareAndSwap(last, elapsed) {
					setIdleDeadline(at)
					return
				}
			}
		}
	}

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-relayCtx.Done():
			closeBoth()
		case <-stopWatch:
		}
	}()
	defer func() {
		close(stopWatch)
		<-watchDone
	}()

	results := make(chan error, 2)
	var pending sync.WaitGroup
	pending.Add(2)
	go func() {
		defer pending.Done()
		results <- clientFramesToDatagrams(clientFrames, upstream, refreshIdle, config.limiter)
	}()
	go func() {
		defer pending.Done()
		results <- datagramsToClientFrames(upstream, client, refreshIdle, config.limiter)
	}()

	first := <-results
	closeBoth()
	second := <-results
	pending.Wait()
	if err := firstRelayError(first, second); err != nil {
		return err
	}
	// A canceled context is the ordinary end of a hijacked request (the
	// client went away or the server is shutting down) and is not a tunnel
	// failure. A deadline is the one context timeout worth reporting.
	if errors.Is(relayCtx.Err(), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return nil
}

// clientFramesToDatagrams turns each framed client datagram into one UDP
// datagram on the connected upstream socket. A datagram refused by the tunnel
// limiter is dropped and the relay continues, so QUIC sees ordinary loss
// instead of the connection being torn down.
func clientFramesToDatagrams(frames io.Reader, upstream net.Conn, refreshIdle func(), limiter *udpTunnelRateLimiter) error {
	scratch := make([]byte, udpMaxDatagramSize)
	for {
		payload, err := readUDPFrame(frames, scratch)
		if err != nil {
			return err
		}
		if limiter != nil && !limiter.allow(len(payload)) {
			refreshIdle()
			continue
		}
		if err := writeDatagram(upstream, payload); err != nil {
			return fmt.Errorf("forward a UDP datagram upstream: %w", err)
		}
		refreshIdle()
	}
}

// datagramsToClientFrames writes each upstream datagram as one frame. The
// buffer reserves the frame header ahead of the payload and is one byte larger
// than the frame limit so an oversized datagram is detected and rejected
// instead of being truncated into a frame the client would mistake for a
// complete datagram. A datagram refused by the tunnel limiter is dropped; the
// relay keeps relaying within the shared budget.
func datagramsToClientFrames(upstream net.Conn, client io.Writer, refreshIdle func(), limiter *udpTunnelRateLimiter) error {
	buffer := make([]byte, udpFrameHeaderSize+udpMaxDatagramSize+1)
	for {
		n, err := upstream.Read(buffer[udpFrameHeaderSize:])
		if err != nil {
			return err
		}
		if n > udpMaxDatagramSize {
			return fmt.Errorf("upstream UDP datagram of %d bytes exceeds the %d-byte frame limit", n, udpMaxDatagramSize)
		}
		if limiter != nil && !limiter.allow(n) {
			refreshIdle()
			continue
		}
		if err := writeBufferedUDPFrame(client, buffer[:udpFrameHeaderSize+n]); err != nil {
			return fmt.Errorf("forward a UDP datagram frame to the client: %w", err)
		}
		refreshIdle()
	}
}

func readUDPFrame(reader io.Reader, scratch []byte) ([]byte, error) {
	if len(scratch) < udpFrameHeaderSize {
		return nil, fmt.Errorf("UDP frame receive buffer of %d bytes is shorter than the %d-byte header", len(scratch), udpFrameHeaderSize)
	}
	// Reuse the payload scratch buffer for the header instead of allocating a
	// per-frame header that escapes to the reader interface.
	header := scratch[:udpFrameHeaderSize]
	if _, err := io.ReadFull(reader, header); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, fmt.Errorf("read UDP frame header: %w", err)
	}
	length := binary.BigEndian.Uint32(header[:])
	if length > uint32(udpMaxDatagramSize) {
		return nil, fmt.Errorf("UDP frame length %d exceeds the %d-byte limit", length, udpMaxDatagramSize)
	}
	if int(length) > len(scratch) {
		return nil, fmt.Errorf("UDP frame length %d exceeds the %d-byte receive buffer", length, len(scratch))
	}
	if length > 0 {
		if _, err := io.ReadFull(reader, scratch[:length]); err != nil {
			return nil, fmt.Errorf("read a %d-byte UDP frame payload: %w", length, err)
		}
	}
	return scratch[:length], nil
}

func writeUDPFrame(writer io.Writer, payload []byte) error {
	if len(payload) > udpMaxDatagramSize {
		return fmt.Errorf("UDP datagram of %d bytes exceeds the %d-byte frame limit", len(payload), udpMaxDatagramSize)
	}
	var header [udpFrameHeaderSize]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	if err := writeAll(writer, header[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	return writeAll(writer, payload)
}

// writeBufferedUDPFrame fills the reserved 4-byte header in frame and writes
// header and payload together, so each datagram leaves in one Write instead of
// splitting the header into its own TCP segment under TCP_NODELAY.
func writeBufferedUDPFrame(writer io.Writer, frame []byte) error {
	if len(frame) < udpFrameHeaderSize {
		return fmt.Errorf("UDP frame buffer of %d bytes is shorter than the %d-byte header", len(frame), udpFrameHeaderSize)
	}
	payloadLen := len(frame) - udpFrameHeaderSize
	if payloadLen > udpMaxDatagramSize {
		return fmt.Errorf("UDP datagram of %d bytes exceeds the %d-byte frame limit", payloadLen, udpMaxDatagramSize)
	}
	binary.BigEndian.PutUint32(frame[:udpFrameHeaderSize], uint32(payloadLen))
	return writeAll(writer, frame)
}

func writeAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := writer.Write(data)
		if err != nil {
			return err
		}
		if written <= 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

func writeDatagram(conn net.Conn, payload []byte) error {
	written, err := conn.Write(payload)
	if err != nil {
		return err
	}
	if written != len(payload) {
		return io.ErrShortWrite
	}
	return nil
}

// firstRelayError reports the first error that is not an ordinary connection
// close. The other direction is closed by the relay as soon as one ends, so its
// net.ErrClosed is expected and must not mask or fabricate a failure.
func firstRelayError(first, second error) error {
	if err := meaningfulRelayError(first); err != nil {
		return err
	}
	return meaningfulRelayError(second)
}

func meaningfulRelayError(err error) error {
	if err == nil ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		// An idle tunnel ends through SetReadDeadline, whose timeout is
		// os.ErrDeadlineExceeded rather than a context deadline. It is a
		// normal close and must not be reported as a forwarding failure.
		errors.Is(err, os.ErrDeadlineExceeded) {
		return nil
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return nil
	}
	return err
}
