package engine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestPullRefCleanupAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		e := h.engine
		defer e.bgCancel()
		defer e.pubCancel()
		a := state.NewPRKey("acme", "app", 1)
		next := state.NewPRKey("acme", "app", 2)
		b := state.NewPRKey("acme", "lib", 1)
		c := state.NewPRKey("acme", "web", 1)
		started := make(chan state.PRKey, 8)
		e.refGC.remove = func(ctx context.Context, key state.PRKey) error {
			started <- key
			<-ctx.Done()
			return ctx.Err()
		}
		closePR := func(k state.PRKey) {
			t.Helper()
			if err := e.closePull(k); err != nil {
				t.Fatal(err)
			}
		}
		closePR(a)
		closePR(next)
		closePR(b)
		closePR(c)
		e.probeSnapshot(h.clock.Now())
		synctest.Wait()
		if len(started) != 2 || e.pr(next).cleanup.cancelRef != nil || e.pr(c).cleanup.cancelRef != nil {
			t.Fatal("queued work used an execution slot or timer")
		}
		<-started
		<-started
		time.Sleep(4 * time.Second)
		e.observeOpenPull(next, openPull(2, "reviewer", "def456"), h.clock.Now())
		e.observeOpenPull(a, openPull(1, "reviewer", "abc123"), h.clock.Now())
		closePR(a)
		fresh := e.pr(a).cleanup
		synctest.Wait()
		if len(started) != 0 || len(e.events) != 1 {
			t.Fatal("cancellation did not retain its slot through completion")
		}
		(<-e.events)()
		synctest.Wait()
		if len(started) != 1 || <-started != c || e.pr(a).cleanup != fresh || fresh.refFailures != 0 {
			t.Fatal("stale completion changed new closure or bypassed waiting repo")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(e.events) != 1 {
			t.Fatal("queue time consumed Git timeout")
		}
		(<-e.events)()
		synctest.Wait()
		if len(started) != 1 || <-started != a || e.pr(next).cleanup != nil {
			t.Fatal("reopened queued PR was not skipped")
		}
		closePR(next)
		e.beginShutdown()
		e.bgWG.Wait()
		for len(e.events) > 0 {
			(<-e.events)()
		}
		if len(started) != 0 || e.refGC.running != 0 {
			t.Fatal("shutdown admitted queued work or leaked workers")
		}
	})
}

func TestPullRefCleanupBackoff(t *testing.T) {
	h := newHarness(t)
	e := h.engine
	defer e.bgCancel()
	defer e.pubCancel()
	key := state.NewPRKey("acme", "app", 1)
	other := state.NewPRKey("acme", "app", 2)
	attempts := 0
	e.refGC.remove = func(_ context.Context, k state.PRKey) error {
		if k == key {
			attempts++
			if attempts <= 2 {
				return context.DeadlineExceeded
			}
		}
		return nil
	}
	finish := func() {
		t.Helper()
		e.bgWG.Wait()
		if len(e.events) != 1 {
			t.Fatalf("got %d completions, want one", len(e.events))
		}
		(<-e.events)()
	}
	if err := e.closePull(key); err != nil {
		t.Fatal(err)
	}
	finish()
	if err := e.closePull(other); err != nil {
		t.Fatal(err)
	}
	finish()
	if e.pr(other).cleanup != nil {
		t.Fatal("backoff blocked unrelated ref in the same repo")
	}
	for n := 1; n <= 2; n++ {
		h.clock.Advance(policy.Backoff(n) - time.Second)
		e.probeSnapshot(h.clock.Now())
		if e.refGC.running != 0 {
			t.Fatal("early retry")
		}
		h.clock.Advance(time.Second)
		e.probeSnapshot(h.clock.Now())
		finish()
	}
	if attempts != 3 || e.pr(key).cleanup != nil || len(e.refGC.queues) != 0 {
		t.Fatal("successful retry did not retire cleanup")
	}
}
