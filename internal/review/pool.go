package review

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	// ErrModelCapacity reports that none of the candidate models currently has
	// primary PR or worker capacity for binding or switching.
	ErrModelCapacity = errors.New("model concurrency limit reached")
	// ErrLaneReleased reports that a lane was already released before binding.
	ErrLaneReleased = errors.New("worker pool lane already released")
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
	owner       *WorkerPool
	active      int
	queued      int
	urgent      bool
	admittedSeq uint64
	endpoints   []string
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
	prLimitFor     func(endpoint string) int
	onAvailable    func()
	inUse          map[string]int
	total          int
	lanes          map[*PoolLane]struct{}
	waiters        []*poolWaiter
	seq            uint64
	laneSeq        uint64

	priority PriorityQueue
	starting map[*PoolLane]*time.Timer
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
	p.scheduleAndUnlock(true)
}

// SetPRLimitPolicy configures optional per-model primary PR concurrency caps
// (prLimitFor <= 0 means unlimited for that model).
func (p *WorkerPool) SetPRLimitPolicy(prLimitFor func(endpoint string) int) {
	p.mu.Lock()
	p.prLimitFor = prLimitFor
	p.scheduleAndUnlock(true)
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

func (p *WorkerPool) modelPRLimitLocked(bucket string) int {
	if p.prLimitFor != nil {
		if n := p.prLimitFor(bucket); n > 0 {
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

// A queued worker competes with express admission. An idle lane between
// stages still keeps its reservation, as do all lanes for normal admission.
func (p *WorkerPool) reservesLocked(lane *PoolLane, urgent bool) bool {
	return lane.active == 0 && (!urgent || lane.urgent || lane.queued == 0)
}

func (p *WorkerPool) availableSlotsLocked(urgent bool) int {
	free := p.globalLimit - p.total
	for lane := range p.lanes {
		if p.reservesLocked(lane, urgent) {
			free--
		}
	}
	return max(0, free)
}

type modelBuckets map[string]bool

func (p *WorkerPool) normalizedBucketsLocked(endpoints []string) modelBuckets {
	var seen modelBuckets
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
			seen = make(modelBuckets, len(endpoints))
		}
		seen[bucket] = true
	}
	return seen
}

func (p *WorkerPool) canReserveLaneLocked(endpoints []string, urgent bool) bool {
	if p.availableSlotsLocked(urgent) == 0 || !urgent && len(p.priorityCapacityLocked(nil).pending) > 0 {
		return false
	}
	return p.canReserveHomeLocked(endpoints, urgent, nil)
}

func (p *WorkerPool) prMatcherLocked() func(modelBuckets) bool {
	owners := make(map[string][]modelBuckets)
	var place func(modelBuckets, modelBuckets) bool
	place = func(choices, visited modelBuckets) bool {
		for b := range choices {
			if visited[b] {
				continue
			}
			visited[b] = true
			limit := p.modelPRLimitLocked(b)
			if len(owners[b]) < limit {
				owners[b] = append(owners[b], choices)
				return true
			}
			for i, other := range owners[b] {
				if place(other, visited) {
					owners[b][i] = choices
					return true
				}
			}
		}
		return false
	}
	return func(choices modelBuckets) bool {
		if len(choices) == 0 {
			return true
		}
		for b := range choices {
			if p.modelPRLimitLocked(b) == 0 {
				return true
			}
		}
		return place(choices, make(modelBuckets))
	}
}

func (p *WorkerPool) canReserveModelPRLocked(endpoints []string, except *PoolLane, pending [][]string) bool {
	incoming := p.normalizedBucketsLocked(endpoints)
	if len(incoming) == 0 {
		return true
	}
	for bucket := range incoming {
		if p.modelPRLimitLocked(bucket) == 0 {
			return true
		}
	}
	match := p.prMatcherLocked()
	for lane := range p.lanes {
		if lane != except {
			match(p.normalizedBucketsLocked(lane.endpoints))
		}
	}
	for _, prep := range pending {
		match(p.normalizedBucketsLocked(prep))
	}
	return match(incoming)
}

func (p *WorkerPool) canReserveModelLocked(endpoints []string, urgent bool, except *PoolLane) bool {
	incoming := p.normalizedBucketsLocked(endpoints)
	if len(incoming) == 0 {
		return true
	}
	for bucket := range incoming {
		if p.modelLimitLocked(bucket) == 0 {
			return true
		}
	}
	match := (&homeMatcher{owners: make(map[string][][]string), free: func(b string) int {
		if n := p.modelLimitLocked(b); n > 0 {
			return n - p.inUse[b]
		}
		return p.globalLimit
	}}).add
	for lane := range p.lanes {
		if lane != except && p.reservesLocked(lane, urgent) {
			match(p.normalizedBucketsLocked(lane.endpoints))
		}
	}
	return match(incoming)
}

// Match each idle lane to a single home that supplies both its PR and its
// first worker. Active lanes already hold workers, so only debit their PRs.
// A hypothetical grant moves its lane from idle to active for this scan.
func (p *WorkerPool) homeMatcherLocked(urgent bool, except, active *PoolLane, afterBucket string) *homeMatcher {
	charged := make(map[string]int)
	for lane := range p.lanes {
		if lane != except && (lane == active || !p.reservesLocked(lane, urgent)) && len(lane.endpoints) > 0 {
			charged[p.bucketLocked(lane.endpoints[0])]++
		}
	}
	return &homeMatcher{owners: make(map[string][][]string), free: func(b string) int {
		free := p.globalLimit
		if n := p.modelLimitLocked(b); n > 0 {
			free = n - p.inUse[b]
			if b == afterBucket {
				free--
			}
		}
		if n := p.modelPRLimitLocked(b); n > 0 {
			free = min(free, n-charged[b])
		}
		return free
	}}
}

type homeMatcher struct {
	owners map[string][][]string
	free   func(string) int
}

func (m *homeMatcher) add(buckets modelBuckets) bool {
	if len(buckets) == 0 {
		return true
	}
	return m.place(slices.Sorted(maps.Keys(buckets)), make(modelBuckets))
}

func (m *homeMatcher) place(choices []string, visited modelBuckets) bool {
	for _, b := range choices {
		if visited[b] {
			continue
		}
		visited[b] = true
		if len(m.owners[b]) < m.free(b) {
			m.owners[b] = append(m.owners[b], choices)
			return true
		}
		for i, other := range m.owners[b] {
			if m.place(other, visited) {
				m.owners[b][i] = choices
				return true
			}
		}
	}
	return false
}

func (p *WorkerPool) canReserveHomeLocked(endpoints []string, urgent bool, except *PoolLane) bool {
	match := p.homeMatcherLocked(urgent, except, nil, "")
	for lane := range p.lanes {
		if lane != except && p.reservesLocked(lane, urgent) {
			match.add(p.normalizedBucketsLocked(lane.endpoints))
		}
	}
	return match.add(p.normalizedBucketsLocked(endpoints))
}

// BindLaneEndpoint chooses a home in runner preference order and narrows the
// admission to that model before client setup. Callers that must handle
// capacity exhaustion on failover/switch should call TryBindLaneEndpoint.
func (p *WorkerPool) BindLaneEndpoint(ctx context.Context, choices []string) string {
	home, _ := p.TryBindLaneEndpoint(ctx, choices)
	return home
}

// TryBindLaneEndpoint atomically binds or switches a lane's primary model under
// the pool lock, enforcing max_pr_concurrency, worker availability, and priority
// preservation. Rebinding to the same canonical bucket is idempotent. When
// switching to a different model that is at capacity, it leaves the lane
// unchanged and returns ErrModelCapacity instead of oversubscribing or blocking.
func (p *WorkerPool) TryBindLaneEndpoint(ctx context.Context, choices []string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if len(choices) == 0 {
		return "", ErrModelCapacity
	}
	lane := poolLaneFromContext(ctx)
	p.mu.Lock()
	_, admitted := p.lanes[lane]
	if lane != nil && lane.owner == p && !admitted {
		p.mu.Unlock()
		return "", ErrLaneReleased
	}
	var curBucket string
	var oldEndpoints []string
	if admitted {
		oldEndpoints = lane.endpoints
		oldBuckets := p.normalizedBucketsLocked(oldEndpoints)
		if len(oldBuckets) == 1 {
			for b := range oldBuckets {
				curBucket = b
			}
		}
		if len(choices) == 1 && curBucket != "" && p.bucketLocked(choices[0]) == curBucket {
			p.mu.Unlock()
			return choices[0], nil
		}
	}

	keep := p.priorityCapacityLocked(nil)
	home := ""
	var best priorityCapacity
	for _, ep := range choices {
		if curBucket != "" && p.bucketLocked(ep) == curBucket {
			home = ep
			break
		}
		if !p.canReserveHomeLocked([]string{ep}, admitted && lane.urgent, lane) {
			continue
		}
		if !admitted {
			home = ep
			break
		}
		lane.endpoints = []string{ep}
		after := p.priorityCapacityLocked(nil)
		if after.preserves(keep) {
			home = ep
			break
		}
		// Failover may cost a slot on every member. Preserve starts first,
		// then the earliest possible admissions; ties keep runner order.
		if home == "" || after.preferableTo(best) {
			home, best = ep, after
		}
	}
	if home == "" {
		if admitted {
			lane.endpoints = oldEndpoints
		}
		p.mu.Unlock()
		return "", ErrModelCapacity
	}
	if !admitted {
		p.mu.Unlock()
		return home, nil
	}
	lane.endpoints = []string{home}
	p.scheduleAndUnlock(true)
	return home, nil
}

// CanPrepare checks per-model PR and worker capacity, including idle lanes.
func (p *WorkerPool) CanPrepare(urgent bool, endpoints ...string) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canReserveHomeLocked(endpoints, urgent, nil)
}

// CanPreparePR checks only per-model primary PR capacity (max_pr_concurrency).
func (p *WorkerPool) CanPreparePR(endpoints ...string) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canReserveModelPRLocked(endpoints, nil, nil)
}

