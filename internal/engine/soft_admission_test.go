package engine

import (
	"net/http"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestSoftDegradeAdmissionDoesNotCountOwnLane(t *testing.T) {
	for _, tc := range []struct {
		name, strategy, wantKey string
		manual                  bool
	}{
		{"manual_round_robin", store.PoolStrategyRoundRobin, "", true},
		{"manual_failover", store.PoolStrategyFailover, "", true},
		{"watch_round_robin", store.PoolStrategyRoundRobin, "p1/model-a\x00p2/model-b", false},
		{"watch_failover", store.PoolStrategyFailover, "p1/model-a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Concurrency = 2
			h.cfg.Watch.Debounce = "1ms"
			h.cfg.Model = "@ab"
			h.cfg.Pools = map[string]store.PoolConfig{
				"ab": {Strategy: tc.strategy, Models: []string{"p1/model-a", "p2/model-b"}},
			}
			key := state.NewPRKey("o", "r", 1)
			if !tc.manual {
				h.watcher.results = []watch.Result{{Me: "me", Repos: []watch.RepoPulls{
					{Repo: "o/r", Owner: "o", RepoName: "r", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				}}}
			}
			h.start()
			defer h.stop()
			h.releasePoll()
			a := h.engine.breakerKey("p1/model-a")
			failure := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable}
			now := h.clock.Now()
			h.engine.breakers.RecordSoftSignal(a, "one", "e1", failure, now)
			if !h.engine.breakers.RecordSoftSignal(a, "two", "e2", failure, now) {
				t.Fatal("expected soft degradation before admission")
			}
			if tc.manual {
				if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "@ab"}, "cli"); err != nil {
					t.Fatal(err)
				}
			} else {
				h.advance(2 * time.Millisecond)
			}
			att := h.awaitStarted()
			if att.PR != key || att.Priority != tc.manual || h.engine.pool.InUsePRFor("p1/model-a") != 1 {
				t.Fatalf("unexpected admission: %+v", att)
			}
			if err := h.engine.call(h.ctx, func() error {
				if next := h.engine.admissionEndpointsForPR(nil); len(next) != 1 || next[0] != "p2/model-b" {
					t.Errorf("next ordinary admission with A in flight = %v, want only B", next)
				}
				if h.engine.lastModel != tc.wantKey {
					t.Errorf("fairness cursor = %q, want pre-admission key %q", h.engine.lastModel, tc.wantKey)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			h.finishAndWait(att.ID, ExecResult{Model: "p1/model-a", Draft: draftFor("o", "r", 1, att.Head)})
		})
	}
}
