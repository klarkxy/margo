package review

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestWorkerPoolPRConcurrencyIsolationAndRebind(t *testing.T) {
	t.Run("C03_C05_pr_cap_isolates_models_and_deduplicates_aliases", func(t *testing.T) {
		p := NewWorkerPool(40)
		p.SetPolicy(40, func(ep string) string {
			switch ep {
			case "model-a", "p1/model-a", "//model-a":
				return "p1/model-a"
			case "model-b", "p2/model-b":
				return "p2/model-b"
			default:
				return ep
			}
		}, func(ep string) int {
			switch ep {
			case "p1/model-a":
				return 32
			case "p2/model-b":
				return 32
			default:
				return 0
			}
		})
		p.SetPRLimitPolicy(func(ep string) int {
			if ep == "p1/model-a" || ep == "p2/model-b" {
				return 2
			}
			return 0
		})

		// Admit via bare alias and full name: both share p1/model-a's cap of 2!
		l1 := p.TryReserveLane("model-a")
		l2 := p.TryReserveLane("p1/model-a")
		if l1 == nil || l2 == nil {
			t.Fatal("expected first 2 lanes for p1/model-a")
		}
		if l3 := p.TryReserveLane("//model-a"); l3 != nil {
			t.Fatal("3rd lane via alias exceeded max_pr_concurrency=2")
		}
		if p.CanPreparePR("p1/model-a") {
			t.Fatal("CanPreparePR should report false when p1/model-a is at cap")
		}
		// Manual urgent lane also respects hard per-model PR cap!
		if urgentA := p.TryAdmit(true, "p1/model-a"); urgentA != nil {
			t.Fatal("urgent lane bypassed hard max_pr_concurrency")
		}
		// Healthy p2/model-b still admits freely!
		lb1 := p.TryReserveLane("p2/model-b")
		if lb1 == nil {
			t.Fatal("expected p2/model-b to admit while p1/model-a is at PR cap")
		}
		// Pending preflight budget check accounts for in-flight reads without double-counting.
		if !p.CanReservePRWithPending(nil, "p2/model-b") {
			t.Fatal("expected 1 more PR slot on p2/model-b")
		}
		if p.CanReservePRWithPending([][]string{{"model-b"}}, "p2/model-b") {
			t.Fatal("in-flight preflight should reserve remaining PR budget on p2/model-b")
		}

		p.ReleaseLane(l1)
		p.ReleaseLane(l2)
		p.ReleaseLane(lb1)
		// Duplicate release is a safe no-op.
		p.ReleaseLane(l1)
	})

	t.Run("C06_bidirectional_switch_no_deadlock_no_oversubscription", func(t *testing.T) {
		p := NewWorkerPool(10)
		p.SetPolicy(10, nil, func(string) int { return 5 })
		p.SetPRLimitPolicy(func(string) int { return 1 })

		laneA := p.TryReserveLane("p1/model-a")
		laneB := p.TryReserveLane("p2/model-b")
		if laneA == nil || laneB == nil {
			t.Fatal("expected initial lanes on A and B")
		}
		ctxA := WithPoolLane(context.Background(), laneA)
		ctxB := WithPoolLane(context.Background(), laneB)

		// Same-canonical rebind is idempotent.
		if home, err := p.TryBindLaneEndpoint(ctxA, []string{"p1/model-a"}); err != nil || home != "p1/model-a" {
			t.Fatalf("idempotent rebind = (%q, %v), want (p1/model-a, nil)", home, err)
		}

		// Simultaneous A->B and B->A switches must both fail fast with ErrModelCapacity
		// without blocking or oversubscribing!
		var wg sync.WaitGroup
		var errA, errB error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errA = p.TryBindLaneEndpoint(ctxA, []string{"p2/model-b"})
		}()
		go func() {
			defer wg.Done()
			_, errB = p.TryBindLaneEndpoint(ctxB, []string{"p1/model-a"})
		}()
		wg.Wait()
		if !errors.Is(errA, ErrModelCapacity) || !errors.Is(errB, ErrModelCapacity) {
			t.Fatalf("expected both switches to return ErrModelCapacity, got errA=%v errB=%v", errA, errB)
		}

		// After laneB yields/releases, laneA can atomically switch from A to B and free A!
		p.ReleaseLane(laneB)
		home, err := p.TryBindLaneEndpoint(ctxA, []string{"p2/model-b"})
		if err != nil || home != "p2/model-b" {
			t.Fatalf("switch A->B after B released = (%q, %v), want (p2/model-b, nil)", home, err)
		}
		// Now A is free for a new lane while B is occupied by laneA!
		newA := p.TryReserveLane("p1/model-a")
		if newA == nil {
			t.Fatal("expected p1/model-a to be free after laneA switched to p2/model-b")
		}
		if dupB := p.TryReserveLane("p2/model-b"); dupB != nil {
			t.Fatal("p2/model-b oversubscribed after switch")
		}

		p.ReleaseLane(laneA)
		p.ReleaseLane(newA)

		// Released lane returns ErrLaneReleased on bind.
		if _, err := p.TryBindLaneEndpoint(ctxA, []string{"p1/model-a"}); !errors.Is(err, ErrLaneReleased) {
			t.Fatalf("released lane bind err = %v, want ErrLaneReleased", err)
		}
	})

	t.Run("C07_overflow_reviewer_consumes_worker_only_not_primary_pr_slot", func(t *testing.T) {
		p := NewWorkerPool(10)
		p.SetPolicy(10, nil, func(ep string) int {
			if ep == "p1/model-a" {
				return 1
			}
			return 2
		})
		p.SetPRLimitPolicy(func(string) int { return 1 })

		laneA := p.TryReserveLane("p1/model-a")
		if laneA == nil {
			t.Fatal("expected laneA")
		}
		// First worker uses A's 1 worker slot.
		mustGrant(t, acquireAsync(p, context.Background(), slotRequest{lane: laneA, home: "p1/model-a"}))
		// Second worker on laneA overflows to p2/model-b.
		ep := mustGrant(t, acquireAsync(p, context.Background(), slotRequest{
			lane:     laneA,
			home:     "p1/model-a",
			overflow: []string{"p2/model-b"},
		}))
		if ep != "p2/model-b" {
			t.Fatalf("overflow granted %q, want p2/model-b", ep)
		}
		// p2/model-b STILL has its 1 primary PR slot and 1 remaining worker slot!
		laneB := p.TryReserveLane("p2/model-b")
		if laneB == nil {
			t.Fatal("overflow reviewer on B must NOT consume B's primary PR slot")
		}
		_, _, _, caps := p.EndpointCapacities([]string{"p1/model-a", "p2/model-b"})
		if caps[0].PRInUse != 1 || caps[0].WorkerInUse != 1 || caps[1].PRInUse != 1 || caps[1].WorkerInUse != 1 {
			t.Fatalf("unexpected attribution: A=%+v B=%+v", caps[0], caps[1])
		}
		p.release(laneA, "p1/model-a")
		p.release(laneA, "p2/model-b")
		p.ReleaseLane(laneA)
		p.ReleaseLane(laneB)
	})

	t.Run("C08_hot_lower_and_raise_pr_limit_wakes_waiters", func(t *testing.T) {
		p := NewWorkerPool(10)
		limit := 3
		var mu sync.Mutex
		p.SetPRLimitPolicy(func(string) int {
			mu.Lock()
			defer mu.Unlock()
			return limit
		})
		woken := make(chan struct{}, 4)
		p.SetOnAvailable(func() {
			select {
			case woken <- struct{}{}:
			default:
			}
		})

		l1 := p.TryReserveLane("p1/model-a")
		l2 := p.TryReserveLane("p1/model-a")
		l3 := p.TryReserveLane("p1/model-a")
		if l1 == nil || l2 == nil || l3 == nil {
			t.Fatal("expected 3 lanes under limit=3")
		}
		// Hot lower to 1: existing 3 stay intact, new admission blocked.
		mu.Lock()
		limit = 1
		mu.Unlock()
		p.SetPRLimitPolicy(func(string) int {
			mu.Lock()
			defer mu.Unlock()
			return limit
		})
		if l4 := p.TryReserveLane("p1/model-a"); l4 != nil {
			t.Fatal("expected admission blocked after hot-lowering limit to 1")
		}
		// Release 1 (still 2 active > limit 1): still blocked.
		p.ReleaseLane(l1)
		if l4 := p.TryReserveLane("p1/model-a"); l4 != nil {
			t.Fatal("expected admission still blocked with 2 active > limit 1")
		}
		// Hot raise to 4: immediately wakes and admits!
		mu.Lock()
		limit = 4
		mu.Unlock()
		p.SetPRLimitPolicy(func(string) int {
			mu.Lock()
			defer mu.Unlock()
			return limit
		})
		select {
		case <-woken:
		default:
			t.Fatal("expected onAvailable wake on raising PR limit")
		}
		l4 := p.TryReserveLane("p1/model-a")
		if l4 == nil {
			t.Fatal("expected admission after raising limit to 4")
		}
		p.ReleaseLane(l2)
		p.ReleaseLane(l3)
		p.ReleaseLane(l4)
	})
}

