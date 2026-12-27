package engine

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
)

// The same fingerprint already has a survey and plan from another request.
// Interrupt the fresh request twice before review.Run, then once after it
// has saved work of its own. Only the latter checkpoints may be reused.
func TestFreshHandoffBeforeAndAfterCheckpoint(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.JobTimeout = "8m"
	dir, checkpoints := t.TempDir(), review.NewCheckpointStore(t.TempDir())
	newReview := func() *handoffReview {
		return &handoffReview{dir: dir, checkpoints: checkpoints, started: make(chan Attempt, 2), direction: make(chan struct{})}
	}
	waitDirection := func(x *handoffReview) {
		t.Helper()
		select {
		case <-x.direction:
		case <-time.After(5 * time.Second):
			t.Fatal("review did not reach its first direction")
		}
	}
	old := newReview()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan ExecResult, 1)
	go func() { done <- old.Run(ctx, h.cfg, Attempt{}, nil) }()
	waitDirection(old)
	cancel()
	if res := <-done; res.Err == nil || old.surveys.Load() != 1 || old.plans.Load() != 1 {
		t.Fatalf("failed to seed interrupted review: %v", res.Err)
	}

	h.start()
	defer h.stop()
	h.releasePoll()
	if err := h.engine.SetPaused(h.ctx, true); err != nil {
		t.Fatal(err)
	}
	key := state.NewPRKey("o", "r", 1)
	params := state.ReviewParams{Model: "provider/m", Fresh: true, Full: true}
	if _, err := h.engine.Request(h.ctx, key, params, "cli"); err != nil {
		t.Fatal(err)
	}
	request := h.book.Request(key)
	if request == nil || request.ID == "" {
		t.Fatal("missing durable request")
	}
	interruptSetup := func(h *harness, wantFresh bool) {
		t.Helper()
		a := h.awaitStarted()
		if a.RequestID != request.ID || a.Retry != 0 || a.Params.Fresh != wantFresh {
			t.Errorf("setup attempt %s: request=%s retry=%d fresh=%t, want fresh=%t", a.ID, a.RequestID, a.Retry, a.Params.Fresh, wantFresh)
		}
		if wantFresh {
			// Two intentional transfers before the first save must not
			// exhaust the fresh request's failed-attempt allowance.
			h.advance(6 * time.Minute)
		}
		if err := h.engine.BeginHandoff(h.ctx); err != nil {
			t.Fatal(err)
		}
		h.exec.waitCanceled(t, a.ID)
		h.exec.finish(a.ID, ExecResult{Err: context.Canceled})
		h.stop()
		if pending := h.book.Request(key); pending == nil || pending.ID != request.ID {
			t.Fatalf("handoff consumed the manual request: %+v", pending)
		}
	}
	interruptSetup(h, true)
	second := reopenHandoff(t, h)
	second.start()
	defer second.stop()
	interruptSetup(second, true)

	x := newReview()
	active := reopenHandoff(t, second)
	active.engine.executor = x
	active.start()
	defer active.stop()
	waitDirection(x)
	first := <-x.started
	if first.RequestID != request.ID || first.Params != params || x.surveys.Load() != 1 || x.plans.Load() != 1 {
		t.Errorf("adopted old progress: fresh=%t survey=%d plan=%d", first.Params.Fresh, x.surveys.Load(), x.plans.Load())
	}
	if err := active.engine.BeginHandoff(active.ctx); err != nil {
		t.Fatal(err)
	}
	active.stop()

	// A later interruption in setup must not re-arm a consumed --fresh.
	later := reopenHandoff(t, active)
	later.start()
	defer later.stop()
	interruptSetup(later, false)
	last := reopenHandoff(t, later)
	last.engine.executor = x
	last.start()
	defer last.stop()
	select {
	case a := <-x.started:
		if v := last.waitFinish(a.ID); a.RequestID != request.ID || a.Params.Fresh || v.Outcome != state.OutcomeSucceeded {
			t.Fatalf("unexpected final attempt: %+v, outcome=%s", a, v.Outcome)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no final attempt")
	}
	if last.book.Request(key) != nil || x.surveys.Load() != 1 || x.plans.Load() != 1 || x.reviews.Load() != 2 {
		t.Fatalf("lost current progress: survey=%d plan=%d review=%d", x.surveys.Load(), x.plans.Load(), x.reviews.Load())
	}
}
