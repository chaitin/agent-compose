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
	recvPendingLimit   = 1024
	recvPollSweep      = 100 * time.Millisecond
	recvPollRetryDelay = 10 * time.Millisecond
	recvIntakePerTurn  = 32
)

// recvRequest is one intercepted receive call awaiting data, cancellation, or
// its timeout. Preparation snapshots each syscall's own ABI layout, socket
// mapping, and wait budget before submission; the worker owns polling, the
// retained-packet cache, and notification liveness. Implementations keep their
// ABI-specific delivery semantics.
type recvRequest interface {
	recvInode() uint64
	recvFD() int
	recvListenerFD() int
	recvNotifID() uint64
	recvNonblocking() bool
	recvExpired(now time.Time) bool
	// recvPollWait bounds how long the request may wait before another expiry
	// check is needed. The worker applies the periodic sweep bound as well.
	recvPollWait(now time.Time) time.Duration
	// recvAttempt advances the request without blocking and reports whether it
	// finished. A finished request is released by the worker.
	recvAttempt(w *recvWorker, now time.Time) bool
	// recvAbandon drops a request that is no longer waiting without replying,
	// retaining any data it already consumed.
	recvAbandon(w *recvWorker)
	close()
}

// One worker per supervisor serializes receives across exec listeners and both
// recvmsg and recvmmsg call shapes. A single poll waits for socket readiness and
// the eventfd; cancellation is swept at most every 100ms, rather than issuing an
// ioctl and poll per entry. The worker also owns the shared retained-packet
// cache and reusable receive scratch, which are never touched by other
// goroutines.
type recvWorker struct {
	add    chan recvRequest
	slots  chan struct{}
	stop   chan struct{}
	done   chan struct{}
	wake   int
	mu     sync.Mutex
	closed bool

	retained recvPacketCache

	payload    []byte
	control    []byte
	controlOut []byte
	arena      []byte
	peekPacket recvPacket
}

func newRecvWorker() (*recvWorker, error) {
	wake, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("create receive wakeup: %w", err)
	}
	w := &recvWorker{
		add:      make(chan recvRequest, recvPendingLimit),
		slots:    make(chan struct{}, recvPendingLimit),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		wake:     wake,
		retained: newRecvPacketCache(),
		payload:  make([]byte, egressDatagramLimit),
		control:  make([]byte, egressControlDataLimit),
	}
	go w.run()
	return w, nil
}

func (w *recvWorker) signal() {
	var value [8]byte
	binary.NativeEndian.PutUint64(value[:], 1)
	for {
		_, err := unix.Write(w.wake, value[:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return // EAGAIN means a wakeup is already pending; the owned fd stays open.
	}
}

func (w *recvWorker) submit(r recvRequest) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		select {
		case w.slots <- struct{}{}:
			w.add <- r
			w.signal()
			return
		default:
		}
	}
	// EAGAIN keeps the receive retryable. ENOMEM makes some resolvers abandon
	// the query instead of polling the socket again.
	replyConnect(r.recvListenerFD(), r.recvNotifID(), unix.EAGAIN)
	r.close()
}

func (w *recvWorker) close() {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.stop)
		w.signal()
	}
	w.mu.Unlock()
	<-w.done
}

func (w *recvWorker) release(r recvRequest) {
	r.close()
	<-w.slots
}

func (w *recvWorker) run() {
	defer close(w.done)
	var pending []recvRequest
	defer w.shutdown(&pending)
	if w.retained.sockets == nil {
		w.retained = newRecvPacketCache()
	}
	if w.payload == nil {
		w.payload = make([]byte, egressDatagramLimit)
	}
	if w.control == nil {
		w.control = make([]byte, egressControlDataLimit)
	}
	sweep := time.Now().Add(recvPollSweep)
	for {
		select {
		case <-w.stop:
			return
		default:
		}
		// Bound intake per turn so new work cannot starve already readable sockets.
		for count := 0; count < recvIntakePerTurn; count++ {
			select {
			case r := <-w.add:
				pending = append(pending, r)
			default:
				count = recvIntakePerTurn
			}
		}
		now := time.Now()
		polls := make([]unix.PollFd, len(pending)+1)
		polls[0] = unix.PollFd{Fd: int32(w.wake), Events: unix.POLLIN}
		wait := sweep.Sub(now)
		for i, r := range pending {
			polls[i+1] = unix.PollFd{Fd: int32(r.recvFD()), Events: unix.POLLIN}
			wait = min(wait, r.recvPollWait(now))
			if w.retained.peek(r.recvInode()) != nil {
				wait = 0
			}
		}
		if len(w.add) > 0 {
			wait = 0
		}
		timeout := max(0, int((wait+time.Millisecond-1)/time.Millisecond))
		if len(pending) == 0 && w.retained.empty() && len(w.add) == 0 {
			timeout = -1
		}
		if _, err := unix.Poll(polls, timeout); err != nil && !errors.Is(err, unix.EINTR) {
			// A transient poll failure must not permanently disable receives
			// while the supervisor keeps serving notifications. Pending requests
			// stay owned and are retried after a short pause.
			time.Sleep(recvPollRetryDelay)
		}
		if polls[0].Revents != 0 {
			var value [8]byte
			_, _ = unix.Read(w.wake, value[:])
		}
		now = time.Now()
		maintenance := !now.Before(sweep)
		kept := pending[:0]
		for i, r := range pending {
			ready := polls[i+1].Revents != 0 || r.recvNonblocking() || w.retained.peek(r.recvInode()) != nil
			if !ready {
				if maintenance && !notificationIDValid(r.recvListenerFD(), r.recvNotifID()) {
					r.recvAbandon(w)
					w.release(r)
					continue
				}
				if !r.recvExpired(now) {
					kept = append(kept, r)
					continue
				}
				// The wait deadline expired without socket readiness; the
				// attempt reports EAGAIN or an already received partial count.
			}
			if r.recvAttempt(w, now) {
				w.release(r)
			} else {
				kept = append(kept, r)
			}
		}
		clear(pending[len(kept):])
		pending = kept
		if maintenance {
			w.retained.expire(now)
			sweep = now.Add(recvPollSweep)
		}
	}
}

// shutdown fails every request still owned by the worker and releases the
// retained cache. It runs on the worker goroutine before the wakeup fd closes,
// after the closed flag has blocked further submissions.
func (w *recvWorker) shutdown(pending *[]recvRequest) {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	for _, r := range *pending {
		replyConnect(r.recvListenerFD(), r.recvNotifID(), unix.EIO)
		w.release(r)
	}
	for {
		select {
		case r := <-w.add:
			replyConnect(r.recvListenerFD(), r.recvNotifID(), unix.EIO)
			w.release(r)
		default:
			w.retained.close()
			_ = unix.Close(w.wake)
			return
		}
	}
}
