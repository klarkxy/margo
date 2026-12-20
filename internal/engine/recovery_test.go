package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestRestartStaggersInterruptedRetries(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	now := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: "0000000000001aaaa", At: now, PR: "o/r#1", Head: "aaa111", Trigger: "watch", Retry: 2},
		{Ev: state.EvStarted, ID: "0000000000002bbbb", At: now, PR: "o/r#2", Head: "bbb222", Trigger: "watch", Retry: 2},
	} {
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"), openPull(2, "me", "bbb222"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	h.barrier()
	if got := h.engine.Snapshot().Running; got != 1 {
		t.Fatalf("running after recovery = %d, want one", got)
	}
	h.advance(time.Second)
	second := h.awaitStarted()
	if first.PR == second.PR || first.Retry != 2 || second.Retry != 2 {
		t.Fatalf("recovered attempts = %+v, %+v", first, second)
	}
	for _, a := range []Attempt{first, second} {
		h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", a.PR.Number, a.Head)})
	}
}

func TestRestartPreservesRetryDeadline(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	now := h.clock.Now()
	const id = "0000000000001aaaa"
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: now.Add(-time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch", Retry: 1},
		{Ev: state.EvFinished, ID: id, At: now, Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassProviderTransient)},
	} {
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(policy.Backoff(2) - time.Millisecond)
	if got := h.engine.Snapshot().Running; got != 0 {
		t.Fatalf("running before retry deadline = %d", got)
	}
	h.advance(time.Millisecond)
	a := h.awaitStarted()
	if a.Retry != 2 {
		t.Fatalf("retry = %d, want 2", a.Retry)
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
}
