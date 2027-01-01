package review

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

// Queue fixtures name their slots directly and use a fixed key function.
// Reload tests exercise the real release closures from acquireWorkerSlot.
func (p *WorkerPool) release(lane *PoolLane, endpoint string) {
	p.mu.Lock()
	bucket := p.bucketLocked(endpoint)
	p.mu.Unlock()
	p.releaseBucket(lane, bucket)
}

func acquireAsync(p *WorkerPool, ctx context.Context, req slotRequest) chan acquireResult {
	ch := make(chan acquireResult, 1)
	go func() {
		ep, err := p.acquire(ctx, req)
		ch <- acquireResult{endpoint: ep.endpoint, err: err}
	}()
	return ch
}

type acquireResult struct {
	endpoint string
	err      error
}

func mustGrant(t *testing.T, ch chan acquireResult) string {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("acquire: %v", r.err)
		}
		return r.endpoint
	case <-time.After(2 * time.Second):
		t.Fatal("acquire did not complete")
		return ""
	}
}

func mustWait(t *testing.T, ch chan acquireResult) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("acquire completed early: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
}

func waitQueued(t *testing.T, p *WorkerPool, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		got := len(p.waiters)
		p.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("waiters never reached %d", n)
}

func TestWorkerPoolGlobalLimitAndOptionalModelCaps(t *testing.T) {
	p := NewWorkerPool(3)
	p.SetPolicy(3, nil, func(endpoint string) int {
		if endpoint == "a" {
			return 2
		}
		return 0 // unlimited by default
	})
	ctx := context.Background()
	lane := &PoolLane{}
	for i := 0; i < 2; i++ {
		if ep := mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "a"})); ep != "a" {
			t.Fatalf("endpoint = %q", ep)
		}
	}
	// Model "a" hit its per-model cap of 2 even though global limit (3) still has 1 free slot.
	blockedA := acquireAsync(p, ctx, slotRequest{lane: lane, home: "a"})
	mustWait(t, blockedA)

	// Model "b" is unlimited per model, so it can use the remaining global slot.
	if ep := mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "b"})); ep != "b" {
		t.Fatalf("endpoint = %q", ep)
	}
	// Global limit (3) is now saturated, so even unlimited model "b" must wait.
	blockedB := acquireAsync(p, ctx, slotRequest{lane: lane, home: "b"})
	mustWait(t, blockedB)
	if p.InUse() != 3 || p.InUseFor("a") != 2 || p.Limit() != 3 {
		t.Fatalf("InUse=%d a=%d Limit=%d", p.InUse(), p.InUseFor("a"), p.Limit())
	}
	// Releasing "b" frees a global slot: "a" is still at 2/2, so "b" gets the slot.
	p.release(lane, "b")
	mustGrant(t, blockedB)
	mustWait(t, blockedA)
	// Releasing "a" frees both a global slot and a model "a" slot.
	p.release(lane, "a")
	mustGrant(t, blockedA)
}

func TestWorkerPoolDefaultUnlimitedModelUsesFullGlobalCap(t *testing.T) {
	p := NewWorkerPool(4)
	p.SetPolicy(4, nil, func(string) int { return 0 })
	ctx := context.Background()
	lane := &PoolLane{}
	for i := 0; i < 4; i++ {
		mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "only-model"}))
	}
	blocked := acquireAsync(p, ctx, slotRequest{lane: lane, home: "only-model"})
	mustWait(t, blocked)
	p.release(lane, "only-model")
	mustGrant(t, blocked)
}

func TestWorkerPoolCriticalStagesJumpTheQueue(t *testing.T) {
	p := NewWorkerPool(1)
	ctx := context.Background()
	holder := &PoolLane{}
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: holder, home: "m"}))
	fanout := acquireAsync(p, ctx, slotRequest{lane: &PoolLane{}, priority: priorityFanout, home: "m"})
	waitQueued(t, p, 1)
	critical := acquireAsync(p, ctx, slotRequest{lane: &PoolLane{}, priority: priorityCritical, home: "m"})
	waitQueued(t, p, 2)
	p.release(holder, "m")
	mustGrant(t, critical)
	mustWait(t, fanout)
}

