package sandboxes

import (
	"context"
	"strings"
	"sync"
)

// LifecycleLocks serializes state-changing operations for a sandbox within a
// daemon process. The lifecycle journal remains the durable crash-recovery
// boundary; these locks close the live remove/resume/start race.
type LifecycleLocks struct {
	mu     sync.Mutex
	locks  map[string]*lifecycleLock
	active map[string]int
}

type executionUseKey struct{}
type executionUse struct {
	mu    sync.Mutex
	locks *LifecycleLocks
	id    string
}

// WithExecutionUse scopes a non-exclusive reference to one command or agent
// turn. A nested agent turn owns its own reference, not its parent's.
func WithExecutionUse(ctx context.Context) context.Context {
	return context.WithValue(ctx, executionUseKey{}, &executionUse{})
}

// TrackExecution is called under the lifecycle lock on reuse, or before a
// newly created sandbox is published. No lock is held during guest work.
func (l *LifecycleLocks) TrackExecution(ctx context.Context, id string) {
	use, _ := ctx.Value(executionUseKey{}).(*executionUse)
	if l == nil || use == nil || id == "" {
		return
	}
	use.mu.Lock()
	defer use.mu.Unlock()
	if use.locks == l && use.id == id {
		return
	}
	use.release()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active == nil {
		l.active = make(map[string]int)
	}
	l.active[id]++
	use.locks, use.id = l, id
}

func ReleaseExecution(ctx context.Context) {
	if use, _ := ctx.Value(executionUseKey{}).(*executionUse); use != nil {
		use.mu.Lock()
		defer use.mu.Unlock()
		use.release()
	}
}

func (u *executionUse) release() {
	l := u.locks
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active[u.id]--
	if l.active[u.id] == 0 {
		delete(l.active, u.id)
	}
	u.locks, u.id = nil, ""
}

func (l *LifecycleLocks) InUse(id string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active[id] > 0
}

type lifecycleLock struct {
	mu    sync.Mutex
	users int
}

func NewLifecycleLocks() *LifecycleLocks {
	return &LifecycleLocks{locks: make(map[string]*lifecycleLock)}
}

func (l *LifecycleLocks) Lock(sandboxID string) func() {
	if l == nil {
		return func() {}
	}
	sandboxID = strings.TrimSpace(sandboxID)
	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[string]*lifecycleLock)
	}
	lock := l.locks[sandboxID]
	if lock == nil {
		lock = &lifecycleLock{}
		l.locks[sandboxID] = lock
	}
	lock.users++
	l.mu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()

		l.mu.Lock()
		lock.users--
		if lock.users == 0 && l.locks[sandboxID] == lock {
			delete(l.locks, sandboxID)
		}
		l.mu.Unlock()
	}
}

// TryLock attempts to acquire the per-sandbox lifecycle lock without blocking.
// If another operation already owns the lock, it returns (nil, false).
func (l *LifecycleLocks) TryLock(sandboxID string) (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	sandboxID = strings.TrimSpace(sandboxID)
	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[string]*lifecycleLock)
	}
	lock := l.locks[sandboxID]
	if lock == nil {
		lock = &lifecycleLock{}
		l.locks[sandboxID] = lock
	}
	if !lock.mu.TryLock() {
		l.mu.Unlock()
		return nil, false
	}
	lock.users++
	l.mu.Unlock()

	return func() {
		lock.mu.Unlock()

		l.mu.Lock()
		lock.users--
		if lock.users == 0 && l.locks[sandboxID] == lock {
			delete(l.locks, sandboxID)
		}
		l.mu.Unlock()
	}, true
}
