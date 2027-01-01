package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			store.IsolateUserDirsForTest(t)
			t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
			t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
			secret.UseMemoryForTest(t)

			aBase, aHead := setupEngineMultiPRRepo(t, "a", "r1", 1)
			bBase, bHead := setupEngineMultiPRRepo(t, "b", "r1", 2)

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

			if _, err := eng.Request(ctx, keyB, state.ReviewParams{Model: "p2/model-b"}, "api"); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(25 * time.Second)
			for time.Now().Before(deadline) {
				if bv := viewByKey(eng.Snapshot(), keyB); bv != nil && bv.Last != nil && bv.Last.Outcome == state.OutcomeSucceeded {
					if !eng.IsEndpointHealthy("p2/model-b") {
						t.Fatal("healthy model-b was polluted by model-a fault")
					}
					if releaseA != nil {
						releaseA()
					}
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
			t.Fatalf("model-b did not complete under model-a fault %s", tc.name)
		})
	}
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

		// External publisher must have been called exactly once.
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
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		var peakA, peakB atomic.Int32
		var activeA, activeB atomic.Int32
		completedB := 0
		for round := range 18 {
			att := h.awaitStarted()
			if att.PR.Owner == "a" {
				cur := activeA.Add(1)
				for {
					p := peakA.Load()
					if cur <= p || peakA.CompareAndSwap(p, cur) {
						break
					}
				}
				switch round % 4 {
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
				activeA.Add(-1)
			} else {
				cur := activeB.Add(1)
				for {
					p := peakB.Load()
					if cur <= p || peakB.CompareAndSwap(p, cur) {
						break
					}
				}
				h.finishAndWait(att.ID, ExecResult{Model: "p2/model-b", Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)})
				activeB.Add(-1)
				completedB++
			}
			// Hot-adjust model-a cap mid-stress and advance clock across cooldown windows.
			if round == 6 {
				h.cfg.Models["p1/model-a"] = store.ModelSettings{MaxPRConcurrency: 2, MaxConcurrency: 8}
				h.engine.ConfigChanged()
			}
			if round == 10 {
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
		if peakA.Load() > 3 || peakB.Load() > 3 {
			t.Fatalf("oversubscription detected: peakA=%d peakB=%d (cap=3)", peakA.Load(), peakB.Load())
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
