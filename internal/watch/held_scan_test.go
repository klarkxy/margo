package watch

import (
	"context"
	"fmt"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSharedRecoverySkipsUnadmittedLists(t *testing.T) {
	now := time.Unix(1900000000, 0)
	clock := func() time.Time { return now }
	gate := policy.NewGitHubReadGate(clock, func(time.Duration) time.Duration { return 0 })
	var requests, denied atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= 3 {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		select {
		case <-release:
		case <-time.After(3 * time.Second):
			t.Error("concurrent callers never denied")
		}
		fmt.Fprint(w, "[]")
	}))
	defer srv.Close()
	c := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	w := New(Options{GitHub: c, Now: clock})
	ctx := gh.WithReadAdmission(t.Context(), func(ctx context.Context, host, id, repo, op string) (func(error), error) {
		p, _ := gate.Acquire(ctx, policy.GitHubReadKey{Host: host, Identity: id, Repo: repo, Operation: op})
		if p == nil {
			if denied.Add(1) == 7 {
				close(release)
			}
			return nil, gh.ErrReadHeld
		}
		return p.Record, nil
	})
	var cfg store.Config
	for i := range 8 {
		name := fmt.Sprintf("o/r%d", i)
		cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: name, Watch: true})
		w.discovery.scans[name] = RepoScan{State: "success", LastAttemptAt: now, LastSuccessAt: now, LastOpenCount: 1}
		if i < 3 {
			if res := w.FetchPulls(ctx, cfg.Repos[i]); res.Err == nil {
				t.Fatal("missing 503")
			}
		}
	}
	now = now.Add(time.Minute)
	out := &PollOutcome{}
	results, valid := w.FetchAllPulls(ctx, cfg.Repos, out)
	w.recordScans(ctx, cfg, cfg.Repos, results, valid, out)
	if requests.Load() != 4 || denied.Load() != 7 || out.Summary.SkippedRepos != 7 {
		t.Fatalf("HTTP=%d denied=%d skipped=%d", requests.Load(), denied.Load(), out.Summary.SkippedRepos)
	}
	for i, r := range results {
		scan := w.discovery.scans[r.Repo]
		if r.Err != nil || !valid[i] || scan.State != "success" || w.Scope(cfg, r.Repo).AutoHoldReason != "" {
			t.Fatalf("%s result=%+v scan=%+v", r.Repo, r, scan)
		}
		if r.Skipped && (scan.LastAttemptAt.Equal(now) || scan.LastOpenCount != 1) {
			t.Fatal("held read overwrote previous scan")
		}
	}
	if !w.discovery.lastFullCoverage.IsZero() {
		t.Fatal("skipped lists advanced full coverage")
	}
}
