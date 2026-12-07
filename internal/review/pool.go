package review

import (
	"context"
	"sync"
	"sync/atomic"
)

type poolWaiter struct {
	ch      chan struct{}
	lane    *poolLane
	granted bool
}

// poolLane groups all worker slots of one review/job so the pool can hand
// free slots to the lane with the fewest active slots instead of letting one
// large job monopolize the FIFO queue.
type poolLane struct {
	pool      *WorkerPool
	active    int
	closed    bool
	throwaway bool
}

type laneKey struct {
	pool *WorkerPool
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
	grants        []*poolLane
	openLanes     int
	admitDirty    bool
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
	lane *poolLane
	held atomic.Bool
}

func (r *slotReservation) take() bool {
	return r != nil && r.held.CompareAndSwap(true, false)
}

// Admit opens a lane for one review/job and binds it to the returned context.
// If a slot is free and no waiter is queued, one slot is reserved for the
// lane's first Acquire (same semantics as the former TryReserve). Otherwise
// the lane is admitted without a reservation as long as fewer than limit
// lanes are open, so a large job that saturates the slot queue cannot block
// admission of other jobs. The returned closer is idempotent, must be called
// once at job end, and returns an unconsumed reservation without firing
// onRelease (avoiding empty-queue scheduler spin loops); when admissions were
// refused since the last wake, closing a lane fires onRelease so a queued job
// can be claimed.
func (p *WorkerPool) Admit(ctx context.Context) (context.Context, func(), bool) {
	if ctx.Err() != nil {
		return ctx, func() {}, false
	}
	lane := &poolLane{pool: p}
	p.mu.Lock()
	reserved := false
	switch {
	case p.inUse < p.limit && len(p.waiters) == 0:
		p.grantLocked(lane)
		reserved = true
	case p.openLanes < p.limit:
	default:
		p.admitDirty = true
		p.mu.Unlock()
		return ctx, func() {}, false
	}
	p.openLanes++
	p.mu.Unlock()

	laneCtx := context.WithValue(ctx, laneKey{p}, lane)
	var res *slotReservation
	if reserved {
		res = &slotReservation{pool: p, lane: lane}
		res.held.Store(true)
		laneCtx = context.WithValue(laneCtx, reservationKey{}, res)
	}
	var once sync.Once
	closer := func() {
		once.Do(func() {
			if res != nil && res.take() {
				p.returnReservation(lane)
			}
			p.closeLane(lane)
		})
	}
	return laneCtx, closer, true
}

// EnsureLane returns ctx unchanged (with a no-op closer) when it already
// carries a lane of this pool; otherwise it opens a lane without a slot
// reservation and without applying the open-lane admission limit, so direct
// CLI reviews also participate in lane fairness.
func (p *WorkerPool) EnsureLane(ctx context.Context) (context.Context, func()) {
	if lane, ok := ctx.Value(laneKey{p}).(*poolLane); ok && lane.pool == p {
		return ctx, func() {}
	}
	lane := &poolLane{pool: p}
	p.mu.Lock()
	p.openLanes++
	p.mu.Unlock()
	var once sync.Once
	closer := func() {
		once.Do(func() {
			p.closeLane(lane)
		})
	}
	return context.WithValue(ctx, laneKey{p}, lane), closer
}

func (p *WorkerPool) closeLane(lane *poolLane) {
	p.mu.Lock()
	if lane.closed {
		p.mu.Unlock()
		return
	}
	lane.closed = true
	if p.openLanes > 0 {
		p.openLanes--
	}
	if p.admitDirty && p.openLanes < p.limit {
		p.admitDirty = false
		p.scheduleNotifyLocked()
	}
	p.mu.Unlock()
}

func (p *WorkerPool) returnReservation(lane *poolLane) {
	p.mu.Lock()
	if p.inUse > 0 {
		p.inUse--
		if lane.active > 0 {
			lane.active--
		}
		p.dropGrantLocked(lane)
		p.wakeWaitersLocked()
	}
	p.mu.Unlock()
}

