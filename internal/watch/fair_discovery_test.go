package watch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func scanConfig(n int) store.Config {
	var cfg store.Config
	for i := 0; i < n; i++ {
		cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: fmt.Sprintf("o/r%02d", i), Watch: true})
	}
	return cfg
}

func scanContext(ctx context.Context, gate *policy.GitHubReadGate) context.Context {
	ctx = WithScanGate(policy.WithDiscoveryReads(ctx), gate)
	return gh.WithReadAdmission(ctx, func(ctx context.Context, host, id, repo, op string) (func(error), error) {
		p, _ := gate.Acquire(ctx, policy.GitHubReadKey{Host: host, Identity: id, Repo: repo, Operation: op})
		if p == nil {
			return nil, gh.ErrReadHeld
		}
		return p.Record, nil
	})
}

func TestFairDiscoveryAndSlowPullPages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := scanConfig(20)
		var calls int
		var order []string
		var slowPages []int
		slow := 21800 * time.Millisecond
		client := &gh.Client{BaseURL: "https://fixture.invalid", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
			h := http.Header{}
			body := "[]"
			switch {
			case r.URL.Path == "/user":
				body = `{"login":"o"}`
			case r.URL.Path == "/graphql":
				body = `{"data":{"viewer":{"login":"o"},"repository":null}}`
			case strings.HasSuffix(r.URL.Path, "/pulls"):
				calls++
				order = append(order, r.URL.Path)
				if r.URL.Path == "/repos/o/r00/pulls" {
					page := 1
					fmt.Sscan(r.URL.Query().Get("page"), &page)
					slowPages = append(slowPages, page)
					if page == 1 || slow > 22*time.Second {
						select {
						case <-time.After(slow):
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					}
					if page < 4 {
						h.Set("Link", fmt.Sprintf(`</repos/o/r00/pulls?page=%d>; rel="next"`, page+1))
					}
					body = fmt.Sprintf(`[{"number":%d,"state":"open","head":{"sha":"h"}}]`, page)
				}
			}
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
		client.Scheduler = gh.NewReadScheduler()
		defer client.Scheduler.Close()
		w := New(Options{GitHub: client})
		ctx := scanContext(t.Context(), policy.NewGitHubReadGate(time.Now, nil))
		poll := func() DiscoverySnapshot {
			t.Helper()
			if _, err := w.Poll(ctx, cfg, nil); err != nil {
				t.Fatal(err)
			}
			return w.DiscoverySnapshot()
		}
		first := poll()
		s := first.Scans["o/r00"]
		if calls != 23 || s.Metrics.HTTP != slow || s.Metrics.Queue <= 0 || s.LastOpenCount != 4 || first.LastFullCoverageAt.IsZero() {
			t.Fatalf("calls=%d scan=%+v coverage=%v", calls, s, first.LastFullCoverageAt)
		}
		t.Logf("20 repos: %d requests, slow repo %+v", calls, s.Metrics)
		slowPages = nil
		slow = 26 * time.Second
		order = nil
		second := poll()
		for i, page := range slowPages {
			if page != i+1 {
				t.Fatalf("repeated or skipped slow page: %v", slowPages)
			}
		}
		s = second.Scans["o/r00"]
		if len(order) == 0 || len(order) >= 4 || s.ErrorCode != "partial_timeout" || !second.LastFullCoverageAt.Equal(first.LastFullCoverageAt) || s.LastOpenCount != 4 || second.AutoHolds["o/r00"] == "" || second.Scans["o/r19"].State != "not_attempted" {
			t.Fatalf("order=%v scan=%+v tail=%+v", order, s, second.Scans["o/r19"])
		}
		order = nil
		slow = 0
		third := poll()
		if order[0] == "/repos/o/r00/pulls" || third.Scans["o/r19"].State != "success" || !third.LastFullCoverageAt.After(first.LastFullCoverageAt) {
			t.Fatalf("recovery order=%v tail=%+v", order, third.Scans["o/r19"])
		}
	})
}

