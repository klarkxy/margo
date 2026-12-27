package review

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkerPoolPriorityAdmissionSharesSurplus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := NewWorkerPool(3)
		p.SetPolicy(3, func(s string) string {
			if s == "alias" {
				return "limited"
			}
			return s
		}, func(s string) int {
			if s == "limited" {
				return 1
			}
			return 0
		})
		limited, first, second := p.TryAcquire("alias"), p.TryAcquire("other"), p.TryAcquire("other")
		defer limited()
		defer first()
		defer second()
		var signals atomic.Int32
		p.SetOnAvailable(func() { signals.Add(1) })
		waiting := acquireAsync(p, ctx, slotRequest{home: "limited", priority: priorityCritical})
		bg := &PoolLane{}
		work := slotRequest{lane: bg, home: "other", priority: priorityFanout}
		one := acquireAsync(p, ctx, work)
		synctest.Wait()
		two := acquireAsync(p, ctx, work)
		synctest.Wait()
		if p.SetPriorityWaiters([][]string{{"limited"}}, 1) {
			t.Fatal("admitted against saturated model")
		}
		first()
		if ep := mustGrant(t, one); ep != "other" || signals.Load() != 0 {
			t.Fatalf("blocked model held unrelated work: %s, notifications=%d", ep, signals.Load())
		}

		// Even if the engine hasn't handled the notification yet, a second
		// release must keep the other model busy. Protect only the last slot.
		limited()
		if signals.Load() == 0 {
			t.Fatal("missing admission wakeup")
		}
		second()
		synctest.Wait()
		if p.InUseFor("other") != 2 || p.InUseFor("limited") != 0 {
			t.Fatalf("surplus worker stranded or protected bucket stolen: %+v", p.Snapshot())
		}
		mustGrant(t, two)
		if p.TryAcquire("other") != nil {
			t.Fatal("non-queued acquire stole the next worker")
		}
		lane := p.TryAdmit(true, "alias")
		if lane == nil {
			t.Fatal("manual lane missed handoff")
		}
		if p.TryAcquire("alias") != nil {
			t.Fatal("lost worker between admission and first acquire")
		}
		manual := acquireAsync(p, ctx, slotRequest{lane: lane, home: "alias"})
		if ep := mustGrant(t, manual); ep != "alias" || p.InUse() != 3 || p.InUseFor("limited") != 1 {
			t.Fatalf("manual grant %q: %+v", ep, p.Snapshot())
		}
		p.release(lane, "alias")
		p.ReleaseLane(lane)
		mustGrant(t, waiting)
		p.release(nil, "limited")
		p.release(bg, "other")
		p.release(bg, "other")
		if s := p.Snapshot(); s.Active != 0 || s.Waiting != 0 || p.AvailableSlots() != 3 {
			t.Fatalf("pool leak: %+v", s)
		}
	})
}

func TestWorkerPoolPriorityAdmissionReturnsUnusedWorker(t *testing.T) {
	for _, action := range []string{"withdraw", "failed-start", "slow-start", "deadline", "blocked-endpoint"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p := NewWorkerPool(1)
				holder := p.TryAcquire("bg")
				bg := acquireAsync(p, ctx, slotRequest{home: "bg", priority: priorityFanout})
				synctest.Wait()
				if p.SetPriorityWaiters([][]string{{"local"}}, 1) {
					t.Fatal("admitted while full")
				}
				holder()
				if p.InUse() != 0 {
					t.Fatal("background took reserved worker")
				}
				var lane *PoolLane
				if action == "withdraw" {
					p.SetPriorityWaiters(nil, 0)
				} else {
					lane = p.TryAdmit(true, "local")
					if lane == nil {
						t.Fatal("priority lane not admitted")
					}
					switch action {
					case "failed-start":
						p.ReleaseLane(lane)
					case "slow-start":
						time.Sleep(firstWorkerGrace)
						synctest.Wait()
					case "deadline":
						expired, stop := context.WithDeadline(ctx, time.Now())
						defer stop()
						if _, err := p.acquire(expired, slotRequest{lane: lane, home: "local"}); err != context.DeadlineExceeded {
							t.Fatal(err)
						}
						p.ReleaseLane(lane)
					case "blocked-endpoint":
						// The runner resolved a different, saturated home.
						p.SetPolicy(2, nil, func(string) int { return 1 })
						if p.InUseFor("bg") != 1 {
							t.Fatal("raising the limit didn't release surplus work")
						}
						next, stop := context.WithCancel(ctx)
						changed := acquireAsync(p, next, slotRequest{lane: lane, home: "bg"})
						synctest.Wait()
						extra := p.TryAcquire("free")
						if extra == nil {
							t.Fatalf("blocked home held unrelated capacity: %+v", p.Snapshot())
						}
						extra()
						stop()
						if r := <-changed; r.err != context.Canceled {
							t.Fatal(r)
						}
					}
				}
				synctest.Wait()
				if p.InUseFor("bg") != 1 {
					t.Fatalf("background not resumed: %+v", p.Snapshot())
				}
				mustGrant(t, bg)
				p.release(nil, "bg")
				p.ReleaseLane(lane)
				if p.InUse() != 0 || p.AvailableSlots() != p.Limit() {
					t.Fatalf("leak: %+v", p.Snapshot())
				}
			})
		})
	}
}

