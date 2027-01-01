package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// TestF01AllFaultModesIsolatedToA verifies F01 across connection hang, hang
// after headers, empty SSE, truncated SSE, and HTTP 502/503/504 using real
// local HTTP/SSE mock services: faults stay isolated to model A while healthy
// model B completes.
func TestF01AllFaultModesIsolatedToA(t *testing.T) {
	modes := []struct {
		name string
		beh  mockLLMBehavior
	}{
		{"hang_before_headers", mockLLMBehavior{hangHeaders: false}},
		{"hang_after_headers", mockLLMBehavior{hangHeaders: true}},
		{"empty_sse", mockLLMBehavior{emptySSE: true}},
		{"truncated_sse", mockLLMBehavior{truncated: true}},
		{"http_502", mockLLMBehavior{statusCode: http.StatusBadGateway}},
		{"http_503", mockLLMBehavior{statusCode: http.StatusServiceUnavailable}},
		{"http_504", mockLLMBehavior{statusCode: http.StatusGatewayTimeout}},
	}
	// Reuse the two fixture repos. Each mode gets a fresh engine, book and checkpoints.
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	aBase, aHead := setupEngineMultiPRRepo(t, "a", "r1", 1)
	bBase, bHead := setupEngineMultiPRRepo(t, "b", "r1", 2)
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/a/r1/pulls/1":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"number": 1, "state": "open", "title": "A", "body": "",
						"html_url": "https://github.com/a/r1/pull/1", "author_association": "OWNER",
						"user": map[string]any{"login": "me"},
						"base": map[string]any{"sha": aBase}, "head": map[string]any{"sha": aHead},
					})
				case "/repos/b/r1/pulls/2":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"number": 2, "state": "open", "title": "B", "body": "",
						"html_url": "https://github.com/b/r1/pull/2", "author_association": "OWNER",
						"user": map[string]any{"login": "me"},
						"base": map[string]any{"sha": bBase}, "head": map[string]any{"sha": bHead},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(ghSrv.Close)

			llmSrv := newMockLLMServer(t)
			beh := tc.beh
			var releaseA func()
			if strings.HasPrefix(tc.name, "hang_") {
				block := make(chan struct{})
				var once sync.Once
				releaseA = func() { once.Do(func() { close(block) }) }
				t.Cleanup(releaseA)
				beh.block = block
				beh.blocked = make(chan bool, 1)
			}
			llmSrv.SetBehavior("model-a", beh)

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
			disableFilter := false
			noChecks := false
			cfg := store.DefaultConfig()
			cfg.Concurrency = 4
			cfg.WorkerConcurrency = 8
			cfg.ConservativeFilter = &disableFilter
			cfg.Model = "p1/model-a"
			cfg.Plan = "survey"
			cfg.Watch.WaitForChecks = &noChecks
			cfg.Providers = []store.ProviderConfig{
				{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: llmSrv.URL()},
				{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: llmSrv.URL()},
			}
			cfg.Models = map[string]store.ModelSettings{
				"p1/model-a": {MaxPRConcurrency: 1, MaxConcurrency: 2},
				"p2/model-b": {MaxPRConcurrency: 2, MaxConcurrency: 4},
			}
			ghClient := &gh.Client{BaseURL: ghSrv.URL, Token: "tok", HTTP: ghSrv.Client()}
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
				Publisher: newFakePublisher(),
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
				if releaseA != nil {
					releaseA()
				}
				cancel()
				<-done
			})
			watcher.release <- struct{}{}

			keyA := state.NewPRKey("a", "r1", 1)
			keyB := state.NewPRKey("b", "r1", 2)
			if _, err := eng.Request(ctx, keyA, state.ReviewParams{Model: "p1/model-a"}, "api"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-llmSrv.Arrivals("model-a"):
			case <-time.After(15 * time.Second):
				t.Fatal("model-a never reached mock server")
			}
			if beh.blocked != nil {
				select {
				case flushed := <-beh.blocked:
					if flushed != (tc.name == "hang_after_headers") {
						t.Fatalf("unexpected SSE header state at barrier: flushed=%t", flushed)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("A did not reach the HTTP barrier")
				}
			}

			if _, err := eng.Request(ctx, keyB, state.ReviewParams{Model: "p2/model-b"}, "api"); err != nil {
				t.Fatal(err)
			}
			b := waitForCheckpointAttempt(t, eng, keyB, "")
			if b.Outcome != state.OutcomeSucceeded || b.Model != "p2/model-b" || b.DraftID == "" || llmSrv.RequestCount("model-b") == 0 || b.Retry != 0 {
				t.Fatalf("B should complete on its first attempt via model-b: %+v", b)
			}
			if releaseA != nil {
				av := viewByKey(eng.Snapshot(), keyA)
				if av == nil || av.Running == nil || av.Last != nil || !eng.IsEndpointHealthy("p1/model-a") || llmSrv.RequestCount("model-a") != 1 {
					t.Fatalf("A must still be blocked on its first request when B finishes: %+v", av)
				}
				if err := eng.Cancel(ctx, keyA); err != nil {
					t.Fatal(err)
				}
			}
			a := waitForCheckpointAttempt(t, eng, keyA, "")
			assertHTTPFault(t, tc.name, a, llmSrv.RequestCount("model-a"))
			if !eng.IsEndpointHealthy("p2/model-b") {
				t.Fatal("healthy model-b was polluted by model-a fault")
			}
		})
	}
}

