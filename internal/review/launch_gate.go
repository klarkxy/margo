package review

import (
	"context"
	"sync"
	"time"
)

const (
	defaultLaunchGateHoldTimeout = 120 * time.Second
	minLaunchGateHoldTimeout     = 30 * time.Second
	maxLaunchGateHoldTimeout     = 180 * time.Second
)

// launchGate is a one-shot broadcast barrier across fan-out workers in a
// review (direction reviewers and recheck) so the first worker warms the
// prompt cache on the home endpoint before all siblings fire in parallel.
//
// Deadlock invariant: callers MUST acquire launchGate BEFORE acquiring a
// WorkerPool slot so queued workers never hold pool capacity, and MUST
// defer release() so errors, panics, and cancellations always open the
// barrier promptly. Callers using AcquireDeferred arm the hold timer only
// AFTER acquiring a home WorkerPool slot so pool queue wait never consumes
// the prefill hold timeout; if a leader spills to overflow, handoff() transfers
// leadership to a waiting sibling instead of broadcasting cold.
type launchGate struct {
	mu          sync.Mutex
	claimed     bool
	opened      bool
	gen         uint64
	holdTimeout time.Duration
	timer       *time.Timer
	done        chan struct{}
	handoff     chan struct{}
}

type launchGateLease struct {
	isLeader bool
	arm      func()
	release  func()
	handoff  func()
}

func noopLease() launchGateLease {
	noop := func() {}
	return launchGateLease{arm: noop, release: noop, handoff: noop}
}

func newLaunchGate() *launchGate {
	return newLaunchGateWithTimeout(defaultLaunchGateHoldTimeout)
}

func newLaunchGateForIdle(idleTimeout time.Duration) *launchGate {
	hold := defaultLaunchGateHoldTimeout
	if idleTimeout > 0 {
		hold = min(maxLaunchGateHoldTimeout, max(minLaunchGateHoldTimeout, idleTimeout))
	}
	return newLaunchGateWithTimeout(hold)
}

func newLaunchGateWithTimeout(holdTimeout time.Duration) *launchGate {
	return &launchGate{
		holdTimeout: holdTimeout,
		done:        make(chan struct{}),
		handoff:     make(chan struct{}, 1),
	}
}

// Acquire returns immediately for the first caller (the barrier leader) with
// an idempotent release function and immediately arms holdTimeout.
// Subsequent callers wait until the leader releases, holdTimeout expires, or
// ctx is canceled; once opened, Acquire returns immediately without blocking.
func (g *launchGate) Acquire(ctx context.Context) (func(), error) {
	lease, err := g.AcquireDeferred(ctx)
	if err != nil {
		return nil, err
	}
	if lease.isLeader {
		lease.arm()
	}
	return lease.release, nil
}

// AcquireDeferred claims barrier leadership without starting holdTimeout.
// The leader MUST call lease.arm() once it acquires its home WorkerPool slot,
// lease.handoff() if it spills to an overflow endpoint without warming home,
// and defer lease.release() so any exit opens the barrier if not handed off.
func (g *launchGate) AcquireDeferred(ctx context.Context) (launchGateLease, error) {
	if g == nil {
		return noopLease(), nil
	}
	if err := ctx.Err(); err != nil {
		return noopLease(), err
	}
	for {
		g.mu.Lock()
		if g.opened {
			g.mu.Unlock()
			return noopLease(), nil
		}
		if !g.claimed {
			g.claimed = true
			g.gen++
			gen := g.gen
			hold := g.holdTimeout
			g.mu.Unlock()
			return g.newLeaderLease(gen, hold), nil
		}
		done := g.done
		handoff := g.handoff
		g.mu.Unlock()
		select {
		case <-done:
			return noopLease(), nil
		case <-handoff:
			// A previous leader spilled without warming home; compete to lead.
		case <-ctx.Done():
			return noopLease(), ctx.Err()
		}
	}
}

func (g *launchGate) newLeaderLease(gen uint64, hold time.Duration) launchGateLease {
	var finishOnce sync.Once
	var armOnce sync.Once

	open := func() {
		finishOnce.Do(func() {
			g.mu.Lock()
			if g.timer != nil {
				g.timer.Stop()
				g.timer = nil
			}
			if !g.opened {
				g.opened = true
				close(g.done)
			}
			g.mu.Unlock()
		})
	}

	arm := func() {
		if hold <= 0 {
			return
		}
		armOnce.Do(func() {
			g.mu.Lock()
			if !g.opened && g.claimed && g.gen == gen {
				if g.timer != nil {
					g.timer.Stop()
				}
				g.timer = time.AfterFunc(hold, open)
			}
			g.mu.Unlock()
		})
	}

	handoff := func() {
		finishOnce.Do(func() {
			g.mu.Lock()
			if !g.opened && g.claimed && g.gen == gen {
				if g.timer != nil {
					g.timer.Stop()
					g.timer = nil
				}
				g.claimed = false
				select {
				case g.handoff <- struct{}{}:
				default:
				}
			}
			g.mu.Unlock()
		})
	}

	return launchGateLease{
		isLeader: true,
		arm:      arm,
		release:  open,
		handoff:  handoff,
	}
}