func TestWorkerPoolPrefersLeastBusyReview(t *testing.T) {
	p := NewWorkerPool(2)
	ctx := context.Background()
	busy, idle := &PoolLane{}, &PoolLane{}
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: busy, home: "m"}))
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: busy, home: "m"}))
	busyNext := acquireAsync(p, ctx, slotRequest{lane: busy, priority: priorityFanout, home: "m"})
	waitQueued(t, p, 1)
	idleNext := acquireAsync(p, ctx, slotRequest{lane: idle, priority: priorityFanout, home: "m"})
	waitQueued(t, p, 2)
	p.release(busy, "m")
	mustGrant(t, idleNext)
	mustWait(t, busyNext)
}

func TestWorkerPoolDrainsOlderActiveReviewBeforeInterleaving(t *testing.T) {
	p := NewWorkerPool(3)
	ctx := context.Background()
	older := p.TryReserveLane("m")
	newer := p.TryReserveLane("m")
	defer p.ReleaseLane(older)
	defer p.ReleaseLane(newer)

	// Give both admitted lanes active workers so neither is idle (active == 0).
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: older, home: "m"}))
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: older, home: "m"}))
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: newer, home: "m"}))

	newerWaiter := acquireAsync(p, ctx, slotRequest{lane: newer, priority: priorityFanout, home: "m"})
	waitQueued(t, p, 1)
	olderWaiter := acquireAsync(p, ctx, slotRequest{lane: older, priority: priorityFanout, home: "m"})
	waitQueued(t, p, 2)

	// Releasing a slot should drain the older active lane first rather than
	// interleaving equally across concurrent active PRs.
	p.release(older, "m")
	mustGrant(t, olderWaiter)
	mustWait(t, newerWaiter)
}

func TestWorkerPoolOverflowTakesOnlyIdleCapacity(t *testing.T) {
	p := NewWorkerPool(2)
	p.SetPolicy(2, nil, func(endpoint string) int { return 1 })
	ctx := context.Background()
	lane := &PoolLane{}
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "a"}))
	if ep := mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, priority: priorityFanout, home: "a", overflow: []string{"b"}})); ep != "b" {
		t.Fatalf("spilled endpoint = %q, want b", ep)
	}
	noSpill := acquireAsync(p, ctx, slotRequest{lane: lane, priority: priorityFanout, home: "a"})
	mustWait(t, noSpill)

	pinned := acquireAsync(p, ctx, slotRequest{lane: &PoolLane{}, priority: priorityFanout, home: "b"})
	waitQueued(t, p, 2)
	spill := acquireAsync(p, ctx, slotRequest{lane: &PoolLane{}, priority: priorityCritical, home: "a", overflow: []string{"b"}})
	waitQueued(t, p, 3)
	p.release(lane, "b")
	if ep := mustGrant(t, pinned); ep != "b" {
		t.Fatalf("pinned endpoint = %q", ep)
	}
	mustWait(t, spill)
	mustWait(t, noSpill)
}

type cancelAfterGrant struct {
	context.Context
	onWait func()
}

func (c cancelAfterGrant) Done() <-chan struct{} {
	c.onWait()
	return c.Context.Done()
}

