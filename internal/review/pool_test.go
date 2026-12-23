package review

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func acquireAsync(p *WorkerPool, ctx context.Context, req slotRequest) chan acquireResult {
	ch := make(chan acquireResult, 1)
	go func() {
		ep, err := p.acquire(ctx, req)
		ch <- acquireResult{endpoint: ep, err: err}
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

func TestWorkerPoolLimitsEachModelSeparately(t *testing.T) {
	p := NewWorkerPool(1)
	p.SetModelPolicy(nil, func(endpoint string) int {
		if endpoint == "a" {
			return 2
		}
		return 0
	}, 0)
	ctx := context.Background()
	lane := &poolLane{}
	for i := 0; i < 2; i++ {
		if ep := mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "a"})); ep != "a" {
			t.Fatalf("endpoint = %q", ep)
		}
	}
	if ep := mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "b"})); ep != "b" {
		t.Fatalf("endpoint = %q", ep)
	}
	blockedA := acquireAsync(p, ctx, slotRequest{lane: lane, home: "a"})
	blockedB := acquireAsync(p, ctx, slotRequest{lane: lane, home: "b"})
	mustWait(t, blockedA)
	mustWait(t, blockedB)
	if p.InUse() != 3 || p.InUseFor("a") != 2 || p.Limit() != 3 {
		t.Fatalf("InUse=%d a=%d Limit=%d", p.InUse(), p.InUseFor("a"), p.Limit())
	}
	p.release(lane, "b")
	mustGrant(t, blockedB)
	mustWait(t, blockedA)
	p.release(lane, "a")
	mustGrant(t, blockedA)
}

func TestWorkerPoolCriticalStagesJumpTheQueue(t *testing.T) {
	p := NewWorkerPool(1)
	ctx := context.Background()
	holder := &poolLane{}
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: holder, home: "m"}))
	fanout := acquireAsync(p, ctx, slotRequest{lane: &poolLane{}, priority: priorityFanout, home: "m"})
	waitQueued(t, p, 1)
	critical := acquireAsync(p, ctx, slotRequest{lane: &poolLane{}, priority: priorityCritical, home: "m"})
	waitQueued(t, p, 2)
	p.release(holder, "m")
	mustGrant(t, critical)
	mustWait(t, fanout)
}

func TestWorkerPoolPrefersLeastBusyReview(t *testing.T) {
	p := NewWorkerPool(2)
	ctx := context.Background()
	busy, idle := &poolLane{}, &poolLane{}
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

func TestWorkerPoolOverflowTakesOnlyIdleCapacity(t *testing.T) {
	p := NewWorkerPool(1)
	ctx := context.Background()
	lane := &poolLane{}
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "a"}))
	if ep := mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, priority: priorityFanout, home: "a", overflow: []string{"b"}})); ep != "b" {
		t.Fatalf("spilled endpoint = %q, want b", ep)
	}
	noSpill := acquireAsync(p, ctx, slotRequest{lane: lane, priority: priorityFanout, home: "a"})
	mustWait(t, noSpill)

	pinned := acquireAsync(p, ctx, slotRequest{lane: &poolLane{}, priority: priorityFanout, home: "b"})
	waitQueued(t, p, 2)
	spill := acquireAsync(p, ctx, slotRequest{lane: &poolLane{}, priority: priorityCritical, home: "a", overflow: []string{"b"}})
	waitQueued(t, p, 3)
	p.release(lane, "b")
	if ep := mustGrant(t, pinned); ep != "b" {
		t.Fatalf("pinned endpoint = %q", ep)
	}
	mustWait(t, spill)
	mustWait(t, noSpill)
}

func TestWorkerPoolRaisingLimitWakesWaiters(t *testing.T) {
	p := NewWorkerPool(1)
	ctx := context.Background()
	lane := &poolLane{}
	mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: lane, home: "m"}))
	waiting := acquireAsync(p, ctx, slotRequest{lane: lane, home: "m"})
	mustWait(t, waiting)
	p.SetModelPolicy(nil, func(string) int { return 2 }, 0)
	mustGrant(t, waiting)
}

func TestWorkerPoolCancelRemovesWaiter(t *testing.T) {
	p := NewWorkerPool(1)
	lane := &poolLane{}
	mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: lane, home: "m"}))
	ctx, cancel := context.WithCancel(context.Background())
	canceled := acquireAsync(p, ctx, slotRequest{lane: &poolLane{}, home: "m"})
	next := acquireAsync(p, context.Background(), slotRequest{lane: &poolLane{}, home: "m"})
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
	p := NewWorkerPool(2)
	p.SetModelPolicy(nil, func(endpoint string) int {
		if endpoint == "b" {
			return 1
		}
		return 0
	}, 0)
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%5)*time.Millisecond)
			defer cancel()
			lane := &poolLane{}
			req := slotRequest{lane: lane, priority: slotPriority(i % 2), home: fmt.Sprintf("%c", 'a'+i%2), overflow: []string{"b"}}
			ep, err := p.acquire(ctx, req)
			if err != nil {
				return
			}
			time.Sleep(time.Millisecond)
			p.release(lane, ep)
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

func TestWorkerPoolCanonicalBucketsAndIdleLimit(t *testing.T) {
	p := NewWorkerPool(8)
	p.SetModelPolicy(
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
			return 4
		},
		1,
	)
	if got := p.Limit(); got != 1 {
		t.Fatalf("idle Limit() = %d, want 1", got)
	}
	lane := &poolLane{}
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