// CanReservePRWithPending checks per-model primary PR capacity accounting for
// both admitted lanes and in-flight preflight reads without mutating pool state.
func (p *WorkerPool) CanReservePRWithPending(pending [][]string, endpoints ...string) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canReserveModelPRLocked(endpoints, nil, pending)
}

// CanPrepareWorkers checks only per-model worker capacity (max_concurrency).
func (p *WorkerPool) CanPrepareWorkers(urgent bool, endpoints ...string) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canReserveModelLocked(endpoints, urgent, nil)
}

// CanReserveLane checks the same capacity and priority holds as TryReserveLane.
func (p *WorkerPool) CanReserveLane(endpoints ...string) bool {
	return p.CanAdmit(false, endpoints...)
}

// CanAdmit includes priority when accounting for idle reservations.
func (p *WorkerPool) CanAdmit(urgent bool, endpoints ...string) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canReserveLaneLocked(endpoints, urgent)
}

// TryReserveLane atomically admits a normal PR until ReleaseLane.
func (p *WorkerPool) TryReserveLane(endpoints ...string) *PoolLane {
	return p.TryAdmit(false, endpoints...)
}

// TryAdmit checks capacity and reserves a lane under the same lock as grants.
func (p *WorkerPool) TryAdmit(urgent bool, endpoints ...string) *PoolLane {
	if p == nil {
		return &PoolLane{endpoints: slices.Clone(endpoints), urgent: urgent}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.canReserveLaneLocked(endpoints, urgent) {
		return nil
	}
	index := -1
	if urgent && p.priority.Limit > 0 {
		buckets := p.normalizedBucketsLocked(endpoints)
		index = slices.IndexFunc(p.priority.Ready, func(candidate []string) bool {
			return maps.Equal(buckets, p.normalizedBucketsLocked(candidate))
		})
	}
	return p.admitLocked(urgent, endpoints, index)
}

// PriorityQueue describes one engine scan. Ready and Expired need new PR
// slots. Refreshing reads already occupy theirs. Limit bounds the combined
// worker openings, including those reserved for in-flight refreshes.
type PriorityQueue struct {
	Ready, Refreshing, Expired [][]string
	OpenSlots, Limit           int
}

func (q PriorityQueue) empty() bool {
	return len(q.Ready) == 0 && len(q.Refreshing) == 0 && len(q.Expired) == 0
}

// TryAdmitPriority shares one budget between ready and expired candidates.
func (p *WorkerPool) TryAdmitPriority(candidates [][]string, slots int, refreshing ...[]string) (int, *PoolLane) {
	return p.TryAdmitPriorityQueue(PriorityQueue{Ready: candidates, Expired: refreshing, OpenSlots: slots, Limit: slots})
}

// TryAdmitPriorityQueue publishes the queue and admits the first feasible
// ready PR under the same lock as releases and worker grants. The pool owns
// the lists. A refresh cannot launch until it returns as a Ready candidate.
func (p *WorkerPool) TryAdmitPriorityQueue(q PriorityQueue) (int, *PoolLane) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ready := p.setPriorityWaitersLocked(q)
	if len(ready) == 0 || ready[0] >= len(q.Ready) {
		return -1, nil
	}
	i := ready[0]
	return i, p.admitLocked(true, q.Ready[i], i)
}