func TestWorkerPoolPriorityAdmissionRefreshOnly(t *testing.T) {
	p := NewWorkerPool(2)
	p.SetPolicy(2, nil, func(string) int { return 1 })
	busy := p.TryAcquire("manual")
	defer busy()
	if _, lane := p.TryAdmitPriority(nil, 1, []string{"manual"}); lane != nil {
		t.Fatal("refresh started a lane")
	}
	if !p.CanReserveLane("normal") {
		t.Fatal("capped refresh blocked a different model")
	}
	busy()
	if !p.CanPrepare(false, "normal") || p.CanReserveLane("normal") || p.TryReserveLane("normal") != nil {
		t.Fatal("a feasible refresh should allow a GET but block normal lane admission")
	}
	p.SetPriorityWaiters(nil, 0)
	if !p.CanReserveLane("normal") {
		t.Fatal("withdrawn refresh still blocks admission")
	}
	lane := p.TryReserveLane("normal")
	if lane == nil {
		t.Fatal("lost the opening after withdrawal")
	}
	p.ReleaseLane(lane)
}

func TestWorkerPoolPriorityAdmissionPreservesIdleLane(t *testing.T) {
	p := NewWorkerPool(1)
	lane := p.TryReserveLane("model")
	if p.CanAdmit(true, "local") || p.TryAdmit(true, "local") != nil {
		t.Fatal("stole an idle lane between stages")
	}
	p.ReleaseLane(lane)
	// A worker freed just before interest was registered. Do not sleep
	// waiting for another release that might never arrive.
	if !p.SetPriorityWaiters([][]string{{"local"}}, 1) {
		t.Fatal("lost release before registration")
	}
	p.SetPriorityWaiters(nil, 0)
}

func TestWorkerPoolPriorityAdmissionConsecutiveReleases(t *testing.T) {
	for _, when := range []string{"before-dispatch", "between-dispatches", "newly-prepared"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p := NewWorkerPool(2)
				first, second := p.TryAcquire("bg"), p.TryAcquire("bg")
				bg := acquireAsync(p, ctx, slotRequest{home: "bg", priority: priorityFanout})
				synctest.Wait()
				waiting := [][]string{{"a"}, {"b"}}
				if when == "newly-prepared" {
					// A completes preflight while B already awaits a worker.
					waiting = waiting[1:]
				}
				if p.SetPriorityWaiters(waiting, 2) {
					t.Fatal("full pool reported capacity")
				}
				first()
				if when == "before-dispatch" {
					second()
				}
				a := p.TryAdmit(true, "a")
				if a == nil {
					t.Fatal("first priority lane missed its slot")
				}
				if when != "before-dispatch" {
					second()
				}
				b := p.TryAdmit(true, "b")
				if b == nil || p.InUse() != 0 || p.Snapshot().Waiting != 1 {
					t.Fatalf("background took a priority admission: %+v", p.Snapshot())
				}
				// Acquire in reverse order. Each start owns one independent slot.
				mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: b, home: "b"}))
				mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: a, home: "a"}))
				if p.InUseFor("bg") != 0 || p.InUse() != 2 {
					t.Fatalf("unexpected grants: %+v", p.Snapshot())
				}
				p.release(a, "a")
				p.ReleaseLane(a)
				mustGrant(t, bg)
				p.release(nil, "bg")
				p.release(b, "b")
				p.ReleaseLane(b)
				if s := p.Snapshot(); s.Active != 0 || s.Waiting != 0 || p.AvailableSlots() != 2 {
					t.Fatalf("pool leak: %+v", s)
				}
			})
		})
	}
}

