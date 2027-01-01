package review

import (
	"errors"
	"testing"
)

func TestWorkerPoolJointCapacity(t *testing.T) {
	t.Run("C02_workers_and_idle_reservations", func(t *testing.T) {
		p := NewWorkerPool(40)
		p.SetPolicy(40, nil, func(string) int { return 32 })
		p.SetPRLimitPolicy(func(string) int { return 8 })
		a := p.TryReserveLane("a")
		if a == nil {
			t.Fatal("missing A lane")
		}
		defer p.ReleaseLane(a)
		for range 32 {
			mustGrant(t, acquireAsync(p, t.Context(), slotRequest{lane: a, home: "a"}))
			defer p.release(a, "a")
		}
		if !p.CanPreparePR("a") || p.CanPrepare(false, "a") || p.TryReserveLane("a") != nil {
			t.Fatal("A must be blocked by workers alone")
		}
		var lanes []*PoolLane
		for range 8 {
			b := p.TryReserveLane("b")
			if b == nil {
				t.Fatal("A blocked an available B lane")
			}
			defer p.ReleaseLane(b)
			lanes = append(lanes, b)
		}
		used, idle, limit, caps := p.EndpointCapacities([]string{"a", "b"})
		if used != 32 || idle != 8 || limit != 40 || caps[0].PRInUse != 1 || caps[1].WorkerReserved != 8 || p.TryReserveLane("c") != nil {
			t.Fatalf("used=%d idle=%d limit=%d caps=%+v", used, idle, limit, caps)
		}
		for _, b := range lanes {
			mustGrant(t, acquireAsync(p, t.Context(), slotRequest{lane: b, home: "b"}))
			defer p.release(b, "b")
		}
		used, idle, _, caps = p.EndpointCapacities([]string{"a", "b"})
		if used != 40 || idle != 0 || caps[0].WorkerInUse != 32 || caps[1].WorkerInUse != 8 || p.TryAcquire("c") != nil {
			t.Fatalf("filled workers: used=%d idle=%d caps=%+v", used, idle, caps)
		}
	})

	t.Run("one_endpoint_must_supply_both_tickets", func(t *testing.T) {
		p := NewWorkerPool(5)
		p.SetPolicy(5, nil, func(string) int { return 2 })
		p.SetPRLimitPolicy(func(string) int { return 1 })
		a := p.TryReserveLane("a")
		defer p.ReleaseLane(a)
		for range 2 {
			release := p.TryAcquire("b")
			if release == nil {
				t.Fatal("missing B worker")
			}
			defer release()
		}
		if p.CanPrepare(false, "a", "b") || p.TryReserveLane("a", "b") != nil {
			t.Error("admitted using A's worker and B's PR")
		}
		i, lane := p.TryAdmitPriority([][]string{{"a", "b"}, {"c"}}, 1)
		defer p.ReleaseLane(lane)
		if i != 1 || lane == nil {
			t.Fatalf("priority picked %d, want feasible C", i)
		}
	})

	t.Run("unbound_lane_is_counted_once_and_can_move", func(t *testing.T) {
		p := NewWorkerPool(3)
		p.SetPRLimitPolicy(func(string) int { return 1 })
		mixed := p.TryReserveLane("a", "b")
		defer p.ReleaseLane(mixed)
		_, idle, _, caps := p.EndpointCapacities([]string{"a", "b"})
		if idle != 1 || caps[0].PRInUse+caps[1].PRInUse != 1 || caps[0].WorkerReserved+caps[1].WorkerReserved != 1 || p.InUsePRFor("a")+p.InUsePRFor("b") != 1 {
			t.Fatalf("unbound allocation: idle=%d caps=%+v", idle, caps)
		}
		pinned := p.TryReserveLane("a")
		defer p.ReleaseLane(pinned)
		_, idle, _, caps = p.EndpointCapacities([]string{"a", "b"})
		if idle != 2 || caps[0].PRInUse != 1 || caps[1].PRInUse != 1 || p.InUsePRFor("a") != 1 || p.InUsePRFor("b") != 1 {
			t.Fatalf("reassigned allocation: idle=%d caps=%+v", idle, caps)
		}
	})

	t.Run("pending_reads_survive_a_filled_bucket", func(t *testing.T) {
		p := NewWorkerPool(4)
		p.SetPRLimitPolicy(func(string) int { return 1 })
		a := p.TryReserveLane("a")
		defer p.ReleaseLane(a)
		_, _, _, caps := p.EndpointCapacitiesWithPending([]string{"a", "b"}, [][]string{{"a"}, {"a", "b"}})
		if caps[0].PRInUse != 1 || caps[0].PRPending != 1 || caps[1].PRPending != 1 {
			t.Fatalf("missing or duplicate preflight reads: %+v", caps)
		}
	})

	t.Run("C06_switch_preserves_idle_worker", func(t *testing.T) {
		p := NewWorkerPool(3)
		p.SetPolicy(3, nil, func(string) int { return 1 })
		a, b := p.TryReserveLane("a"), p.TryReserveLane("b")
		defer p.ReleaseLane(a)
		defer p.ReleaseLane(b)
		ctx := WithPoolLane(t.Context(), a)
		if home, err := p.TryBindLaneEndpoint(ctx, []string{"b"}); home != "" || !errors.Is(err, ErrModelCapacity) || p.InUsePRFor("a") != 1 {
			t.Fatalf("switch took B's reserved worker: home=%q err=%v", home, err)
		}
		if home := p.BindLaneEndpoint(ctx, []string{"b"}); home != "" {
			t.Fatalf("failed bind returned %q", home)
		}
		p.ReleaseLane(b)
		if home, err := p.TryBindLaneEndpoint(ctx, []string{"b"}); home != "b" || err != nil {
			t.Fatalf("switch after release: home=%q err=%v", home, err)
		}
	})
}