func TestWorkerPoolPRConcurrency50xStress(t *testing.T) {
	for iter := range 50 {
		p := NewWorkerPool(10)
		p.SetPolicy(10, nil, func(string) int { return 4 })
		p.SetPRLimitPolicy(func(string) int { return 2 })

		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				models := []string{"p1/a", "p2/b", "p3/c"}
				home := models[(id+iter)%len(models)]
				alt := models[(id+iter+1)%len(models)]
				lane := p.TryReserveLane(home)
				if lane == nil {
					return
				}
				ctx := WithPoolLane(context.Background(), lane)
				_, _ = p.TryBindLaneEndpoint(ctx, []string{home})
				// Attempt switch to alt (must never panic, deadlock, or oversubscribe).
				_, _ = p.TryBindLaneEndpoint(ctx, []string{alt})
				p.ReleaseLane(lane)
				// Duplicate release must stay safe.
				p.ReleaseLane(lane)
			}(g)
		}
		wg.Wait()
		gIn, gRes, _, caps := p.EndpointCapacities([]string{"p1/a", "p2/b", "p3/c"})
		if gIn != 0 || gRes != 0 {
			t.Fatalf("iter %d leaked global slots: in=%d res=%d", iter, gIn, gRes)
		}
		for _, c := range caps {
			if c.PRInUse != 0 || c.WorkerInUse != 0 || c.WorkerReserved != 0 {
				t.Fatalf("iter %d leaked bucket %+v", iter, c)
			}
		}
	}
}