func TestWorkerPoolPriorityAdmissionConcurrentStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := NewWorkerPool(3)
		p.SetPolicy(3, nil, func(string) int { return 1 })
		holder := p.TryAcquire("busy")
		bg := acquireAsync(p, ctx, slotRequest{home: "busy", priority: priorityFanout})
		synctest.Wait()
		a, b := p.TryAdmit(true, "a"), p.TryAdmit(true, "b")
		if a == nil || b == nil {
			t.Fatal("expected two eligible priority lanes")
		}
		holder()
		mustGrant(t, bg)
		late := acquireAsync(p, ctx, slotRequest{home: "other", priority: priorityFanout})
		synctest.Wait()
		if p.InUse() != 1 || p.TryAcquire("other") != nil {
			t.Fatalf("second start lost its first worker: %+v", p.Snapshot())
		}
		p.ReleaseLane(a)
		mustGrant(t, late)
		if p.TryAcquire("extra") != nil {
			t.Fatal("releasing A discarded B's protection")
		}
		mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: b, home: "b"}))
		if p.InUse() != 3 || p.InUseFor("b") != 1 {
			t.Fatal(p.Snapshot())
		}
		p.release(b, "b")
		p.ReleaseLane(b)
		p.release(nil, "busy")
		p.release(nil, "other")
	})
}

func TestWorkerPoolPriorityAdmissionIndependentGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := NewWorkerPool(2)
		a := p.TryAdmit(true, "a")
		time.Sleep(firstWorkerGrace / 2)
		b := p.TryAdmit(true, "b")
		if a == nil || b == nil {
			t.Fatal("two start slots required")
		}
		bg := &PoolLane{}
		for range 2 {
			acquireAsync(p, ctx, slotRequest{lane: bg, home: "bg", priority: priorityFanout})
		}
		synctest.Wait()
		if s := p.Snapshot(); s.Active != 0 || s.Waiting != 2 {
			t.Fatalf("unprotected starts: %+v", s)
		}
		// Only A's virtual timer has fired. B still owns its first slot.
		time.Sleep(firstWorkerGrace / 2)
		synctest.Wait()
		if s := p.Snapshot(); s.Active != 1 || s.Waiting != 1 {
			t.Fatalf("shared expiry: %+v", s)
		}
		time.Sleep(firstWorkerGrace / 2)
		synctest.Wait()
		if s := p.Snapshot(); s.Active != 2 || s.Waiting != 0 {
			t.Fatalf("stale hold: %+v", s)
		}
		p.release(bg, "bg")
		p.release(bg, "bg")
		p.ReleaseLane(a)
		p.ReleaseLane(b)
	})
}

func TestWorkerPoolPriorityAdmissionKeepsBothEarlierModels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := NewWorkerPool(3)
		p.SetPolicy(3, nil, func(string) int { return 1 })
		a, b, c := p.TryAcquire("a"), p.TryAcquire("b"), p.TryAcquire("c")
		if _, lane := p.TryAdmitPriority([][]string{{"a"}, {"b"}, {"c"}}, 2); lane != nil {
			t.Fatal("full pool admitted a PR")
		}
		// B is the older background waiter. Substituting C for the second
		// ready PR would preserve the count but violate the admission order.
		bgB := acquireAsync(p, ctx, slotRequest{home: "b"})
		synctest.Wait()
		bgC := acquireAsync(p, ctx, slotRequest{home: "c"})
		synctest.Wait()
		b()
		a()
		c()
		synctest.Wait()
		if p.InUseFor("b") != 0 || p.InUseFor("c") != 1 {
			t.Fatalf("wanted only C to refill: %+v", p.Snapshot())
		}
		mustGrant(t, bgC)
		i, lane := p.TryAdmitPriority([][]string{{"a"}, {"b"}, {"c"}}, 2)
		if i != 0 || lane == nil {
			t.Fatalf("first admission=%d, want A", i)
		}
		p.SetPriorityWaiters(nil, 0)
		mustGrant(t, bgB)
		p.release(nil, "b")
		p.release(nil, "c")
		p.ReleaseLane(lane)
	})
}

