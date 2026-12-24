package review

import (
	"context"
	"sync"
	"time"
)

const defaultLaunchGateHoldTimeout = 15 * time.Second

// launchGate is a one-shot broadcast barrier across fan-out workers in a
// review (direction reviewers and recheck) so the first worker warms the
// prompt cache on the home endpoint before all siblings fire in parallel.
//
// Deadlock invariant: callers MUST acquire launchGate BEFORE acquiring a
// WorkerPool slot so queued workers never hold pool capacity, and MUST
// defer release() so errors, panics, retries, and spilled overflow slots
// always open the barrier promptly. A bounded holdTimeout guarantees a
// stalled leader (e.g. hanging response headers or endless SSE keepalives)
// never blocks sibling workers or overflow indefinitely.
type launchGate struct {
	mu          sync.Mutex
	claimed     bool
	opened      bool
	holdTimeout time.Duration
	done        chan struct{}
}

func newLaunchGate() *launchGate {
	return newLaunchGateWithTimeout(defaultLaunchGateHoldTimeout)
}

func newLaunchGateWithTimeout(holdTimeout time.Duration) *launchGate {
	return &launchGate{
		holdTimeout: holdTimeout,
		done:        make(chan struct{}),
	}
}

// Acquire returns immediately for the first caller (the barrier leader) with
// an idempotent release function that broadcasts to all waiting siblings.
// Subsequent callers wait until the leader releases, holdTimeout expires, or
// ctx is canceled; once opened, Acquire returns immediately without blocking.
func (g *launchGate) Acquire(ctx context.Context) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.opened {
		g.mu.Unlock()
		return func() {}, nil
	}
	if !g.claimed {
		g.claimed = true
		hold := g.holdTimeout
		g.mu.Unlock()
		var once sync.Once
		var timer *time.Timer
		open := func() {
			once.Do(func() {
				g.mu.Lock()
				if timer != nil {
					timer.Stop()
				}
				g.opened = true
				close(g.done)
				g.mu.Unlock()
			})
		}
		if hold > 0 {
			g.mu.Lock()
			if !g.opened {
				timer = time.AfterFunc(hold, open)
			}
			g.mu.Unlock()
		}
		return open, nil
	}
	done := g.done
	g.mu.Unlock()
	select {
	case <-done:
		return func() {}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
