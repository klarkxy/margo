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

type poolLane struct {
	pool      *WorkerPool
	active    int
	closed    bool
	throwaway bool
}

type laneKey struct {
	pool *WorkerPool
}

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

func NewWorkerPool(limit int) *WorkerPool {
	if limit < 1 {
		limit = 1
	}
	return &WorkerPool{limit: limit}
}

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
			p.releaseLane(lane)
			return nil, err
		}
		return lane, nil
	case <-ctx.Done():
		p.mu.Lock()
		if w.granted {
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

func (p *WorkerPool) Limit() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit
}

func (p *WorkerPool) InUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse
}

func (p *WorkerPool) OpenLanes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.openLanes
}

func (p *WorkerPool) Available() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inUse >= p.limit {
		return 0
	}
	return p.limit - p.inUse
}
