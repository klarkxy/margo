package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// TestC01HangingModelAWith10x40And8x32AllowsHealthyBToFinishEndToEnd is the
// core end-to-end acceptance contract (C01):
//   - Global concurrency=10, worker_concurrency=40
//   - Model A capped at max_pr_concurrency=8, max_concurrency=32
//   - Model B capped at max_pr_concurrency=8, max_concurrency=32
//   - All 8 A PRs enter a permanent hanging state (zero errors, breaker closed)
//   - A's 9th PR waits with dispatch.wait_reason == "model_pr_capacity"
//   - A PR targeting B completes its ENTIRE review through real local HTTP/SSE
//     mock services BEFORE A's blocking barrier is released!
//
// Tested with both a shared single mock HTTP server and two independent mock servers.
func TestC01HangingModelAWith10x40And8x32AllowsHealthyBToFinishEndToEnd(t *testing.T) {
	for _, twoServers := range []bool{false, true} {
		name := "single_http_server"
		if twoServers {
			name = "two_independent_http_servers"
		}
		t.Run(name, func(t *testing.T) {
			store.IsolateUserDirsForTest(t)
			t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
			t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
			secret.UseMemoryForTest(t)

			// 9 A repos (a/r01..a/r09) + 1 B repo (z/b01), independent repos to avoid repo locks.
			type repoSHA struct{ base, head string }
			shas := map[string]repoSHA{}
			for i := 1; i <= 9; i++ {
				rn := fmt.Sprintf("r%02d", i)
				b, h := setupEngineMultiPRRepo(t, "a", rn, i)
				shas["a/"+rn] = repoSHA{b, h}
			}
			bBase, bHead := setupEngineMultiPRRepo(t, "z", "b01", 1)
			shas["z/b01"] = repoSHA{bBase, bHead}

			ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// /repos/{owner}/{repo}/pulls/{num}
				parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
				if len(parts) == 4 && parts[2] == "pulls" {
					num, err := strconv.Atoi(parts[3])
					if err == nil {
						sha := shas[parts[0]+"/"+parts[1]]
						_ = json.NewEncoder(w).Encode(map[string]any{
							"number": num, "state": "open",
							"title":              fmt.Sprintf("PR %s/%s#%d", parts[0], parts[1], num),
							"body":               "",
							"html_url":           fmt.Sprintf("https://github.com/%s/%s/pull/%d", parts[0], parts[1], num),
							"author_association": "OWNER",
							"user":               map[string]any{"login": "me"},
							"base":               map[string]any{"sha": sha.base},
							"head":               map[string]any{"sha": sha.head},
						})
						return
					}
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(ghSrv.Close)

			srvA := newMockLLMServer(t)
			srvB := srvA
			if twoServers {
				srvB = newMockLLMServer(t)
			}
			blockA := make(chan struct{})
			var releaseOnce sync.Once
			releaseA := func() { releaseOnce.Do(func() { close(blockA) }) }
			t.Cleanup(releaseA)
			srvA.SetBehavior("model-a", mockLLMBehavior{block: blockA, hangHeaders: true})

			if err := secret.Set("p1", "sk-a"); err != nil {
				t.Fatal(err)
			}
			if err := secret.Set("p2", "sk-b"); err != nil {
				t.Fatal(err)
			}

			st, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			book, err := state.OpenBook(st, nil)
			if err != nil {
				t.Fatal(err)
			}
			clock := newFakeClock()
			watcher := newFakeWatcher()
			pub := newFakePublisher()

			disableFilter := false
			noChecks := false
			cfg := store.DefaultConfig()
			cfg.Concurrency = 10
			cfg.WorkerConcurrency = 40
			cfg.ConservativeFilter = &disableFilter
			cfg.Model = "p1/model-a"
			cfg.Plan = "survey"
			cfg.Watch.WaitForChecks = &noChecks
			cfg.Watch.Debounce = "1ms"
			cfg.Watch.Limits.PerHour = 100
			cfg.Watch.Limits.PerDay = 200
			cfg.Providers = []store.ProviderConfig{
				{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: srvA.URL()},
				{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: srvB.URL()},
			}
			cfg.Models = map[string]store.ModelSettings{
				"p1/model-a": {MaxPRConcurrency: 8, MaxConcurrency: 32},
				"p2/model-b": {MaxPRConcurrency: 8, MaxConcurrency: 32},
			}
			cfg.Routes = []store.RouteConfig{
				{Name: "route-b", Repos: []string{"z/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
				{Name: "default-a", Action: store.RouteActionReview},
			}

			repos := make([]watch.RepoPulls, 0, 9)
			for i := 1; i <= 9; i++ {
				rn := fmt.Sprintf("r%02d", i)
				sha := shas["a/"+rn]
				repos = append(repos, watch.RepoPulls{
					Repo: "a/" + rn, Owner: "a", RepoName: rn,
					Pulls: []gh.Pull{openPull(i, "me", sha.head)},
				})
			}
			withB := append(repos, watch.RepoPulls{
				Repo: "z/b01", Owner: "z", RepoName: "b01", Pulls: []gh.Pull{openPull(1, "me", bHead)},
			})
			watcher.results = []watch.Result{
				{Me: "me", Outcome: &watch.PollOutcome{}, Repos: repos},
				{Me: "me", Outcome: &watch.PollOutcome{}, Repos: withB},
			}

			ghClient := &gh.Client{BaseURL: ghSrv.URL, Token: "gh-token", HTTP: ghSrv.Client()}
			eng, err := New(Options{
				LoadConfig: func() (store.Config, error) { return cfg, nil },
				Store:      st,
				Book:       book,
				Watcher:    watcher,
				Executor: &RunnerExecutor{
					GitHub:      ghClient,
					Book:        book,
					Checkpoints: review.NewCheckpointStore(t.TempDir()),
				},
				Publisher: pub,
				Clock:     clock,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = eng.Run(ctx)
			}()
			t.Cleanup(func() {
				releaseA()
				cancel()
				<-done
			})

			h := &harness{t: t, engine: eng, watcher: watcher, clock: clock}
			h.releasePoll()
			h.advance(2 * time.Millisecond)

			// Wait until ALL 8 allowed A requests arrive at mock LLM server and are hanging!
			arrA := srvA.Arrivals("model-a")
			for i := range 8 {
				select {
				case <-arrA:
				case <-time.After(30 * time.Second):
					t.Fatalf("only %d/8 model-a requests arrived at mock server", i)
				}
			}

			// Confirm zero failures, breaker closed, exactly 8 A running, and 9th A waiting on model_pr_capacity!
			if !eng.IsEndpointHealthy("p1/model-a") {
				t.Fatal("model-a breaker must remain closed (no failures returned)")
			}
			snapBeforeB := eng.Snapshot()
			if snapBeforeB.Running != 8 {
				t.Fatalf("running = %d, want 8 (A capped at max_pr_concurrency=8)", snapBeforeB.Running)
			}
			a9Key := state.NewPRKey("a", "r09", 9)
			a9v := viewByKey(snapBeforeB, a9Key)
			if a9v == nil || a9v.Running != nil || a9v.Dispatch == nil || a9v.Dispatch.WaitReason != WaitReasonModelPRCapacity {
				t.Fatalf("9th A PR should wait on model_pr_capacity, got %+v", a9v)
			}

			// Discover B through the normal watch queue, with no express slot or model override.
			bKey := state.NewPRKey("z", "b01", 1)
			eng.events <- func() { eng.startPoll(ctx) }
			h.releasePoll()
			h.advance(2 * time.Millisecond)
			select {
			case <-srvB.Arrivals("model-b"):
			case <-time.After(30 * time.Second):
				t.Fatalf("B did not reach the server: %+v", viewByKey(eng.Snapshot(), bKey))
			}

			// Wait for B to COMPLETE its entire review BEFORE releasing A's barrier!
			deadline := time.Now().Add(30 * time.Second)
			bCompleted := false
			for time.Now().Before(deadline) {
				bv := viewByKey(eng.Snapshot(), bKey)
				if bv != nil && bv.Last != nil && bv.Last.Outcome == state.OutcomeSucceeded {
					if bv.Last.Model != "p2/model-b" {
						t.Fatalf("B finished with model %q, want p2/model-b", bv.Last.Model)
					}
					if srvB.RequestCount("model-b") == 0 {
						t.Fatal("B never sent a real HTTP request to mock server")
					}
					// Confirm all 8 A PRs are STILL running (barrier NOT released yet!).
					if running := eng.Snapshot().Running; running != 8 {
						t.Fatalf("expected 8 A PRs still running when B completed, got %d", running)
					}
					bCompleted = true
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			if !bCompleted {
				t.Fatalf("B did not complete while A remained hanging; B view=%+v", viewByKey(eng.Snapshot(), bKey))
			}

			// ONLY NOW release A's barrier!
			releaseA()
		})
	}
}

func TestDispatchPendingAndAdmittedCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		h.cfg.Concurrency, h.cfg.WorkerConcurrency = 3, 4
		h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
		h.cfg.Models = map[string]store.ModelSettings{"up/a": {MaxPRConcurrency: 1, MaxConcurrency: 8}}
		reads := slowPriorityReads(h)
		h.start()
		defer h.stop()
		h.releasePoll()
		first := queuedManual(t, h, "a", "up/a")
		second := queuedManual(t, h, "b", "up/a")
		snap := h.engine.Snapshot()
		reading, waiting := viewByKey(snap, first).Dispatch, viewByKey(snap, second).Dispatch
		if reading.WaitReason != WaitReasonPreflight || slices.Contains(reading.ExtraReasons, WaitReasonModelPRCapacity) {
			t.Fatalf("preflight counted its own budget twice: %+v", reading)
		}
		c := waiting.Candidates[0]
		if reads[1].Load() != 0 || waiting.WaitReason != WaitReasonModelPRCapacity || c.PRPending != 1 || c.PRInUse != 0 || c.WorkerLimit != 4 {
			t.Fatalf("waiting behind preflight: %+v", waiting)
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		att := h.awaitStarted()
		waiting = viewByKey(h.engine.Snapshot(), second).Dispatch
		c = waiting.Candidates[0]
		if att.PR != first || waiting.WaitReason != WaitReasonModelPRCapacity || c.PRPending != 0 || c.PRInUse != 1 {
			t.Fatalf("waiting behind admitted PR: %+v", waiting)
		}
		h.finishAndWait(att.ID, ExecResult{Model: "up/a", Draft: draftFor("o", "a", 1, att.Head)})
	})
}

// TestDualLayerCapacityFairnessAndLifecycle covers C04, C06 (engine yield), C07, C08, C09.
func TestDualLayerCapacityFairnessAndLifecycle(t *testing.T) {
	t.Run("C04_round_robin_fairness_across_N_models_with_concurrency_1", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 1
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Watch.Limits.PerHour = 50
		h.cfg.Watch.Limits.PerDay = 100
		h.cfg.Model = "p1/m1"
		h.cfg.Routes = []store.RouteConfig{
			{Name: "m1", Repos: []string{"m1/*"}, Action: store.RouteActionReview, Model: "p1/m1"},
			{Name: "m2", Repos: []string{"m2/*"}, Action: store.RouteActionReview, Model: "p2/m2"},
			{Name: "m3", Repos: []string{"m3/*"}, Action: store.RouteActionReview, Model: "p3/m3"},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				// Plain repository rotation would admit both m1 repos before m2.
				{Repo: "m1/r1", Owner: "m1", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "m1/r2", Owner: "m1", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
				{Repo: "m2/r1", Owner: "m2", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h3"), openPull(2, "me", "h4")}},
				{Repo: "m3/r1", Owner: "m3", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h5"), openPull(2, "me", "h6")}},
			},
		}}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		// First 3 admissions MUST visit all 3 distinct models (1 each in 3 turns, zero starvation).
		firstCycle := map[string]bool{}
		for range 3 {
			att := h.awaitStarted()
			firstCycle[att.PR.Owner] = true
			h.finishAndWait(att.ID, ExecResult{Model: "p/" + att.PR.Owner, Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
		}
		if len(firstCycle) != 3 {
			t.Fatalf("expected all 3 models in first 3 admissions, got %v", firstCycle)
		}
		// Next 3 admissions also visit all 3 models!
		secondCycle := map[string]bool{}
		for range 3 {
			att := h.awaitStarted()
			secondCycle[att.PR.Owner] = true
			h.finishAndWait(att.ID, ExecResult{Model: "p/" + att.PR.Owner, Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
		}
		if len(secondCycle) != 3 {
			t.Fatalf("expected all 3 models in second 3 admissions, got %v", secondCycle)
		}
	})

	t.Run("C06_engine_capacity_yield_requeues_without_consuming_retry_or_breaking_usage", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}}},
		}}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		att1 := h.awaitStarted()
		if att1.Retry != 0 {
			t.Fatalf("initial retry = %d, want 0", att1.Retry)
		}
		// Simulate runner yielding cleanly due to ErrModelCapacity after spending some tokens.
		h.finishAndWait(att1.ID, ExecResult{
			Model: "p1/model-a",
			Usage: &state.Usage{UncachedInput: 100, Output: 25},
			Err:   review.ErrModelCapacity,
		})
		// Engine must immediately re-queue with Retry still 0 (not consumed!) and preserve usage!
		att2 := h.awaitStarted()
		if att2.Retry != 0 {
			t.Fatalf("after capacity yield retry = %d, want 0", att2.Retry)
		}
		h.finishAndWait(att2.ID, ExecResult{
			Model: "p2/model-b",
			Draft: draftFor("o", "r1", 1, "h1"),
			Usage: &state.Usage{UncachedInput: 50, Output: 10},
		})
		a1View, ok := h.engine.Attempt(att1.ID)
		if !ok || a1View.Outcome != state.OutcomeInterrupted || a1View.Usage == nil || a1View.Usage.Total() != 125 {
			t.Fatalf("yielded attempt view = %+v, want interrupted with preserved 125 tokens", a1View)
		}

		// Verify batch_retry continuation also preserves pending batch after ErrClassModelCapacity yield!
		now := h.clock.Now()
		req := &state.Request{ID: "batch-1", Head: "h1", Via: string(policy.TriggerBatchRetry), BatchAccount: "me", BatchAttemptID: "prev-fail"}
		summaries := []policy.AttemptSummary{
			{ID: "prev-fail", Head: "h1", Trigger: policy.TriggerManual, Outcome: state.OutcomeFailed, ErrorClass: policy.ErrClassProviderTransient},
			{ID: "batch-att-1", Head: "h1", Trigger: policy.TriggerBatchRetry, RequestID: "batch-1", Outcome: state.OutcomeInterrupted, ErrorClass: policy.ErrClassModelCapacity, StartedAt: now.Add(-time.Second), FinishedAt: now},
		}
		if !policy.BatchAttemptPending(summaries, req, "batch-att-1", store.WatchSettings{MaxRetries: 3, MaxRetriesSet: true}) {
			t.Fatal("BatchAttemptPending returned false after ErrClassModelCapacity yield")
		}
	})

	t.Run("C07_C09_manual_express_respects_hard_model_pr_cap_and_cancel_releases_cleanly", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.WorkerConcurrency = 10
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Model = "p1/model-a"
		h.cfg.Models = map[string]store.ModelSettings{
			"p1/model-a": {MaxPRConcurrency: 1},
			"p2/model-b": {MaxPRConcurrency: 1},
		}
		h.cfg.Routes = []store.RouteConfig{
			{Name: "b", Repos: []string{"b/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
			{Name: "a", Action: store.RouteActionReview},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "a/r1", Owner: "a", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "a/r2", Owner: "a", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
				{Repo: "b/r1", Owner: "b", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h3")}},
				{Repo: "b/r2", Owner: "b", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h4")}},
			},
		}}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		// 1 A and 1 B start (filling global concurrency=2 and each model's PR cap=1).
		started := map[string]Attempt{}
		for range 2 {
			att := h.awaitStarted()
			started[att.PR.Owner] = att
		}
		h.expectNoStart()

		// Manual express request for A CANNOT bypass A's hard max_pr_concurrency=1!
		if _, err := h.engine.Request(h.ctx, state.NewPRKey("a", "r2", 2), state.ReviewParams{Model: "p1/model-a"}, "cli"); err != nil {
			t.Fatal(err)
		}
		h.expectNoStart()

		// Manual express request for a 3rd model C uses the global +1 express slot immediately!
		cKey := state.NewPRKey("b", "r2", 2)
		if _, err := h.engine.Request(h.ctx, cKey, state.ReviewParams{Model: "p3/model-c"}, "cli"); err != nil {
			t.Fatal(err)
		}
		attC := h.awaitStarted()
		if attC.PR != cKey {
			t.Fatalf("expected express %s to start on p3/model-c, got %s", cKey, attC.PR)
		}

		// Cancel running A1 -> releases A's ticket -> manual A2 immediately acquires A!
		if err := h.engine.Cancel(h.ctx, started["a"].PR); err != nil {
			t.Fatal(err)
		}
		h.exec.waitCanceled(t, started["a"].ID)
		h.finishAndWait(started["a"].ID, ExecResult{Err: context.Canceled})

		attA2 := h.awaitStarted()
		if attA2.PR != state.NewPRKey("a", "r2", 2) {
			t.Fatalf("expected manual a/r2#2 to start after a/r1#1 canceled, got %s", attA2.PR)
		}

		h.finishAndWait(attA2.ID, ExecResult{Model: "p1/model-a", Draft: draftFor("a", "r2", 2, "h2")})
		h.finishAndWait(attC.ID, ExecResult{Model: "p3/model-c", Draft: draftFor("b", "r2", 2, "h4")})
		h.finishAndWait(started["b"].ID, ExecResult{Model: "p2/model-b", Draft: draftFor("b", "r1", 1, "h3")})
		h.barrier()

		// Verify zero leaked tickets in WorkerPool.
		gIn, gRes, _, caps := h.engine.pool.EndpointCapacities([]string{"p1/model-a", "p2/model-b", "p3/model-c"})
		if gIn != 0 || gRes != 0 {
			t.Fatalf("pool leaked global slots: inUse=%d reserved=%d", gIn, gRes)
		}
		for _, c := range caps {
			if c.PRInUse != 0 || c.WorkerInUse != 0 || c.WorkerReserved != 0 {
				t.Fatalf("pool leaked model ticket: %+v", c)
			}
		}
	})
}