func TestWorkerPoolReleaseAfterProviderReload(t *testing.T) {
	const model = "vendor/model"
	for _, mode := range []string{"worker", "overflow", "extra", "canceled", "budget"} {
		t.Run(mode, func(t *testing.T) {
			p := NewWorkerPool(3)
			configure := func(providers ...store.ProviderConfig) {
				cfg := store.Config{Providers: providers}
				p.SetPolicy(3, func(ep string) string { return store.CanonicalModelEndpoint(cfg, ep) }, func(string) int { return 1 })
			}
			old := store.ProviderConfig{BaseURL: "https://old.invalid"}
			configure(old)
			reload := func() { configure(old, store.ProviderConfig{Name: "vendor", BaseURL: "https://new.invalid"}) }
			lane := &PoolLane{}
			req := slotRequest{lane: lane, home: model}
			if mode == "budget" {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				b := newTimeBudget(t.Context(), time.Minute, cancel)
				defer b.close()
				calls := 0
				b.reserveJobTime(func() time.Duration {
					calls++
					if calls == 1 {
						return time.Minute
					}
					// The grant was made but the service window closed
					// before the worker could start.
					reload()
					return 0
				})
				_, _, err := acquireWorkerSlot(context.WithValue(ctx, budgetKey{}, b), p, req)
				if !errors.Is(err, ErrReviewTimeout) || p.InUse() != 0 || lane.active != 0 {
					t.Fatalf("late grant leaked: err=%v pool=%+v", err, p.Snapshot())
				}
				return
			}
			if mode == "canceled" {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				// The wait select evaluates Done after the immediate grant.
				ctx = cancelAfterGrant{ctx, sync.OnceFunc(func() { reload(); cancel() })}
				_, _, err := acquireWorkerSlot(ctx, p, req)
				if err != context.Canceled || p.InUse() != 0 || lane.active != 0 {
					t.Fatalf("canceled grant leaked: err=%v pool=%+v", err, p.Snapshot())
				}
				return
			}
			var release func()
			if mode == "extra" {
				release = p.TryAcquire(model)
			} else {
				var hold func()
				if mode == "overflow" {
					req.home, req.overflow = "home", []string{model}
					hold = p.TryAcquire("home")
					if hold == nil {
						t.Fatal("could not occupy home")
					}
				}
				ep, done, err := acquireWorkerSlot(t.Context(), p, req)
				if err != nil || ep != model {
					t.Fatalf("lost original selection: %q %v", ep, err)
				}
				if hold != nil {
					hold()
				}
				release = done
			}
			if release == nil || p.InUseFor("//"+model) != 1 {
				t.Fatal("old bucket was not charged")
			}
			reload()
			next := p.TryAcquire(model)
			if next == nil {
				t.Fatal("new provider unexpectedly blocked")
			}
			release()
			if p.InUseFor("//"+model) != 0 || p.InUseFor(model) != 1 || lane.active != 0 {
				t.Fatalf("released the wrong grant: %+v", p.Snapshot())
			}
			next()
			if p.InUse() != 0 {
				t.Fatalf("leaked capacity: %+v", p.Snapshot())
			}
		})
	}
}

func TestWorkerPoolRaisingLimitWakesWaiters(t *testing.T) {
	p := NewWorkerPool(1)
	ctx := context.Background()
	lane := &PoolLane{}
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "m"}))
	waiting := acquireAsync(p, ctx, slotRequest{lane: lane, home: "m"})
	mustWait(t, waiting)
	p.SetPolicy(2, nil, nil)
	mustGrant(t, waiting)
}

func TestWorkerPoolCancelRemovesWaiter(t *testing.T) {
	p := NewWorkerPool(1)
	lane := &PoolLane{}
	mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: lane, home: "m"}))
	ctx, cancel := context.WithCancel(context.Background())
	canceled := acquireAsync(p, ctx, slotRequest{lane: &PoolLane{}, home: "m"})
	next := acquireAsync(p, context.Background(), slotRequest{lane: &PoolLane{}, home: "m"})
	waitQueued(t, p, 2)
	cancel()
	select {
	case r := <-canceled:
		if r.err == nil {
			t.Fatal("canceled acquire succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled acquire did not return")
	}
	p.release(lane, "m")
	mustGrant(t, next)
}