func (p *WorkerPool) admitLocked(urgent bool, endpoints []string, index int) *PoolLane {
	if p.lanes == nil {
		p.lanes = map[*PoolLane]struct{}{}
	}
	p.laneSeq++
	lane := &PoolLane{owner: p, endpoints: slices.Clone(endpoints), urgent: urgent, admittedSeq: p.laneSeq}
	p.lanes[lane] = struct{}{}
	if urgent {
		// Consume just this admission. A second release can arrive before
		// the engine gets back to dispatchReady to refresh the remaining PRs.
		if q := &p.priority; q.Limit > 0 {
			q.Limit--
			q.OpenSlots--
			if index >= 0 {
				q.Ready = slices.Delete(q.Ready, index, index+1)
			}
			// Keep the remaining order until the actor confirms this start
			// by publishing its next scan. A zero budget protects no workers.
			if q.empty() {
				*q = PriorityQueue{}
			}
		}
		if p.starting == nil {
			p.starting = make(map[*PoolLane]*time.Timer)
		}
		p.starting[lane] = time.AfterFunc(firstWorkerGrace, func() {
			p.mu.Lock()
			if p.starting[lane] == nil {
				p.mu.Unlock()
				return
			}
			delete(p.starting, lane)
			p.scheduleAndUnlock(true)
		})
		p.wakeLocked()
	}
	return lane
}