// Hold a real worker alongside each simulated attempt, including cancellations.
type stressExecutor struct {
	*fakeExecutor
	pool *review.WorkerPool
	t    *testing.T
}

func (x stressExecutor) Run(ctx context.Context, cfg store.Config, a Attempt, progress func(Progress)) ExecResult {
	models := []string{"p1/model-a", "p2/model-b"}
	idx := 0
	if a.PR.Owner == "b" {
		idx = 1
	}
	release := x.pool.TryAcquire(models[idx])
	if release == nil {
		x.t.Errorf("worker unavailable for %s", a.ID)
	} else {
		defer release()
	}
	check := func() {
		used, reserved, limit, live := x.pool.EndpointCapacities(models)
		if used+reserved > limit || live[idx].WorkerInUse == 0 {
			x.t.Errorf("attempt %s: used=%d reserved=%d limit=%d live=%+v", a.ID, used, reserved, limit, live)
		}
		for _, ep := range live {
			if ep.PRInUse > 3 || ep.WorkerInUse+ep.WorkerReserved > ep.WorkerLimit {
				x.t.Errorf("attempt %s exceeded capacity: %+v", a.ID, ep)
			}
		}
	}
	check()
	defer check()
	return x.fakeExecutor.Run(ctx, cfg, a, progress)
}

