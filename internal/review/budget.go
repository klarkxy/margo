package review

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var ErrReviewTimeout = errors.New("review timeout")

// reviewTimeoutError names a cancellation caused by the review time budget. It
// wraps ErrReviewTimeout without context.Canceled, so failure records and
// policy.ClassifyError both read it as a timeout instead of a manual stop.
type reviewTimeoutError struct{ timeout time.Duration }

func (e *reviewTimeoutError) Error() string {
	return fmt.Sprintf("timed out after %s of active review time", e.timeout)
}

func (e *reviewTimeoutError) Unwrap() error { return ErrReviewTimeout }

// timeoutError rewrites err when the review time budget stopped the agent that
// returned it. A cancellation that came from the caller keeps its original
// error, even when the budget timer fired at the same moment.
func timeoutError(ctx context.Context, err error, timeout time.Duration) error {
	if err == nil || !errors.Is(err, context.Canceled) || !errors.Is(context.Cause(ctx), ErrReviewTimeout) {
		return err
	}
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil && budget.parent.Err() != nil {
		return err
	}
	return &reviewTimeoutError{timeout: timeout}
}

type budgetKey struct{}

type timeBudget struct {
	mu      sync.Mutex
	parent  context.Context
	timeout time.Duration
	active  int
	elapsed time.Duration
	since   time.Time
	timer   *time.Timer
	expired bool
	closed  bool
	cancel  context.CancelCauseFunc
}

func newTimeBudget(parent context.Context, timeout time.Duration, cancel context.CancelCauseFunc) *timeBudget {
	return &timeBudget{parent: parent, timeout: timeout, cancel: cancel}
}

func (b *timeBudget) start() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.expired || b.closed {
		return
	}
	b.active++
	if b.active == 1 {
		b.since = time.Now()
		remaining := b.timeout - b.elapsed
		b.timer = time.AfterFunc(remaining, b.fire)
	}
}

func (b *timeBudget) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active <= 0 {
		return
	}
	b.active--
	if b.active == 0 {
		b.elapsed += time.Since(b.since)
		if b.timer != nil {
			b.timer.Stop()
			b.timer = nil
		}
	}
}

func (b *timeBudget) fire() {
	b.mu.Lock()
	if b.expired || b.closed {
		b.mu.Unlock()
		return
	}
	b.expired = true
	cancel := b.cancel
	b.mu.Unlock()
	cancel(ErrReviewTimeout)
}

func (b *timeBudget) fired() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.expired
}

func (b *timeBudget) remaining() (time.Duration, time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timeout <= 0 {
		return 0, 0, false
	}
	if b.expired {
		return 0, b.timeout, true
	}
	elapsed := b.elapsed
	if b.active > 0 {
		elapsed += time.Since(b.since)
	}
	rem := b.timeout - elapsed
	if rem < 0 {
		rem = 0
	}
	return rem, b.timeout, true
}

func (b *timeBudget) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}
