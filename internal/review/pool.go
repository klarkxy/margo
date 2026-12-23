package review

import (
	"context"
	"slices"
	"strings"
	"sync"
)

type slotPriority int

const (
	priorityCritical slotPriority = iota
	priorityFanout
)

type slotRequest struct {
	lane     *PoolLane
	priority slotPriority
	home     string
	overflow []string
}

type PoolLane struct {
	active    int
	endpoints []string
}

type poolLane = PoolLane

type poolLaneKey struct{}

// WithPoolLane attaches an admitted review lane to ctx so review.Run accounts
// its active workers against the same lane reserved when the PR started.
func WithPoolLane(ctx context.Context, lane *PoolLane) context.Context {
	if lane == nil {
		return ctx
	}
	return context.WithValue(ctx, poolLaneKey{}, lane)
}

func poolLaneFromContext(ctx context.Context) *PoolLane {
	if ctx == nil {
		return nil
	}
	lane, _ := ctx.Value(poolLaneKey{}).(*PoolLane)
	return lane
}

type poolWaiter struct {
	req      slotRequest
	seq      uint64
	ch       chan struct{}
	granted  bool
	endpoint string
}

type WorkerPool struct {
	mu          sync.Mutex
	globalLimit int
	keyFor      func(endpoint string) string
	limitFor    func(endpoint string) int
	onAvailable func()
	inUse       map[string]int
	total       int
	lanes       map[*PoolLane]struct{}
	waiters     []*poolWaiter
	seq         uint64
}

func NewWorkerPool(limit int) *WorkerPool {
	if limit < 1 {
		limit = 1
	}
	return &WorkerPool{
		globalLimit: limit,
		inUse:       map[string]int{},
		lanes:       map[*PoolLane]struct{}{},
	}
}

// SetOnAvailable registers a non-blocking callback invoked whenever releasing a
// worker/lane or raising limits leaves available worker capacity for new PRs.
func (p *WorkerPool) SetOnAvailable(fn func()) {
	p.mu.Lock()
	p.onAvailable = fn
	p.mu.Unlock()
}

// SetPolicy configures the model-independent global worker limit and optional
// per-model concurrency policy (limitFor <= 0 means unlimited for that model).
func (p *WorkerPool) SetPolicy(globalLimit int, keyFor func(endpoint string) string, limitFor func(endpoint string) int) {
	p.mu.Lock()
	if globalLimit > 0 {
		p.globalLimit = globalLimit
	}
	p.keyFor = keyFor
	p.limitFor = limitFor
	p.wakeLocked()
	notify := p.availableSlotsLocked() > 0
	cb := p.onAvailable
	p.mu.Unlock()
	if notify && cb != nil {
		cb()
	}
}

func (p *WorkerPool) bucketLocked(endpoint string) string {
	if p.keyFor != nil {
		if k := p.keyFor(endpoint); k != "" {
			return k
		}
	}
	return endpoint
}

func (p *WorkerPool) modelLimitLocked(bucket string) int {
	if p.limitFor != nil {
		if n := p.limitFor(bucket); n > 0 {
			return n
		}
	}
	return 0
}

func (p *WorkerPool) modelFreeLocked(endpoint string) bool {
	bucket := p.bucketLocked(endpoint)
	limit := p.modelLimitLocked(bucket)
	return limit <= 0 || p.inUse[bucket] < limit
}

func (p *WorkerPool) freeLocked(endpoint string) bool {
	return p.total < p.globalLimit && p.modelFreeLocked(endpoint)
}

func (p *WorkerPool) idleLanesLocked() int {
	n := 0
	for lane := range p.lanes {
		if lane.active == 0 {
			n++
		}
	}
	return n
}

func (p *WorkerPool) availableSlotsLocked() int {
	demand := p.total + p.idleLanesLocked()
	if demand >= p.globalLimit {
		return 0
	}
	return p.globalLimit - demand
}

func (p *WorkerPool) normalizedBucketsLocked(endpoints []string) map[string]bool {
	var seen map[string]bool
	for _, ep := range endpoints {
		ep = strings.TrimSpace(ep)
		if ep == "" {
			continue
		}
		bucket := p.bucketLocked(ep)
		if bucket == "" {
			continue
		}
		if seen == nil {
			seen = make(map[string]bool, len(endpoints))
		}
		seen[bucket] = true
	}
	return seen
}

func (p *WorkerPool) canReserveLaneLocked(endpoints []string) bool {
	if p.availableSlotsLocked() <= 0 {
		return false
	}
	seen := p.normalizedBucketsLocked(endpoints)
	if len(seen) == 0 {
		return true
	}
	free := 0
	for bucket := range seen {
		limit := p.modelLimitLocked(bucket)
		if limit <= 0 {
			return true
		}
		if rem := limit - p.inUse[bucket]; rem > 0 {
			free += rem
		}
	}
	if free <= 0 {
		return false
	}
	for lane := range p.lanes {
		if lane.active > 0 || len(lane.endpoints) == 0 {
			continue
		}
		laneBuckets := p.normalizedBucketsLocked(lane.endpoints)
		if len(laneBuckets) == 0 {
			continue
		}
		subset := true
		for b := range laneBuckets {
			if !seen[b] {
				subset = false
				break
			}
		}
		if subset {
			free--
			if free <= 0 {
				return false
			}
		}
	}
	return free > 0
}

// CanReserveLane reports whether the pool currently has enough global and
// per-model worker capacity to admit a new PR targeting endpoints.
func (p *WorkerPool) CanReserveLane(endpoints ...string) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canReserveLaneLocked(endpoints)
}

