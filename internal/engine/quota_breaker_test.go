package engine

import (
	"net/http"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestLiveQuotaAndScheduledResetStopConcurrentPRsBeforeFirstFinishes(t *testing.T) {
	h := newHarness(t)
	h.clock.now = time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	h.cfg.Concurrency = 2
	h.cfg.Model = "p1/primary"
	h.cfg.Watch.Interval = "1m"
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	// Start with only PR #1 so PR #2 arrives while PR #1 is still executing.
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "h1")),
		pullResult("o/r", "o", "r", openPull(1, "me", "h1"), openPull(2, "me", "h2")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	att1 := h.awaitStarted()
	resetAt := h.clock.Now().Add(6 * time.Hour)
	schedErr := &llm.HTTPError{
		StatusCode:    http.StatusTooManyRequests,
		Body:          "usage exceeds frequency limit, will reset at " + resetAt.Format(time.DateTime) + " UTC",
		RetryAfter:    6 * time.Hour,
		RetryAfterAt:  resetAt,
		ExplicitReset: true,
	}

	// Simulate live reporting from worker inside PR #1 BEFORE PR #1 finishes.
	h.engine.recordEndpointLimit(h.engine.breakerKey("p1/primary"), schedErr)
	h.barrier()

	if got := h.engine.breakers.OpenUntil(h.engine.breakerKey("p1/primary"), h.clock.Now()); !got.Equal(resetAt) {
		t.Fatalf("live scheduled reset OpenUntil = %v, want %v", got, resetAt)
	}

	// Poll discovers PR #2 while PR #1 is still running: PR #2 must NOT start.
	h.advance(time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	h.expectNoStart()

	snap := h.engine.Snapshot()
	if !snap.BreakerOpenUntil.Equal(resetAt) {
		t.Fatalf("Snapshot.BreakerOpenUntil = %v, want %v", snap.BreakerOpenUntil, resetAt)
	}

	// When PR #1 finishes with ReportedLimitError, RetryNotBefore still persists
	// the full 6h scheduled reset and the live breaker is NOT double-counted.
	genBeforeFinish := h.engine.breakers.Generation(h.engine.breakerKey("p1/primary"))
	reported := &review.ReportedLimitError{Err: schedErr}
	view := h.finishAndWait(att1.ID, ExecResult{Model: "p1/primary", Err: reported})
	if view.Outcome != state.OutcomeFailed || view.ErrorClass != policy.ErrClassProviderTransient {
		t.Fatalf("attempt 1 finish = %+v, want failed/provider_transient", view)
	}
	if gotGen := h.engine.breakers.Generation(h.engine.breakerKey("p1/primary")); gotGen != genBeforeFinish {
		t.Fatalf("ReportedLimitError double-counted at finishAttempt: gen %d -> %d", genBeforeFinish, gotGen)
	}

	// Verify persisted RetryNotBefore survives restart reconstruction with a fresh BreakerSet.
	pr1Key := state.NewPRKey("o", "r", 1)
	var persistedSummary *policy.AttemptSummary
	h.barrier()
	if _, err := h.store.ScanAttempts(func(ev state.AttemptEvent) error {
		if ev.ID == att1.ID && ev.Ev == state.EvFinished {
			persistedSummary = &policy.AttemptSummary{
				ID:             ev.ID,
				Head:           ev.Head,
				Trigger:        policy.TriggerWatch,
				Outcome:        ev.Outcome,
				ErrorClass:     policy.ErrorClass(ev.ErrorClass),
				StartedAt:      h.clock.Now().Add(-time.Minute),
				FinishedAt:     ev.At,
				RetryNotBefore: ev.RetryNotBefore,
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if persistedSummary == nil || !persistedSummary.RetryNotBefore.Equal(resetAt) {
		t.Fatalf("persisted RetryNotBefore = %+v, want %v", persistedSummary, resetAt)
	}
	// Simulate restart 15m later (BreakerOpenUntil is zero in fresh process).
	restartIn := policy.Input{
		Now:      h.clock.Now().Add(15 * time.Minute),
		Settings: store.WatchSettings{Who: "all", Authors: []string{"OWNER"}, Debounce: time.Millisecond, MaxRetries: policy.MaxRetries},
		RepoName: "o/r",
		Me:       "me",
		Repo:     policy.RepoScope{Watched: true},
		Pull:     &policy.Observation{State: "open", Author: "me", AuthorAssociation: "OWNER", HeadSHA: "h1", HeadSeenAt: h.clock.Now().Add(-time.Hour)},
		Attempts: []policy.AttemptSummary{*persistedSummary},
	}
	d := policy.Decide(restartIn)
	if d.Action != policy.ActionWait || d.Reason != policy.ReasonRetryBackoff || !d.At.Equal(resetAt) {
		t.Fatalf("restart Decide did not reconstruct 6h wait for %s: %+v", pr1Key, d)
	}
}

func TestStaleSuccessGenerationGuardPreservesNewlyOpenedBreaker(t *testing.T) {
	h := newHarness(t)
	h.clock.now = time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)
	h.cfg.Concurrency = 2
	h.cfg.Model = "p1/primary"
	h.cfg.Watch.Interval = "1m"
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r",
			openPull(1, "me", "h1"),
			openPull(2, "me", "h2"),
			openPull(3, "me", "h3"),
		),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// PR A and PR B both start concurrently at generation 0.
	attA := h.awaitStarted()
	attB := h.awaitStarted()
	h.expectNoStart() // concurrency=2 holds PR C

	// While PR A is still in flight, PR B hits live 403 balance exhaustion.
	quotaErr := &llm.HTTPError{
		StatusCode: http.StatusForbidden,
		Body:       `{"error":{"type":"permission_error","code":"billing_error","message":"Insufficient user balance"}}`,
	}
	h.engine.recordEndpointLimit(h.engine.breakerKey("p1/primary"), quotaErr)
	h.barrier()

	wantUntil := h.clock.Now().Add(policy.DefaultQuotaCooldown)
	if got := h.engine.breakers.OpenUntil(h.engine.breakerKey("p1/primary"), h.clock.Now()); !got.Equal(wantUntil) {
		t.Fatalf("breaker OpenUntil = %v, want %v", got, wantUntil)
	}

	// PR A (admitted before the outage, at generation 0) finishes cleanly.
	h.finishAndWait(attA.ID, ExecResult{
		Model: "p1/primary",
		Draft: draftFor(attA.PR.Owner, attA.PR.Repo, attA.PR.Number, attA.Head),
	})

	// Stale success from PR A must NOT clear the newly opened breaker or dispatch PR C.
	if got := h.engine.breakers.OpenUntil(h.engine.breakerKey("p1/primary"), h.clock.Now()); !got.Equal(wantUntil) {
		t.Fatalf("stale success wiped out breaker: OpenUntil = %v, want %v", got, wantUntil)
	}
	h.expectNoStart()

	// Finish PR B with ReportedLimitError; breaker remains open until wantUntil.
	h.finishAndWait(attB.ID, ExecResult{
		Model: "p1/primary",
		Err:   &review.ReportedLimitError{Err: quotaErr},
	})
	h.expectNoStart()

	// After 20m quota cooldown expires, PR C starts as the half-open probe.
	h.advance(policy.DefaultQuotaCooldown + time.Second)
	attC := h.awaitStarted()
	h.finishAndWait(attC.ID, ExecResult{
		Model: "p1/primary",
		Draft: draftFor(attC.PR.Owner, attC.PR.Repo, attC.PR.Number, attC.Head),
	})
	if !h.engine.IsEndpointHealthy("p1/primary") {
		t.Fatal("same-generation probe success after cooldown should close breaker")
	}
}

func TestScheduledResetInPoolKeepsHealthyBackupImmediatelyEligible(t *testing.T) {
	h := newHarness(t)
	h.clock.now = time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)
	h.cfg.Concurrency = 2
	h.cfg.Pools = map[string]store.PoolConfig{
		"daily": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/limited", "p2/healthy"},
		},
	}
	h.cfg.Model = "@daily"
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "h1"), openPull(2, "me", "h2")),
	}
	h.start()
	defer h.stop()

	// Put p1/limited on a 6-hour explicit scheduled reset before PRs arrive.
	resetAt := h.clock.Now().Add(6 * time.Hour)
	schedErr := &llm.HTTPError{
		StatusCode:    http.StatusTooManyRequests,
		RetryAfter:    6 * time.Hour,
		RetryAfterAt:  resetAt,
		ExplicitReset: true,
	}
	h.engine.recordEndpointLimit(h.engine.breakerKey("p1/limited"), schedErr)
	h.barrier()

	if got := h.engine.breakers.OpenUntil(h.engine.breakerKey("p1/limited"), h.clock.Now()); !got.Equal(resetAt) {
		t.Fatalf("p1/limited OpenUntil = %v, want %v", got, resetAt)
	}
	if !h.engine.IsEndpointHealthy("p2/healthy") {
		t.Fatal("p2/healthy must remain healthy")
	}

	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Both PRs dispatch immediately because p2/healthy is available.
	att1 := h.awaitStarted()
	att2 := h.awaitStarted()
	h.finishAndWait(att1.ID, ExecResult{Model: "p2/healthy", Draft: draftFor(att1.PR.Owner, att1.PR.Repo, att1.PR.Number, att1.Head)})
	h.finishAndWait(att2.ID, ExecResult{Model: "p2/healthy", Draft: draftFor(att2.PR.Owner, att2.PR.Repo, att2.PR.Number, att2.Head)})

	// Primary stays cooled down for the full 6h; backup stays healthy.
	if got := h.engine.breakers.OpenUntil(h.engine.breakerKey("p1/limited"), h.clock.Now()); !got.Equal(resetAt) {
		t.Fatalf("p1/limited OpenUntil changed after backup completions: %v", got)
	}
}
