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
	owner     *WorkerPool
	active    int
	urgent    bool
	endpoints []string
}

type poolLane = PoolLane

// BelongsTo reports whether lane was reserved from p so review.Run never shares
// mutable lane counters across two distinct WorkerPool instances.
func (l *PoolLane) BelongsTo(p *WorkerPool) bool {
	return l != nil && p != nil && l.owner == p
}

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

// A reload may resolve the same selection to a different bucket. Keep
// routing and accounting separate for the lifetime of each grant.
type slotGrant struct {
	endpoint string
	bucket   string
}

type poolWaiter struct {
	req     slotRequest
	seq     uint64
	ch      chan struct{}
	granted bool
	grant   slotGrant
}

type WorkerPool struct {
	mu             sync.Mutex
	globalLimit    int
	defaultBuckets []string
	keyFor         func(endpoint string) string
	limitFor       func(endpoint string) int
	onAvailable    func()
	inUse          map[string]int
	total          int
	lanes          map[*PoolLane]struct{}
	waiters        []*poolWaiter
	seq            uint64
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

func (p *WorkerPool) SetDefaultBuckets(buckets []string) {
	p.mu.Lock()
	p.defaultBuckets = append([]string(nil), buckets...)
	p.mu.Unlock()
}

func (p *WorkerPool) SetLaneUrgent(lane *PoolLane, urgent bool) {
	if lane == nil || !urgent {
		return
	}
	if p == nil {
		lane.urgent = true
		return
	}
	p.mu.Lock()
	lane.urgent = true
	p.mu.Unlock()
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
	for bucket := range seen {
		if p.modelLimitLocked(bucket) <= 0 {
			return true
		}
	}
	rem := map[string]int{}
	addBucket := func(b string) {
		if _, ok := rem[b]; ok {
			return
		}
		if lim := p.modelLimitLocked(b); lim > 0 {
			if free := lim - p.inUse[b]; free > 0 {
				rem[b] = free
			} else {
				rem[b] = 0
			}
		}
	}
	incoming := make([]string, 0, len(seen))
	for b := range seen {
		addBucket(b)
		if rem[b] > 0 {
			incoming = append(incoming, b)
		}
	}
	if len(incoming) == 0 {
		return false
	}
	var existing [][]string
	for lane := range p.lanes {
		if lane.active > 0 || len(lane.endpoints) == 0 {
			continue
		}
		lb := p.normalizedBucketsLocked(lane.endpoints)
		if len(lb) == 0 {
			continue
		}
		unlimited := false
		for b := range lb {
			if p.modelLimitLocked(b) <= 0 {
				unlimited = true
				break
			}
		}
		if unlimited {
			continue
		}
		var choices []string
		for b := range lb {
			addBucket(b)
			if rem[b] > 0 {
				choices = append(choices, b)
			}
		}
		if len(choices) > 0 {
			existing = append(existing, choices)
		}
	}
	slotOwner := make([]int, 0)
	bucketSlots := make(map[string][]int, len(rem))
	for b, n := range rem {
		for i := 0; i < n; i++ {
			idx := len(slotOwner)
			slotOwner = append(slotOwner, -1)
			bucketSlots[b] = append(bucketSlots[b], idx)
		}
	}
	allLanes := append(existing, incoming)
	var augment func(laneIdx int, visited []bool) bool
	augment = func(laneIdx int, visited []bool) bool {
		for _, b := range allLanes[laneIdx] {
			for _, slot := range bucketSlots[b] {
				if visited[slot] {
					continue
				}
				visited[slot] = true
				if slotOwner[slot] == -1 || augment(slotOwner[slot], visited) {
					slotOwner[slot] = laneIdx
					return true
				}
			}
		}
		return false
	}
	for i := 0; i < len(existing); i++ {
		augment(i, make([]bool, len(slotOwner)))
	}
	return augment(len(existing), make([]bool, len(slotOwner)))
}

// HasModelCapacity reports whether endpoint currently has free per-model
// capacity (ignoring global worker saturation).
func (p *WorkerPool) HasModelCapacity(endpoint string) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.modelFreeLocked(endpoint)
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
	lane := &PoolLane{owner: p, endpoints: slices.Clone(endpoints)}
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

func (p *WorkerPool) acquire(ctx context.Context, req slotRequest) (slotGrant, error) {
	if err := ctx.Err(); err != nil {
		return slotGrant{}, err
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
			p.releaseBucket(req.lane, w.grant.bucket)
			return slotGrant{}, err
		}
		return w.grant, nil
	case <-ctx.Done():
		p.mu.Lock()
		released := false
		if w.granted {
			p.releaseLocked(req.lane, w.grant.bucket)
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
		return slotGrant{}, ctx.Err()
	}
}

func (p *WorkerPool) releaseBucket(lane *PoolLane, bucket string) {
	p.mu.Lock()
	p.releaseLocked(lane, bucket)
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
			p.releaseBucket(nil, bucket)
		})
	}
}

func (p *WorkerPool) releaseLocked(lane *PoolLane, bucket string) {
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
		w.grant = slotGrant{endpoint: endpoint, bucket: bucket}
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
	if a.req.lane.urgent != b.req.lane.urgent {
		return a.req.lane.urgent
	}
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

type PoolBucketSnapshot struct {
	Model   string `json:"model"`
	Active  int    `json:"active"`
	Waiting int    `json:"waiting"`
	Limit   int    `json:"limit"`
}

type PoolSnapshot struct {
	Active  int                  `json:"active"`
	Waiting int                  `json:"waiting"`
	Limit   int                  `json:"limit"`
	Buckets []PoolBucketSnapshot `json:"buckets,omitempty"`
}

func (p *WorkerPool) anyDefaultBucketSeenLocked(seen map[string]bool) bool {
	for _, db := range p.defaultBuckets {
		if seen[p.bucketLocked(db)] {
			return true
		}
	}
	return false
}

func (p *WorkerPool) Snapshot() PoolSnapshot {
	if p == nil {
		return PoolSnapshot{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	byBucket := map[string]*PoolBucketSnapshot{}
	seen := map[string]bool{}
	ensure := func(bucket string) *PoolBucketSnapshot {
		seen[bucket] = true
		if b, ok := byBucket[bucket]; ok {
			return b
		}
		b := &PoolBucketSnapshot{
			Model: bucket,
			Limit: p.modelLimitLocked(bucket),
		}
		byBucket[bucket] = b
		return b
	}
	for bucket, active := range p.inUse {
		if active <= 0 {
			continue
		}
		b := ensure(bucket)
		b.Active = active
	}
	for _, w := range p.waiters {
		bucket := p.bucketLocked(w.req.home)
		b := ensure(bucket)
		b.Waiting++
	}
	if p.anyDefaultBucketSeenLocked(seen) {
		for _, db := range p.defaultBuckets {
			ensure(p.bucketLocked(db))
		}
	}
	buckets := make([]PoolBucketSnapshot, 0, len(byBucket))
	for _, b := range byBucket {
		buckets = append(buckets, *b)
	}
	slices.SortFunc(buckets, func(a, b PoolBucketSnapshot) int {
		if a.Model < b.Model {
			return -1
		}
		if a.Model > b.Model {
			return 1
		}
		return 0
	})
	return PoolSnapshot{
		Active:  p.total,
		Waiting: len(p.waiters),
		Limit:   p.globalLimit,
		Buckets: buckets,
	}
}
