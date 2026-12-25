package gemini

import (
	"context"
	"sync"
	"time"
)

// limiter spaces requests at least `interval` apart. One Client, and so
// one limiter, is shared by every worker of the process, so a burst of
// incidents queues here instead of turning into 429s.
//
// It reserves the next free slot under a mutex and then waits outside it,
// so waiting callers do not block each other's bookkeeping. A caller that
// gives up (context done) leaves its slot unused: slightly conservative,
// never over the limit. This limits one process; several replicas would
// need a shared limiter (e.g. in Postgres or Redis).
type limiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

// newLimiter returns nil (no limit) for rpm <= 0.
func newLimiter(rpm int) *limiter {
	if rpm <= 0 {
		return nil
	}
	return &limiter{interval: time.Minute / time.Duration(rpm)}
}

// wait blocks until the caller's slot, or returns ctx's error. A nil
// limiter never waits; methods on nil pointers are legal in Go.
func (l *limiter) wait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	at := l.next
	if at.Before(now) {
		at = now
	}
	l.next = at.Add(l.interval)
	l.mu.Unlock()

	d := at.Sub(now)
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
