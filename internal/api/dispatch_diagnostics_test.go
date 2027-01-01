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

func TestPullsAndTimelineExposeDispatchDiagnosticsWithoutSensitiveData(t *testing.T) {
	h := enginetest.New(t, enginetest.Options{
		NoAutoStart: true,
		Config: func(c *store.Config) {
			c.Concurrency = 1
			c.Watch.Debounce = "1ms"
			c.Model = "p1/model-a"
			c.Providers = []store.ProviderConfig{
				{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://private-a.example.internal/v1"},
				{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://private-b.example.internal/v1"},
			}
			c.Routes = []store.RouteConfig{
				{Name: "route-b", Repos: []string{"z/*"}, Action: store.RouteActionReview, Model: "p2/model-b"},
				{Name: "default-a", Action: store.RouteActionReview},
			}
		},
	})
	h.Watcher.Results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "a/r1", Owner: "a", RepoName: "r1", Pulls: []gh.Pull{{Number: 1, State: "open", Title: "A", Author: "me", HeadSHA: "ha1"}}},
			{Repo: "z/b1", Owner: "z", RepoName: "b1", Pulls: []gh.Pull{{Number: 1, State: "open", Title: "B", Author: "me", HeadSHA: "hb1"}}},
		},
	}}
	h.Start()
	h.ReleasePoll()
	h.Clock.Advance(2 * time.Millisecond)

	attA := h.AwaitStarted()
	defer h.Executor.Finish(attA.ID, engine.ExecResult{Model: "p1/model-a"})
	h.Barrier()

	handler := NewServer(Backend{Engine: h.Engine})
	handler.addr, handler.token = "127.0.0.1:0", "test"
	get := func(path, etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "http://"+handler.addr+path, nil)
		req.Header.Set("Authorization", "Bearer "+handler.token)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	// GET /api/pulls returns dispatch diagnostics for waiting PR z/b1#1.
	wPulls := get("/api/pulls", "")
	if wPulls.Code != http.StatusOK {
		t.Fatalf("/api/pulls status = %d: %s", wPulls.Code, wPulls.Body.String())
	}
	if strings.Contains(wPulls.Body.String(), "private-a") || strings.Contains(wPulls.Body.String(), "private-b") {
		t.Fatalf("/api/pulls leaked private provider URL: %s", wPulls.Body.String())
	}
	var pullsResp struct {
		Pulls []engine.PRView `json:"pulls"`
	}
	if err := json.Unmarshal(wPulls.Body.Bytes(), &pullsResp); err != nil {
		t.Fatal(err)
	}
	var bPull *engine.PRView
	for i := range pullsResp.Pulls {
		if pullsResp.Pulls[i].Key.String() == "z/b1#1" {
			bPull = &pullsResp.Pulls[i]
		}
	}
	if bPull == nil || bPull.Dispatch == nil || bPull.Dispatch.WaitReason != engine.WaitReasonGlobalPRCapacity {
		t.Fatalf("z/b1#1 in /api/pulls = %+v, want wait_reason=global_pr_capacity", bPull)
	}

	// GET /api/pulls/z/b1/1/timeline returns dispatch events even though z/b1#1 never started.
	wTL := get("/api/pulls/z/b1/1/timeline", "")
	if wTL.Code != http.StatusOK {
		t.Fatalf("timeline status = %d: %s", wTL.Code, wTL.Body.String())
	}
	var tl Timeline
	if err := json.Unmarshal(wTL.Body.Bytes(), &tl); err != nil {
		t.Fatal(err)
	}
	if len(tl.Events) != 0 {
		t.Fatalf("expected 0 attempt events for never-started PR, got %d", len(tl.Events))
	}
	if len(tl.Dispatch) == 0 || tl.Dispatch[len(tl.Dispatch)-1].WaitReason != engine.WaitReasonGlobalPRCapacity {
		t.Fatalf("expected dispatch timeline for never-started PR, got %+v", tl.Dispatch)
	}

	// Completing A changes capacity and invalidates /api/pulls ETag.
	etag1 := wPulls.Header().Get("ETag")
	h.Executor.Finish(attA.ID, engine.ExecResult{Model: "p1/model-a"})
	attB := h.AwaitStarted()
	defer h.Executor.Finish(attB.ID, engine.ExecResult{Model: "p2/model-b"})
	h.Barrier()

	wPulls2 := get("/api/pulls", etag1)
	if wPulls2.Code != http.StatusOK {
		t.Fatalf("expected /api/pulls ETag to invalidate on capacity/dispatch change, got %d", wPulls2.Code)
	}
}
