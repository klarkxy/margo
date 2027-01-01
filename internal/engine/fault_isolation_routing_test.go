package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func viewByKey(snap *Snapshot, key state.PRKey) *PRView {
	if snap == nil {
		return nil
	}
	for _, pv := range snap.PRs {
		if pv.Key == key {
			return pv
		}
	}
	return nil
}

// TestBaselinePRAndWorkerSaturationDiagnostics establishes the PR 1 baseline
// repros (Group 1 & Group 2): hanging model A saturating global PR slots or
// worker slots produces exact, auditable dispatch diagnostics and timelines
// even for PRs that have never started.
func TestBaselinePRAndWorkerSaturationDiagnostics(t *testing.T) {
	t.Run("group1_global_pr_saturation_by_hanging_A", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 10
		h.cfg.WorkerConcurrency = 40
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Watch.Limits.PerHour = 100
		h.cfg.Watch.Limits.PerDay = 200
		h.cfg.Model = "p1/model-a"
		h.cfg.Routes = []store.RouteConfig{
			{Name: "route-b", Repos: []string{"z/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
			{Name: "default-a", Action: store.RouteActionReview},
		}

		repos := make([]watch.RepoPulls, 0, 10)
		for i := 1; i <= 10; i++ {
			name := fmt.Sprintf("a/r%02d", i)
			repos = append(repos, watch.RepoPulls{
				Repo: name, Owner: "a", RepoName: fmt.Sprintf("r%02d", i),
				Pulls: []gh.Pull{openPull(i, "me", fmt.Sprintf("sha-a-%d", i))},
			})
		}
		h.watcher.results = []watch.Result{{Me: "me", Outcome: &watch.PollOutcome{}, Repos: repos}}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		startedA := make([]Attempt, 0, 10)
		for range 10 {
			att := h.awaitStarted()
			if att.PR.Owner != "a" {
				t.Fatalf("expected A PR to occupy first 10 slots, got %s", att.PR)
			}
			startedA = append(startedA, att)
		}
		// Now B arrives after A's 10 hanging tasks have saturated global concurrency=10.
		bKey := state.NewPRKey("z", "b1", 1)
		if err := h.engine.call(h.ctx, func() error {
			h.engine.observeOpenPull(bKey, openPull(1, "me", "sha-b-1"), h.clock.Now())
			h.engine.decideAndDispatch(nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		h.advance(2 * time.Millisecond)
		h.expectNoStart()

		// B has never started; verify exact dispatch diagnostics and bounded timeline.
		snap := h.engine.Snapshot()
		bv := viewByKey(snap, bKey)
		if bv == nil || bv.Dispatch == nil {
			t.Fatalf("missing dispatch view for %s: %+v", bKey, bv)
		}
		if bv.Action != policy.ActionRun || bv.Running != nil || bv.Last != nil {
			t.Fatalf("unexpected B state before slot release: action=%s running=%v last=%v", bv.Action, bv.Running, bv.Last)
		}
		if bv.Dispatch.Selection != "p2/model-b" || bv.Dispatch.Source != "route" || bv.Dispatch.RuleIndex == nil || *bv.Dispatch.RuleIndex != 0 {
			t.Fatalf("unexpected B dispatch target: %+v", bv.Dispatch)
		}
		if bv.Dispatch.WaitReason != WaitReasonGlobalPRCapacity {
			t.Fatalf("B wait_reason = %q, want %q (dispatch=%+v)", bv.Dispatch.WaitReason, WaitReasonGlobalPRCapacity, bv.Dispatch)
		}
		if len(bv.Dispatch.Candidates) != 1 || bv.Dispatch.Candidates[0].Health != "healthy" {
			t.Fatalf("B candidates = %+v, want 1 healthy candidate", bv.Dispatch.Candidates)
		}
		events := h.engine.PRDispatchEvents(bKey)
		if len(events) == 0 {
			t.Fatalf("expected dispatch timeline events for never-started PR %s", bKey)
		}
		if events[len(events)-1].WaitReason != WaitReasonGlobalPRCapacity {
			t.Fatalf("last dispatch event = %+v, want %q", events[len(events)-1], WaitReasonGlobalPRCapacity)
		}

		// Releasing one A unblocks B cleanly.
		h.finishAndWait(startedA[0].ID, ExecResult{Model: "p1/model-a", Draft: draftFor(startedA[0].PR.Owner, startedA[0].PR.Repo, startedA[0].PR.Number, startedA[0].Head)})
		attB := h.awaitStarted()
		if attB.PR != bKey {
			t.Fatalf("expected %s to start after slot opened, got %s", bKey, attB.PR)
		}
		h.finishAndWait(attB.ID, ExecResult{Model: "p2/model-b", Draft: draftFor("z", "b1", 1, "sha-b-1")})
		for _, att := range startedA[1:] {
			h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
		}
	})

	t.Run("group2_worker_capacity_isolation_and_diagnostics", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 10
		h.cfg.WorkerConcurrency = 4
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Watch.Limits.PerHour = 100
		h.cfg.Watch.Limits.PerDay = 200
		h.cfg.Model = "p1/model-a"
		h.cfg.Models = map[string]store.ModelSettings{
			"p1/model-a": {MaxConcurrency: 2},
		}
		h.cfg.Routes = []store.RouteConfig{
			{Name: "route-b", Repos: []string{"z/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
			{Name: "default-a", Action: store.RouteActionReview},
		}

		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "a/r1", Owner: "a", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "a/r2", Owner: "a", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
				{Repo: "a/r3", Owner: "a", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
				{Repo: "z/b1", Owner: "z", RepoName: "b1", Pulls: []gh.Pull{openPull(1, "me", "hb1")}},
			},
		}}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		// A is capped at 2 workers, global worker cap is 4.
		// a/r1, a/r2 take A's 2 worker reservations; a/r3 must wait on model_worker_capacity,
		// while z/b1 MUST NOT be blocked by a/r3 and starts immediately!
		started := map[state.PRKey]Attempt{}
		for range 3 {
			att := h.awaitStarted()
			started[att.PR] = att
		}
		h.expectNoStart()

		bKey := state.NewPRKey("z", "b1", 1)
		if _, ok := started[bKey]; !ok {
			t.Fatalf("expected healthy %s to start even when model-a worker cap is full; started=%v", bKey, started)
		}
		a3Key := state.NewPRKey("a", "r3", 3)
		a3v := viewByKey(h.engine.Snapshot(), a3Key)
		if a3v == nil || a3v.Dispatch == nil || a3v.Dispatch.WaitReason != WaitReasonModelWorkerCapacity {
			t.Fatalf("a/r3#3 dispatch = %+v, want wait_reason=%q", a3v, WaitReasonModelWorkerCapacity)
		}

		for _, att := range started {
			h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
		}
		att3 := h.awaitStarted()
		h.finishAndWait(att3.ID, ExecResult{Model: "p1/model-a", Draft: draftFor(att3.PR.Owner, att3.PR.Repo, att3.PR.Number, att3.Head)})
	})
}

// TestRoutingAndDiagnosticsMatrix covers R02, R03, R04, V01, V02.
func TestRoutingAndDiagnosticsMatrix(t *testing.T) {
	t.Run("R02_V01_default_open_does_not_block_B_or_pool_with_B", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 4
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.cfg.Providers = []store.ProviderConfig{
			{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://secret-relay.example.internal/v1"},
			{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://other-relay.example.internal/v1"},
		}
		h.cfg.Pools = map[string]store.PoolConfig{
			"resilient": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/model-a", "p2/model-b"}},
		}
		h.cfg.Routes = []store.RouteConfig{
			{Name: "explicit-b", Repos: []string{"b/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
			{Name: "pooled", Repos: []string{"pool/*"}, Action: store.RouteActionReview, Model: "@resilient"},
			{Name: "default-a", Action: store.RouteActionReview},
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

		// Trip default model A breaker before poll releases.
		for range 3 {
			h.engine.RecordEndpointFailure("p1/model-a", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "private-error-payload"})
		}
		h.barrier()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		started := map[state.PRKey]Attempt{}
		for range 2 {
			att := h.awaitStarted()
			started[att.PR] = att
		}
		h.expectNoStart()

		bKey := state.NewPRKey("b", "r1", 1)
		pKey := state.NewPRKey("pool", "r1", 1)
		aKey := state.NewPRKey("a", "r1", 1)
		if _, ok := started[bKey]; !ok {
			t.Fatalf("explicit B PR did not start while default A was open")
		}
		if _, ok := started[pKey]; !ok {
			t.Fatalf("pool [A,B] PR did not start while A was open")
		}

		snap := h.engine.Snapshot()
		if snap.BreakerOpenUntil.IsZero() {
			t.Fatal("expected default model A alert BreakerOpenUntil to be set")
		}
		av := viewByKey(snap, aKey)
		if av == nil || av.Reason != policy.ReasonBreakerOpen || av.Dispatch == nil || av.Dispatch.WaitReason != WaitReasonBreakerOpen {
			t.Fatalf("only-A view = %+v, want breaker_open", av)
		}
		if len(av.Dispatch.Candidates) != 1 || av.Dispatch.Candidates[0].Health != "open" || av.Dispatch.RecheckAt.IsZero() {
			t.Fatalf("only-A dispatch = %+v", av.Dispatch)
		}
		pv := viewByKey(snap, pKey)
		if pv == nil || pv.Dispatch == nil || pv.Dispatch.PreferredModel != "p2/model-b" {
			t.Fatalf("pool dispatch preferred_model = %+v, want p2/model-b", pv)
		}

		// Ensure no private URL or upstream error body ever serializes in Snapshot PRViews.
		raw, err := json.Marshal(snap.PRs)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"secret-relay", "other-relay", "private-error-payload", "\x00"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("PRViews JSON leaked sensitive token %q: %s", secret, raw)
			}
		}

		for _, att := range started {
			h.finishAndWait(att.ID, ExecResult{Model: "p2/model-b", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
		}
	})

	t.Run("R03_historical_model_never_impersonates_current_target_or_active", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.cfg.Routes = []store.RouteConfig{
			{Name: "use-b", Repos: []string{"o/r1"}, Action: store.RouteActionReview, Model: "p2/model-b"},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "head-1")}}},
		}}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		att1 := h.awaitStarted()
		// Emit live bound model progress and verify ActiveModel updates while running.
		h.exec.emitProgress(att1.ID, Progress{Model: "p2/model-b", ModelSource: "route use-b"})
		h.barrier()
		key := state.NewPRKey("o", "r1", 1)
		runningView := viewByKey(h.engine.Snapshot(), key)
		if runningView == nil || runningView.Dispatch == nil || runningView.Dispatch.ActiveModel != "p2/model-b" {
			t.Fatalf("expected live ActiveModel=p2/model-b while running, got %+v", runningView)
		}
		h.finishAndWait(att1.ID, ExecResult{Model: "p2/model-b", Draft: draftFor("o", "r1", 1, "head-1")})

		// Change route so future target is p1/model-a, while Last.Model remains p2/model-b.
		h.cfg.Routes = []store.RouteConfig{
			{Name: "use-a", Repos: []string{"o/r1"}, Action: store.RouteActionReview, Model: "p1/model-a"},
		}
		h.engine.ConfigChanged()
		h.barrier()
		afterReload := viewByKey(h.engine.Snapshot(), key)
		if afterReload.Last == nil || afterReload.Last.Model != "p2/model-b" {
			t.Fatalf("expected historical Last.Model=p2/model-b, got %+v", afterReload.Last)
		}
		if afterReload.Dispatch == nil || afterReload.Dispatch.Selection != "p1/model-a" || afterReload.Dispatch.PreferredModel != "p1/model-a" || afterReload.Dispatch.ActiveModel != "" {
			t.Fatalf("expected new target p1/model-a with empty active_model, got %+v", afterReload.Dispatch)
		}

		// Explicit manual override to p3/model-c shows source=manual and active_model when bound.
		if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "p3/model-c"}, "cli"); err != nil {
			t.Fatal(err)
		}
		att2 := h.awaitStarted()
		manualView := viewByKey(h.engine.Snapshot(), key)
		if manualView.Dispatch == nil || manualView.Dispatch.Selection != "p3/model-c" || manualView.Dispatch.Source != "manual" || manualView.Dispatch.ActiveModel != "" {
			t.Fatalf("expected manual override before bind (unbound active_model), got %+v", manualView.Dispatch)
		}
		h.exec.emitProgress(att2.ID, Progress{Model: "p3/model-c", ModelSource: "flag"})
		h.barrier()
		boundView := viewByKey(h.engine.Snapshot(), key)
		if boundView.Dispatch.ActiveModel != "p3/model-c" || boundView.Last.Model != "p2/model-b" {
			t.Fatalf("expected active=p3/model-c and last=p2/model-b, got dispatch=%+v last=%+v", boundView.Dispatch, boundView.Last)
		}
		h.finishAndWait(att2.ID, ExecResult{Model: "p3/model-c", Draft: draftFor("o", "r1", 1, "head-1")})
	})

	t.Run("R04_invalid_pool_never_falls_back_to_default_and_recovers_on_reload", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.cfg.Routes = []store.RouteConfig{
			{Name: "broken-pool", Repos: []string{"bad/*"}, Action: store.RouteActionReview, Model: "@missing"},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "bad/r1", Owner: "bad", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}}},
		}}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		h.expectNoStart()
		key := state.NewPRKey("bad", "r1", 1)
		v := viewByKey(h.engine.Snapshot(), key)
		if v == nil || v.Action != policy.ActionWait || v.Reason != policy.ReasonModelResolveError {
			t.Fatalf("invalid pool view = %+v, want wait/model_resolve_error", v)
		}
		if v.Dispatch == nil || v.Dispatch.WaitReason != WaitReasonModelResolveError || !strings.Contains(v.Dispatch.Error, "@missing") {
			t.Fatalf("invalid pool dispatch = %+v, want error mentioning @missing", v.Dispatch)
		}
		rows, waiting := h.engine.ModelStatuses()
		if waiting != 1 {
			t.Fatalf("unresolved PR missing from queue total: %d", waiting)
		}
		for _, row := range rows {
			if row.WaitingPRs != 0 {
				t.Fatalf("unresolved PR attributed to a model: %+v", row)
			}
		}
		if h.engine.pool.InUse() != 0 {
			t.Fatalf("pool leaked slots on resolve error: inUse=%d", h.engine.pool.InUse())
		}

		// Fix config via hot reload -> PR dispatches immediately without restart.
		h.cfg.Pools = map[string]store.PoolConfig{
			"missing": {Strategy: store.PoolStrategyFailover, Models: []string{"p2/model-b"}},
		}
		h.engine.ConfigChanged()
		h.barrier()
		att := h.awaitStarted()
		if att.PR != key {
			t.Fatalf("expected %s to start after config fix, got %s", key, att.PR)
		}
		h.finishAndWait(att.ID, ExecResult{Model: "p2/model-b", Draft: draftFor("bad", "r1", 1, "h1")})
	})

	t.Run("V02_bounded_dispatch_timeline_and_probe_wait_reason", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 3
		h.cfg.Watch.Debounce = "1ms"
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

		for range 3 {
			h.engine.RecordEndpointFailure("p1/flaky", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
		}
		h.barrier()
		h.advance(5*time.Minute + time.Second)
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		probe := h.awaitStarted()
		h.expectNoStart()

		k2 := state.NewPRKey("o", "r2", 2)
		v2 := viewByKey(h.engine.Snapshot(), k2)
		if v2 == nil || v2.Dispatch == nil || v2.Dispatch.WaitReason != WaitReasonModelProbe {
			t.Fatalf("expected o/r2#2 wait_reason=model_probe while probe active, got %+v", v2)
		}
		if len(v2.Dispatch.Candidates) != 1 || v2.Dispatch.Candidates[0].Health != "probing" || !v2.Dispatch.Candidates[0].Probing {
			t.Fatalf("expected probing candidate status, got %+v", v2.Dispatch.Candidates)
		}

		// Verify repeated polls without state change do not append duplicate dispatch events.
		evCount := len(h.engine.PRDispatchEvents(k2))
		h.barrier()
		if err := h.engine.call(h.ctx, func() error { h.engine.publishSnapshot(""); return nil }); err != nil {
			t.Fatal(err)
		}
		if got := len(h.engine.PRDispatchEvents(k2)); got != evCount {
			t.Fatalf("dispatch events grew on no-op snapshot: %d -> %d", evCount, got)
		}

		h.finishAndWait(probe.ID, ExecResult{Model: "p1/flaky", Draft: draftFor("o", "r1", 1, "h1")})
		att2 := h.awaitStarted()
		h.finishAndWait(att2.ID, ExecResult{Model: "p1/flaky", Draft: draftFor("o", "r2", 2, "h2")})
	})

	t.Run("idle_pr_dispatch_refreshes_on_breaker_change_and_priority_recheck_uses_consistent_now", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.cfg.Pools = map[string]store.PoolConfig{
			"resilient": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/model-a", "p2/model-b"}},
		}
		h.cfg.Routes = []store.RouteConfig{
			{Name: "skip-idle", Repos: []string{"idle/*"}, Action: store.RouteActionSkip, Model: "@resilient"},
			{Name: "review-all", Action: store.RouteActionReview, Model: "@resilient"},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "idle/r1", Owner: "idle", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "hi1")}},
			},
		}}
		h.start()
		defer h.stop()
		h.barrier()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		idleKey := state.NewPRKey("idle", "r1", 1)
		vBefore := viewByKey(h.engine.Snapshot(), idleKey)
		if vBefore == nil || vBefore.Action != policy.ActionIdle || vBefore.Dispatch == nil ||
			vBefore.Dispatch.PreferredModel != "p1/model-a" || len(vBefore.Dispatch.Candidates) != 2 ||
			vBefore.Dispatch.Candidates[0].Health != "healthy" {
			t.Fatalf("initial idle PR view = %+v", vBefore)
		}

		// Open p1/model-a breaker; idle PR's dispatch view must refresh live!
		for range 3 {
			h.engine.RecordEndpointFailure("p1/model-a", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
		}
		h.barrier()
		vAfter := viewByKey(h.engine.Snapshot(), idleKey)
		if vAfter == nil || vAfter.Dispatch == nil ||
			vAfter.Dispatch.PreferredModel != "p2/model-b" ||
			vAfter.Dispatch.Candidates[0].Health != "open" {
			t.Fatalf("idle PR dispatch did not refresh after breaker open: %+v", vAfter.Dispatch)
		}

		// Advance clock past breaker expiry and dispatch a priority request with an earlier fixed now:
		// dispatchReady must terminate cleanly without spinning.
		openUntil := vAfter.Dispatch.Candidates[0].Until
		h.advance(openUntil.Sub(h.clock.Now()) + time.Second)
		if _, err := h.engine.Request(h.ctx, idleKey, state.ReviewParams{}, "cli"); err != nil {
			t.Fatal(err)
		}
		att := h.awaitStarted()
		h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Draft: draftFor("idle", "r1", 1, "hi1")})
	})
}