func (p *WorkerPool) laneFor(ctx context.Context) *poolLane {
	if lane, ok := ctx.Value(laneKey{p}).(*poolLane); ok && lane.pool == p {
		return lane
	}
	return &poolLane{pool: p, throwaway: true}
}

func (p *WorkerPool) grantLocked(lane *poolLane) {
	p.inUse++
	if lane != nil {
		lane.active++
	}
	p.grants = append(p.grants, lane)
}

func (p *WorkerPool) dropGrantLocked(lane *poolLane) {
	for i, g := range p.grants {
		if g == lane {
			copy(p.grants[i:], p.grants[i+1:])
			p.grants[len(p.grants)-1] = nil
			p.grants = p.grants[:len(p.grants)-1]
			return
		}
	}
}

// Acquire blocks until a worker slot is available or ctx is canceled.
// Waiters are served lane-fair: the waiter whose lane holds the fewest active
// slots is served first, with ties broken in FIFO arrival order.
func (p *WorkerPool) Acquire(ctx context.Context) error {
	_, err := p.acquireLane(ctx)
	return err
}

func (p *WorkerPool) acquireLane(ctx context.Context) (*poolLane, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if res, ok := ctx.Value(reservationKey{}).(*slotReservation); ok && res.pool == p && res.take() {
		return res.lane, nil
	}
	lane := p.laneFor(ctx)
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return nil, err
	}
	if p.inUse < p.limit && len(p.waiters) == 0 {
		p.grantLocked(lane)
		p.mu.Unlock()
		return lane, nil
	}
	w := &poolWaiter{ch: make(chan struct{}), lane: lane}
	p.waiters = append(p.waiters, w)
	p.mu.Unlock()

	select {
	case <-w.ch:
		if err := ctx.Err(); err != nil {
			// Context was canceled concurrently with slot handoff; return the
			// slot immediately so the next waiter is not blocked.
			p.releaseLane(lane)
			return nil, err
		}
		return lane, nil
	case <-ctx.Done():
		p.mu.Lock()
		if w.granted {
			// A Release/Resize handed a slot to us concurrently with ctx
			// cancellation; return it immediately so no slot leaks.
			p.releaseLaneLocked(lane)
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
		return nil, ctx.Err()
	}
}

// Release returns one acquired worker slot to the pool. Slots acquired
// through acquireLane are returned with releaseLane instead, which pairs the
// release with the exact lane; plain Release pairs the oldest outstanding
// grant and exists for compatibility with direct Acquire callers.
func (p *WorkerPool) Release() {
	p.mu.Lock()
	var lane *poolLane
	if len(p.grants) > 0 {
		lane = p.grants[0]
	}
	p.releaseLaneLocked(lane)
	p.mu.Unlock()
}

func (p *WorkerPool) releaseLane(lane *poolLane) {
	p.mu.Lock()
	p.releaseLaneLocked(lane)
	p.mu.Unlock()
}

func (p *WorkerPool) releaseLaneLocked(lane *poolLane) {
	if p.inUse <= 0 {
		return
	}
	p.inUse--
	if lane != nil {
		if lane.active > 0 {
			lane.active--
		}
		p.dropGrantLocked(lane)
	}
	p.wakeWaitersLocked()
	if p.inUse < p.limit && len(p.waiters) == 0 {
		p.scheduleNotifyLocked()
	}
}

func (p *WorkerPool) wakeWaitersLocked() {
	for p.inUse < p.limit && len(p.waiters) > 0 {
		best := 0
		bestActive := -1
		for i, w := range p.waiters {
			active := 0
			if w.lane != nil {
				active = w.lane.active
			}
			if bestActive < 0 || active < bestActive {
				bestActive = active
				best = i
			}
		}
		w := p.waiters[best]
		copy(p.waiters[best:], p.waiters[best+1:])
		p.waiters[len(p.waiters)-1] = nil
		p.waiters = p.waiters[:len(p.waiters)-1]
		w.granted = true
		p.grantLocked(w.lane)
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
	if p.admitDirty && p.openLanes < p.limit {
		p.admitDirty = false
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

// OpenLanes returns the number of currently open admission lanes.
func (p *WorkerPool) OpenLanes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.openLanes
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