// TestT04AndS01ShutdownPublishIdempotencyAndRepeatedFaultSwitchStress verifies
// T04 (at-most-once publication + exact usage accounting across stop/switch)
// and S01 (repeated fault/cancel/switch/reload/recovery under queue pressure
// with zero oversubscription, zero deadlock, and zero leaked slots).
func TestT04AndS01ShutdownPublishIdempotencyAndRepeatedFaultSwitchStress(t *testing.T) {
	t.Run("T04_usage_and_publish_idempotency_across_switch_and_restart", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Watch.AutoPost = true
		h.cfg.Model = "p1/model-a"
		h.cfg.Routes = []store.RouteConfig{
			{Name: "r1", Repos: []string{"o/r1"}, Action: store.RouteActionReview, Model: "p1/model-a"},
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "sha1")}}},
		}}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		att1 := h.awaitStarted()
		h.finishAndWait(att1.ID, ExecResult{
			Model: "p1/model-a",
			Usage: &state.Usage{UncachedInput: 200, Output: 50},
			Err:   &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, RetryAfter: 5 * time.Minute},
		})
		// Switch route to B and finish cleanly with draft -> publishes at most once!
		h.cfg.Routes = []store.RouteConfig{
			{Name: "r1", Repos: []string{"o/r1"}, Action: store.RouteActionReview, Model: "p2/model-b"},
		}
		h.engine.ConfigChanged()
		att2 := h.awaitStarted()
		h.finishAndWait(att2.ID, ExecResult{
			Model: "p2/model-b",
			Usage: &state.Usage{UncachedInput: 300, Output: 75},
			Draft: draftFor("o", "r1", 1, "sha1"),
		})
		h.waitPubsIdle()

		h.stop()
		restarted := newHarness(t)
		restarted.cfg = h.cfg
		restarted.clock = h.clock
		restarted.publisher = h.publisher
		restarted.watcher.results = []watch.Result{pullResult("o/r1", "o", "r1", openPull(1, "me", "sha1"))}
		st, err := state.Open(h.dir)
		if err != nil {
			t.Fatal(err)
		}
		book, err := state.OpenBook(st, h.clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		restarted.engine, err = New(Options{
			Store: st, Book: book, Watcher: restarted.watcher, Executor: restarted.exec,
			Publisher: restarted.publisher, Clock: h.clock,
			LoadConfig: func() (store.Config, error) { return restarted.cfg, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		restarted.start()
		defer restarted.stop()
		restarted.releasePoll()
		restarted.advance(time.Minute)
		decideAll(restarted)
		restarted.waitPubsIdle()
		if got := restarted.engine.StatusSummary(h.clock.Now()).DayTokens; got != 625 {
			t.Fatalf("replayed usage = %d, want 625", got)
		}
		if v := viewByKey(restarted.engine.Snapshot(), att2.PR); v == nil || v.Last == nil || v.Last.ID != att2.ID || v.Last.Publish == nil || v.Last.Publish.Status != "posted" || len(restarted.exec.started) != 0 {
			t.Fatalf("published attempt not preserved across restart: %+v", v)
		}
		// Both engine instances share one external publisher.
		if got := len(h.publisher.posts); got != 1 {
			t.Fatalf("publish count = %d, want exactly 1", got)
		}
		// Total recorded daily token spend must equal 250 + 375 = 625 (no loss, no duplication).
		summary := h.engine.StatusSummary(h.clock.Now())
		if summary.DayTokens != 625 {
			t.Fatalf("DayTokens = %d, want 625", summary.DayTokens)
		}
	})

	t.Run("S01_repeated_faults_cancels_switches_reloads_no_leak_no_oversubscription", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 6
		h.cfg.WorkerConcurrency = 24
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Watch.Limits.PerHour = 500
		h.cfg.Watch.Limits.PerDay = 1000
		h.cfg.Model = "p1/model-a"
		h.cfg.Models = map[string]store.ModelSettings{
			"p1/model-a": {MaxPRConcurrency: 3, MaxConcurrency: 12},
			"p2/model-b": {MaxPRConcurrency: 3, MaxConcurrency: 12},
		}
		h.cfg.Routes = []store.RouteConfig{
			{Name: "b", Repos: []string{"b/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
			{Name: "a", Action: store.RouteActionReview},
		}

		repos := make([]watch.RepoPulls, 0, 12)
		for i := 1; i <= 6; i++ {
			repos = append(repos,
				watch.RepoPulls{Repo: fmt.Sprintf("a/r%d", i), Owner: "a", RepoName: fmt.Sprintf("r%d", i), Pulls: []gh.Pull{openPull(i, "me", "ha-"+strconv.Itoa(i))}},
				watch.RepoPulls{Repo: fmt.Sprintf("b/r%d", i), Owner: "b", RepoName: fmt.Sprintf("r%d", i), Pulls: []gh.Pull{openPull(i, "me", "hb-"+strconv.Itoa(i))}},
			)
		}
		h.watcher.results = []watch.Result{{Me: "me", Outcome: &watch.PollOutcome{}, Repos: repos}}
		h.engine.executor = stressExecutor{fakeExecutor: h.exec, pool: h.engine.pool, t: t}
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		var peakA, peakB int
		fault := 0
		completedB := 0
		for round := range 18 {
			att := h.awaitStarted()
			h.barrier()
			_, _, _, live := h.engine.pool.EndpointCapacities([]string{"p1/model-a", "p2/model-b"})
			peakA = max(peakA, live[0].PRInUse)
			peakB = max(peakB, live[1].PRInUse)
			if att.PR.Owner == "a" {
				fault++
				switch fault % 4 {
				case 0:
					h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Err: &llm.HTTPError{StatusCode: 503}})
				case 1:
					h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Err: review.ErrModelCapacity})
				case 2:
					_ = h.engine.Cancel(h.ctx, att.PR)
					h.exec.waitCanceled(t, att.ID)
					h.finishAndWait(att.ID, ExecResult{Err: context.Canceled})
				default:
					h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
				}
			} else {
				h.finishAndWait(att.ID, ExecResult{Model: "p2/model-b", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
				completedB++
			}
			// Hot-adjust model-a cap mid-stress and advance clock across cooldown windows.
			if round == 6 {
				h.cfg.Models = maps.Clone(h.cfg.Models)
				h.cfg.Models["p1/model-a"] = store.ModelSettings{MaxPRConcurrency: 2, MaxConcurrency: 8}
				h.engine.ConfigChanged()
			}
			if round == 10 {
				h.cfg.Models = maps.Clone(h.cfg.Models)
				h.cfg.Models["p1/model-a"] = store.ModelSettings{MaxPRConcurrency: 3, MaxConcurrency: 12}
				h.engine.ConfigChanged()
				h.advance(6 * time.Minute)
			}
			if completedB >= 6 {
				break
			}
		}

		// Drain any remaining running attempts cleanly.
		for {
			select {
			case att := <-h.exec.started:
				h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
			case <-time.After(100 * time.Millisecond):
				goto drained
			}
		}
	drained:
		h.barrier()
		if peakA != 3 || peakB != 3 || completedB != 6 {
			t.Fatalf("want both models saturated at 3 and six B completions, got A=%d B=%d completed=%d", peakA, peakB, completedB)
		}
		gIn, gRes, _, caps := h.engine.pool.EndpointCapacities([]string{"p1/model-a", "p2/model-b"})
		if gIn != 0 || gRes != 0 {
			t.Fatalf("leaked global pool slots after stress: in=%d res=%d", gIn, gRes)
		}
		for _, c := range caps {
			if c.PRInUse != 0 || c.WorkerInUse != 0 || c.WorkerReserved != 0 {
				t.Fatalf("leaked per-model pool slot after stress: %+v", c)
			}
		}
	})
}

