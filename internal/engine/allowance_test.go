package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestAllowanceStopsWatchAndManualRetriesButAllowsNewRequests(t *testing.T) {
	const model = "up/limited"
	h := newHarness(t)
	h.clock.now = time.Date(2026, 12, 26, 21, 10, 0, 0, time.UTC)
	h.cfg.Concurrency = 1
	h.cfg.Model = model
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "one"), openPull(2, "me", "two"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	first := h.awaitStarted()
	reset := time.Date(2027, 1, 2, 2, 52, 0, 0, time.UTC)
	quota := &llm.HTTPError{
		StatusCode:   429,
		Body:         "usage_limit_reached: The usage limit has been reached",
		RetryAfter:   reset.Sub(h.clock.now),
		RetryAfterAt: reset,
	}
	checkFailure := func(a Attempt) {
		t.Helper()
		view := h.finishAndWait(a.ID, ExecResult{Model: model, Err: quota})
		if view.Outcome != state.OutcomeFailed || view.ErrorClass != policy.ErrClassProviderQuota {
			t.Fatalf("failure = %+v", view)
		}
		h.barrier()
		snap := h.engine.Snapshot()
		if len(snap.BreakerDetails) != 1 || snap.BreakerDetails[0].Model != model || snap.BreakerDetails[0].PR != a.PR.String() || snap.BreakerDetails[0].HTTPStatus != 429 || snap.BreakerDetails[0].Reason != "provider_quota" {
			t.Fatalf("wrong breaker details: %+v", snap.BreakerDetails)
		}
		if !snap.BreakerOpenUntil.Equal(reset) || len(snap.PRs) != 2 || !h.engine.IsEndpointHealthy("up/other") {
			t.Fatalf("wrong endpoint cooldown: %+v", snap)
		}
		for _, pr := range snap.PRs {
			if pr.Key == first.PR {
				if pr.Reason != policy.ReasonFailed || pr.Request != nil {
					t.Fatalf("failed attempt should be terminal: %+v", pr)
				}
			} else if pr.Reason != policy.ReasonBreakerOpen || !pr.At.Equal(reset) {
				t.Fatalf("other watch should wait for reset: %+v", pr)
			}
		}
		h.advance(8 * time.Minute)
		h.expectNoStart()
	}
	checkFailure(first)
	request := func() Attempt {
		t.Helper()
		params := state.ReviewParams{Model: model, Fresh: true}
		if _, err := h.engine.Request(h.ctx, first.PR, params, "cli"); err != nil {
			t.Fatal(err)
		}
		a := h.awaitStarted()
		if a.Trigger != policy.TriggerManual || a.Retry != 0 || !a.Priority || a.PR != first.PR || a.Params != params {
			t.Fatalf("manual intent lost: %+v", a)
		}
		return a
	}
	checkFailure(request())
	probe := request()
	h.finishAndWait(probe.ID, ExecResult{Model: model, Draft: draftFor("o", "r", probe.PR.Number, probe.Head)})
	next := h.awaitStarted()
	if next.Trigger != policy.TriggerWatch || next.PR == first.PR || next.Retry != 0 || !h.engine.IsEndpointHealthy(model) {
		t.Fatalf("successful manual request did not release other watch: %+v", next)
	}
	h.finishAndWait(next.ID, ExecResult{Model: model, Draft: draftFor("o", "r", next.PR.Number, next.Head)})
}
