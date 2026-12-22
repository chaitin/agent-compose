package proxy

import (
	"math"
	"sync"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
)

// Default resource bounds for relayed UDP tunnels. The daemon enforces them
// itself: a sandbox can neither raise them from inside nor be relied on to
// apply its own relay limits.
//
// The tunnel cap matches sandbox-init's per-sandbox connected-UDP stream limit
// (256), so a well-behaved sandbox within the init limit is never refused by
// the daemon while the daemon still bounds the tunnels and relay goroutines it
// owns without trusting init.
//
// The per-tunnel budgets are generous for interactive QUIC and HTTP/3: 10,000
// datagrams per second at a typical 1,350-byte QUIC datagram is about 13 MB/s,
// and 64 MiB/s covers large datagrams. The bursts absorb startup flights and
// short spikes without loss. Beyond those bounds datagrams are dropped rather
// than the tunnel being closed, so QUIC's loss recovery and congestion
// control adapt while a long-lived connection stays open.
//
// The values are owned by pkg/config so the daemon's environment variables and
// the proxy's option defaults cannot drift apart.
const (
	// DefaultEgressUDPMaxTunnelsPerSandbox is the default number of active
	// UDP tunnels one sandbox may hold at once.
	DefaultEgressUDPMaxTunnelsPerSandbox = appconfig.DefaultEgressUDPMaxTunnelsPerSandbox
	// DefaultEgressUDPDatagramRate is the default sustained datagram budget
	// of one UDP tunnel, counting both directions combined.
	DefaultEgressUDPDatagramRate = appconfig.DefaultEgressUDPDatagramRate
	// DefaultEgressUDPDatagramBurst is the default datagram burst of one UDP
	// tunnel (two seconds at the default rate).
	DefaultEgressUDPDatagramBurst = appconfig.DefaultEgressUDPDatagramBurst
	// DefaultEgressUDPByteRate is the default sustained payload-byte budget
	// of one UDP tunnel, counting both directions combined.
	DefaultEgressUDPByteRate = appconfig.DefaultEgressUDPByteRate
	// DefaultEgressUDPByteBurst is the default payload-byte burst of one UDP
	// tunnel (one second at the default rate, well above the 65507-byte
	// maximum datagram).
	DefaultEgressUDPByteBurst = appconfig.DefaultEgressUDPByteBurst
)

// udpRateLimits is the normalized per-tunnel token-bucket configuration.
type udpRateLimits struct {
	datagramRate  int
	datagramBurst int
	byteRate      int64
	byteBurst     int64
}

// normalizeUDPRateLimits applies the defaults to absent option values. The
// caller owns the returned table limit separately.
func normalizeUDPRateLimits(options EgressProxyOptions) (udpRateLimits, int) {
	limits := udpRateLimits{
		datagramRate:  options.UDPDatagramRate,
		datagramBurst: options.UDPDatagramBurst,
		byteRate:      options.UDPByteRate,
		byteBurst:     options.UDPByteBurst,
	}
	if limits.datagramRate <= 0 {
		limits.datagramRate = DefaultEgressUDPDatagramRate
	}
	if limits.datagramBurst <= 0 {
		limits.datagramBurst = DefaultEgressUDPDatagramBurst
	}
	if limits.byteRate <= 0 {
		limits.byteRate = DefaultEgressUDPByteRate
	}
	if limits.byteBurst <= 0 {
		limits.byteBurst = DefaultEgressUDPByteBurst
	}
	maxTunnels := options.UDPMaxTunnelsPerSandbox
	if maxTunnels <= 0 {
		maxTunnels = DefaultEgressUDPMaxTunnelsPerSandbox
	}
	return limits, maxTunnels
}

// udpTunnelTable counts active UDP tunnels per sandbox so the daemon bounds
// them independently of sandbox-init. A tunnel takes a slot before its
// upstream socket is opened and the caller's deferred release returns it on
// every exit path, including dial, hijack, and relay failures.
type udpTunnelTable struct {
	mu     sync.Mutex
	limit  int
	active map[string]int
}

func newUDPTunnelTable(limit int) *udpTunnelTable {
	return &udpTunnelTable{limit: limit, active: make(map[string]int)}
}

