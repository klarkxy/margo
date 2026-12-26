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
		if p.SetPriorityWaiters([][]string{{"limited"}}) {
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
				if p.SetPriorityWaiters([][]string{{"local"}}) {
					t.Fatal("admitted while full")
				}
				holder()
				if p.InUse() != 0 {
					t.Fatal("background took reserved worker")
				}
				var lane *PoolLane
				if action == "withdraw" {
					p.SetPriorityWaiters(nil)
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

func TestWorkerPoolPriorityAdmissionPreservesIdleLane(t *testing.T) {
	p := NewWorkerPool(1)
	lane := p.TryReserveLane("model")
	if p.CanAdmit(true, "local") || p.TryAdmit(true, "local") != nil {
		t.Fatal("stole an idle lane between stages")
	}
	p.ReleaseLane(lane)
	// A worker freed just before interest was registered. Do not sleep
	// waiting for another release that might never arrive.
	if !p.SetPriorityWaiters([][]string{{"local"}}) {
		t.Fatal("lost release before registration")
	}
	p.SetPriorityWaiters(nil)
}
