package review

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var ErrReviewTimeout = errors.New("review timeout")

// failureText renders err for a failure record. A cancellation whose cause is
// the review time budget is reported as a timeout, because the bare
// context.Canceled that agents return reads like a manual stop.
func failureText(ctx context.Context, err error, timeout time.Duration) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), ErrReviewTimeout) {
		return fmt.Sprintf("timed out after %s of active review time", timeout)
	}
	return err.Error()
}

type budgetKey struct{}

type timeBudget struct {
	mu      sync.Mutex
	timeout time.Duration
	active  int
	elapsed time.Duration
	since   time.Time
	timer   *time.Timer
	expired bool
	closed  bool
	cancel  context.CancelCauseFunc
}

func newTimeBudget(timeout time.Duration, cancel context.CancelCauseFunc) *timeBudget {
	return &timeBudget{timeout: timeout, cancel: cancel}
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

func (b *timeBudget) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}
