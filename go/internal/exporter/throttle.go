package exporter

import (
	"context"
	"sync"
)

// limiterRecoverySuccesses is how many successful downloads at a reduced limit
// are needed before the limiter raises concurrency by one.
const limiterRecoverySuccesses = 8

// adaptiveLimiter bounds concurrent downloads and lowers the limit when the
// server rate-limits the run. Workers that find no free slot wait on changed
// until a running download finishes, the limit grows, or ctx is canceled.
type adaptiveLimiter struct {
	mu        sync.Mutex
	limit     int
	max       int
	active    int
	successes int
	changed   chan struct{}
}

// newAdaptiveLimiter builds a limiter that starts at max concurrency.
func newAdaptiveLimiter(max int) *adaptiveLimiter {
	if max < 1 {
		max = 1
	}
	return &adaptiveLimiter{limit: max, max: max, changed: make(chan struct{})}
}

// acquire waits for a free download slot and claims it.
func (l *adaptiveLimiter) acquire(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.mu.Lock()
		if l.active < l.limit {
			l.active++
			l.mu.Unlock()
			return nil
		}
		ch := l.changed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// release frees one download slot and wakes waiting workers.
func (l *adaptiveLimiter) release() {
	l.mu.Lock()
	if l.active > 0 {
		l.active--
	}
	l.broadcastLocked()
	l.mu.Unlock()
}

// onRateLimit halves the concurrency limit (never below one) and resets the
// recovery counter. It reports the new limit and whether it changed.
func (l *adaptiveLimiter) onRateLimit() (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.successes = 0
	if l.limit <= 1 {
		return l.limit, false
	}
	l.limit /= 2
	if l.limit < 1 {
		l.limit = 1
	}
	return l.limit, true
}

// onSuccess records one successful download. After enough successes at a
// reduced limit it raises the limit by one, up to max, and wakes waiters. It
// reports the resulting limit and whether it changed.
func (l *adaptiveLimiter) onSuccess() (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limit >= l.max {
		return l.limit, false
	}
	l.successes++
	if l.successes < limiterRecoverySuccesses {
		return l.limit, false
	}
	l.successes = 0
	l.limit++
	if l.limit > l.max {
		l.limit = l.max
	}
	l.broadcastLocked()
	return l.limit, true
}

// broadcastLocked wakes every worker waiting for a slot. The caller holds l.mu.
func (l *adaptiveLimiter) broadcastLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}