func TestWorkerPoolPriorityAdmissionFailoverProtectsOldest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewWorkerPool(3)
		p.SetPolicy(3, nil, func(string) int { return 1 })
		normal := p.TryReserveLane("c")
		defer p.ReleaseLane(normal)
		a, b := p.TryAcquire("a"), p.TryAcquire("b")
		waiting := [][]string{{"a"}, {"b"}}
		p.SetPriorityWaiters(waiting, 2)
		// Both manual requests become feasible before the actor wakes up.
		// C fails during setup, and either replacement costs one admission.
		a()
		b()
		home := p.BindLaneEndpoint(WithPoolLane(t.Context(), normal), []string{"a", "b"})
		i, lane := p.TryAdmitPriority(waiting, 2)
		defer p.ReleaseLane(lane)
		if home != "b" || i != 0 || lane == nil {
			t.Fatalf("home=%s admission=%d, want B and the older A", home, i)
		}
	})
}

func TestWorkerPoolPriorityAdmissionBindRespectsOtherHomes(t *testing.T) {
	for _, kind := range []string{"idle", "pending"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := NewWorkerPool(2)
				p.SetPolicy(2, nil, func(string) int { return 1 })
				lane := p.TryAdmit(true, "a", "b")
				defer p.ReleaseLane(lane)
				if kind == "idle" {
					other := p.TryReserveLane("a")
					if other == nil {
						t.Fatal("missing idle lane")
					}
					defer p.ReleaseLane(other)
				} else {
					if !p.SetPriorityWaiters([][]string{{"a"}, {"b"}}, 1) {
						t.Fatal("missing pending admission")
					}
					defer p.SetPriorityWaiters(nil, 0)
				}
				if got := p.BindLaneEndpoint(WithPoolLane(t.Context(), lane), []string{"a", "b"}); got != "b" {
					t.Fatalf("home=%s, must leave A for the %s lane", got, kind)
				}
			})
		})
	}
}

func TestWorkerPoolPriorityAdmissionBindsBeforeFirstWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewWorkerPool(2)
		p.SetPolicy(2, nil, func(string) int { return 1 })
		held := p.TryAcquire("b")
		defer held()
		lane := p.TryAdmit(true, "a", "b")
		if lane == nil {
			t.Fatal("missing start")
		}
		defer p.ReleaseLane(lane)
		ctx := WithPoolLane(t.Context(), lane)
		time.Sleep(firstWorkerGrace / 2)
		if home := p.BindLaneEndpoint(ctx, []string{"b", "a"}); home != "a" {
			t.Fatalf("home=%s", home)
		}
		bg := acquireAsync(p, t.Context(), slotRequest{home: "a", priority: priorityFanout})
		synctest.Wait()
		held()
		synctest.Wait()
		if s := p.Snapshot(); s.Active != 0 || s.Waiting != 1 {
			t.Fatalf("released b displaced a: %+v", s)
		}
		spare := p.TryAcquire("b")
		if spare == nil {
			t.Fatal("unused member held during setup")
		}
		defer spare()
		// Binding must not reset or extend the lane's original grace period.
		time.Sleep(firstWorkerGrace / 2)
		synctest.Wait()
		if p.InUseFor("a") != 1 {
			t.Fatal("binding extended the grace period")
		}
		mustGrant(t, bg)
		p.release(nil, "a")
	})
}

func TestWorkerPoolPriorityAdmissionMixedStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewWorkerPool(3)
		p.SetPolicy(3, func(ep string) string {
			if ep == "alias" {
				return "a"
			}
			return ep
		}, func(string) int { return 1 })
		flexible := p.TryAdmit(true, "a", "b")
		pinned := p.TryAdmit(true, "alias")
		if flexible == nil || pinned == nil {
			t.Fatal("expected both starts to fit")
		}
		if p.TryAcquire("a") != nil || p.TryAcquire("b") != nil {
			t.Fatal("lost a required model slot")
		}
		spare := p.TryAcquire("c")
		if spare == nil {
			t.Fatal("model protection stranded unrelated capacity")
		}
		ctx := WithPoolLane(t.Context(), flexible)
		home := p.BindLaneEndpoint(ctx, []string{"a", "b"})
		if home != "b" {
			t.Fatalf("flexible home=%s, pinned lane needs a", home)
		}
		mustGrant(t, acquireAsync(p, ctx, slotRequest{lane: flexible, home: home}))
		mustGrant(t, acquireAsync(p, t.Context(), slotRequest{lane: pinned, home: "a"}))
		if p.InUseFor("alias") != 1 || p.InUseFor("b") != 1 || p.InUse() != 3 {
			t.Fatal(p.Snapshot())
		}
		spare()
		p.release(flexible, "b")
		p.release(pinned, "a")
		p.ReleaseLane(flexible)
		p.ReleaseLane(pinned)
	})
}