// TestFaultIsolationSoak runs a time-bounded local soak test when
// MARGO_SOAK_DURATION (e.g. "2m" or "30m") is set, periodically injecting
// slow/503/429/capacity-yield/cancel/hot-reload events and asserting bounded
// goroutines, bounded memory trend, zero oversubscription, and zero residual slots.
func TestFaultIsolationSoak(t *testing.T) {
	rawDur := strings.TrimSpace(os.Getenv("MARGO_SOAK_DURATION"))
	if rawDur == "" {
		t.Skip("set MARGO_SOAK_DURATION (e.g. 2m or 30m) to run sustained soak test")
	}
	dur, err := time.ParseDuration(rawDur)
	if err != nil || dur <= 0 {
		t.Fatalf("invalid MARGO_SOAK_DURATION=%q: %v", rawDur, err)
	}
	start := time.Now()
	deadline := start.Add(dur)
	var baseline runtime.MemStats
	var baseG int
	for cycle := 1; time.Now().Before(deadline); cycle++ {
		// Bound the test event history and compare post-shutdown live memory
		// at the same workload, including all engine and fixture cleanup.
		if !t.Run(fmt.Sprintf("cycle-%d", cycle), func(t *testing.T) {
			runFaultIsolationCycle(t, deadline)
		}) {
			t.FailNow()
		}
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		g := runtime.NumGoroutine()
		if cycle == 1 {
			baseline, baseG = ms, g
		}
		t.Logf("cycle=%d elapsed=%s post-shutdown goroutines=%d heapMB=%.2f", cycle, time.Since(start), g, float64(ms.HeapAlloc)/(1024*1024))
		if g > baseG+10 || ms.HeapAlloc > baseline.HeapAlloc+16<<20 {
			t.Fatalf("post-shutdown growth at cycle %d: goroutines=%d->%d heap=%d->%d", cycle, baseG, g, baseline.HeapAlloc, ms.HeapAlloc)
		}
		if time.Until(deadline) < time.Second {
			time.Sleep(time.Until(deadline))
			break
		}
	}
}

