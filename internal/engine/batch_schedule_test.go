package engine

import (
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestBatchRetryPacesPendingPreflights(t *testing.T) {
	q := newPrepareQueue(t, nil, false)
	q.online.Store(true)
	e := q.engine
	if err := e.call(q.ctx, func() error {
		e.cfg.Watch.AutoPost = true
		for n := 1; n <= 3; n++ {
			k := state.NewPRKey("o", fmt.Sprintf("r%d", n), n)
			id := fmt.Sprintf("failed%d", n)
			e.indexPreflightFailure(e.pr(k), state.AttemptEvent{ID: id, At: q.clock.Now(), PR: k.String(), Head: "abc", Outcome: state.OutcomeFailed, Trigger: "manual"})
			if err := e.book.SetRequest(k, state.Request{ID: fmt.Sprintf("request%d", n), Via: "batch_retry", RequestedAt: q.clock.Now(), Head: "abc", BatchAttemptID: id, BatchAccount: "me"}); err != nil {
				return err
			}
		}
		e.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 3; n++ {
		a := q.awaitStarted()
		if a.Preflight == nil || a.Preflight.HeadSHA != "abc" || a.ExpectedHead != "abc" || a.Trigger != policy.TriggerBatchRetry || a.Params.Fresh {
			t.Fatalf("unexpected batch attempt %+v", a)
		}
		v := q.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", a.PR.Repo, a.PR.Number, "abc")})
		if v.DraftID == "" {
			t.Fatalf("expected draft: %+v", v)
		}
		select {
		case id := <-q.publisher.posts:
			if id != v.DraftID {
				t.Fatalf("published %q, want %q", id, v.DraftID)
			}
		case <-time.After(time.Second):
			t.Fatalf("expected auto-post for batch retry %s", v.DraftID)
		}
		q.advance(5*time.Second - time.Millisecond)
		if got := q.recovered.Load(); got != int32(n) {
			t.Fatalf("after %d starts got %d detail reads", n, got)
		}
		q.advance(time.Millisecond)
	}
}

func TestBatchRetryDiscardsChangedHeadBeforeStart(t *testing.T) {
	q := newPrepareQueue(t, nil, false)
	e := q.engine
	key := state.NewPRKey("o", "healthy", 1)
	if err := e.call(q.ctx, func() error {
		e.indexPreflightFailure(e.pr(key), state.AttemptEvent{ID: "failure", At: q.clock.Now(), PR: key.String(), Head: "old", Outcome: state.OutcomeFailed, Trigger: "manual"})
		if err := e.book.SetRequest(key, state.Request{ID: "request", Via: "batch_retry", RequestedAt: q.clock.Now(), Head: "old", BatchAttemptID: "failure", BatchAccount: "me"}); err != nil {
			return err
		}
		e.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cleared, err := callActor(e, q.ctx, func() (bool, error) { return e.book.Request(key) == nil, nil })
		if err != nil {
			t.Fatal(err)
		}
		if cleared {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stale request still pending")
		}
		time.Sleep(time.Millisecond)
	}
	if q.healthy.Load() != 1 {
		t.Fatalf("expected a live read, got %d", q.healthy.Load())
	}
	q.expectNoStart()
}
