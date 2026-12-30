package engine

import (
	"net/http"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestHalfOpenPoolBindingMemberADoesNotBlockProbingMemberB(t *testing.T) {
	t.Run("two half-open pool members probe independently in parallel", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 3
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Watch.Limits.PerHour = 20
		h.cfg.Watch.Limits.PerDay = 100
		h.cfg.Pools = map[string]store.PoolConfig{
			"dual": {
				Strategy: store.PoolStrategyFailover,
				Models:   []string{"p1/halfopen-a", "p2/halfopen-b"},
			},
		}
		h.cfg.Model = "@dual"
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
				{Repo: "o/r3", Owner: "o", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
			},
		}}
		h.start()
		defer h.stop()

		for range 3 {
			h.engine.RecordEndpointFailure("p1/halfopen-a", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
			h.engine.RecordEndpointFailure("p2/halfopen-b", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
		}
		h.barrier()
		h.advance(5*time.Minute + time.Second)
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		// PR1 probes member A, PR2 probes member B concurrently; PR3 waits until one recovers.
		att1 := h.awaitStarted()
		att2 := h.awaitStarted()
		h.expectNoStart()

		keyA := h.engine.breakerKey("p1/halfopen-a")
		keyB := h.engine.breakerKey("p2/halfopen-b")
		if !h.engine.healthyKeyForAttempt(keyA, att1.ID) || h.engine.healthyKeyForAttempt(keyB, att1.ID) {
			t.Fatalf("att1 should own probe on A only, got A=%v B=%v",
				h.engine.healthyKeyForAttempt(keyA, att1.ID), h.engine.healthyKeyForAttempt(keyB, att1.ID))
		}
		if h.engine.healthyKeyForAttempt(keyA, att2.ID) || !h.engine.healthyKeyForAttempt(keyB, att2.ID) {
			t.Fatalf("att2 should own probe on B only, got A=%v B=%v",
				h.engine.healthyKeyForAttempt(keyA, att2.ID), h.engine.healthyKeyForAttempt(keyB, att2.ID))
		}

		h.finishAndWait(att1.ID, ExecResult{Model: "p1/halfopen-a", Draft: draftFor(att1.PR.Owner, att1.PR.Repo, att1.PR.Number, att1.Head)})
		att3 := h.awaitStarted()
		h.finishAndWait(att2.ID, ExecResult{Model: "p2/halfopen-b", Draft: draftFor(att2.PR.Owner, att2.PR.Repo, att2.PR.Number, att2.Head)})
		h.finishAndWait(att3.ID, ExecResult{Model: "p1/halfopen-a", Draft: draftFor(att3.PR.Owner, att3.PR.Repo, att3.PR.Number, att3.Head)})
	})

	t.Run("binding healthy member A leaves half-open member B free for another PR", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Watch.Limits.PerHour = 20
		h.cfg.Watch.Limits.PerDay = 100
		h.cfg.Pools = map[string]store.PoolConfig{
			"mixed": {
				Strategy: store.PoolStrategyFailover,
				Models:   []string{"p1/good", "p2/halfopen-b"},
			},
		}
		h.cfg.Model = "@mixed"
		h.cfg.Repos = []store.RepoConfig{
			{Name: "o/r1", Model: "@mixed"},
			{Name: "o/r2", Model: "p2/halfopen-b"},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
			},
		}}
		h.start()
		defer h.stop()

		for range 3 {
			h.engine.RecordEndpointFailure("p2/halfopen-b", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
		}
		h.barrier()
		h.advance(5*time.Minute + time.Second)
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		// o/r1 binds healthy p1/good without touching p2/halfopen-b, so o/r2 immediately probes p2/halfopen-b!
		att1 := h.awaitStarted()
		att2 := h.awaitStarted()
		h.finishAndWait(att1.ID, ExecResult{Model: "p1/good", Draft: draftFor(att1.PR.Owner, att1.PR.Repo, att1.PR.Number, att1.Head)})
		h.finishAndWait(att2.ID, ExecResult{Model: "p2/halfopen-b", Draft: draftFor(att2.PR.Owner, att2.PR.Repo, att2.PR.Number, att2.Head)})
	})
}

func TestEarlyValidatedTurnRecoveryWakesWaitingPRsBeforeProbeFinishes(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 3
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/flaky"
	h.watcher.results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
			{Repo: "o/r3", Owner: "o", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
		},
	}}
	h.start()
	defer h.stop()

	for range 3 {
		h.engine.RecordEndpointFailure("p1/flaky", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
	}
	h.barrier()
	h.advance(5*time.Minute + time.Second)
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Only PR1 starts as the half-open probe; PR2 and PR3 wait.
	probe := h.awaitStarted()
	h.expectNoStart()

	// Simulate runner binding home and completing its first live validated model turn
	// WHILE PR1 is still running (has not called finishAttempt yet!).
	probeCtx := h.exec.attemptCtx(probe.ID)
	gate := review.EndpointProbeFromContext(probeCtx)
	if gate == nil {
		t.Fatal("expected EndpointProbeGate in attempt execution context")
	}
	adm := gate.Admit("p1/flaky")
	if !adm.Allowed || !adm.Probing {
		t.Fatalf("expected active half-open probe admission, got %+v", adm)
	}
	rel, err := gate.AcquireTurn(probeCtx, "p1/flaky")
	if err != nil {
		t.Fatalf("AcquireTurn error: %v", err)
	}
	rel(true) // First validated turn succeeds!

	// Waiting PR2 and PR3 must wake and start IMMEDIATELY while PR1 is still in flight!
	woken1 := h.awaitStarted()
	woken2 := h.awaitStarted()

	h.finishAndWait(probe.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(probe.PR.Owner, probe.PR.Repo, probe.PR.Number, probe.Head)})
	h.finishAndWait(woken1.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(woken1.PR.Owner, woken1.PR.Repo, woken1.PR.Number, woken1.Head)})
	h.finishAndWait(woken2.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(woken2.PR.Owner, woken2.PR.Repo, woken2.PR.Number, woken2.Head)})
}