func runFaultIsolationCycle(t *testing.T, deadline time.Time) {
	h := newHarness(t)
	h.cfg.Concurrency = 10
	h.cfg.WorkerConcurrency = 40
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 100000
	h.cfg.Watch.Limits.PerDay = 100000
	h.cfg.Model = "p1/model-a"
	h.cfg.Models = map[string]store.ModelSettings{
		"p1/model-a": {MaxPRConcurrency: 8, MaxConcurrency: 32},
		"p2/model-b": {MaxPRConcurrency: 8, MaxConcurrency: 32},
	}
	h.cfg.Routes = []store.RouteConfig{
		{Name: "b", Repos: []string{"b/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
		{Name: "a", Action: store.RouteActionReview},
	}
	h.watcher.results = []watch.Result{{Me: "me", Outcome: &watch.PollOutcome{}}}
	h.start()
	defer h.stop()
	h.releasePoll()

	start := time.Now()
	warmupAt := start.Add(min(10*time.Second, time.Until(deadline)/5))
	var warmupRecorded bool
	var warmupGoroutines int
	var warmupHeapMB float64
	var peakA, peakB, totalRounds, completedB int

	var faults [5]int
	capA := 8
	for totalRounds < 250 && (totalRounds == 0 || time.Now().Before(deadline)) {
		totalRounds++
		head := fmt.Sprintf("sha-%d", totalRounds)
		if err := h.engine.call(h.ctx, func() error {
			now := h.clock.Now()
			for i := range 10 {
				owner := "a"
				if i >= 8 {
					owner = "b"
				}
				key := state.NewPRKey(owner, fmt.Sprintf("r%d", i), i+1)
				h.engine.observeOpenPull(key, openPull(key.Number, "me", head), now)
			}
			h.engine.decideAndDispatch(nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		h.advance(2 * time.Millisecond)

		// Drain started attempts for this wave with mixed fault injection.
		drained := 0
		for drained < 10 {
			select {
			case att := <-h.exec.started:
				drained++
				_, _, _, caps := h.engine.pool.EndpointCapacities([]string{"p1/model-a", "p2/model-b"})
				if caps[0].PRInUse > peakA {
					peakA = caps[0].PRInUse
				}
				if caps[1].PRInUse > peakB {
					peakB = caps[1].PRInUse
				}
				if caps[0].PRInUse > capA || caps[1].PRInUse > 8 || caps[0].PRInUse+caps[1].PRInUse > 10 {
					t.Fatalf("round=%d oversubscription: A=%d B=%d", totalRounds, caps[0].PRInUse, caps[1].PRInUse)
				}
				if att.PR.Owner == "a" {
					mode := (totalRounds + att.PR.Number) % len(faults)
					faults[mode]++
					if mode == 4 {
						time.Sleep(40 * time.Millisecond)
					}
					switch mode {
					case 0:
						h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Err: &llm.HTTPError{StatusCode: 503}})
					case 1:
						h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Err: &llm.HTTPError{StatusCode: 429, RetryAfter: time.Minute}})
					case 2:
						_ = h.engine.Cancel(h.ctx, att.PR)
						h.exec.waitCanceled(t, att.ID)
						h.finishAndWait(att.ID, ExecResult{Err: context.Canceled})
					case 3:
						h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Err: review.ErrModelCapacity})
					default:
						h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
					}
				} else {
					h.finishAndWait(att.ID, ExecResult{Model: "p2/model-b", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
					completedB++
				}
			case <-time.After(150 * time.Millisecond):
				drained = 10
			}
		}
		if totalRounds%5 == 0 {
			// A lower limit applies to new admissions only. Settle old lanes
			// first so the next sample measures only post-reload admissions.
			for {
				h.barrier()
				_, _, _, live := h.engine.pool.EndpointCapacities([]string{"p1/model-a", "p2/model-b"})
				if live[0].PRInUse+live[1].PRInUse == 0 {
					break
				}
				att := h.awaitStarted()
				h.finishAndWait(att.ID, ExecResult{Model: att.Params.Model, Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
			}
			if err := h.engine.call(h.ctx, func() error {
				capA = 12 - capA
				h.cfg.Models = maps.Clone(h.cfg.Models)
				h.cfg.Models["p1/model-a"] = store.ModelSettings{MaxPRConcurrency: capA, MaxConcurrency: capA * 4}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			h.engine.ConfigChanged()
			h.barrier()
		}
		h.advance(6 * time.Minute)
		if totalRounds%250 == 0 {
			runtime.GC()
			var sample runtime.MemStats
			runtime.ReadMemStats(&sample)
			t.Logf("round=%d elapsed=%v goroutines=%d heapMB=%.2f tracked=%d queuedStarts=%d completedB=%d", totalRounds, time.Since(start), runtime.NumGoroutine(), float64(sample.HeapAlloc)/(1024*1024), len(h.engine.Snapshot().PRs), len(h.exec.started), completedB)
		}
		if !warmupRecorded && time.Now().After(warmupAt) {
			runtime.GC()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			warmupGoroutines = runtime.NumGoroutine()
			warmupHeapMB = float64(ms.HeapAlloc) / (1024 * 1024)
			warmupRecorded = true
		}
	}

	// Drain any stragglers and inspect residuals.
	for {
		select {
		case att := <-h.exec.started:
			h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
		case <-time.After(100 * time.Millisecond):
			goto doneDrain
		}
	}
doneDrain:
	h.barrier()
	runtime.GC()
	var endMS runtime.MemStats
	runtime.ReadMemStats(&endMS)
	endGoroutines := runtime.NumGoroutine()
	endHeapMB := float64(endMS.HeapAlloc) / (1024 * 1024)

	gIn, gRes, _, caps := h.engine.pool.EndpointCapacities([]string{"p1/model-a", "p2/model-b"})
	t.Logf("SOAK SUMMARY modes=%v duration=%s rounds=%d completedB=%d peakA=%d peakB=%d residualGlobal=(%d,%d) goroutines=(warmup=%d,end=%d) heapMB=(warmup=%.2f,end=%.2f)",
		faults, time.Since(start), totalRounds, completedB, peakA, peakB, gIn, gRes, warmupGoroutines, endGoroutines, warmupHeapMB, endHeapMB)
	if completedB == 0 || peakA < 2 || peakB < 1 {
		t.Fatal("soak did not exercise concurrent traffic on both models")
	}
	if gIn != 0 || gRes != 0 {
		t.Fatalf("residual global pool slots: in=%d res=%d", gIn, gRes)
	}
	for _, c := range caps {
		if c.PRInUse != 0 || c.WorkerInUse != 0 || c.WorkerReserved != 0 {
			t.Fatalf("residual model slot: %+v", c)
		}
	}
	if warmupRecorded && endGoroutines > warmupGoroutines+25 {
		t.Fatalf("goroutine growth detected: warmup=%d end=%d", warmupGoroutines, endGoroutines)
	}
}