func TestWorkerPoolNoSlotLeakUnderCancel(t *testing.T) {
	p := NewWorkerPool(3)
	p.SetPolicy(3, nil, func(endpoint string) int {
		if endpoint == "b" {
			return 1
		}
		return 0
	})
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%5)*time.Millisecond)
			defer cancel()
			lane := &PoolLane{}
			req := slotRequest{lane: lane, priority: slotPriority(i % 2), home: fmt.Sprintf("%c", 'a'+i%2), overflow: []string{"b"}}
			ep, err := p.acquire(ctx, req)
			if err != nil {
				return
			}
			time.Sleep(time.Millisecond)
			p.releaseBucket(lane, ep.bucket)
		}(i)
	}
	wg.Wait()
	if p.InUse() != 0 {
		t.Fatalf("leaked slots: InUse=%d", p.InUse())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.waiters) != 0 || len(p.inUse) != 0 {
		t.Fatalf("leaked state: waiters=%d inUse=%v", len(p.waiters), p.inUse)
	}
}

func TestWorkerPoolCanonicalBucketsAndGlobalLimit(t *testing.T) {
	p := NewWorkerPool(8)
	p.SetPolicy(
		8,
		func(ep string) string {
			if ep == "m1" {
				return "p1/m1"
			}
			return ep
		},
		func(ep string) int {
			if ep == "p1/m1" {
				return 1
			}
			return 0
		},
	)
	if got := p.Limit(); got != 8 {
		t.Fatalf("Limit() = %d, want 8", got)
	}
	lane := &PoolLane{}
	if ep := mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: lane, home: "p1/m1"})); ep != "p1/m1" {
		t.Fatalf("granted %q, want p1/m1", ep)
	}
	// Bare alias "m1" resolves to the same bucket and must wait rather than exceeding max_concurrency=1.
	aliasWaiter := acquireAsync(p, context.Background(), slotRequest{lane: lane, home: "m1"})
	mustWait(t, aliasWaiter)
	// Overflow candidate that aliases home must not be treated as idle spare capacity.
	aliasSpill := acquireAsync(p, context.Background(), slotRequest{lane: lane, home: "p1/m1", overflow: []string{"m1"}})
	mustWait(t, aliasSpill)

	p.release(lane, "p1/m1")
	if ep := mustGrant(t, aliasWaiter); ep != "m1" {
		t.Fatalf("granted %q, want m1", ep)
	}
	if p.InUseFor("p1/m1") != 1 || p.InUseFor("m1") != 1 {
		t.Fatalf("InUseFor canonical/bare = %d/%d, want 1/1", p.InUseFor("p1/m1"), p.InUseFor("m1"))
	}
	p.release(lane, "m1")
	_ = mustGrant(t, aliasSpill)
	p.release(lane, "p1/m1")
}

func TestWorkerPoolLaneAdmissionAndNotification(t *testing.T) {
	p := NewWorkerPool(2)
	var notified atomic.Int32
	p.SetOnAvailable(func() { notified.Add(1) })

	// Two PRs can reserve lanes against 2 global workers even before acquiring any worker.
	lane1 := p.TryReserveLane("m1")
	lane2 := p.TryReserveLane("m1")
	if lane1 == nil || lane2 == nil {
		t.Fatalf("expected 2 lanes admitted, got lane1=%v lane2=%v", lane1, lane2)
	}
	if p.AvailableSlots() != 0 {
		t.Fatalf("AvailableSlots = %d, want 0", p.AvailableSlots())
	}
	if lane3 := p.TryReserveLane("m1"); lane3 != nil {
		t.Fatalf("3rd PR admitted when global worker pool (2) is fully spoken for")
	}

	// Acquiring 1 worker on lane1 keeps demand at 2 (1 active + 1 idle lane).
	mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: lane1, priority: priorityCritical, home: "m1"}))
	if p.AvailableSlots() != 0 || p.TryReserveLane("m1") != nil {
		t.Fatal("expected pool still full with 1 active + 1 idle lane")
	}

	// Releasing lane1's worker during a survey->planner gap does NOT let a 3rd PR sneak in.
	p.release(lane1, "m1")
	if p.AvailableSlots() != 0 || p.TryReserveLane("m1") != nil {
		t.Fatal("3rd PR snuck in during active PR stage gap")
	}

	// Finishing lane2 frees 1 slot and notifies engine.
	before := notified.Load()
	p.ReleaseLane(lane2)
	if p.AvailableSlots() != 1 || notified.Load() <= before {
		t.Fatalf("after ReleaseLane: available=%d notified=%d (before=%d)", p.AvailableSlots(), notified.Load(), before)
	}

	// Now lane1 takes both workers (2/2 fanout) -> no new PR can start.
	mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: lane1, priority: priorityFanout, home: "m1"}))
	mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: lane1, priority: priorityFanout, home: "m1"}))
	if p.AvailableSlots() != 0 || p.TryReserveLane("m1") != nil {
		t.Fatal("PR admitted while lane1 holds all 2 workers")
	}

	// One of lane1's fanout workers finishes -> 1 free worker while lane1 still runs -> notifies and admits lane3!
	before = notified.Load()
	p.release(lane1, "m1")
	if p.AvailableSlots() != 1 || notified.Load() <= before {
		t.Fatalf("releasing 1 of 2 fanout workers did not notify: available=%d notified=%d (before=%d)", p.AvailableSlots(), notified.Load(), before)
	}
	lane3 := p.TryReserveLane("m1")
	if lane3 == nil {
		t.Fatal("expected lane3 admitted once 1 worker freed")
	}
	p.release(lane1, "m1")
	p.ReleaseLane(lane1)
	p.ReleaseLane(lane3)
	if p.AvailableSlots() != 2 {
		t.Fatalf("final AvailableSlots = %d, want 2", p.AvailableSlots())
	}
}

