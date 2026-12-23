package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestPerEndpointBreakerIsolatesHealthyProvidersAndPools(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/flaky"
	h.cfg.Pools = map[string]store.PoolConfig{
		"resilient": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/flaky", "p2/good"},
		},
	}
	h.cfg.Routes = []store.RouteConfig{
		{Name: "healthy-repo", Repos: []string{"good/*"}, Model: "p2/good"},
		{Name: "pooled-repo", Repos: []string{"pool/*"}, Model: "@resilient"},
	}

	// Alphabetical PR key order dispatches flaky/r1..r3 first under Concurrency=1.
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "flaky/r1", Owner: "flaky", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "flaky/r2", Owner: "flaky", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
				{Repo: "flaky/r3", Owner: "flaky", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
				{Repo: "flaky/r4", Owner: "flaky", RepoName: "r4", Pulls: []gh.Pull{openPull(4, "me", "h4")}},
				{Repo: "good/r1", Owner: "good", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h5")}},
				{Repo: "pool/r1", Owner: "pool", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h6")}},
			},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Trip p1/flaky breaker via flaky/r1..r3
	for range 3 {
		attempt := h.awaitStarted()
		h.finishAndWait(attempt.ID, ExecResult{
			Model: "p1/flaky",
			Err:   &llm.HTTPError{StatusCode: 503, Body: "upstream overloaded"},
		})
	}
	if h.engine.IsEndpointHealthy("p1/flaky") {
		t.Fatal("p1/flaky endpoint should be marked unhealthy while breaker is open")
	}
	if !h.engine.IsEndpointHealthy("p2/good") {
		t.Fatal("p2/good endpoint must remain healthy")
	}

	// flaky/r4 must now be held in breaker_open while good/r1 and pool/r1 dispatch immediately!
	startedRepos := map[string]bool{}
	for range 2 {
		att := h.awaitStarted()
		startedRepos[att.PR.FullName()] = true
		h.finishAndWait(att.ID, ExecResult{
			Model: "p2/good",
			Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head),
		})
	}
	if !startedRepos["good/r1"] || !startedRepos["pool/r1"] {
		t.Fatalf("expected good/r1 and pool/r1 to bypass p1/flaky breaker, started=%v", startedRepos)
	}
	h.expectNoStart()

	snap := h.engine.Snapshot()
	byPR := map[string]*PRView{}
	for _, pv := range snap.PRs {
		byPR[pv.Key.String()] = pv
	}
	if got := byPR["flaky/r4#4"]; got == nil || got.Reason != policy.ReasonBreakerOpen {
		t.Fatalf("flaky/r4#4 view = %+v, want breaker_open", got)
	}
}

func TestPoolImmediate429CooldownMarksEndpointUnhealthy(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Pools = map[string]store.PoolConfig{
		"daily": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/kimi", "p2/deepseek"},
		},
	}
	h.cfg.Model = "@daily"
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	att := h.awaitStarted()
	// Simulate pool failover reporting a single HTTP 429 on primary member p1/kimi.
	h.engine.RecordEndpointFailure("p1/kimi", &llm.HTTPError{StatusCode: 429, Body: "usage limit"})
	h.barrier()

	if h.engine.IsEndpointHealthy("p1/kimi") {
		t.Fatal("p1/kimi should be immediately unhealthy after single HTTP 429 failover")
	}
	if !h.engine.IsEndpointHealthy("p2/deepseek") {
		t.Fatal("p2/deepseek must remain healthy")
	}
	// Finish the attempt on the backup model.
	h.finishAndWait(att.ID, ExecResult{
		Model: "p2/deepseek",
		Draft: draftFor("o", "r1", 1, "h1"),
	})
	// Primary stays in cooldown until DefaultRateLimitCooldown elapses, then recovers.
	if h.engine.IsEndpointHealthy("p1/kimi") {
		t.Fatal("p1/kimi should remain in cooldown before expiry")
	}
	h.advance(policy.DefaultRateLimitCooldown)
	if !h.engine.IsEndpointHealthy("p1/kimi") {
		t.Fatal("p1/kimi should recover after 429 cooldown")
	}
}

func TestFinishAttemptDoesNotMisattributeOverflow429ToPrimary(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/primary"
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	att := h.awaitStarted()
	// Attempt fails with a joined error where p1/primary got 503 and overflow p2/overflow got 429.
	h.finishAndWait(att.ID, ExecResult{
		Model: "p1/primary",
		Err: errors.Join(
			&review.EndpointError{Endpoint: "p1/primary", Err: &llm.HTTPError{StatusCode: 503, Body: "overloaded"}},
			&review.EndpointError{Endpoint: "p2/overflow", Err: &llm.HTTPError{StatusCode: 429, Body: "rate limit"}},
		),
	})
	// Single 503 on primary must NOT trigger immediate 429 cooldown on p1/primary.
	if !h.engine.IsEndpointHealthy("p1/primary") {
		t.Fatal("p1/primary should remain healthy after single 503 when 429 came from overflow endpoint")
	}

	// Same-endpoint [503, 429] across directions must preserve the 429 and trigger immediate cooldown.
	h.advance(time.Minute + 2*time.Millisecond)
	att2 := h.awaitStarted()
	h.finishAndWait(att2.ID, ExecResult{
		Model: "p1/primary",
		Err: errors.Join(
			&review.EndpointError{Endpoint: "p1/primary", Err: &llm.HTTPError{StatusCode: 503, Body: "overloaded"}},
			&review.EndpointError{Endpoint: "p1/primary", Err: &llm.HTTPError{StatusCode: 429, Body: "rate limit"}},
		),
	})
	if h.engine.IsEndpointHealthy("p1/primary") {
		t.Fatal("p1/primary should enter immediate 429 cooldown when one direction returned 503 and another returned 429")
	}
}
