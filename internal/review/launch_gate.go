package review

import (
	"context"
	"sync"
)

// launchGate is a one-shot broadcast barrier across fan-out workers in a
// review (direction reviewers and recheck) so the first worker warms the
// prompt cache on the home endpoint before all siblings fire in parallel.
//
// Deadlock invariant: callers MUST acquire launchGate BEFORE acquiring a
// WorkerPool slot so queued workers never hold pool capacity, and MUST
// defer release() so errors, panics, retries, and spilled overflow slots
// always open the barrier promptly.
type launchGate struct {
	mu      sync.Mutex
	claimed bool
	opened  bool
	done    chan struct{}
}

func newLaunchGate() *launchGate {
	return &launchGate{done: make(chan struct{})}
}

// Acquire returns immediately for the first caller (the barrier leader) with
// an idempotent release function that broadcasts to all waiting siblings.
// Subsequent callers wait until the leader releases or ctx is canceled; once
// opened, Acquire returns immediately without blocking.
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
		g.mu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				g.mu.Lock()
				g.opened = true
				close(g.done)
				g.mu.Unlock()
			})
		}, nil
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