// SetPriorityWaiters takes ownership of one endpoint list per prepared PR.
// Protect only as many admissions as the engine can actually dispatch.
// Return true for an immediate retry if a release raced registration.
func (p *WorkerPool) SetPriorityWaiters(candidates [][]string, slots int) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.setPriorityWaitersLocked(PriorityQueue{Ready: candidates, OpenSlots: slots, Limit: slots})) > 0
}

func (p *WorkerPool) setPriorityWaitersLocked(q PriorityQueue) []int {
	if q.empty() || q.Limit <= 0 {
		if p.priority.empty() {
			return nil
		}
		q = PriorityQueue{}
	}
	p.priority = q
	return p.wakeLocked()
}

// Bound each lane's setup independently. The real waiter retains its urgent
// ordering after this grace expires. Preflight never holds a worker.
const firstWorkerGrace = time.Second

func (p *WorkerPool) clearStartLocked(lane *PoolLane) {
	if timer := p.starting[lane]; timer != nil {
		timer.Stop()
		delete(p.starting, lane)
	}
}

type priorityCapacity struct {
	starting int
	pending  []int // FIFO positions of the feasible PRs, up to the dispatch limit
}

func (c priorityCapacity) preferableTo(other priorityCapacity) bool {
	if c.starting != other.starting {
		return c.starting > other.starting
	}
	n := min(len(c.pending), len(other.pending))
	if order := slices.Compare(c.pending[:n], other.pending[:n]); order != 0 {
		return order < 0
	}
	return len(c.pending) > len(other.pending)
}

// A later PR on another model cannot stand in for an earlier feasible one.
// A lane becoming active may itself make an earlier request feasible.
func (c priorityCapacity) preserves(keep priorityCapacity) bool {
	if c.starting < keep.starting || len(c.pending) < len(keep.pending) {
		return false
	}
	for i, earlier := range keep.pending {
		if c.pending[i] > earlier {
			return false
		}
	}
	return true
}

