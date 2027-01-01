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
					_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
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
		if s.Metrics.Failure != gh.PullFailureRoundBudget || s.Metrics.FailedPage != 3 || s.Metrics.Pages != 2 || s.Metrics.HTTP < 52*time.Second || s.Metrics.FailedHTTP >= 30*time.Second {
			t.Fatalf("expected round_budget on page 3, got metrics=%+v", s.Metrics)
		}
		order = nil
		slow = 0
		third := poll()
		if order[0] == "/repos/o/r00/pulls" || third.Scans["o/r19"].State != "success" || !third.LastFullCoverageAt.After(first.LastFullCoverageAt) {
			t.Fatalf("recovery order=%v tail=%+v", order, third.Scans["o/r19"])
		}
	})
}

func TestMultiRoundOverlapSlowPagesAndFairRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := scanConfig(4)
		cache := NewMemoryPullsCache()
		var mode string
		var order []string
		client := &gh.Client{BaseURL: "https://fixture.invalid", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
			h := http.Header{}
			body := "[]"
			switch {
			case r.URL.Path == "/user":
				body = `{"login":"o"}`
			case r.URL.Path == "/graphql":
				body = `{"data":{"viewer":{"login":"o"},"repository":null}}`
			case strings.HasSuffix(r.URL.Path, "/pulls"):
				order = append(order, r.URL.Path)
				if r.URL.Path == "/repos/o/r00/pulls" {
					page := 1
					_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
					switch mode {
					case "overlap":
						time.Sleep(150 * time.Millisecond)
						if page < 4 {
							h.Set("Link", fmt.Sprintf(`</repos/o/r00/pulls?page=%d>; rel="next"`, page+1))
						}
						prNum := 100 + page
						if page == 4 {
							prNum = 103 // Overlap between pages 3 and 4.
						}
						h.Set("ETag", fmt.Sprintf("overlap-%d", page))
						body = fmt.Sprintf(`[{"number":%d,"state":"open","head":{"sha":"h%d"}}]`, prNum, prNum)
					case "page_timeout":
						delay := 200 * time.Millisecond
						if page == 2 {
							delay = 40 * time.Second // Exceeds 30s single-page limit while round budget remains.
						}
						select {
						case <-time.After(delay):
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
						if page < 4 {
							h.Set("Link", fmt.Sprintf(`</repos/o/r00/pulls?page=%d>; rel="next"`, page+1))
						}
						h.Set("ETag", fmt.Sprintf("slow-%d", page))
						body = fmt.Sprintf(`[{"number":%d,"state":"open","head":{"sha":"h%d"}}]`, 100+page, 100+page)
					case "round_budget":
						select {
						case <-time.After(26 * time.Second):
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
						if page < 4 {
							h.Set("Link", fmt.Sprintf(`</repos/o/r00/pulls?page=%d>; rel="next"`, page+1))
						}
						h.Set("ETag", fmt.Sprintf("budget-%d", page))
						body = fmt.Sprintf(`[{"number":%d,"state":"open","head":{"sha":"h%d"}}]`, 100+page, 100+page)
					default:
						time.Sleep(100 * time.Millisecond)
						etag := fmt.Sprintf("ok-%d", page)
						h.Set("ETag", etag)
						if page < 4 {
							h.Set("Link", fmt.Sprintf(`</repos/o/r00/pulls?page=%d>; rel="next"`, page+1))
						}
						if r.Header.Get("If-None-Match") == etag {
							return &http.Response{StatusCode: http.StatusNotModified, Header: h, Body: http.NoBody}, nil
						}
						body = fmt.Sprintf(`[{"number":%d,"state":"open","head":{"sha":"h%d"}}]`, 100+page, 100+page)
					}
				} else {
					body = `[{"number":1,"state":"open","head":{"sha":"other"}}]`
				}
			}
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
		client.Scheduler = gh.NewReadScheduler()
		defer client.Scheduler.Close()
		w := New(Options{GitHub: client, Pulls: cache})
		ctx := scanContext(t.Context(), policy.NewGitHubReadGate(time.Now, nil))
		poll := func() (Result, DiscoverySnapshot) {
			t.Helper()
			order = nil
			res, err := w.Poll(ctx, cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, repoRes := range res.Repos {
				if err := w.SavePullsCache(repoRes); err != nil {
					t.Fatal(err)
				}
			}
			w.RecordPoll(t.Context(), *res.Outcome)
			return res, w.DiscoverySnapshot()
		}

		// Round 1: healthy baseline establishes trusted 4-page cache and coverage.
		mode = "ok"
		_, round1 := poll()
		trustedCache, _ := cache.GetPullsCache("o/r00")
		if trustedCache == "" || round1.LastFullCoverageAt.IsZero() || round1.Scans["o/r00"].LastOpenCount != 4 || len(round1.AutoHolds) != 0 {
			t.Fatalf("round 1 baseline = %+v cache=%q", round1, trustedCache)
		}

		// Round 2: adjacent-page overlap on pages 3 and 4 preserves cache and scans other repos.
		mode = "overlap"
		_, round2 := poll()
		afterOverlap, _ := cache.GetPullsCache("o/r00")
		s2 := round2.Scans["o/r00"]
		if afterOverlap != trustedCache || s2.State != "failed" || s2.ErrorCode != "partial_overlapping_pages" ||
			s2.Metrics.Failure != gh.PullFailureOverlap || s2.Metrics.FailedPage != 4 || s2.Metrics.OverlapPage != 3 ||
			s2.Metrics.Pages != 3 || s2.Metrics.Requests != 4 || s2.Metrics.FailedQueue <= 0 || s2.Metrics.FailedHTTP <= 0 ||
			s2.Metrics.Queue <= s2.Metrics.FailedQueue || s2.Metrics.HTTP <= s2.Metrics.FailedHTTP ||
			s2.LastOpenCount != 4 || !s2.LastSuccessAt.Equal(round1.LastFullCoverageAt) ||
			round2.AutoHolds["o/r00"] != string(policy.ReasonScanUnverified) || !round2.LastFullCoverageAt.Equal(round1.LastFullCoverageAt) {
			t.Fatalf("round 2 overlap scan=%+v holds=%v", s2, round2.AutoHolds)
		}
		for _, other := range []string{"o/r01", "o/r02", "o/r03"} {
			if round2.Scans[other].State != "success" || round2.AutoHolds[other] != "" {
				t.Fatalf("round 2 starved %s: %+v", other, round2.Scans[other])
			}
		}

		// Round 3: single-page 30s timeout on page 2 while round budget remains; other repos still scan.
		mode = "page_timeout"
		_, round3 := poll()
		afterPageTimeout, _ := cache.GetPullsCache("o/r00")
		s3 := round3.Scans["o/r00"]
		if afterPageTimeout != trustedCache || s3.State != "failed" || s3.ErrorCode != "partial_timeout" ||
			s3.Metrics.Failure != gh.PullFailurePageTimeout || s3.Metrics.FailedPage != 2 || s3.Metrics.Pages != 1 ||
			s3.Metrics.Requests != 2 || s3.Metrics.FailedHTTP != 30*time.Second || s3.Metrics.FailedQueue <= 0 ||
			s3.LastOpenCount != 4 || round3.AutoHolds["o/r00"] != string(policy.ReasonScanUnverified) ||
			!round3.LastFullCoverageAt.Equal(round1.LastFullCoverageAt) {
			t.Fatalf("round 3 page timeout scan=%+v holds=%v", s3, round3.AutoHolds)
		}
		for _, other := range []string{"o/r01", "o/r02", "o/r03"} {
			if round3.Scans[other].State != "success" {
				t.Fatalf("round 3 starved %s after single-page timeout: %+v", other, round3.Scans[other])
			}
		}

		// Round 4: multi-page slow requests exhaust the outer round budget on page 3.
		mode = "round_budget"
		res4, round4 := poll()
		afterBudget, _ := cache.GetPullsCache("o/r00")
		s4 := round4.Scans["o/r00"]
		if afterBudget != trustedCache || s4.State != "failed" || s4.ErrorCode != "partial_timeout" ||
			s4.Metrics.Failure != gh.PullFailureRoundBudget || s4.Metrics.FailedPage != 3 || s4.Metrics.Pages != 2 ||
			s4.Metrics.Requests != 3 || s4.Metrics.FailedHTTP <= 0 || s4.Metrics.FailedHTTP >= 30*time.Second ||
			res4.Outcome.Summary.FailureKind != "timeout" || s4.LastOpenCount != 4 ||
			round4.Scans["o/r01"].State != "not_attempted" || round4.Scans["o/r03"].State != "not_attempted" ||
			!round4.LastFullCoverageAt.Equal(round1.LastFullCoverageAt) {
			t.Fatalf("round 4 budget scan=%+v outcome=%+v r01=%+v", s4, res4.Outcome.Summary, round4.Scans["o/r01"])
		}

		// Round 5: recovery rotates previously unattempted repos first and clears auto-holds.
		mode = "ok"
		_, round5 := poll()
		if len(order) < 4 || order[0] == "/repos/o/r00/pulls" {
			t.Fatalf("round 5 did not rotate unattempted repos ahead of slow repo: order=%v", order)
		}
		s5 := round5.Scans["o/r00"]
		if s5.State != "success" || s5.ErrorCode != "" || s5.Metrics.Failure != "" || s5.Metrics.FailedPage != 0 ||
			s5.Metrics.Pages != 4 || s5.LastOpenCount != 4 || len(round5.AutoHolds) != 0 ||
			!round5.LastFullCoverageAt.After(round1.LastFullCoverageAt) || w.Health().PollSummary != nil {
			t.Fatalf("round 5 recovery scan=%+v holds=%v health=%+v", s5, round5.AutoHolds, w.Health())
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
