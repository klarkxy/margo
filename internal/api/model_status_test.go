package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestStatusAggregatesModelsAndDeduplicatesWaitingPRs(t *testing.T) {
	h := enginetest.New(t, enginetest.Options{
		NoAutoStart: true,
		Config: func(c *store.Config) {
			c.Concurrency = 1
			c.WorkerConcurrency = 4
			c.Watch.Debounce = "1ms"
			c.Model = "p1/model-a"
			c.Providers = []store.ProviderConfig{
				{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://secret-a.example.internal/v1"},
				{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://secret-b.example.internal/v1"},
			}
			c.Pools = map[string]store.PoolConfig{
				"dual": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/model-a", "p2/model-b"}},
			}
			c.Models = map[string]store.ModelSettings{
				"p1/model-a": {MaxPRConcurrency: 1, MaxConcurrency: 2},
			}
			c.Routes = []store.RouteConfig{
				{Name: "pool-route", Repos: []string{"pool/*"}, Action: store.RouteActionReview, Model: "@dual"},
				{Name: "default-route", Action: store.RouteActionReview},
			}
		},
	})
	h.Watcher.Results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "a/r1", Owner: "a", RepoName: "r1", Pulls: []gh.Pull{{Number: 1, State: "open", Title: "A1", Author: "me", HeadSHA: "h1"}}},
			{Repo: "pool/r1", Owner: "pool", RepoName: "r1", Pulls: []gh.Pull{{Number: 1, State: "open", Title: "P1", Author: "me", HeadSHA: "h2"}}},
		},
	}}
	h.Start()
	h.ReleasePoll()
	h.Clock.Advance(2 * time.Millisecond)

	att := h.AwaitStarted()
	defer h.Executor.Finish(att.ID, engine.ExecResult{Model: "p1/model-a"})
	h.Barrier()

	handler := NewServer(Backend{Engine: h.Engine})
	handler.addr, handler.token = "127.0.0.1:0", "test"
	req := httptest.NewRequest("GET", "http://"+handler.addr+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+handler.token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/api/status = %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "secret-a") || strings.Contains(body, "secret-b") {
		t.Fatalf("/api/status leaked private provider URL: %s", body)
	}
	var st Status
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Models) != 2 {
		t.Fatalf("status.Models = %+v, want 2 canonical models", st.Models)
	}
	// Unique waiting PRs is 1 (pool/r1#1), even though pool/r1#1 references both A and B!
	if st.WaitingPRs != 1 {
		t.Fatalf("status.WaitingPRs = %d, want 1 deduplicated waiting PR", st.WaitingPRs)
	}
	byModel := map[string]engine.ModelStatus{}
	for _, m := range st.Models {
		byModel[m.Model] = m
	}
	ma, mb := byModel["p1/model-a"], byModel["p2/model-b"]
	if ma.Health != "healthy" || ma.PRLimit != 1 || ma.WorkerLimit != 2 || ma.WaitingPRs != 1 {
		t.Fatalf("model-a status = %+v", ma)
	}
	if mb.Health != "healthy" || mb.PRLimit != 0 || mb.WorkerLimit != 0 || mb.WaitingPRs != 1 {
		t.Fatalf("model-b status = %+v (PRLimit=0 means unlimited)", mb)
	}
}
