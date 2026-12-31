package deployment

import (
	"context"
	"sync"
)

// appCoordinator serializes workload mutations per app. User mutations
// and boot acquire the app lock blocking; periodic reconciliation
// probes it with TryAcquire and skips busy apps instead of waiting.
// An entry lives as long as someone holds or waits for it, so a lock is
// never re-created under a holder and names sent by callers do not pile up.
type appCoordinator struct {
	mu    sync.Mutex
	locks map[string]*appLock
	// admit refuses a blocking acquisition, and so every app mutation, while
	// the daemon is not ready for it. Nil admits everything.
	admit func() error
}

// appLock is free while its token is in the channel.
type appLock struct {
	token chan struct{}
	// users counts the holder and the waiters, guarded by appCoordinator.mu.
	users int
}

func newAppCoordinator() *appCoordinator {
	return &appCoordinator{locks: map[string]*appLock{}}
}

// use returns the app's lock, creating it free on first use, and counts the
// caller, who must call leave or the release of held.
func (c *appCoordinator) use(app string) *appLock {
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, ok := c.locks[app]
	if !ok {
		lock = &appLock{token: make(chan struct{}, 1)}
		lock.token <- struct{}{}
		c.locks[app] = lock
	}
	lock.users++
	return lock
}

// leave uncounts one user and drops an idle entry.
func (c *appCoordinator) leave(app string, lock *appLock) {
	c.mu.Lock()
	defer c.mu.Unlock()
	lock.users--
	if lock.users == 0 {
		delete(c.locks, app)
	}
}

// held returns the release of a taken lock.
func (c *appCoordinator) held(app string, lock *appLock) func() {
	return func() {
		lock.token <- struct{}{}
		c.leave(app, lock)
	}
}

// acquire blocks until the app lock is held or ctx ends. The returned
// release must be called exactly once by the holder.
func (c *appCoordinator) acquire(ctx context.Context, app string) (func(), error) {
	if c.admit != nil {
		if err := c.admit(); err != nil {
			return nil, err
		}
	}
	lock := c.use(app)
	select {
	case <-ctx.Done():
		c.leave(app, lock)
		return nil, ctx.Err()
	case <-lock.token:
		return c.held(app, lock), nil
	}
}

// tryAcquire takes the app lock without blocking. ok is false when the
// app is busy; the caller must skip the app in that case.
func (c *appCoordinator) tryAcquire(app string) (release func(), ok bool) {
	lock := c.use(app)
	select {
	case <-lock.token:
		return c.held(app, lock), true
	default:
		c.leave(app, lock)
		return nil, false
	}
}