// TryReserveLane atomically admits a new PR attempt if worker capacity is
// available, tracking its reservation until it finishes (ReleaseLane).
func (p *WorkerPool) TryReserveLane(endpoints ...string) *PoolLane {
	if p == nil {
		return &PoolLane{endpoints: slices.Clone(endpoints)}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.canReserveLaneLocked(endpoints) {
		return nil
	}
	if p.lanes == nil {
		p.lanes = map[*PoolLane]struct{}{}
	}
	lane := &PoolLane{endpoints: slices.Clone(endpoints)}
	p.lanes[lane] = struct{}{}
	return lane
}

// ReleaseLane removes a finished PR attempt's lane and notifies waiters if
// global worker capacity is available.
func (p *WorkerPool) ReleaseLane(lane *PoolLane) {
	if p == nil || lane == nil {
		return
	}
	p.mu.Lock()
	delete(p.lanes, lane)
	notify := p.availableSlotsLocked() > 0
	cb := p.onAvailable
	p.mu.Unlock()
	if notify && cb != nil {
		cb()
	}
}

// AvailableSlots returns how many new PRs could currently be admitted under
// the global worker limit.
func (p *WorkerPool) AvailableSlots() int {
	if p == nil {
		return 1
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.availableSlotsLocked()
}

func (p *WorkerPool) acquire(ctx context.Context, req slotRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if req.lane == nil {
		req.lane = &PoolLane{}
	}
	p.mu.Lock()
	w := &poolWaiter{req: req, seq: p.seq, ch: make(chan struct{})}
	p.seq++
	p.waiters = append(p.waiters, w)
	p.wakeLocked()
	p.mu.Unlock()
	select {
	case <-w.ch:
		if err := ctx.Err(); err != nil {
			p.release(req.lane, w.endpoint)
			return "", err
		}
		return w.endpoint, nil
	case <-ctx.Done():
		p.mu.Lock()
		released := false
		if w.granted {
			p.releaseLocked(req.lane, w.endpoint)
			released = true
		} else {
			p.waiters = slices.DeleteFunc(p.waiters, func(c *poolWaiter) bool { return c == w })
		}
		notify := released && p.availableSlotsLocked() > 0
		cb := p.onAvailable
		p.mu.Unlock()
		if notify && cb != nil {
			cb()
		}
		return "", ctx.Err()
	}
}

func (p *WorkerPool) release(lane *PoolLane, endpoint string) {
	p.mu.Lock()
	p.releaseLocked(lane, endpoint)
	notify := p.availableSlotsLocked() > 0
	cb := p.onAvailable
	p.mu.Unlock()
	if notify && cb != nil {
		cb()
	}
}

// TryAcquire attempts to acquire an extra non-blocking concurrency slot for
// endpoint without queuing. It returns a release func if a slot was acquired,
// or nil if the global or per-model concurrency limit is reached.
func (p *WorkerPool) TryAcquire(endpoint string) func() {
	if p == nil {
		return func() {}
	}
	p.mu.Lock()
	if !p.freeLocked(endpoint) {
		p.mu.Unlock()
		return nil
	}
	bucket := p.bucketLocked(endpoint)
	p.inUse[bucket]++
	p.total++
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.release(nil, endpoint)
		})
	}
}

func (p *WorkerPool) releaseLocked(lane *PoolLane, endpoint string) {
	bucket := p.bucketLocked(endpoint)
	if p.inUse[bucket] <= 0 {
		return
	}
	p.inUse[bucket]--
	if p.inUse[bucket] == 0 {
		delete(p.inUse, bucket)
	}
	p.total--
	if lane != nil && lane.active > 0 {
		lane.active--
	}
	p.wakeLocked()
}

func (p *WorkerPool) wakeLocked() {
	for len(p.waiters) > 0 {
		w, endpoint := p.pickLocked(false)
		if w == nil {
			w, endpoint = p.pickLocked(true)
		}
		if w == nil {
			return
		}
		bucket := p.bucketLocked(endpoint)
		p.waiters = slices.DeleteFunc(p.waiters, func(c *poolWaiter) bool { return c == w })
		p.inUse[bucket]++
		p.total++
		w.req.lane.active++
		w.granted = true
		w.endpoint = endpoint
		close(w.ch)
	}
}

func (p *WorkerPool) pickLocked(overflow bool) (*poolWaiter, string) {
	if p.total >= p.globalLimit {
		return nil, ""
	}
	var best *poolWaiter
	bestEndpoint := ""
	for _, w := range p.waiters {
		endpoint, ok := w.req.home, false
		if overflow {
			homeBucket := p.bucketLocked(w.req.home)
			for _, candidate := range w.req.overflow {
				if p.bucketLocked(candidate) == homeBucket {
					continue
				}
				if p.modelFreeLocked(candidate) {
					endpoint, ok = candidate, true
					break
				}
			}
		} else {
			ok = p.modelFreeLocked(endpoint)
		}
		if ok && (best == nil || waiterBefore(w, best)) {
			best, bestEndpoint = w, endpoint
		}
	}
	return best, bestEndpoint
}

func waiterBefore(a, b *poolWaiter) bool {
	if a.req.priority != b.req.priority {
		return a.req.priority < b.req.priority
	}
	if a.req.lane.active != b.req.lane.active {
		return a.req.lane.active < b.req.lane.active
	}
	return a.seq < b.seq
}

func (p *WorkerPool) InUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

func (p *WorkerPool) InUseFor(endpoint string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse[p.bucketLocked(endpoint)]
}

func (p *WorkerPool) Limit() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.globalLimit
}