func TestWorkerPoolLaneAdmissionRespectsPerModelCaps(t *testing.T) {
	p := NewWorkerPool(4)
	p.SetPolicy(4, nil, func(endpoint string) int {
		if endpoint == "limited" {
			return 1
		}
		return 0
	})

	laneA := p.TryReserveLane("limited")
	if laneA == nil {
		t.Fatal("expected first PR on limited model to be admitted")
	}
	// Second PR on the same limited model must wait, even though 3 global workers are free.
	if p.CanReserveLane("limited") || p.TryReserveLane("limited") != nil {
		t.Fatal("admitted second PR on model capped at 1")
	}
	// PR on an unlimited model can still start immediately using remaining global capacity.
	laneB := p.TryReserveLane("unlimited")
	if laneB == nil {
		t.Fatal("expected PR on unlimited model to start while limited model is full")
	}
	p.ReleaseLane(laneA)
	p.ReleaseLane(laneB)
}

func TestWorkerPoolMixedCandidateLaneMatching(t *testing.T) {
	// Case 1: no over-admission when a multi-endpoint idle lane shares finite buckets
	// with single-endpoint lanes.
	p := NewWorkerPool(4)
	p.SetPolicy(4, nil, func(endpoint string) int {
		if endpoint == "a" || endpoint == "b" {
			return 1
		}
		return 0
	})
	lMix := p.TryReserveLane("a", "b")
	lA := p.TryReserveLane("a")
	if lMix == nil || lA == nil {
		t.Fatalf("expected {a,b} and {a} admitted, got lMix=%v lA=%v", lMix, lA)
	}
	// Both finite slots (a=1, b=1) are now spoken for; {b} must not be over-admitted.
	if p.CanReserveLane("b") || p.TryReserveLane("b") != nil {
		t.Fatal("over-admitted {b} when {a,b} and {a} already claim both slots")
	}
	p.ReleaseLane(lMix)
	p.ReleaseLane(lA)

	// Case 2: no false blocking when an idle lane pinned to an already-full bucket "a"
	// coexists with a new {a,b} candidate while bucket "b" is free.
	holder := p.TryReserveLane("a")
	if holder == nil {
		t.Fatal("expected holder lane on a")
	}
	mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: holder, home: "a"}))
	// Suppose another idle lane only wants "a" (already full); it must not steal "b" from {a,b}.
	staleA := &PoolLane{owner: p, endpoints: []string{"a"}}
	p.mu.Lock()
	p.lanes[staleA] = struct{}{}
	p.mu.Unlock()
	if !p.CanReserveLane("a", "b") {
		t.Fatal("falsely blocked {a,b} while bucket b is free and stale lane only targets full bucket a")
	}
	p.ReleaseLane(staleA)
	p.release(holder, "a")
	p.ReleaseLane(holder)

	// Case 3: lane ownership guard prevents cross-pool lane reuse.
	other := NewWorkerPool(2)
	l := p.TryReserveLane("a")
	if !l.BelongsTo(p) || l.BelongsTo(other) {
		t.Fatalf("BelongsTo(p)=%v BelongsTo(other)=%v, want true/false", l.BelongsTo(p), l.BelongsTo(other))
	}
	p.ReleaseLane(l)
}

