package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

type queueExecutor struct {
	*fakeExecutor
	client *gh.Client
}

func (x queueExecutor) PreflightClient() *gh.Client { return x.client }

type cachedQueueWatcher struct {
	localReads
	checks *watch.Watcher
}

func (w cachedQueueWatcher) HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error) {
	return w.checks.HeadChecks(ctx, interval, owner, repo, sha)
}

type prepareQueue struct {
	ciState atomic.Value
	ciReads atomic.Int32
	checks  *watch.Watcher
	*harness
	failed, healthy, recovered atomic.Int32
	online                     atomic.Bool
}

func newPrepareQueue(t *testing.T, repos map[string]int, waitForChecks bool) *prepareQueue {
	t.Helper()
	q := &prepareQueue{harness: newHarness(t)}
	mux := http.NewServeMux()
	q.ciState.Store("success")
	mux.HandleFunc("GET /repos/o/bad/commits/abc/check-runs", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"check_runs":[]}`) })
	mux.HandleFunc("GET /repos/o/bad/commits/abc/status", func(w http.ResponseWriter, r *http.Request) {
		q.ciReads.Add(1)
		fmt.Fprintf(w, `{"state":%[1]q,"total_count":1,"statuses":[{"state":%[1]q}]}`, q.ciState.Load())
	})
	mux.HandleFunc("GET /repos/o/{repo}/pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		repo := r.PathValue("repo")
		if repo == "healthy" {
			q.healthy.Add(1)
		} else if !q.online.Load() {
			q.failed.Add(1)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		} else {
			q.recovered.Add(1)
		}
		fmt.Fprintf(w, `{"number":%s,"state":"open","head":{"sha":"abc"},"author_association":"MEMBER","user":{"login":"me"},"base":{"repo":{"full_name":"o/%s"}}}`, r.PathValue("number"), repo)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	q.engine.executor = queueExecutor{q.exec, client}
	q.checks = watch.New(watch.Options{GitHub: client, Now: q.clock.Now})
	q.engine.watcher = cachedQueueWatcher{localReads{q.watcher, client}, q.checks}
	q.engine.reads = policy.NewGitHubReadGate(q.clock.Now, func(time.Duration) time.Duration { return 0 })
	q.cfg.Concurrency = 3
	q.cfg.Watch.WaitForChecks = &waitForChecks
	q.cfg.Watch.Debounce = "1ms"
	q.cfg.Watch.Limits.PerHour = 4
	result := watch.Result{Me: "me", Outcome: &watch.PollOutcome{}}
	for repo, count := range repos {
		r := watch.RepoPulls{Repo: "o/" + repo, Owner: "o", RepoName: repo}
		for n := 1; n <= count; n++ {
			r.Pulls = append(r.Pulls, openPull(n, "me", "abc"))
		}
		result.Repos = append(result.Repos, r)
	}
	q.watcher.results = []watch.Result{result}
	q.start()
	t.Cleanup(q.stop)
	q.releasePoll()
	q.advance(time.Millisecond)
	return q
}

func (q *prepareQueue) waitCooldown(repo, scope string, delay time.Duration) {
	q.t.Helper()
	until := q.clock.Now().Add(delay)
	ctx, cancel := context.WithTimeout(q.ctx, 5*time.Second)
	defer cancel()
	for {
		s := q.engine.readStatus(repo, "get_pr")
		if !s.Allowed && s.Scope == scope && s.Until.Equal(until) {
			// The gate records a failure before the detail callback is queued.
			// Keep fake time fixed until the actor has applied each affected
			// result, including the failure time that anchors retry backoff.
			var pending []<-chan struct{}
			if err := q.engine.call(ctx, func() error {
				for key, pr := range q.engine.prs {
					if pr.detail != nil && (scope == "shared" || key.FullName() == repo) {
						pending = append(pending, pr.detail.done)
					}
				}
				return nil
			}); err != nil {
				q.t.Fatal(err)
			}
			for _, done := range pending {
				select {
				case <-done:
				case <-ctx.Done():
					q.t.Fatalf("waiting for %s cooldown callbacks for %s: %v", scope, repo, ctx.Err())
				}
			}
			return
		}
		if ctx.Err() != nil {
			q.t.Fatalf("want %s cooldown until %v, got %+v (%d failures)", scope, until, s, q.failed.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

func (q *prepareQueue) checkStarts(want int) {
	q.t.Helper()
	if err := q.engine.call(q.ctx, func() error {
		if got := len(q.engine.watchStarts); got != want {
			return fmt.Errorf("watch starts = %d, want %d", got, want)
		}
		return nil
	}); err != nil {
		q.t.Fatal(err)
	}
	starts := 0
	failures := map[string]int{}
	_, err := q.store.ScanAttempts(func(ev state.AttemptEvent) error {
		if ev.Ev == state.EvPreflightFailed {
			failures[ev.PR]++
		}
		if ev.Ev == state.EvStarted {
			starts++
			if ev.Retry != failures[ev.PR] || ev.Retry > 1 {
				return fmt.Errorf("unexpected retry: %+v", ev)
			}
		}
		return nil
	})
	if err != nil || starts != want {
		q.t.Fatalf("journal starts = %d, want %d, err=%v", starts, want, err)
	}
}

func (q *prepareQueue) finishDraft() state.PRKey {
	q.t.Helper()
	a := q.awaitStarted()
	if a.Retry > 1 || a.Preflight == nil || a.Preflight.Number != a.PR.Number || a.Preflight.HeadSHA != "abc" || a.Preflight.BaseRepo != "o/"+a.PR.Repo {
		q.t.Fatalf("unexpected attempt %+v, preflight %+v", a, a.Preflight)
	}
	q.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", a.PR.Repo, a.PR.Number, "abc")})
	if len(q.bookKeysDrafts(q.t, a.PR)) != 1 {
		q.t.Fatalf("expected one draft for %s", a.PR)
	}
	return a.PR
}

func TestGitHubPrepareFailureDefersQueue(t *testing.T) {
	q := newPrepareQueue(t, map[string]int{"bad": 248, "healthy": 1}, false)
	q.waitCooldown("o/bad", "repo", time.Minute)
	if key := q.finishDraft(); key.Repo != "healthy" || q.healthy.Load() != 1 {
		t.Fatalf("first draft %s, healthy requests %d", key, q.healthy.Load())
	}
	initial := q.failed.Load()
	if initial != 1 {
		t.Fatalf("initial requests = %d, want 1", initial)
	}
	for i, delay := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		q.advance(delay)
		q.waitCooldown("o/bad", "repo", 2*delay)
		if got := q.failed.Load(); got != initial+int32(i+1) {
			t.Fatalf("probe %d: %d failures after %d initial requests", i+1, got, initial)
		}
	}
	q.advance(3 * time.Minute)
	q.checkStarts(1)
	if q.failed.Load() != initial+3 || q.healthy.Load() != 1 {
		t.Fatalf("after ten minutes: bad=%d healthy=%d", q.failed.Load(), q.healthy.Load())
	}
	t.Logf("10m: bad GETs=%d (1 initial + 3 probes), healthy GETs=%d, healthy drafts=1, bad starts=0", q.failed.Load(), q.healthy.Load())
	q.online.Store(true)
	q.advance(5 * time.Minute)
	for range 3 {
		if key := q.finishDraft(); key.Repo != "bad" {
			t.Fatal(key)
		}
	}
	q.checkStarts(4)
	if len(q.bookKeysDrafts(t, state.NewPRKey("o", "bad", 1))) != 1 {
		t.Fatal("original failed PR was not resumed")
	}
}

func TestGitHubPrepareCrossRepoPromotionAndRecovery(t *testing.T) {
	q := newPrepareQueue(t, map[string]int{"a": 1, "b": 1, "c": 1}, false)
	q.waitCooldown("o/unrelated", "shared", time.Minute)
	for _, pr := range q.engine.Snapshot().PRs {
		if a := pr.Last; a == nil || a.Stage != "prepare" || a.ErrorClass != policy.ErrClassGitHubTransient || !a.FinishedAt.Equal(q.clock.Now()) {
			t.Fatalf("%s: expected initial preflight failure before advancing time, got %+v", pr.Key, a)
		}
	}
	q.advance(time.Minute - time.Nanosecond)
	q.checkStarts(0)
	if got := q.failed.Load(); got != 3 {
		t.Fatalf("requests before shared probe = %d, want 3", got)
	}
	q.online.Store(true)
	q.advance(time.Nanosecond)
	pending := map[string]bool{"a": true, "b": true, "c": true}
	for range 3 {
		key := q.finishDraft()
		if !pending[key.Repo] {
			t.Fatalf("unexpected draft %s", key)
		}
		delete(pending, key.Repo)
	}
	q.checkStarts(3)
	if got := q.recovered.Load(); got != 4 {
		t.Fatalf("recovery requests = %d, want two confirmations and two remaining reads, total 4", got)
	}
}

func TestGitHubPrepareRecoveryRechecksCI(t *testing.T) {
	for _, tc := range []struct {
		status string
		reason policy.Reason
		checks gh.ChecksState
	}{{"pending", policy.ReasonChecksPending, gh.ChecksPending}, {"failure", policy.ReasonChecksFailed, gh.ChecksFailed}} {
		t.Run(tc.status, func(t *testing.T) {
			q := newPrepareQueue(t, map[string]int{"bad": 1}, true)
			q.waitCooldown("o/bad", "repo", time.Minute)
			assertCached := func(want gh.ChecksState, n int32) {
				t.Helper()
				got, err := q.checks.HeadChecks(t.Context(), 10*time.Minute, "o", "bad", "abc")
				if err != nil || got != want || q.ciReads.Load() != n {
					t.Fatalf("checks=%v err=%v status GETs=%d want %v/%d", got, err, q.ciReads.Load(), want, n)
				}
			}
			q.ciState.Store(tc.status)
			assertCached(gh.ChecksPassed, 1)
			q.online.Store(true)
			q.advance(time.Minute)
			deadline := time.Now().Add(5 * time.Second)
			for q.engine.Snapshot().PRs[0].Reason != tc.reason {
				if q.engine.Snapshot().Running > 0 || time.Now().After(deadline) {
					t.Fatalf("recovered PR: %+v status GETs=%d", q.engine.Snapshot().PRs[0], q.ciReads.Load())
				}
				time.Sleep(time.Millisecond)
			}
			q.checkStarts(0)
			q.ciState.Store("success")
			assertCached(tc.checks, 2)
			q.advance(10 * time.Minute)
			q.finishDraft()
			q.checkStarts(1)
		})
	}
}