// acquire reserves one active UDP tunnel slot for sandboxID. It reports false
// without changing the count when the sandbox already holds the limit. The
// returned release is safe to call more than once, so a double cleanup cannot
// leak a negative count or free another tunnel's slot.
func (t *udpTunnelTable) acquire(sandboxID string) (func(), bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active[sandboxID] >= t.limit {
		return nil, false
	}
	t.active[sandboxID]++
	var once sync.Once
	return func() {
		once.Do(func() { t.release(sandboxID) })
	}, true
}

func (t *udpTunnelTable) release(sandboxID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch count := t.active[sandboxID]; {
	case count <= 1:
		delete(t.active, sandboxID)
	default:
		t.active[sandboxID] = count - 1
	}
}

// activeCount reports the active UDP tunnels held by one sandbox.
func (t *udpTunnelTable) activeCount(sandboxID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[sandboxID]
}

// udpTokenBucket is a continuous-refill token bucket. It carries no mutex of
// its own: the owning limiter holds one mutex across the refill and both
// budget checks so a datagram is charged atomically against datagram and byte
// tokens.
type udpTokenBucket struct {
	rate     float64
	capacity float64
	tokens   float64
	last     time.Time
}

func (b *udpTokenBucket) refill(now time.Time) {
	elapsed := now.Sub(b.last).Seconds()
	if elapsed <= 0 {
		return
	}
	b.last = now
	b.tokens = math.Min(b.capacity, b.tokens+elapsed*b.rate)
}

func (b *udpTokenBucket) has(cost float64) bool {
	return b.tokens >= cost
}

func (b *udpTokenBucket) take(cost float64) {
	b.tokens -= cost
}

// udpDropCounts reports the datagrams and payload bytes a limiter dropped.
type udpDropCounts struct {
	datagrams uint64
	bytes     uint64
}

// udpTunnelRateLimiter applies the datagram and byte budgets shared by both
// directions of one UDP tunnel. The two relay directions call allow
// concurrently, so it is safe for concurrent use.
type udpTunnelRateLimiter struct {
	mu               sync.Mutex
	now              func() time.Time
	datagrams        udpTokenBucket
	bytes            udpTokenBucket
	droppedDatagrams uint64
	droppedBytes     uint64
}

// newUDPTunnelRateLimiter starts a tunnel with full buckets. now is the time
// source; nil uses time.Now, and tests inject a clock so refill behavior is
// deterministic.
func newUDPTunnelRateLimiter(now func() time.Time, limits udpRateLimits) *udpTunnelRateLimiter {
	if now == nil {
		now = time.Now
	}
	started := now()
	return &udpTunnelRateLimiter{
		now: now,
		datagrams: udpTokenBucket{
			rate:     float64(limits.datagramRate),
			capacity: float64(limits.datagramBurst),
			tokens:   float64(limits.datagramBurst),
			last:     started,
		},
		bytes: udpTokenBucket{
			rate:     float64(limits.byteRate),
			capacity: float64(limits.byteBurst),
			tokens:   float64(limits.byteBurst),
			last:     started,
		},
	}
}

// allow reports whether one datagram of size payload bytes may be relayed,
// charging one datagram token and size byte tokens. Both budgets are checked
// before either is charged, so a datagram refused by one budget consumes no
// token from the other. A zero-length datagram costs one datagram token and no
// byte tokens.
func (l *udpTunnelRateLimiter) allow(size int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.datagrams.refill(now)
	l.bytes.refill(now)
	bytesCost := float64(size)
	if !l.datagrams.has(1) || !l.bytes.has(bytesCost) {
		l.droppedDatagrams++
		if size > 0 {
			l.droppedBytes += uint64(size)
		}
		return false
	}
	l.datagrams.take(1)
	l.bytes.take(bytesCost)
	return true
}

// dropped snapshots the limiter's drop counters.
func (l *udpTunnelRateLimiter) dropped() udpDropCounts {
	l.mu.Lock()
	defer l.mu.Unlock()
	return udpDropCounts{datagrams: l.droppedDatagrams, bytes: l.droppedBytes}
}
