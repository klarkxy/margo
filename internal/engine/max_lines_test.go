package engine

import (
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func tooLargeResult() ExecResult {
	return ExecResult{Err: fmt.Errorf("%w: 13000 lines, over the 5000 line limit", runner.ErrTooLarge)}
}

func TestRequestMaxLinesFollowsTriggerAndLayers(t *testing.T) {
	cfg := store.Config{MaxLines: 5000, Repos: []store.RepoConfig{{Name: "o/r", MaxLines: 800}, {Name: "o/s"}}}
	if got := requestMaxLines(cfg, Attempt{PR: state.NewPRKey("o", "r", 1), Trigger: policy.TriggerWatch}); got != 800 {
		t.Fatalf("repo override = %d, want 800", got)
	}
	if got := requestMaxLines(cfg, Attempt{PR: state.NewPRKey("o", "s", 2), Trigger: policy.TriggerWatch}); got != 5000 {
		t.Fatalf("global = %d, want 5000", got)
	}
	for _, a := range []Attempt{
		{PR: state.NewPRKey("o", "r", 1), Trigger: policy.TriggerBatchRetry},
		{PR: state.NewPRKey("o", "r", 1), Trigger: policy.TriggerManual, ExpectedHead: "abc"},
		{PR: state.NewPRKey("o", "r", 1), Trigger: policy.TriggerManual, cliRetry: true},
	} {
		if got := requestMaxLines(cfg, a); got != 800 {
			t.Fatalf("retry %s bypassed repository limit: %d", a.Trigger, got)
		}
		a.PR = state.NewPRKey("o", "s", 2)
		if got := requestMaxLines(cfg, a); got != 5000 {
			t.Fatalf("retry %s bypassed global limit: %d", a.Trigger, got)
		}
	}
	if got := requestMaxLines(cfg, Attempt{PR: state.NewPRKey("o", "r", 1), Trigger: policy.TriggerManual}); got != 0 {
		t.Fatalf("manual = %d, want 0", got)
	}
}

func TestTooLargeWatchAttemptIsNotRetriedOnSameHead(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
		pullResult("o/r", "o", "r", openPull(1, "me", "bbb222")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	if first.Trigger != policy.TriggerWatch {
		t.Fatalf("first trigger = %q", first.Trigger)
	}
	view := h.finishAndWait(first.ID, tooLargeResult())
	if view.Outcome != state.OutcomeFailed || view.ErrorClass != policy.ErrClassTooLarge {
		t.Fatalf("outcome=%q class=%q", view.Outcome, view.ErrorClass)
	}
	if policy.Transient(view.ErrorClass) {
		t.Fatal("too_large must not be transient")
	}

	h.advance(10 * time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	h.expectNoStart()

	h.advance(10 * time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	second := h.awaitStarted()
	if second.Head != "bbb222" || second.Trigger != policy.TriggerWatch {
		t.Fatalf("a new head was not judged again: %+v", second)
	}
	h.exec.finish(second.ID, ExecResult{Draft: draftFor("o", "r", 1, "bbb222")})
	h.barrier()
}

func TestManualAttemptIgnoresLineLimit(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.MaxLines = 5000
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	h.finishAndWait(first.ID, tooLargeResult())

	key := state.NewPRKey("o", "r", 1)
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual {
		t.Fatalf("manual trigger = %q", manual.Trigger)
	}
	if got := requestMaxLines(h.cfg, manual); got != 0 {
		t.Fatalf("manual request carried a limit: %d", got)
	}
	h.exec.finish(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	h.barrier()
}