func TestScanSharedCooldownRecovery(t *testing.T) {
	now := time.Unix(1800000000, 0)
	clock := func() time.Time { return now }
	gate := policy.NewGitHubReadGate(clock, func(time.Duration) time.Duration { return 0 })
	ctx := scanContext(t.Context(), gate)
	var calls, active, peak atomic.Int32
	var healthy atomic.Bool
	w := roundWatcher(t, Options{Now: clock}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"o"}`)
			return
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			calls.Add(1)
			n := active.Add(1)
			defer active.Add(-1)
			if n > peak.Load() {
				peak.Store(n)
			}
			if !healthy.Load() {
				w.WriteHeader(503)
				return
			}
		}
		fmt.Fprint(w, "[]")
	})
	cfg := scanConfig(18)
	poll := func() DiscoverySnapshot {
		t.Helper()
		if _, err := w.Poll(ctx, cfg, nil); err != nil {
			t.Fatal(err)
		}
		return w.DiscoverySnapshot()
	}
	before := poll()
	retry := now.Add(time.Minute)
	if calls.Load() != 3 || len(before.Scans) != 18 || len(before.AutoHolds) != 18 {
		t.Fatalf("calls=%d scans=%+v", calls.Load(), before.Scans)
	}
	for k, s := range before.Scans {
		if !s.NextRetryAt.Equal(retry) || !s.LastSuccessAt.IsZero() || (k >= "o/r03" && (s.State != "cooldown" || !s.LastAttemptAt.IsZero())) {
			t.Fatalf("%s %+v", k, s)
		}
	}
	healthy.Store(true)
	now = retry
	after := poll()
	if calls.Load() != 21 || peak.Load() != 1 || len(after.AutoHolds) != 0 || !after.LastFullCoverageAt.Equal(now) {
		t.Fatalf("calls=%d peak=%d coverage=%v holds=%v", calls.Load(), peak.Load(), after.LastFullCoverageAt, after.AutoHolds)
	}
	for k, s := range after.Scans {
		if !s.LastSuccessAt.Equal(now) || !s.NextRetryAt.IsZero() {
			t.Fatalf("%s %+v", k, s)
		}
	}
	t.Logf("18 repos: 3 failures, 15 held, retry=%v, 18 recovered, last success=%v peak=%d", retry, now, peak.Load())
}

func TestSecondPage503DefersOnlyOneRepo(t *testing.T) {
	now := time.Unix(1800000000, 0)
	clock := func() time.Time { return now }
	gate := policy.NewGitHubReadGate(clock, func(time.Duration) time.Duration { return 0 })
	ctx := scanContext(t.Context(), gate)
	cache := NewMemoryPullsCache()
	var broken atomic.Bool
	var calls atomic.Int32
	w := roundWatcher(t, Options{Now: clock, Pulls: cache}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"o"}`)
			return
		case "/repos/o/r00/pulls":
			calls.Add(1)
			if broken.Load() {
				if r.URL.Query().Has("page") {
					w.WriteHeader(503)
					return
				}
				w.Header().Set("Link", `</repos/o/r00/pulls?page=2>; rel="next"`)
				break
			}
			w.Header().Set("ETag", "v1")
			if r.Header.Get("If-None-Match") == "v1" {
				w.WriteHeader(304)
				return
			}
			fmt.Fprint(w, `[{"number":9,"state":"open","head":{"sha":"old"}}]`)
			return
		}
		fmt.Fprint(w, "[]")
	})
	poll := func() DiscoverySnapshot {
		t.Helper()
		res, err := w.Poll(ctx, scanConfig(2), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range res.Repos {
			if err := w.SavePullsCache(r); err != nil {
				t.Fatal(err)
			}
		}
		return w.DiscoverySnapshot()
	}
	first := poll()
	trusted, _ := cache.GetPullsCache("o/r00")
	broken.Store(true)
	now = now.Add(time.Second)
	failed := poll()
	s := failed.Scans["o/r00"]
	after, _ := cache.GetPullsCache("o/r00")
	if trusted == "" || trusted != after || s.ErrorCode != "partial_http_503" || s.LastOpenCount != 1 || !s.LastSuccessAt.Equal(first.LastFullCoverageAt) || failed.AutoHolds["o/r00"] == "" || !failed.Scans["o/r01"].LastSuccessAt.Equal(now) {
		t.Fatalf("partial %+v", failed)
	}
	broken.Store(false)
	now = now.Add(time.Second)
	held := poll()
	if calls.Load() != 3 || held.Scans["o/r00"].State != "cooldown" || held.Scans["o/r01"].State != "success" {
		t.Fatalf("cooldown %+v", held)
	}
	now = s.NextRetryAt
	recovered := poll()
	if calls.Load() != 4 || recovered.Scans["o/r00"].LastOpenCount != 1 || !recovered.LastFullCoverageAt.Equal(now) || len(recovered.AutoHolds) != 0 {
		t.Fatalf("recovery %+v", recovered)
	}
}

func TestPullPageAdmissionDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		expire bool
		after  int
		want   string
	}{
		{"expired after first page", true, 1, "partial_timeout"},
		{"busy after first page", false, 1, "partial_permit"},
		{"expired before dispatch", true, 0, "permit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				c := &gh.Client{BaseURL: "https://fixture.invalid", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					return &http.Response{StatusCode: 200, Header: http.Header{"Link": {`</repos/o/r00/pulls?page=2>; rel="next"`}}, Body: io.NopCloser(strings.NewReader("[]"))}, nil
				})}}
				w := New(Options{GitHub: c})
				cfg := scanConfig(1)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				ctx = gh.WithReadAdmission(ctx, func(ctx context.Context, _, _, _, _ string) (func(error), error) {
					if calls < tc.after {
						return nil, nil
					}
					if tc.expire {
						<-ctx.Done()
					}
					return nil, gh.ErrReadHeld
				})
				out := &PollOutcome{}
				results, valid := w.FetchAllPulls(ctx, cfg.Repos, out)
				w.recordScans(ctx, cfg, cfg.Repos, results, valid, out)
				s := w.DiscoverySnapshot().Scans["o/r00"]
				if calls != tc.after || s.Metrics.Requests != tc.after || s.Metrics.Pages != tc.after || s.ErrorCode != tc.want || s.LastAttemptAt.IsZero() != (tc.after == 0) || !s.LastSuccessAt.IsZero() {
					t.Fatalf("calls=%d scan=%+v want=%s", calls, s, tc.want)
				}
			})
		})
	}
}
