package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestPollOnceConcurrentReposAnd304FastPath(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var pullRequests atomic.Int32
	var notModified atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"login":"me"}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/repos/o/repo-") && strings.HasSuffix(r.URL.Path, "/pulls") {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			pullRequests.Add(1)
			time.Sleep(20 * time.Millisecond)

			etag := `W/"etag-` + r.URL.Path + `"`
			if r.Header.Get("If-None-Match") == etag {
				notModified.Add(1)
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", etag)
			fmt.Fprint(w, "["+prJSON(1, "me", "OWNER", "sha1", false)+"]")
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	var repos []store.RepoConfig
	for i := 1; i <= 12; i++ {
		repos = append(repos, store.RepoConfig{Name: fmt.Sprintf("o/repo-%02d", i), Watch: true})
	}
	cfg := store.Config{
		Model: "m",
		Repos: repos,
		Watch: store.WatchConfig{Who: "mine", Debounce: "3m"},
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	client := &gh.Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	svc := New(Options{
		DB:         db,
		GitHub:     client,
		Now:        func() time.Time { return now },
		LoadConfig: func() (store.Config, error) { return cfg, nil },
		Review: func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
			return runner.PRResult{}, nil
		},
		WorkerTick: time.Millisecond,
	})

	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatalf("first PollOnce: %v", err)
	}
	if got := pullRequests.Load(); got != 12 {
		t.Fatalf("expected 12 repo polls, got %d", got)
	}
	if got := maxInFlight.Load(); got < 2 || got > watch.MaxPollConcurrency {
		t.Fatalf("expected bounded concurrency in [2, %d], got %d", watch.MaxPollConcurrency, got)
	}
	if got := len(db.ListPulls()); got != 12 {
		t.Fatalf("expected 12 stored pulls, got %d", got)
	}

	// Second poll hits 304 for all 12 repos and still enqueues all 12 PRs after debounce.
	now = now.Add(4 * time.Minute)
	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	if got := notModified.Load(); got != 12 {
		t.Fatalf("expected 12 HTTP 304 responses, got %d", got)
	}
	assertSuccessfulPoll(t, svc, now)
	if got := svc.Health().PollSummary; got != nil {
		t.Fatalf("HTTP 304 poll summary = %+v", got)
	}
	jobs, err := db.ListJobs(50)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if got := len(jobs); got != 12 {
		t.Fatalf("expected 12 enqueued watch jobs after debounce on 304 fast-path, got %d", got)
	}
}
