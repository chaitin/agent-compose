//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	recvmmsgPendingLimit   = 1024
	recvmmsgPollSweep      = 100 * time.Millisecond
	recvmmsgPollRetryDelay = 10 * time.Millisecond
	recvmmsgIntakePerTurn  = 32
)

// One worker per supervisor serializes recvmmsg receives across exec listeners.
// A single poll waits for mapped socket readiness and the eventfd; notification
// cancellation is swept periodically instead of issuing an ioctl per poll, so
// blocking batches cannot stall the serving loop. The worker also owns the
// per-batch arena and reusable receive buffers, which are never touched by
// other goroutines.
type recvmmsgQueue struct {
	add    chan *recvmmsgRequest
	slots  chan struct{}
	stop   chan struct{}
	done   chan struct{}
	wake   int
	mu     sync.Mutex
	closed bool

	payload    []byte
	control    []byte
	controlOut []byte
	arena      []byte
	peekPacket recvmmsgPacket
	retained   recvmmsgRetained
}

func newRecvmmsgQueue() (*recvmmsgQueue, error) {
	wake, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("create recvmmsg wakeup: %w", err)
	}
	q := &recvmmsgQueue{
		add:      make(chan *recvmmsgRequest, recvmmsgPendingLimit),
		slots:    make(chan struct{}, recvmmsgPendingLimit),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		wake:     wake,
		payload:  make([]byte, egressDatagramLimit),
		control:  make([]byte, egressControlDataLimit),
		retained: newRecvmmsgRetained(),
	}
	go q.run()
	return q, nil
}

func (q *recvmmsgQueue) signal() {
	var value [8]byte
	binary.NativeEndian.PutUint64(value[:], 1)
	for {
		_, err := unix.Write(q.wake, value[:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return // EAGAIN means a wakeup is already pending; the owned fd stays open.
	}
}

func (q *recvmmsgQueue) submit(r *recvmmsgRequest) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		select {
		case q.slots <- struct{}{}:
			q.add <- r
			q.signal()
			return
		default:
		}
	}
	// EAGAIN keeps a receive retryable; the supervisor never consumes data when
	// its pending-request bound is reached.
	replyConnect(r.listenerFD, r.request.ID, unix.EAGAIN)
	r.close()
}

func (q *recvmmsgQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.stop)
		q.signal()
	}
	q.mu.Unlock()
	<-q.done
}

func (q *recvmmsgQueue) release(r *recvmmsgRequest) {
	r.close()
	<-q.slots
}

func (q *recvmmsgQueue) run() {
	defer close(q.done)
	defer func() {
		// Serialize with signal callers so closing the wakeup fd cannot race a
		// submit or close that writes to it after it is closed.
		q.mu.Lock()
		q.closed = true
		q.mu.Unlock()
		_ = unix.Close(q.wake)
	}()
	if q.retained.sockets == nil {
		q.retained = newRecvmmsgRetained()
	}
	if q.payload == nil {
		q.payload = make([]byte, egressDatagramLimit)
	}
	if q.control == nil {
		q.control = make([]byte, egressControlDataLimit)
	}
	var pending []*recvmmsgRequest
	sweep := time.Now().Add(recvmmsgPollSweep)
	defer q.shutdown(&pending)
	for {
		select {
		case <-q.stop:
			return
		default:
		}
		// Bound intake per turn so new work cannot starve already readable sockets.
		for count := 0; count < recvmmsgIntakePerTurn; count++ {
			select {
			case r := <-q.add:
				pending = append(pending, r)
			default:
				count = recvmmsgIntakePerTurn
			}
		}
		polls := make([]unix.PollFd, len(pending)+1)
		polls[0] = unix.PollFd{Fd: int32(q.wake), Events: unix.POLLIN}
		wait := time.Until(sweep)
		for i, r := range pending {
			polls[i+1] = unix.PollFd{Fd: int32(r.fd), Events: unix.POLLIN}
			if r.nonblocking || r.expired() || q.retained.peek(r.inode) != nil {
				wait = 0
				continue
			}
			wait = min(wait, time.Until(r.deadline))
		}
		if len(q.add) > 0 {
			wait = 0
		}
		timeout := max(0, int((wait+time.Millisecond-1)/time.Millisecond))
		if len(pending) == 0 && len(q.retained.sockets) == 0 && len(q.add) == 0 {
			timeout = -1
		}
		if _, err := unix.Poll(polls, timeout); err != nil && !errors.Is(err, unix.EINTR) {
			// A transient poll failure must not permanently disable receives
			// while the supervisor keeps serving notifications. Pending requests
			// stay owned and are retried after a short pause.
			time.Sleep(recvmmsgPollRetryDelay)
		}
		if polls[0].Revents != 0 {
			var value [8]byte
			_, _ = unix.Read(q.wake, value[:])
		}
		maintenance := !time.Now().Before(sweep)
		kept := pending[:0]
		for i, r := range pending {
			ready := polls[i+1].Revents != 0 || r.nonblocking || q.retained.peek(r.inode) != nil
			if !ready {
				if maintenance && !notificationIDValid(r.listenerFD, r.request.ID) {
					q.abandon(r)
					q.release(r)
					continue
				}
				if !r.expired() {
					kept = append(kept, r)
					continue
				}
				// The deadline expired without socket readiness; service reports
				// EAGAIN or the already received partial count.
			}
			if q.service(r) {
				q.release(r)
			} else {
				kept = append(kept, r)
			}
		}
		clear(pending[len(kept):])
		pending = kept
		if maintenance {
			q.retained.expire(time.Now())
			sweep = time.Now().Add(recvmmsgPollSweep)
		}
	}
}

func (q *recvmmsgQueue) shutdown(pending *[]*recvmmsgRequest) {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	for _, r := range *pending {
		replyConnect(r.listenerFD, r.request.ID, unix.EIO)
		q.release(r)
	}
	for {
		select {
		case r := <-q.add:
			replyConnect(r.listenerFD, r.request.ID, unix.EIO)
			q.release(r)
		default:
			q.retained.close()
			return
		}
	}
}