func TestWorkerPoolUrgentLaneJumpsBackgroundWaiters(t *testing.T) {
	p := NewWorkerPool(1)
	ctx := context.Background()
	holder := &poolLane{}
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: holder, home: "m"}))

	bgCritical := acquireAsync(p, ctx, slotRequest{lane: &poolLane{}, priority: priorityCritical, home: "m"})
	waitQueued(t, p, 1)
	bgFanout := acquireAsync(p, ctx, slotRequest{lane: &poolLane{}, priority: priorityFanout, home: "m"})
	waitQueued(t, p, 2)

	urgentLane := &poolLane{urgent: true}
	urgentFanout := acquireAsync(p, ctx, slotRequest{lane: urgentLane, priority: priorityFanout, home: "m"})
	waitQueued(t, p, 3)
	urgentCritical := acquireAsync(p, ctx, slotRequest{lane: &poolLane{urgent: true}, priority: priorityCritical, home: "m"})
	waitQueued(t, p, 4)

	// Urgent critical goes first, then urgent fanout, before any background stage.
	p.release(holder, "m")
	mustGrant(t, urgentCritical)
	mustWait(t, urgentFanout)
	mustWait(t, bgCritical)

	p.release(&poolLane{urgent: true}, "m")
	mustGrant(t, urgentFanout)
	mustWait(t, bgCritical)

	p.release(urgentLane, "m")
	mustGrant(t, bgCritical)
	mustWait(t, bgFanout)

	p.release(&poolLane{}, "m")
	mustGrant(t, bgFanout)
	p.release(&poolLane{}, "m")
}

func TestWorkerPoolEndpointCapacities(t *testing.T) {
	p := NewWorkerPool(10)
	p.SetPolicy(10, func(ep string) string {
		if ep == "alias-a" {
			return "p1/model-a"
		}
		return ep
	}, func(ep string) int {
		if ep == "p1/model-a" {
			return 4
		}
		return 0
	})

	lane1 := p.TryReserveLane("alias-a")
	lane2 := p.TryReserveLane("p1/model-a")
	if lane1 == nil || lane2 == nil {
		t.Fatal("expected two lanes for model-a")
	}
	mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: lane1, home: "alias-a"}))

	gInUse, gRes, gLim, caps := p.EndpointCapacities([]string{"alias-a", "p2/model-b"})
	if gInUse != 1 || gRes != 1 || gLim != 10 {
		t.Fatalf("global = (%d, %d, %d), want (1, 1, 10)", gInUse, gRes, gLim)
	}
	if len(caps) != 2 {
		t.Fatalf("len(caps) = %d, want 2", len(caps))
	}
	if caps[0].Canonical != "p1/model-a" || caps[0].PRInUse != 2 || caps[0].WorkerInUse != 1 || caps[0].WorkerReserved != 1 || caps[0].WorkerLimit != 4 {
		t.Fatalf("caps[0] = %+v", caps[0])
	}
	if caps[1].Canonical != "p2/model-b" || caps[1].PRInUse != 0 || caps[1].WorkerInUse != 0 || caps[1].WorkerLimit != 0 {
		t.Fatalf("caps[1] = %+v", caps[1])
	}

	p.release(lane1, "alias-a")
	p.ReleaseLane(lane1)
	p.ReleaseLane(lane2)
}
