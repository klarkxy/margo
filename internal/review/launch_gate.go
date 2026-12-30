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
// lease.handoff() if it spills to an overflow endpoint without warming home or
// backs off after a single transient home failure so one sibling probes next,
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
			return g.newLeaderLease(ctx, gen, hold), nil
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

// effectiveLaunchGateHold caps hold against half of the remaining review time
// budget or context deadline so a stalled leader leaves headroom for sibling
// workers when budget is tight, while preserving the full hold timeout when
// ample budget remains.
func effectiveLaunchGateHold(ctx context.Context, hold time.Duration) time.Duration {
	if hold <= 0 || ctx == nil {
		return hold
	}
	var rem time.Duration
	hasRem := false
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil {
		if r, _, ok := budget.remaining(); ok {
			rem = r
			hasRem = true
		}
	}
	if deadline, ok := ctx.Deadline(); ok {
		if d := time.Until(deadline); !hasRem || d < rem {
			rem = d
			hasRem = true
		}
	}
	if !hasRem {
		return hold
	}
	if rem <= 0 {
		return 0
	}
	if capHold := rem / 2; capHold < hold {
		return capHold
	}
	return hold
}

func (g *launchGate) newLeaderLease(ctx context.Context, gen uint64, hold time.Duration) launchGateLease {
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
			d := effectiveLaunchGateHold(ctx, hold)
			if d <= 0 {
				open()
				return
			}
			g.mu.Lock()
			if !g.opened && g.claimed && g.gen == gen {
				if g.timer != nil {
					g.timer.Stop()
				}
				g.timer = time.AfterFunc(d, open)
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