// Count feasible first workers, then admissions in the remaining PR slots.
// A proposed grant turns its own idle lane into an active lane. Account for
// that transition only once, and allow surplus workers on any viable model.
func (p *WorkerPool) priorityCapacityLocked(grant *slotRequest) (capacity priorityCapacity) {
	free := p.globalLimit - p.total
	q := &p.priority
	if free <= 0 || len(p.starting) == 0 && q.Limit == 0 {
		return capacity
	}
	var active *PoolLane
	var bucket string
	if grant != nil {
		free--
		active = grant.lane
		bucket = p.bucketLocked(grant.home)
	}
	match := p.homeMatcherLocked(true, nil, active, bucket).add
	for lane := range p.starting {
		if match(p.normalizedBucketsLocked(lane.endpoints)) {
			capacity.starting++
		}
	}
	if q.Limit == 0 {
		return capacity
	}
	for lane := range p.lanes {
		if lane == active || !p.reservesLocked(lane, true) {
			continue
		}
		free--
		if p.starting[lane] == nil {
			match(p.normalizedBucketsLocked(lane.endpoints))
		}
	}
	// Keep stable positions across the three groups for preserves. An
	// extra ready PR cannot use a slot that belongs to a refresh, even
	// when that PR's model becomes available before the actor can rescan.
	limit, offset := min(free, q.Limit), 0
	cover := func(group [][]string, slots int) int {
		for i, endpoints := range group {
			if slots <= 0 || len(capacity.pending) >= limit {
				break
			}
			if match(p.normalizedBucketsLocked(endpoints)) {
				capacity.pending = append(capacity.pending, offset+i)
				slots--
			}
		}
		offset += len(group)
		return slots
	}
	remaining := cover(q.Ready, q.OpenSlots)
	cover(q.Refreshing, limit)
	cover(q.Expired, remaining)
	return capacity
}

func (p *WorkerPool) freeLocked(endpoint string, lane *PoolLane, keep priorityCapacity) bool {
	if p.total+keep.starting+len(keep.pending) >= p.globalLimit || !p.modelFreeLocked(endpoint) {
		return false
	}
	if keep.starting == 0 && len(keep.pending) == 0 {
		return true
	}
	after := p.priorityCapacityLocked(&slotRequest{lane: lane, home: endpoint})
	return after.preserves(keep)
}

type laneRelease int

const (
	laneFinished laneRelease = iota
	laneRejected
	laneExpired
)

// ReleaseLane removes a finished PR attempt's lane and notifies waiters if
// global worker capacity is available.
func (p *WorkerPool) ReleaseLane(lane *PoolLane) {
	p.releaseLane(lane, laneFinished)
}

// RollbackPriority returns an unstarted admission to the remaining ready PRs
// before waking background workers. The actor calls it before its next scan.
func (p *WorkerPool) RollbackPriority(lane *PoolLane) {
	p.releaseLane(lane, laneRejected)
}

// RequeueExpiredPriority keeps an opening until the actor's next scan can
// start the refresh. Releasing first would synchronously grant it to a waiter.
func (p *WorkerPool) RequeueExpiredPriority(lane *PoolLane) {
	p.releaseLane(lane, laneExpired)
}

func (p *WorkerPool) releaseLane(lane *PoolLane, reason laneRelease) {
	if p == nil || lane == nil {
		return
	}
	p.mu.Lock()
	if _, admitted := p.lanes[lane]; admitted && lane.urgent && reason != laneFinished {
		if reason == laneExpired {
			p.priority.Expired = append(p.priority.Expired, lane.endpoints)
		}
		if !p.priority.empty() {
			p.priority.Limit++
			p.priority.OpenSlots++
		}
	}
	delete(p.lanes, lane)
	p.clearStartLocked(lane)
	p.scheduleAndUnlock(true)
}

