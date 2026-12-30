package engine

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestDiscoveryFiltersSupersededProbeBeforeRead(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "24h"
	key := state.NewPRKey("o", "r", 1)
	other := state.NewPRKey("o", "r", 2)
	pw := h.verifyClosed(key)
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "old"), openPull(2, "me", "other")),
		pullResult("o/r", "o", "r"),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(10 * time.Minute)
	h.awaitPollStarted()
	if err := h.injectOpenPull(key, openPull(1, "me", "new")); err != nil {
		t.Fatal(err)
	}
	h.watcher.release <- struct{}{}
	select {
	case <-h.watcher.recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("poll not applied")
	}
	h.barrier()
	pv, ok := findPRView(h.engine.Snapshot(), key)
	if !ok || pv.Head != "new" || pv.VerificationPending {
		t.Fatalf("stale probe replaced current observation: %+v", pv)
	}
	h.expectNoStart()
	pw.probeMu.Lock()
	defer pw.probeMu.Unlock()
	if len(pw.probeCalls) != 1 || len(pw.probeCalls[0]) != 1 || pw.probeCalls[0][0] != other {
		t.Fatalf("expected only PR 2 to need a read, got %v", pw.probeCalls)
	}
}

func TestDiscoveryCoalescesWakesDuringPoll(t *testing.T) {
	h := newHarness(t)
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	if err := h.engine.call(h.ctx, func() error {
		for range 100 {
			h.engine.kickPoll(h.engine.bgCtx)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.barrier()
	if got := h.watcher.pollsCount(); got != 1 {
		t.Fatalf("overlapping polls: %d", got)
	}
	h.watcher.release <- struct{}{}
	select {
	case <-h.watcher.recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("initial poll not applied")
	}
	h.releasePoll()
	h.advance(time.Minute)
	if got := h.watcher.pollsCount(); got != 2 {
		t.Fatalf("expected a single follow-up poll, got %d total polls", got)
	}
	h.expectNoStart()
}

func TestIncompletePollReconcilesRunningAndQueuedReviews(t *testing.T) {
	for _, closeRunning := range []bool{false, true} {
		name := "skipped"
		if closeRunning {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Concurrency = 1
			h.cfg.Watch.Debounce = "1ms"
			next := pullResult("o/r", "o", "r")
			if closeRunning {
				next.Repos[0].Err = context.DeadlineExceeded
			} else {
				next.Repos[0].Skipped = true
			}
			idle := openPull(1, "me", "idle")
			idle.Draft = true
			h.watcher.results = []watch.Result{
				pullResult("o/r", "o", "r", idle, openPull(2, "me", "old2"), openPull(3, "me", "old3")),
				next,
			}
			pw := h.verifyClosed(state.NewPRKey("o", "r", 1))
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(2 * time.Millisecond)
			first := h.awaitStarted()
			queued := state.NewPRKey("o", "r", 5-first.PR.Number)
			closed, updated := queued, first.PR
			want := state.OutcomeSuperseded
			if closeRunning {
				closed, updated = first.PR, queued
				want = state.OutcomeStopped
			}
			pw.probeMu.Lock()
			pw.probed[closed] = closedProbe(closed)
			pw.probed[updated] = watch.ProbedPR{State: watch.ProbeOpen, Pull: openPull(updated.Number, "me", "new")}
			pw.probeMu.Unlock()
			h.advance(10 * time.Minute)
			h.releasePoll()
			pw.probeMu.Lock()
			calls := pw.probeCalls
			pw.probeMu.Unlock()
			if len(calls) != 1 || !slices.Equal(calls[0], []state.PRKey{first.PR, queued}) {
				t.Fatalf("expected running then queued, got %v", calls)
			}
			h.exec.waitCanceled(t, first.ID)
			if v, ok := findPRView(h.engine.Snapshot(), closed); !ok || v.State != "closed" {
				t.Fatalf("closure not applied: %+v", v)
			}
			if v := h.finishAndWait(first.ID, ExecResult{Err: context.Canceled}); v.Outcome != want {
				t.Fatalf("outcome = %v, want %v", v.Outcome, want)
			}
			h.advance(2 * time.Millisecond)
			second := h.awaitStarted()
			if second.PR != updated || second.Head != "new" {
				t.Fatalf("started obsolete review: %+v", second)
			}
			h.finishAndWait(second.ID, ExecResult{Draft: draftFor("o", "r", updated.Number, "new")})
			h.expectNoStart()
		})
	}
}

func TestIncompletePollRetriesUnconfirmedReviews(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	next := watch.Result{Me: "me", Watched: map[string]bool{"o/r": true}}
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "a"), openPull(2, "me", "b")),
		next, next,
	}
	pw := &probingFakeWatcher{fakeWatcher: h.watcher, probed: make(map[state.PRKey]watch.ProbedPR)}
	h.engine.watcher = pw
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	queued := state.NewPRKey("o", "r", 3-first.PR.Number)
	pw.probeMu.Lock()
	pw.probed[first.PR] = watch.ProbedPR{State: watch.ProbeUnknown, Reason: "timeout"}
	// The queued PR gets no result, as when the probe budget runs out.
	pw.probeMu.Unlock()
	h.advance(10 * time.Minute)
	h.releasePoll()
	for _, key := range []state.PRKey{first.PR, queued} {
		if v, ok := findPRView(h.engine.Snapshot(), key); !ok || !v.VerificationPending || v.State != "open" {
			t.Fatalf("unconfirmed review: %+v", v)
		}
	}
	if err := h.engine.call(h.ctx, func() error {
		if r := h.engine.prs[first.PR].running; r == nil || r.cause != "" {
			return errors.New("unconfirmed read canceled the review")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pw.probeMu.Lock()
	pw.probed[first.PR] = closedProbe(first.PR)
	pw.probed[queued] = closedProbe(queued)
	pw.probeMu.Unlock()
	h.advance(10 * time.Minute)
	h.releasePoll()
	h.exec.waitCanceled(t, first.ID)
	h.finishAndWait(first.ID, ExecResult{Err: context.Canceled})
	if v, ok := findPRView(h.engine.Snapshot(), queued); !ok || v.State != "closed" {
		t.Fatalf("queued review was not rechecked: %+v", v)
	}
	h.expectNoStart()
}

func TestIncompletePollPreservesQueuedRetryWhenReadyClearedDuringScan(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "a"), openPull(2, "me", "b")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	queued := state.NewPRKey("o", "r", 3-first.PR.Number)

	incomplete := watch.Result{Me: "me", Watched: map[string]bool{"o/r": true}}
	if err := h.engine.call(h.ctx, func() error {
		candidates, versions := h.engine.probeSnapshot(h.clock.Now())
		// Simulate a shared read backoff clearing pr.ready while the list scan is in flight.
		h.engine.prs[queued].ready = false
		missing := missingPulls(incomplete, candidates)
		approved := h.engine.planProbes(missing, versions, incomplete)
		if !slices.Contains(approved, queued) {
			return errors.New("queued PR was not approved for probe")
		}
		pr := h.engine.prs[queued]
		if pr.explicitProbeSeq == 0 || pr.explicitProbeSeq != pr.observationSeq {
			return errors.New("explicitProbeSeq not preserved when ready cleared during scan")
		}
		// Next incomplete poll snapshot must still treat it as an explicit candidate.
		nextCandidates, _ := h.engine.probeSnapshot(h.clock.Now())
		nextMissing := missingPulls(incomplete, nextCandidates)
		found := false
		for _, c := range nextMissing {
			if c.key == queued {
				found = true
				break
			}
		}
		if !found {
			return errors.New("queued PR lost retry eligibility on next incomplete poll")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.finishAndWait(first.ID, ExecResult{Draft: draftFor("o", "r", first.PR.Number, first.Head)})
}

func TestProbeInvalidOpenHeadReportsInvalidState(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	incomplete := watch.Result{Me: "me", Watched: map[string]bool{"o/r": true}}
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "abc")),
		incomplete,
	}
	pw := &probingFakeWatcher{fakeWatcher: h.watcher, probed: make(map[state.PRKey]watch.ProbedPR)}
	h.engine.watcher = pw
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	pw.probeMu.Lock()
	pw.probed[first.PR] = watch.ProbedPR{
		State:  watch.ProbeOpen,
		Reason: "confirmed_open",
		Pull:   openPull(1, "me", "abc def"),
	}
	pw.probeMu.Unlock()
	h.advance(10 * time.Minute)
	h.releasePoll()
	if v, ok := findPRView(h.engine.Snapshot(), first.PR); !ok || !v.VerificationPending || v.VerificationReason != "invalid_state" {
		t.Fatalf("invalid open head view = %+v, want verification_pending=true reason=invalid_state", v)
	}
	h.finishAndWait(first.ID, ExecResult{Draft: draftFor("o", "r", first.PR.Number, first.Head)})
}

func TestRunningReviewCompletionDoesNotDropInFlightCloseProbe(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "abc")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	if err := h.engine.call(h.ctx, func() error {
		h.engine.prs[first.PR].awaitVerification("awaiting_probe")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	staleOpen := openPull(1, "me", "abc")
	h.finishAndWait(first.ID, ExecResult{
		Draft: draftFor("o", "r", first.PR.Number, first.Head),
		Pull:  &staleOpen,
	})
	if v, ok := findPRView(h.engine.Snapshot(), first.PR); !ok || !v.VerificationPending {
		t.Fatalf("stale pre-review pull cleared verificationPending: %+v", v)
	}
}
