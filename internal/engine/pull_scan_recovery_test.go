package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestPullScanFailureLogFormatting(t *testing.T) {
	t.Run("page timeout", func(t *testing.T) {
		m := gh.PullMetrics{
			Pages:       2,
			Requests:    3,
			Queue:       1600 * time.Millisecond,
			HTTP:        42 * time.Second,
			FailedPage:  3,
			FailedQueue: 800 * time.Millisecond,
			FailedHTTP:  30 * time.Second,
			Failure:     gh.PullFailurePageTimeout,
		}
		err := &gh.PullPageError{
			Page:        3,
			Pages:       2,
			Requests:    3,
			Failure:     gh.PullFailurePageTimeout,
			Queue:       m.Queue,
			HTTP:        m.HTTP,
			FailedQueue: m.FailedQueue,
			FailedHTTP:  m.FailedHTTP,
			Cause:       errors.New("GitHub list_pulls: timeout"),
		}
		sig, msg := pullScanFailureLog(watch.RepoPulls{Repo: "o/multi", Metrics: m, Err: err})
		for _, want := range []string{
			"poll o/multi:",
			"pull page 3 failed (page_timeout)",
			"cause=page_timeout",
			"failed_page=3",
			"pages_ok=2",
			"requests=3",
			"queue=1.6s",
			"http=42s",
			"page_queue=800ms",
			"page_http=30s",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("missing %q in %q", want, msg)
			}
		}
		if sig == "" {
			t.Fatal("empty signature")
		}
	})

	t.Run("round budget", func(t *testing.T) {
		m := gh.PullMetrics{
			Pages:       2,
			Requests:    3,
			Queue:       2400 * time.Millisecond,
			HTTP:        72600 * time.Millisecond,
			FailedPage:  3,
			FailedQueue: 800 * time.Millisecond,
			FailedHTTP:  20600 * time.Millisecond,
			Failure:     gh.PullFailureRoundBudget,
		}
		err := &gh.PullPageError{
			Page:    3,
			Pages:   2,
			Failure: gh.PullFailureRoundBudget,
		}
		_, msg := pullScanFailureLog(watch.RepoPulls{Repo: "o/multi", Metrics: m, Err: err})
		for _, want := range []string{
			"round budget exhausted",
			"cause=round_budget",
			"failed_page=3",
			"pages_ok=2",
			"page_queue=800ms",
			"page_http=20.6s",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("missing %q in %q", want, msg)
			}
		}
	})

	t.Run("overlap pages 3 and 4", func(t *testing.T) {
		m := gh.PullMetrics{
			Pages:       3,
			Requests:    4,
			Queue:       2400 * time.Millisecond,
			HTTP:        18200 * time.Millisecond,
			FailedPage:  4,
			OverlapPage: 3,
			FailedQueue: 800 * time.Millisecond,
			FailedHTTP:  6100 * time.Millisecond,
			Failure:     gh.PullFailureOverlap,
		}
		err := &gh.PullPageError{
			Page:        4,
			Pages:       3,
			OverlapPage: 3,
			Failure:     gh.PullFailureOverlap,
			Cause:       errors.New("overlapping pull pages 3 and 4"),
		}
		_, msg := pullScanFailureLog(watch.RepoPulls{Repo: "o/multi", Metrics: m, Err: err})
		for _, want := range []string{
			"overlapping pull pages 3 and 4",
			"cause=overlap",
			"failed_page=4",
			"overlap_page=3",
			"pages_ok=3",
			"requests=4",
			"page_queue=800ms",
			"page_http=6.1s",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("missing %q in %q", want, msg)
			}
		}
	})
}