func TestEarlyValidatedRecoveryNeverClearsUnexpiredAuthoritativeDeadlineOrNewerGeneration(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 3
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/sched"
	h.watcher.results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
		},
	}}
	h.start()
	defer h.stop()

	// Record an authoritative 6-hour scheduled reset on p1/sched.
	now := h.clock.Now()
	resetAt := now.Add(6 * time.Hour)
	schedErr := &llm.HTTPError{
		StatusCode:    http.StatusTooManyRequests,
		RetryAfter:    6 * time.Hour,
		RetryAfterAt:  resetAt,
		ExplicitReset: true,
	}
	h.engine.recordEndpointLimit(h.engine.breakerKey("p1/sched"), schedErr)
	h.barrier()

	h.releasePoll()
	h.advance(2 * time.Millisecond)
	h.expectNoStart() // Both watched PRs wait behind authoritative 6h deadline.

	// Start a manual request on o/r1 at +1h (before resetAt) and simulate a validated turn.
	h.advance(time.Hour)
	pr1 := state.NewPRKey("o", "r1", 1)
	if _, err := h.engine.Request(h.ctx, pr1, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	schedGen := h.engine.breakers.Generation(h.engine.breakerKey("p1/sched"))
	// Direct validated turn during unexpired authoritative reset must NOT clear the breaker or wake o/r2!
	if h.engine.breakers.RecordValidatedTurnSuccess(h.engine.breakerKey("p1/sched"), schedGen, h.clock.Now()) {
		t.Fatal("validated turn must not clear unexpired authoritative deadline")
	}
	h.barrier()
	if h.engine.IsEndpointHealthy("p1/sched") {
		t.Fatal("p1/sched must remain closed until authoritative 6h reset")
	}
	h.expectNoStart()
	h.finishAndWait(manual.ID, ExecResult{Model: "p1/sched", Draft: draftFor(manual.PR.Owner, manual.PR.Repo, manual.PR.Number, manual.Head)})

	// Now test stale generation rejection: advance past resetAt so o/r2 starts as probe.
	h.advance(5*time.Hour + time.Second)
	probe := h.awaitStarted()
	probeCtx := h.exec.attemptCtx(probe.ID)
	gate := review.EndpointProbeFromContext(probeCtx)
	adm := gate.Admit("p1/sched")
	if !adm.Allowed || !adm.Probing {
		t.Fatalf("expected post-reset probe admission, got %+v", adm)
	}
	rel, err := gate.AcquireTurn(probeCtx, "p1/sched")
	if err != nil {
		t.Fatalf("AcquireTurn: %v", err)
	}

	// While probe turn is in flight, a newer 429 advances breaker generation.
	h.engine.recordEndpointLimit(h.engine.breakerKey("p1/sched"), &llm.HTTPError{
		StatusCode: http.StatusTooManyRequests,
		RetryAfter: 2 * time.Minute,
	})
	h.barrier()

	// Stale probe turn validates at older generation -> must NOT clear the newer 429 cooldown!
	rel(true)
	h.barrier()
	if h.engine.IsEndpointHealthy("p1/sched") {
		t.Fatal("stale-generation validated turn wiped out newer 429 breaker")
	}
	h.finishAndWait(probe.ID, ExecResult{Model: "p1/sched", Draft: draftFor(probe.PR.Owner, probe.PR.Repo, probe.PR.Number, probe.Head)})
}

func TestStaleProbeLeaseReleaseDoesNotClearNewerProbeInEngine(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 3
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/flaky"
	h.watcher.results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
		},
	}}
	h.start()
	defer h.stop()

	key := h.engine.breakerKey("p1/flaky")
	for range 3 {
		h.engine.RecordEndpointFailure("p1/flaky", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
	}
	h.barrier()
	h.advance(5*time.Minute + time.Second)
	oldAdm := h.engine.breakers.AdmitEndpoint(key, "stale-att", h.clock.Now())
	if !oldAdm.Allowed || !oldAdm.Lease.Valid() {
		t.Fatalf("expected old lease, got %+v", oldAdm)
	}

	// Failure advances generation and escalates cooldown to 10m; after 10m, PR1 claims the new probe.
	h.engine.RecordEndpointFailure("p1/flaky", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
	h.barrier()
	h.advance(10*time.Minute + time.Second)
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	probe := h.awaitStarted()
	h.expectNoStart()

	// Stale release from older generation must NOT release probe's lease or wake PR2!
	if h.engine.breakers.ReleaseProbeLease(oldAdm.Lease) {
		t.Fatal("stale probe lease release succeeded across generations")
	}
	h.barrier()
	h.expectNoStart()

	h.finishAndWait(probe.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(probe.PR.Owner, probe.PR.Repo, probe.PR.Number, probe.Head)})
	next := h.awaitStarted()
	h.finishAndWait(next.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(next.PR.Owner, next.PR.Repo, next.PR.Number, next.Head)})
}
