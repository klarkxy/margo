package engine

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestFaultResponseSoftDegradePoolStatesAndScopedSwitch(t *testing.T) {
	t.Run("F03_soft_degrade_stops_new_PR_expansion_allows_in_flight_and_wakes_on_expiry", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 4
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "a/r1", Owner: "a", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "a/r2", Owner: "a", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
				{Repo: "a/r3", Owner: "a", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
			},
		}}
		h.start()
		defer h.stop()
		h.barrier()

		// Start only r1 first by pausing before adding r2/r3, or simpler: trigger soft degradation
		// after r1 starts while r2 is waiting on debounce.
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "a/r1", Owner: "a", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}}},
		}}
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		att1 := h.awaitStarted()
		// Two independent role soft failures on p1/model-a enter 30s soft degradation!
		keyA := h.engine.breakerKey("p1/model-a")
		err503 := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable}
		now := h.clock.Now()
		h.engine.breakers.RecordSoftSignal(keyA, "att1:d1", "ev-1", err503, now)
		h.engine.breakers.RecordSoftSignal(keyA, "att1:d2", "ev-2", err503, now.Add(time.Second))
		h.barrier()

		// Now PR a/r2 arrives while a/r1 is still in-flight on degraded p1/model-a.
		if err := h.engine.call(h.ctx, func() error {
			h.engine.observeOpenPull(state.NewPRKey("a", "r2", 2), openPull(2, "me", "h2"), h.clock.Now())
			h.engine.decideAndDispatch(nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		h.advance(2 * time.Millisecond)
		// a/r2 must NOT start while p1/model-a is soft-degraded with att1 in-flight!
		h.expectNoStart()
		k2 := state.NewPRKey("a", "r2", 2)
		v2 := viewByKey(h.engine.Snapshot(), k2)
		if v2 == nil || v2.Dispatch == nil || v2.Dispatch.WaitReason != WaitReasonModelDegraded {
			t.Fatalf("a/r2#2 dispatch = %+v, want wait_reason=%q", v2, WaitReasonModelDegraded)
		}

		// Advancing 31s expires soft degradation -> a/r2 wakes automatically via timer!
		h.advance(31 * time.Second)
		att2 := h.awaitStarted()
		if att2.PR != k2 {
			t.Fatalf("expected %s to wake on soft-degrade expiry, got %s", k2, att2.PR)
		}
		h.finishAndWait(att1.ID, ExecResult{Model: "p1/model-a", Draft: draftFor("a", "r1", 1, "h1")})
		h.finishAndWait(att2.ID, ExecResult{Model: "p1/model-a", Draft: draftFor("a", "r2", 2, "h2")})
	})

	t.Run("F05_mixed_pool_A_open_B_full_shows_B_capacity_and_A_open_not_full_breaker", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 4
		h.cfg.WorkerConcurrency = 10
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.cfg.Pools = map[string]store.PoolConfig{
			"ab": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/model-a", "p2/model-b"}},
		}
		h.cfg.Models = map[string]store.ModelSettings{
			"p2/model-b": {MaxPRConcurrency: 1},
		}
		h.cfg.Routes = []store.RouteConfig{
			{Name: "pool-ab", Repos: []string{"pool/*"}, Action: store.RouteActionReview, Model: "@ab"},
			{Name: "only-b", Repos: []string{"b/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
			{Name: "only-a", Action: store.RouteActionReview},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "a/r1", Owner: "a", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "ha1")}},
				{Repo: "b/r1", Owner: "b", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "hb1")}},
				{Repo: "pool/r1", Owner: "pool", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "hp1")}},
			},
		}}
		h.start()
		defer h.stop()
		h.barrier()

		// Open p1/model-a breaker before poll releases.
		for range 3 {
			h.engine.RecordEndpointFailure("p1/model-a", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
		}
		h.barrier()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		// b/r1 takes p2/model-b's 1 PR slot!
		attB := h.awaitStarted()
		if attB.PR != state.NewPRKey("b", "r1", 1) {
			t.Fatalf("expected b/r1#1 to take B slot, got %s", attB.PR)
		}
		h.expectNoStart()

		snap := h.engine.Snapshot()
		// a/r1#1 (only A) waits with breaker_open.
		av := viewByKey(snap, state.NewPRKey("a", "r1", 1))
		if av == nil || av.Reason != policy.ReasonBreakerOpen {
			t.Fatalf("only-A view = %+v, want breaker_open", av)
		}
		// pool/r1#1 ([A open, B healthy & full]) must NOT show ActionWait/breaker_open;
		// it must show ActionRun with dispatch.wait_reason == model_pr_capacity and extra_reasons containing breaker_open!
		pv := viewByKey(snap, state.NewPRKey("pool", "r1", 1))
		if pv == nil || pv.Dispatch == nil {
			t.Fatalf("missing pool view: %+v", pv)
		}
		if pv.Reason == policy.ReasonBreakerOpen {
			t.Fatalf("mixed pool with healthy B must not report top-level breaker_open: %+v", pv)
		}
		if pv.Dispatch.WaitReason != WaitReasonModelPRCapacity || pv.Dispatch.PreferredModel != "p2/model-b" {
			t.Fatalf("mixed pool dispatch = %+v, want wait_reason=model_pr_capacity preferred=p2/model-b", pv.Dispatch)
		}
		// Finishing b/r1 unblocks pool/r1 on B immediately!
		h.finishAndWait(attB.ID, ExecResult{Model: "p2/model-b", Draft: draftFor("b", "r1", 1, "hb1")})
		attPool := h.awaitStarted()
		if attPool.PR != state.NewPRKey("pool", "r1", 1) {
			t.Fatalf("expected pool/r1#1 to start after B freed, got %s", attPool.PR)
		}
		h.finishAndWait(attPool.ID, ExecResult{Model: "p2/model-b", Draft: draftFor("pool", "r1", 1, "hp1")})
	})

	t.Run("T01_T03_switch_same_head_from_cooling_A_to_B_and_restore_cooldown_after_restart", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.cfg.Routes = []store.RouteConfig{
			{Name: "r1-route", Repos: []string{"o/r1"}, Action: store.RouteActionReview, Model: "p1/model-a"},
			{Name: "default", Action: store.RouteActionReview},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "sha1")}}},
		}}
		h.start()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		// Attempt 1 on o/r1 fails with 503 + Retry-After: 300s (explicit RetryNotBefore!).
		att1 := h.awaitStarted()
		h.finishAndWait(att1.ID, ExecResult{
			Model: "p1/model-a",
			Usage: &state.Usage{UncachedInput: 100, Output: 20},
			Err:   &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, RetryAfter: 5 * time.Minute},
		})
		k1 := state.NewPRKey("o", "r1", 1)
		vWait := viewByKey(h.engine.Snapshot(), k1)
		if vWait == nil || vWait.Action != policy.ActionWait || vWait.Reason != policy.ReasonRetryBackoff {
			t.Fatalf("after 503 Retry-After, o/r1#1 = %+v, want wait/retry_backoff", vWait)
		}

		// Hot-switch route for o/r1 to healthy p2/model-b on the SAME head -> must start IMMEDIATELY!
		h.cfg.Routes = []store.RouteConfig{
			{Name: "r1-route", Repos: []string{"o/r1"}, Action: store.RouteActionReview, Model: "p2/model-b"},
			{Name: "default", Action: store.RouteActionReview},
		}
		h.engine.ConfigChanged()
		att2 := h.awaitStarted()
		if att2.PR != k1 || att2.Retry != 1 {
			t.Fatalf("switched attempt = %+v, want o/r1#1 with Retry=1", att2)
		}
		h.finishAndWait(att2.ID, ExecResult{Model: "p2/model-b", Draft: draftFor("o", "r1", 1, "sha1")})
		h.stop()

		// T03: Restart a fresh Engine from the SAME durable state directory while A's 5m cooldown
		// is still unexpired -> p1/model-a's cooldown MUST be restored before first dispatch!
		st2, err := state.Open(h.dir)
		if err != nil {
			t.Fatal(err)
		}
		book2, err := state.OpenBook(st2, h.clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		watcher2 := newFakeWatcher()
		exec2 := newFakeExecutor()
		e2, err := New(Options{
			Store:      st2,
			Book:       book2,
			Watcher:    watcher2,
			Executor:   exec2,
			Publisher:  newFakePublisher(),
			Clock:      h.clock,
			LoadConfig: func() (store.Config, error) { return h.cfg, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		done2 := make(chan error, 1)
		go func() { done2 <- e2.Run(ctx2) }()
		defer func() {
			cancel2()
			<-done2
		}()
		watcher2.release <- struct{}{}
		// Synchronize via callActor to ensure recoverStartup finished.
		if err := e2.call(ctx2, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if e2.IsEndpointHealthy("p1/model-a") {
			t.Fatal("expected p1/model-a unexpired cooldown to be restored after restart")
		}
		if !e2.IsEndpointHealthy("p2/model-b") {
			t.Fatal("healthy p2/model-b must remain healthy after restart")
		}
	})
}