func TestPullScanDiagnosticsSnapshotSafetyAndAutoRecovery(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeClock()
	book, err := state.OpenBook(st, clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	const secretToken = "ghp_engine_secret_token_490"
	var mu sync.Mutex
	mode := "baseline"
	var roundOrder []string
	var detailProbes atomic.Int32
	var logs []string
	logf := func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	getLogs := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), logs...)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/graphql":
			var req struct{ Variables map[string]string }
			_ = json.NewDecoder(r.Body).Decode(&req)
			fmt.Fprintf(w, `{"data":{"viewer":{"login":"me"},"repository":{"nameWithOwner":"%s/%s","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":1}}}}`, req.Variables["owner"], req.Variables["name"])
		case "/user/repository_invitations":
			fmt.Fprint(w, "[]")
		case "/repos/o/multi/pulls":
			mu.Lock()
			curMode := mode
			roundOrder = append(roundOrder, r.URL.Path)
			mu.Unlock()
			page := 1
			_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
			switch curMode {
			case "overlap":
				if page < 4 {
					w.Header().Set("Link", fmt.Sprintf(`</repos/o/multi/pulls?page=%d>; rel="next"`, page+1))
				}
				prNum := 100 + page
				if page == 4 {
					prNum = 103 // Overlap between pages 3 and 4.
				}
				w.Header().Set("ETag", fmt.Sprintf("ov-%d", page))
				fmt.Fprintf(w, `[{"number":%d,"state":"open","draft":false,"user":{"login":"me"},"author_association":"MEMBER","head":{"sha":"sha-base-%d"},"requested_reviewers":[]}]`, prNum, prNum)
			case "page_timeout":
				if page == 2 {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(5 * time.Second):
						return
					}
				}
				if page < 4 {
					w.Header().Set("Link", fmt.Sprintf(`</repos/o/multi/pulls?page=%d>; rel="next"`, page+1))
				}
				w.Header().Set("ETag", fmt.Sprintf("pt-%d", page))
				fmt.Fprintf(w, `[{"number":%d,"state":"open","draft":false,"user":{"login":"me"},"author_association":"MEMBER","head":{"sha":"sha-base-%d"},"requested_reviewers":[]}]`, 100+page, 100+page)
			case "round_budget":
				delay := 300 * time.Millisecond
				if page == 4 {
					delay = 5 * time.Second
				}
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
				if page < 4 {
					w.Header().Set("Link", fmt.Sprintf(`</repos/o/multi/pulls?page=%d>; rel="next"`, page+1))
				}
				w.Header().Set("ETag", fmt.Sprintf("rb-%d", page))
				fmt.Fprintf(w, `[{"number":%d,"state":"open","draft":false,"user":{"login":"me"},"author_association":"MEMBER","head":{"sha":"sha-base-%d"},"requested_reviewers":[]}]`, 100+page, 100+page)
			case "recover":
				if page < 4 {
					w.Header().Set("Link", fmt.Sprintf(`</repos/o/multi/pulls?page=%d>; rel="next"`, page+1))
				}
				w.Header().Set("ETag", fmt.Sprintf("rec-%d", page))
				fmt.Fprintf(w, `[{"number":%d,"state":"open","draft":false,"user":{"login":"me"},"author_association":"MEMBER","head":{"sha":"sha-base-%d"},"requested_reviewers":[]}]`, 100+page, 100+page)
			default: // baseline
				if page < 4 {
					w.Header().Set("Link", fmt.Sprintf(`</repos/o/multi/pulls?page=%d>; rel="next"`, page+1))
				}
				w.Header().Set("ETag", fmt.Sprintf("base-%d", page))
				fmt.Fprintf(w, `[{"number":%d,"state":"open","draft":false,"user":{"login":"me"},"author_association":"MEMBER","head":{"sha":"sha-base-%d"},"requested_reviewers":[]}]`, 100+page, 100+page)
			}
		case "/repos/o/other/pulls":
			mu.Lock()
			roundOrder = append(roundOrder, r.URL.Path)
			mu.Unlock()
			w.Header().Set("ETag", "other-v1")
			fmt.Fprint(w, `[{"number":1,"state":"open","draft":false,"user":{"login":"me"},"author_association":"MEMBER","head":{"sha":"other-sha"},"requested_reviewers":[]}]`)
		default:
			if strings.Contains(r.URL.Path, "/pulls/") {
				detailProbes.Add(1)
			}
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &gh.Client{BaseURL: server.URL, HTTP: server.Client(), Token: secretToken}
	pullsCache := watch.NewMemoryPullsCache()
	wt := watch.New(watch.Options{
		GitHub:       client,
		Pulls:        pullsCache,
		Now:          clock.Now,
		ReadTimeout:  600 * time.Millisecond,
		RoundBudget:  1500 * time.Millisecond,
		ProbeReserve: 200 * time.Millisecond,
	})
	exec := newFakeExecutor()
	pub := newFakePublisher()
	noChecks := false
	cfg := store.Config{
		Concurrency: 1,
		Watch: store.WatchConfig{
			Who:           "all",
			Debounce:      "5m",
			Interval:      "2m",
			JobTimeout:    "30m",
			WaitForChecks: &noChecks,
		},
		Repos: []store.RepoConfig{
			{Name: "o/multi", Watch: true},
			{Name: "o/other", Watch: true},
		},
	}
	cfg.Watch.Limits.PerHour = 20
	cfg.Watch.Limits.PerDay = 100

	eng, err := New(Options{
		Store:         st,
		Book:          book,
		Watcher:       wt,
		Executor:      exec,
		Publisher:     pub,
		ShutdownGrace: 100 * time.Millisecond,
		LoadConfig:    func() (store.Config, error) { return cfg, nil },
		Clock:         clock,
		Logf:          logf,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			_ = err
		case <-time.After(10 * time.Second):
			t.Fatal("engine did not stop")
		}
	}()

	waitSnapshot := func(desc string, match func(*Snapshot) bool) *Snapshot {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			snap := eng.Snapshot()
			if match(snap) {
				return snap
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s: watch=%+v", desc, eng.Snapshot().Watch)
		return nil
	}
	findRepo := func(snap *Snapshot, name string) (WatchRepo, bool) {
		for _, r := range snap.Watch.Repos {
			if strings.EqualFold(r.Name, name) {
				return r, true
			}
		}
		return WatchRepo{}, false
	}

	// Round 1: baseline establishes 4 trusted PRs in o/multi and 1 in o/other.
	snap1 := waitSnapshot("round 1 baseline", func(s *Snapshot) bool {
		return s.Watch.State == "complete" && s.Watch.Summary.Success == 2 && len(s.PRs) == 5
	})
	trustedCache, _ := pullsCache.GetPullsCache("o/multi")
	if trustedCache == "" || snap1.Watch.LastFullCoverageAt == nil {
		t.Fatalf("round 1 missing baseline cache or coverage: %+v", snap1.Watch)
	}
	baselineCoverage := *snap1.Watch.LastFullCoverageAt
	prevInv := snap1.Watch.InventoryVersion

	// Round 2: overlapping pages 3 and 4 on o/multi.
	mu.Lock()
	mode = "overlap"
	roundOrder = nil
	mu.Unlock()
	clock.Advance(2 * time.Minute)
	snap2 := waitSnapshot("round 2 overlap", func(s *Snapshot) bool {
		if s.Watch.InventoryVersion == prevInv {
			return false
		}
		r, ok := findRepo(s, "o/multi")
		return ok && r.Scan == "failed" && r.ErrorCode != nil && *r.ErrorCode == "partial_overlapping_pages"
	})
	prevInv = snap2.Watch.InventoryVersion
	if after, _ := pullsCache.GetPullsCache("o/multi"); after != trustedCache {
		t.Fatal("overlap overwrote trusted pulls cache")
	}
	if detailProbes.Load() != 0 {
		t.Fatalf("overlap triggered %d closure detail probes", detailProbes.Load())
	}
	for num := 101; num <= 104; num++ {
		pv, ok := findPRView(snap2, state.NewPRKey("o", "multi", num))
		if !ok || pv.State != "open" || pv.VerificationPending || pv.Reason != policy.ReasonScanUnverified {
			t.Fatalf("round 2 PR #%d = %+v, want open + scan_unverified without probe", num, pv)
		}
	}
	if rOther, ok := findRepo(snap2, "o/other"); !ok || rOther.Scan != "success" || rOther.AutoHoldReason != "" {
		t.Fatalf("round 2 starved o/other: %+v", rOther)
	}

	// Round 3: single-page timeout on page 2 while round budget remains.
	mu.Lock()
	mode = "page_timeout"
	roundOrder = nil
	mu.Unlock()
	clock.Advance(2 * time.Minute)
	snap3 := waitSnapshot("round 3 page timeout", func(s *Snapshot) bool {
		if s.Watch.InventoryVersion == prevInv {
			return false
		}
		r, ok := findRepo(s, "o/multi")
		return ok && r.Scan == "failed" && r.ErrorCode != nil && *r.ErrorCode == "partial_timeout"
	})
	prevInv = snap3.Watch.InventoryVersion
	if after, _ := pullsCache.GetPullsCache("o/multi"); after != trustedCache {
		t.Fatal("single-page timeout overwrote trusted pulls cache")
	}
	if detailProbes.Load() != 0 {
		t.Fatalf("single-page timeout triggered %d closure probes", detailProbes.Load())
	}
	if rOther, ok := findRepo(snap3, "o/other"); !ok || rOther.Scan != "success" {
		t.Fatalf("round 3 starved o/other: %+v", rOther)
	}
	if d3 := wt.DiscoverySnapshot().Scans["o/multi"].Metrics; d3.Failure != gh.PullFailurePageTimeout || d3.FailedPage != 2 || d3.Pages != 1 {
		t.Fatalf("round 3 scan metrics = %+v", d3)
	}

	// At t=5m (debounce elapsed), healthy o/other#1 starts review while o/multi remains held in scan_unverified.
	waitAttemptDone := func(id string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if v, ok := eng.Attempt(id); ok && v.Outcome != "" {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("attempt %s did not finish", id)
	}
	clock.Advance(1 * time.Minute)
	select {
	case attempt := <-exec.started:
		if attempt.PR != state.NewPRKey("o", "other", 1) {
			t.Fatalf("expected o/other#1 to start while o/multi is scan_unverified, got %+v", attempt)
		}
		exec.finish(attempt.ID, ExecResult{Draft: &store.Draft{Owner: "o", Repo: "other", Number: 1, HeadSHA: attempt.Head}})
		waitAttemptDone(attempt.ID)
	case <-time.After(5 * time.Second):
		t.Fatal("healthy o/other#1 did not start after debounce")
	}

	// Round 4 (at t=6m): multi-page slow requests exhaust outer round budget on page 4.
	mu.Lock()
	mode = "round_budget"
	roundOrder = nil
	mu.Unlock()
	clock.Advance(1 * time.Minute)
	snap4 := waitSnapshot("round 4 round budget", func(s *Snapshot) bool {
		if s.Watch.InventoryVersion == prevInv {
			return false
		}
		d := wt.DiscoverySnapshot().Scans["o/multi"]
		return d.Metrics.Failure == gh.PullFailureRoundBudget
	})
	prevInv = snap4.Watch.InventoryVersion
	if after, _ := pullsCache.GetPullsCache("o/multi"); after != trustedCache {
		t.Fatal("round budget exhaustion overwrote trusted pulls cache")
	}
	if detailProbes.Load() != 0 {
		t.Fatalf("round budget exhaustion triggered %d closure probes", detailProbes.Load())
	}
	if snap4.Watch.LastFullCoverageAt == nil || !snap4.Watch.LastFullCoverageAt.Equal(baselineCoverage) {
		t.Fatalf("round 4 altered LastFullCoverageAt: %+v", snap4.Watch.LastFullCoverageAt)
	}
	if d4 := wt.DiscoverySnapshot().Scans["o/multi"].Metrics; d4.FailedPage != 4 || d4.Pages != 3 {
		t.Fatalf("round 4 scan metrics = %+v", d4)
	}
	if rOther, ok := findRepo(snap4, "o/other"); !ok || rOther.Scan != "not_attempted" {
		t.Fatalf("round 4 expected o/other not_attempted, got %+v", rOther)
	}
	for num := 101; num <= 104; num++ {
		pv, ok := findPRView(snap4, state.NewPRKey("o", "multi", num))
		if !ok || pv.State != "open" || pv.Reason != policy.ReasonScanUnverified {
			t.Fatalf("round 4 PR #%d = %+v, want open + scan_unverified", num, pv)
		}
	}
	select {
	case attempt := <-exec.started:
		t.Fatalf("unexpected review started while o/multi held in scan_unverified: %+v", attempt)
	default:
	}

	// Verify actionable, secret-free diagnostic logs across all 3 failure modes.
	allLogs := strings.Join(getLogs(), "\n")
	for _, want := range []string{
		"cause=overlap failed_page=4 overlap_page=3 pages_ok=3 requests=4",
		"cause=page_timeout failed_page=2 pages_ok=1 requests=2",
		"cause=round_budget failed_page=4 pages_ok=3 requests=4",
		"poll round budget exhausted",
		"queue=",
		"http=",
		"page_queue=",
		"page_http=",
	} {
		if !strings.Contains(allLogs, want) {
			t.Fatalf("missing %q in engine logs:\n%s", want, allLogs)
		}
	}
	if strings.Contains(allLogs, secretToken) || strings.Contains(allLogs, "Authorization") {
		t.Fatalf("engine logs leaked credentials:\n%s", allLogs)
	}

	// Round 5: full scan succeeds automatically on next scheduled poll without restart or manual trigger.
	mu.Lock()
	mode = "recover"
	roundOrder = nil
	mu.Unlock()
	clock.Advance(2 * time.Minute)
	snap5 := waitSnapshot("round 5 automatic recovery", func(s *Snapshot) bool {
		if s.Watch.InventoryVersion == prevInv {
			return false
		}
		return s.Watch.State == "complete" && s.Watch.Summary.Success == 2
	})
	mu.Lock()
	order5 := append([]string(nil), roundOrder...)
	mu.Unlock()
	if len(order5) == 0 || order5[0] != "/repos/o/other/pulls" {
		t.Fatalf("round 5 did not rotate unattempted o/other first: order=%v", order5)
	}
	rMulti, ok := findRepo(snap5, "o/multi")
	if !ok || rMulti.Scan != "success" || rMulti.AutoHoldReason != "" || rMulti.ErrorCode != nil || rMulti.Stale {
		t.Fatalf("round 5 did not clear o/multi hold: %+v", rMulti)
	}
	if snap5.Watch.LastFullCoverageAt == nil || !snap5.Watch.LastFullCoverageAt.After(baselineCoverage) {
		t.Fatalf("round 5 did not advance LastFullCoverageAt: %+v", snap5.Watch.LastFullCoverageAt)
	}
	if wt.Health().PollSummary != nil {
		t.Fatalf("round 5 left PollSummary set: %+v", wt.Health().PollSummary)
	}

	// Debounce already elapsed; PRs in o/multi are automatically re-evaluated and dispatched.
	select {
	case attempt := <-exec.started:
		if attempt.PR.Owner != "o" || attempt.PR.Repo != "multi" || attempt.PR.Number < 101 || attempt.PR.Number > 104 {
			t.Fatalf("unexpected attempt after recovery: %+v", attempt)
		}
		// Pause before finishing so remaining PRs do not stay in-flight during shutdown.
		_ = eng.SetPaused(ctx, true)
		exec.finish(attempt.ID, ExecResult{Draft: &store.Draft{Owner: attempt.PR.Owner, Repo: attempt.PR.Repo, Number: attempt.PR.Number, HeadSHA: attempt.Head}})
		waitAttemptDone(attempt.ID)
	case <-time.After(5 * time.Second):
		pv, _ := findPRView(eng.Snapshot(), state.NewPRKey("o", "multi", 101))
		t.Fatalf("o/multi PR was not automatically dispatched after recovery: %+v", pv)
	}
}
