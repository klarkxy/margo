package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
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
