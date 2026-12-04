package review

import (
	"context"
	"sync"
)

type poolWaiter struct {
	ch      chan struct{}
	granted bool
}

// WorkerPool bounds total concurrent LLM agent workers across one or more
// review runs. Unlike a per-job cap, multiple jobs share the same pool so
// idle slots from a small job (e.g. 2 directions) can immediately be used by
// another job (e.g. 3 of 5 directions) while keeping total concurrency capped.
type WorkerPool struct {
	mu        sync.Mutex
	limit     int
	inUse     int
	waiters   []*poolWaiter
	onRelease func()
}

// NewWorkerPool returns a WorkerPool with at least 1 slot.
func NewWorkerPool(limit int) *WorkerPool {
	if limit < 1 {
		limit = 1
	}
	return &WorkerPool{limit: limit}
}

// SetOnRelease registers a non-blocking callback invoked when a slot becomes
// available with no waiting acquirers (for example, so the service loop can
// wake and claim another queued job).
func (p *WorkerPool) SetOnRelease(fn func()) {
	p.mu.Lock()
	p.onRelease = fn
	p.mu.Unlock()
}

// Acquire blocks until a worker slot is available or ctx is canceled.
// Waiters are served in FIFO order.
func (p *WorkerPool) Acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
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
		return nil
	case <-ctx.Done():
		var notify func()
		p.mu.Lock()
		if w.granted {
			// A Release/Resize handed a slot to us concurrently with ctx
			// cancellation; return it immediately so no slot leaks.
			notify = p.releaseLocked()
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
		if notify != nil {
			notify()
		}
		return ctx.Err()
	}
}

// Release returns one acquired worker slot to the pool.
func (p *WorkerPool) Release() {
	p.mu.Lock()
	notify := p.releaseLocked()
	p.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (p *WorkerPool) releaseLocked() func() {
	if p.inUse > 0 {
		p.inUse--
	}
	p.wakeWaitersLocked()
	if p.inUse < p.limit && len(p.waiters) == 0 {
		return p.onRelease
	}
	return nil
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

// Resize updates the pool's maximum concurrency at runtime (e.g. after config
// hot-reload). Shrinking lets currently active workers finish without
// interruption; growing immediately wakes queued waiters.
func (p *WorkerPool) Resize(limit int) {
	if limit < 1 {
		limit = 1
	}
	p.mu.Lock()
	p.limit = limit
	p.wakeWaitersLocked()
	var notify func()
	if p.inUse < p.limit && len(p.waiters) == 0 {
		notify = p.onRelease
	}
	p.mu.Unlock()
	if notify != nil {
		notify()
	}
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
