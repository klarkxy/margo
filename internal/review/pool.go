package review

import (
	"context"
	"slices"
	"sync"
)

type slotPriority int

const (
	priorityCritical slotPriority = iota
	priorityFanout
)

type slotRequest struct {
	lane     *poolLane
	priority slotPriority
	home     string
	overflow []string
}

type poolLane struct {
	active int
	urgent bool
}

type poolWaiter struct {
	req      slotRequest
	seq      uint64
	ch       chan struct{}
	granted  bool
	endpoint string
}

type WorkerPool struct {
	mu             sync.Mutex
	limit          int
	idleLimit      int
	defaultBuckets []string
	keyFor         func(endpoint string) string
	limitFor       func(endpoint string) int
	inUse          map[string]int
	total          int
	waiters        []*poolWaiter
	seq            uint64
}

func NewWorkerPool(limit int) *WorkerPool {
	if limit < 1 {
		limit = 1
	}
	return &WorkerPool{limit: limit, inUse: map[string]int{}}
}

func (p *WorkerPool) SetModelPolicy(keyFor func(endpoint string) string, limitFor func(endpoint string) int, idleLimit int) {
	p.mu.Lock()
	p.keyFor = keyFor
	p.limitFor = limitFor
	p.idleLimit = max(0, idleLimit)
	p.wakeLocked()
	p.mu.Unlock()
}

func (p *WorkerPool) SetDefaultBuckets(buckets []string) {
	p.mu.Lock()
	p.defaultBuckets = append([]string(nil), buckets...)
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

func (p *WorkerPool) limitLocked(bucket string) int {
	if p.limitFor != nil {
		if n := p.limitFor(bucket); n > 0 {
			return n
		}
	}
	return p.limit
}

func (p *WorkerPool) freeLocked(endpoint string) bool {
	bucket := p.bucketLocked(endpoint)
	return p.inUse[bucket] < p.limitLocked(bucket)
}

func (p *WorkerPool) acquire(ctx context.Context, req slotRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if req.lane == nil {
		req.lane = &poolLane{}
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
		if w.granted {
			p.releaseLocked(req.lane, w.endpoint)
		} else {
			p.waiters = slices.DeleteFunc(p.waiters, func(c *poolWaiter) bool { return c == w })
		}
		p.mu.Unlock()
		return "", ctx.Err()
	}
}

func (p *WorkerPool) release(lane *poolLane, endpoint string) {
	p.mu.Lock()
	p.releaseLocked(lane, endpoint)
	p.mu.Unlock()
}

// TryAcquire attempts to acquire an extra non-blocking concurrency slot for
// endpoint without queuing. It returns a release func if a slot was acquired,
// or nil if the endpoint bucket is already at its concurrency limit.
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

func (p *WorkerPool) releaseLocked(lane *poolLane, endpoint string) {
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
				if p.freeLocked(candidate) {
					endpoint, ok = candidate, true
					break
				}
			}
		} else {
			ok = p.freeLocked(endpoint)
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
	seen := map[string]bool{}
	total := 0
	add := func(bucket string) {
		if !seen[bucket] {
			seen[bucket] = true
			total += p.limitLocked(bucket)
		}
	}
	for bucket := range p.inUse {
		add(bucket)
	}
	for _, w := range p.waiters {
		add(p.bucketLocked(w.req.home))
	}
	if p.anyDefaultBucketSeenLocked(seen) {
		for _, db := range p.defaultBuckets {
			add(p.bucketLocked(db))
		}
	}
	if total == 0 {
		if p.idleLimit > 0 {
			return p.idleLimit
		}
		return p.limit
	}
	if total < p.total {
		return p.total
	}
	return total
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
			Limit: p.limitLocked(bucket),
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
	totalLimit := 0
	for _, b := range byBucket {
		buckets = append(buckets, *b)
		totalLimit += b.Limit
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
	if totalLimit == 0 {
		if p.idleLimit > 0 {
			totalLimit = p.idleLimit
		} else {
			totalLimit = p.limit
		}
	}
	if totalLimit < p.total {
		totalLimit = p.total
	}
	return PoolSnapshot{
		Active:  p.total,
		Waiting: len(p.waiters),
		Limit:   totalLimit,
		Buckets: buckets,
	}
}