// AvailableSlots returns how many new PRs could currently be admitted under
// the global worker limit.
func (p *WorkerPool) AvailableSlots() int {
	if p == nil {
		return 1
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.availableSlotsLocked(false)
}

func (p *WorkerPool) acquire(ctx context.Context, req slotRequest) (slotGrant, error) {
	if err := ctx.Err(); err != nil {
		return slotGrant{}, err
	}
	if req.lane == nil {
		req.lane = &PoolLane{}
	}
	p.mu.Lock()
	if req.lane.admittedSeq == 0 {
		p.laneSeq++
		req.lane.admittedSeq = p.laneSeq
	}
	w := &poolWaiter{req: req, seq: p.seq, ch: make(chan struct{})}
	p.seq++
	p.waiters = append(p.waiters, w)
	req.lane.queued++
	p.clearStartLocked(req.lane)
	p.scheduleAndUnlock(false)
	select {
	case <-w.ch:
		if err := ctx.Err(); err != nil {
			p.releaseBucket(req.lane, w.grant.bucket)
			return slotGrant{}, err
		}
		return w.grant, nil
	case <-ctx.Done():
		p.mu.Lock()
		if w.granted {
			p.releaseLocked(req.lane, w.grant.bucket)
		} else {
			p.waiters = slices.DeleteFunc(p.waiters, func(c *poolWaiter) bool { return c == w })
			req.lane.queued--
		}
		p.scheduleAndUnlock(w.granted)
		return slotGrant{}, ctx.Err()
	}
}

func (p *WorkerPool) releaseBucket(lane *PoolLane, bucket string) {
	p.mu.Lock()
	p.releaseLocked(lane, bucket)
	p.scheduleAndUnlock(true)
}

// TryAcquire attempts to acquire an extra non-blocking concurrency slot for
// endpoint without queuing. It returns a release func if a slot was acquired,
// or nil if the global or per-model concurrency limit is reached.
func (p *WorkerPool) TryAcquire(endpoint string) func() {
	if p == nil {
		return func() {}
	}
	p.mu.Lock()
	if !p.freeLocked(endpoint, nil, p.priorityCapacityLocked(nil)) {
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
}

// Never call the engine with the pool locked. An express admission can be
// possible even when AvailableSlots is zero for ordinary PRs.
func (p *WorkerPool) scheduleAndUnlock(released bool) {
	priorityReady := len(p.wakeLocked()) > 0
	notify := priorityReady || released && p.availableSlotsLocked(false) > 0
	cb := p.onAvailable
	p.mu.Unlock()
	if notify && cb != nil {
		cb()
	}
}

// Return the ordered admissions still feasible after granting surplus work.
func (p *WorkerPool) wakeLocked() []int {
	for {
		keep := p.priorityCapacityLocked(nil)
		if len(p.waiters) == 0 || p.total+keep.starting+len(keep.pending) >= p.globalLimit {
			return keep.pending
		}
		w, endpoint := p.pickLocked(false, keep)
		if w == nil {
			w, endpoint = p.pickLocked(true, keep)
		}
		if w == nil {
			return keep.pending
		}
		bucket := p.bucketLocked(endpoint)
		p.waiters = slices.DeleteFunc(p.waiters, func(c *poolWaiter) bool { return c == w })
		p.inUse[bucket]++
		p.total++
		w.req.lane.queued--
		w.req.lane.active++
		w.granted = true
		w.grant = slotGrant{endpoint: endpoint, bucket: bucket}
		close(w.ch)
	}
}

func (p *WorkerPool) pickLocked(overflow bool, keep priorityCapacity) (*poolWaiter, string) {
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
				if p.freeLocked(candidate, w.req.lane, keep) {
					endpoint, ok = candidate, true
					break
				}
			}
		} else {
			ok = p.freeLocked(endpoint, w.req.lane, keep)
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
	// Never starve an admitted PR with zero active workers.
	aIdle, bIdle := a.req.lane.active == 0, b.req.lane.active == 0
	if aIdle != bIdle {
		return aIdle
	}
	// Among already-active PRs, drain the older/hotter review lane first so
	// its warm KV cache finishes quickly instead of interleaving equally.
	if !aIdle && a.req.lane != b.req.lane {
		if a.req.lane.admittedSeq != b.req.lane.admittedSeq {
			return a.req.lane.admittedSeq < b.req.lane.admittedSeq
		}
		if a.req.lane.active != b.req.lane.active {
			return a.req.lane.active > b.req.lane.active
		}
	}
	return a.seq < b.seq
}

func (p *WorkerPool) InUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

// Count each unbound lane once using the same movable reservations as admission.
// Stable lane and bucket ordering keeps independent snapshot reads consistent.
func (p *WorkerPool) laneCountsLocked() (map[string]int, map[string]int) {
	prs, reserved := make(map[string]int), make(map[string]int)
	var idle []*PoolLane
	for lane := range p.lanes {
		if lane.active == 0 {
			idle = append(idle, lane)
		} else if len(lane.endpoints) > 0 {
			prs[p.bucketLocked(lane.endpoints[0])]++
		}
	}
	slices.SortFunc(idle, func(a, b *PoolLane) int {
		return cmp.Compare(a.admittedSeq, b.admittedSeq)
	})
	match := p.homeMatcherLocked(false, nil, nil, "")
	for _, lane := range idle {
		buckets := p.normalizedBucketsLocked(lane.endpoints)
		if !match.add(buckets) {
			// A hot limit decrease cannot revoke a previously held ticket.
			reserved[slices.Min(slices.Collect(maps.Keys(buckets)))]++
		}
	}
	for b, owners := range match.owners {
		reserved[b] += len(owners)
	}
	for b, n := range reserved {
		prs[b] += n
	}
	return prs, reserved
}

// InUsePRFor returns the primary PR count for endpoint's canonical bucket.
func (p *WorkerPool) InUsePRFor(endpoint string) int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	target := p.bucketLocked(strings.TrimSpace(endpoint))
	if target == "" {
		return 0
	}
	prs, _ := p.laneCountsLocked()
	return prs[target]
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

// EndpointCapacity is a read-only capacity snapshot for a single canonical endpoint.
type EndpointCapacity struct {
	Canonical      string
	PRInUse        int
	PRPending      int
	PRLimit        int
	WorkerInUse    int
	WorkerReserved int
	WorkerLimit    int
}

// EndpointCapacities inspects global and per-endpoint capacity under one lock
// without mutating pool state or invoking onAvailable. Policy lookup functions
// (keyFor, limitFor) are called under the lock, matching CanPrepare and InUseFor.
func (p *WorkerPool) EndpointCapacities(endpoints []string) (globalWorkerInUse, globalWorkerReserved, globalWorkerLimit int, byEndpoint []EndpointCapacity) {
	return p.EndpointCapacitiesWithPending(endpoints, nil)
}

// EndpointCapacitiesWithPending separates temporary preflight budgets from
// admitted PRs. A multi-model read contributes to just one candidate.
func (p *WorkerPool) EndpointCapacitiesWithPending(endpoints []string, pending [][]string) (globalWorkerInUse, globalWorkerReserved, globalWorkerLimit int, byEndpoint []EndpointCapacity) {
	byEndpoint = make([]EndpointCapacity, len(endpoints))
	if p == nil {
		for i, ep := range endpoints {
			byEndpoint[i] = EndpointCapacity{Canonical: strings.TrimSpace(ep)}
		}
		return 0, 0, 0, byEndpoint
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	globalWorkerInUse = p.total
	globalWorkerLimit = p.globalLimit
	prCount, reservedCount := p.laneCountsLocked()
	prep := homeMatcher{owners: make(map[string][][]string), free: func(b string) int {
		if n := p.modelPRLimitLocked(b); n > 0 {
			return n - prCount[b]
		}
		return len(pending)
	}}
	overflow := make(map[string]int)
	for _, eps := range pending {
		buckets := p.normalizedBucketsLocked(eps)
		if !prep.add(buckets) {
			// A read may still be running after admission filled its bucket.
			// Count it once without displacing an assignable reservation.
			overflow[slices.Min(slices.Collect(maps.Keys(buckets)))]++
		}
	}
	for lane := range p.lanes {
		if lane.active == 0 {
			globalWorkerReserved++
		}
	}
	for i, ep := range endpoints {
		trimmed := strings.TrimSpace(ep)
		bucket := ""
		if trimmed != "" {
			bucket = p.bucketLocked(trimmed)
		}
		byEndpoint[i] = EndpointCapacity{
			Canonical:      bucket,
			PRInUse:        prCount[bucket],
			PRPending:      len(prep.owners[bucket]) + overflow[bucket],
			PRLimit:        p.modelPRLimitLocked(bucket),
			WorkerInUse:    p.inUse[bucket],
			WorkerReserved: reservedCount[bucket],
			WorkerLimit:    p.modelLimitLocked(bucket),
		}
	}
	return globalWorkerInUse, globalWorkerReserved, globalWorkerLimit, byEndpoint
}
