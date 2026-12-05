package review

import (
	"context"
	"sync"
	"sync/atomic"
)

type poolWaiter struct {
	ch      chan struct{}
	granted bool
}

// WorkerPool bounds total concurrent LLM agent workers across one or more
// review runs. Unlike a per-job cap, multiple jobs share the same pool so
// idle slots from a small job (e.g. 2 directions) can immediately be used by
// another job (e.g. 3 of 5 directions) while keeping total concurrency capped.
//
// Always construct WorkerPool with NewWorkerPool; the zero value has limit 0.
type WorkerPool struct {
	mu            sync.Mutex
	limit         int
	inUse         int
	waiters       []*poolWaiter
	onRelease     func()
	notifying     bool
	notifyPending bool
}

// NewWorkerPool returns a WorkerPool with at least 1 slot.
func NewWorkerPool(limit int) *WorkerPool {
	if limit < 1 {
		limit = 1
	}
	return &WorkerPool{limit: limit}
}

// SetOnRelease registers a callback invoked asynchronously (coalesced and
// non-reentrant) when a slot becomes available with no waiting acquirers (for
// example, so the service loop can wake and claim another queued job).
func (p *WorkerPool) SetOnRelease(fn func()) {
	p.mu.Lock()
	p.onRelease = fn
	p.mu.Unlock()
}

type reservationKey struct{}

type slotReservation struct {
	pool *WorkerPool
	held atomic.Bool
}

func (r *slotReservation) take() bool {
	return r != nil && r.held.CompareAndSwap(true, false)
}

// TryReserve atomically claims one free worker slot without blocking and
// binds it to the returned context. The first Acquire(ctx) on that context
// consumes the reserved slot instead of acquiring a second one; callers must
// always invoke the returned release function (which is a no-op if Acquire
// already consumed the reservation) so slots never leak on early exit.
// Returning an unconsumed reservation restores capacity and wakes any FIFO
// waiters without firing onRelease, avoiding empty-queue scheduler spin loops.
func (p *WorkerPool) TryReserve(ctx context.Context) (context.Context, func(), bool) {
	if ctx.Err() != nil {
		return ctx, func() {}, false
	}
	p.mu.Lock()
	if p.inUse >= p.limit || len(p.waiters) > 0 {
		p.mu.Unlock()
		return ctx, func() {}, false
	}
	p.inUse++
	p.mu.Unlock()

	res := &slotReservation{pool: p}
	res.held.Store(true)
	release := func() {
		if res.take() {
			p.cancelReservation()
		}
	}
	return context.WithValue(ctx, reservationKey{}, res), release, true
}

func (p *WorkerPool) cancelReservation() {
	p.mu.Lock()
	if p.inUse > 0 {
		p.inUse--
		p.wakeWaitersLocked()
	}
	p.mu.Unlock()
}

// Acquire blocks until a worker slot is available or ctx is canceled.
// Waiters are served in FIFO order.
func (p *WorkerPool) Acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if res, ok := ctx.Value(reservationKey{}).(*slotReservation); ok && res.pool == p && res.take() {
		return nil
	}
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	if p.inUse < p.limit && len(p.waiters) == 0 {
		p.inUse++
		p.mu.Unlock()
		return nil
	}
	w := &poolWaiter{ch: make(chan struct{})}
	p.waiters = append(p.waiters, w)
	p.mu.Unlock()

	select {
	case <-w.ch:
		if err := ctx.Err(); err != nil {
			// Context was canceled concurrently with slot handoff; return the
			// slot immediately so the next FIFO waiter is not blocked.
			p.Release()
			return err
		}
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		if w.granted {
			// A Release/Resize handed a slot to us concurrently with ctx
			// cancellation; return it immediately so no slot leaks.
			p.releaseLocked()
		} else {
			for i, cand := range p.waiters {
				if cand == w {
					copy(p.waiters[i:], p.waiters[i+1:])
					p.waiters[len(p.waiters)-1] = nil
					p.waiters = p.waiters[:len(p.waiters)-1]
					break
				}
			}
		}
		p.mu.Unlock()
		return ctx.Err()
	}
}

// Release returns one acquired worker slot to the pool.
func (p *WorkerPool) Release() {
	p.mu.Lock()
	p.releaseLocked()
	p.mu.Unlock()
}

func (p *WorkerPool) releaseLocked() {
	if p.inUse <= 0 {
		return
	}
	p.inUse--
	p.wakeWaitersLocked()
	if p.inUse < p.limit && len(p.waiters) == 0 {
		p.scheduleNotifyLocked()
	}
}

func (p *WorkerPool) wakeWaitersLocked() {
	for p.inUse < p.limit && len(p.waiters) > 0 {
		w := p.waiters[0]
		copy(p.waiters, p.waiters[1:])
		p.waiters[len(p.waiters)-1] = nil
		p.waiters = p.waiters[:len(p.waiters)-1]
		w.granted = true
		p.inUse++
		close(w.ch)
	}
}

func (p *WorkerPool) scheduleNotifyLocked() {
	if p.onRelease == nil {
		return
	}
	p.notifyPending = true
	if p.notifying {
		return
	}
	p.notifying = true
	go p.drainNotify()
}

func (p *WorkerPool) drainNotify() {
	for {
		p.mu.Lock()
		if !p.notifyPending || p.onRelease == nil {
			p.notifyPending = false
			p.notifying = false
			p.mu.Unlock()
			return
		}
		fn := p.onRelease
		p.notifyPending = false
		p.mu.Unlock()
		fn()
	}
}

// Resize updates the pool's maximum concurrency at runtime (e.g. after config
// hot-reload). Shrinking lets currently active workers finish without
// interruption; growing immediately wakes queued waiters.
func (p *WorkerPool) Resize(limit int) {
	if limit < 1 {
		limit = 1
	}
	p.mu.Lock()
	oldLimit := p.limit
	p.limit = limit
	p.wakeWaitersLocked()
	if p.limit > oldLimit && p.inUse < p.limit && len(p.waiters) == 0 {
		p.scheduleNotifyLocked()
	}
	p.mu.Unlock()
}

// Limit returns the current maximum concurrency.
func (p *WorkerPool) Limit() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit
}

// InUse returns the number of currently acquired worker slots.
func (p *WorkerPool) InUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse
}

// Available returns the number of currently free worker slots (never negative).
func (p *WorkerPool) Available() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inUse >= p.limit {
		return 0
	}
	return p.limit - p.inUse
}
