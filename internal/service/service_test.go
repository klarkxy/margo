package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

type fixture struct {
	db            *store.DB
	svc           *Service
	clock         atomic.Pointer[time.Time]
	pulls         atomic.Value
	prResponse    atomic.Value
	graphql       atomic.Value
	checks        atomic.Value
	count         atomic.Int32
	reviewPosts   atomic.Int32
	reviewRequest atomic.Value
	reviewStatus  atomic.Int32
	beforePost    atomic.Value
	commentStatus atomic.Int32
	server        *httptest.Server
}

func prJSON(number int, author, association, sha string, draft bool, reviewers ...string) string {
	objs := make([]map[string]string, len(reviewers))
	for i, reviewer := range reviewers {
		objs[i] = map[string]string{"login": reviewer}
	}
	r, _ := json.Marshal(objs)
	return fmt.Sprintf(`{"number":%d,"title":"t","state":"open","user":{"login":%q},"author_association":%q,"html_url":"u","head":{"sha":%q},"base":{"ref":"main"},"draft":%v,"requested_reviewers":%s,"updated_at":"2026-01-01T00:00:00Z"}`, number, author, association, sha, draft, r)
}

func newFixture(t *testing.T, who string) *fixture {
	t.Helper()
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fixture{db: db}
	f.pulls.Store("[]")
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.count.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/graphql":
			if response := f.graphql.Load(); response != nil {
				fmt.Fprint(w, response.(string))
			} else {
				http.NotFound(w, r)
			}
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/repos/o/r/commits/aaa/check-runs", "/repos/o/r/commits/aaa/status":
			if response := f.checks.Load(); response != nil {
				fmt.Fprint(w, response.(string))
			} else {
				if strings.HasSuffix(r.URL.Path, "check-runs") {
					fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
				} else {
					fmt.Fprint(w, `{"state":"success","statuses":[]}`)
				}
			}
		case "/repos/o/r/pulls":
			body := f.pulls.Load().(string)
			etag := fmt.Sprintf("pu-%x", crc32.ChecksumIEEE([]byte(body)))
			if r.Header.Get("If-None-Match") == etag {
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			fmt.Fprint(w, body)
		case "/repos/o/r/pulls/1":
			if override := f.prResponse.Load(); override != nil {
				fmt.Fprint(w, override)
			} else {
				fmt.Fprint(w, `{"number":1,"title":"t","state":"open","user":{"login":"me"},"html_url":"u","head":{"sha":"aaa"},"base":{"ref":"main"},"draft":false}`)
			}
		case "/repos/o/r/pulls/1/reviews":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, `[]`)
				return
			}
			f.reviewPosts.Add(1)
			if status := f.reviewStatus.Load(); status != 0 {
				if status == http.StatusUnprocessableEntity {
					http.Error(w, fmt.Sprintf(`{"message":"Validation Failed","errors":[{"message":%q}]}`, strings.Repeat("line must be part of the diff; ", 16)), int(status))
					return
				}
				http.Error(w, `{"message":"review failed: Bearer fake-review-key"}`, int(status))
				return
			}
			var request gh.ReviewRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.reviewRequest.Store(request)
			if before, ok := f.beforePost.Load().(func(context.Context)); ok {
				before(r.Context())
			}
			fmt.Fprintf(w, `{"id":123,"html_url":"https://example.test/review/123","submitted_at":%q}`, time.Now().Format(time.RFC3339Nano))
		case "/repos/o/r/pulls/1/reviews/123/comments":
			if status := f.commentStatus.Load(); status != 0 {
				http.Error(w, "list comments failed", int(status))
				return
			}
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.clock.Store(&now)
	cfg := store.Config{Model: "m", Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	cfg.Watch.Who = who
	client := &gh.Client{BaseURL: f.server.URL, Token: "t", HTTP: f.server.Client()}
	f.svc = New(Options{DB: db, GitHub: client, Now: f.now, LoadConfig: func() (store.Config, error) { return cfg, nil }, Review: func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
		return runner.PRResult{}, nil
	}, WorkerTick: time.Millisecond})
	return f
}

func (f *fixture) now() time.Time { return *f.clock.Load() }

func (f *fixture) advance(d time.Duration) {
	now := f.now().Add(d)
	f.clock.Store(&now)
}

func (f *fixture) poll(t *testing.T) {
	t.Helper()
	if err := f.svc.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPollerTrackingEligibilityDebounce(t *testing.T) {
	for _, tc := range []struct {
		who, body         string
		tracked, eligible bool
	}{
		{"mine", "[" + prJSON(1, "me", "OWNER", "aaa", false) + "]", true, true},
		{"requested", "[" + prJSON(1, "other", "MEMBER", "aaa", false, "me") + "]", true, true},
		{"all", "[" + prJSON(1, "other", "MEMBER", "aaa", false) + "]", true, true},
		{"mine", "[" + prJSON(1, "other", "CONTRIBUTOR", "aaa", false) + "]", false, false},
	} {
		t.Run(tc.who+tc.body[:20], func(t *testing.T) {
			f := newFixture(t, tc.who)
			f.pulls.Store(tc.body)
			f.poll(t)
			pull, err := f.db.GetPull("o/r", 1)
			if err != nil {
				t.Fatal(err)
			}
			if pull.Tracked != tc.tracked || pull.Eligible != tc.eligible {
				t.Fatalf("pull %#v", pull)
			}
			jobs, _ := f.db.ListJobs(0)
			if len(jobs) != 0 {
				t.Fatalf("job before debounce %#v", jobs)
			}
			f.advance(4 * time.Minute)
			f.poll(t)
			jobs, _ = f.db.ListJobs(0)
			want := 0
			if tc.eligible {
				want = 1
			}
			if len(jobs) != want {
				t.Fatalf("jobs %#v", jobs)
			}
		})
	}
}

func TestPollerStickyRequestedDraftAndClosed(t *testing.T) {
	f := newFixture(t, "requested")
	f.pulls.Store("[" + prJSON(1, "other", "MEMBER", "aaa", false, "me") + "," + prJSON(2, "other", "MEMBER", "bbb", true, "me") + "]")
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)
	f.pulls.Store("[" + prJSON(1, "other", "MEMBER", "aaa", false) + "]")
	f.poll(t)
	pull, _ := f.db.GetPull("o/r", 1)
	if !pull.Tracked {
		t.Fatal("requested tracking not sticky")
	}
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 || jobs[0].Number != 1 {
		t.Fatalf("draft or sticky jobs %#v", jobs)
	}
	draft := store.Draft{ID: "d1", Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa", Status: store.DraftOpen, CreatedAt: f.now()}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	f.pulls.Store("[]")
	f.poll(t)
	pull, _ = f.db.GetPull("o/r", 1)
	job, _ := f.db.GetJob(jobs[0].ID)
	draft, _ = f.db.LoadDraft("d1")
	if pull.State != "closed" || job.Status != store.JobStatusCanceled || draft.Status != store.DraftStale {
		t.Fatalf("closed pull=%#v job=%#v draft=%s", pull, job, draft.Status)
	}
}

func TestPollerNewHeadAndHandledHeads(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 {
		t.Fatalf("jobs %#v", jobs)
	}
	id := jobs[0].ID
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "bbb", false) + "]")
	f.poll(t)
	job, _ := f.db.GetJob(id)
	jobs, _ = f.db.ListJobs(0)
	if len(jobs) != 1 || job.HeadSHA != "bbb" || job.NotBefore == nil || job.NotBefore.Sub(f.now()) != 3*time.Minute {
		t.Fatalf("updated job %#v all %#v", job, jobs)
	}
	// Reusing an already-errored or discarded head is a regression risk and must not enqueue.
	if err := f.db.FinishJob(id, store.JobStatusError, "x"); err != nil {
		t.Fatal(err)
	}
	f.advance(4 * time.Minute)
	f.poll(t)
	jobs, _ = f.db.ListJobs(0)
	if len(jobs) != 1 {
		t.Fatalf("errored head reenqueued %#v", jobs)
	}
	// A newer head discards the old error and becomes eligible after debounce.
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "ccc", false) + "]")
	f.poll(t)
	job, _ = f.db.GetJob(id)
	if job.Status != store.JobStatusDiscarded {
		t.Fatalf("old error %#v", job)
	}
	f.advance(4 * time.Minute)
	f.poll(t)
	jobs, _ = f.db.ListJobs(0)
	if len(jobs) != 2 || jobs[0].HeadSHA != "ccc" || jobs[0].Status != store.JobStatusQueued {
		t.Fatalf("new head jobs %#v", jobs)
	}
}

func TestPollerBlocksDraftAndDirectHead(t *testing.T) {
	f := newFixture(t, "mine")
	direct, err := f.db.StartDirectJob("o/r", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpdateJob(direct, store.JobUpdate{HeadSHA: ptr("aaa")}); err != nil {
		t.Fatal(err)
	}
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 || jobs[0].Kind != store.JobKindDirect {
		t.Fatalf("direct head jobs %#v", jobs)
	}
}

func ptr(s string) *string { return &s }

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if f() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func waitForSignal(t *testing.T, ch <-chan struct{}, event string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", event)
	}
}

func TestWorkerPriorityLimitsTimeoutAndRetries(t *testing.T) {
	f := newFixture(t, "mine")
	t.Cleanup(f.svc.wg.Wait)
	ctx := t.Context()
	prioCfg := store.Config{Model: "m", Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	prioCfg.Watch.Who = "mine"
	prioCfg.Watch.MaxJobs = 1
	f.svc.loadConfig = func() (store.Config, error) { return prioCfg, nil }
	now := f.now()
	seedWatchPull(t, f.db, "o/r", 1, "a")
	watch, _ := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "a", "")
	queued, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 2, "b", "")
	var calls atomic.Int32
	queuedStarted := make(chan struct{}, 1)
	releaseQueued := make(chan struct{})
	f.svc.review = func(ctx context.Context, _ runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		calls.Add(1)
		if req.Number == 2 {
			select {
			case queuedStarted <- struct{}{}:
			case <-ctx.Done():
				return runner.PRResult{}, ctx.Err()
			}
			select {
			case <-releaseQueued:
			case <-ctx.Done():
				return runner.PRResult{}, ctx.Err()
			}
		}
		return runner.PRResult{}, nil
	}
	if err := f.svc.WorkOnce(ctx); err != nil {
		t.Fatal(err)
	}
	waitForSignal(t, queuedStarted, "queued review start")
	if calls.Load() != 1 {
		t.Fatalf("review calls %d, want 1", calls.Load())
	}
	watchJob, _ := f.db.GetJob(watch)
	if watchJob.Status != store.JobStatusQueued {
		t.Fatalf("max_jobs not respected %#v", watchJob)
	}
	close(releaseQueued)
	f.svc.wg.Wait()
	if job, _ := f.db.GetJob(queued); job.Status != store.JobStatusDone {
		t.Fatalf("queued job %#v", job)
	}
	// Limits block watch but explicit jobs still run.
	if err := f.svc.WorkOnce(ctx); err != nil {
		t.Fatal(err)
	}
	f.svc.wg.Wait()
	if job, _ := f.db.GetJob(watch); job.Status != store.JobStatusDone {
		t.Fatalf("watch job %#v", job)
	}
	for i := 0; i < 3; i++ {
		if _, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 10+i, "x", ""); err != nil {
			t.Fatal(err)
		}
		j, _, _ := f.db.ClaimNextJob(now, true)
		_ = j
	}
	// Timeout is a permanent job error and is not retried.
	cfg := store.Config{Model: "m"}
	cfg.Watch.JobTimeout = "20ms"
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
	id, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 5, "z", "")
	f.svc.review = func(ctx context.Context, d runner.Deps, r runner.PRRequest) (runner.PRResult, error) {
		<-ctx.Done()
		return runner.PRResult{}, ctx.Err()
	}
	if err := f.svc.WorkOnce(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(id); return j.Status == store.JobStatusError })
	job, _ := f.db.GetJob(id)
	if job.Attempts != 0 || len(job.Error) < 10 || job.Error[:3] != "job" {
		t.Fatalf("timeout job %#v", job)
	}
}

func TestWorkerTransientBackoff(t *testing.T) {
	f := newFixture(t, "mine")
	id, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 1, "a", "")
	f.svc.review = func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
		return runner.PRResult{}, &llm.HTTPError{StatusCode: 503}
	}
	for attempt, delay := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		if err := f.svc.WorkOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		f.svc.wg.Wait()
		job, _ := f.db.GetJob(id)
		if job.Status != store.JobStatusQueued || job.Attempts != attempt+1 || job.NotBefore == nil || job.NotBefore.Sub(f.now()) != delay {
			t.Fatalf("attempt %d job %#v", attempt, job)
		}
		f.advance(delay + time.Millisecond)
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.svc.wg.Wait()
	if job, _ := f.db.GetJob(id); job.Status != store.JobStatusError {
		t.Fatalf("exhausted retries job %#v", job)
	}
}

func TestTickTriggersDuePoll(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.advance(3 * time.Minute)
	f.svc.Tick(context.Background())
	waitFor(t, func() bool { _, err := f.db.GetPull("o/r", 1); return err == nil })
}

func TestWorkerCancelRestartQueuedAndStop(t *testing.T) {
	for _, tc := range []struct {
		name, kind  string
		reason      int
		wantRestart bool
	}{
		{store.JobKindQueued, store.JobKindQueued, store.CancelRestart, true},
		{store.JobKindWatch, store.JobKindWatch, store.CancelRestart, false},
		{"stop", store.JobKindQueued, store.CancelStop, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "mine")
			t.Cleanup(f.svc.wg.Wait)
			ctx := t.Context()
			const request = `{"model":"m"}`
			if tc.kind == store.JobKindWatch {
				f.svc.lastPoll = f.now()
				seedWatchPull(t, f.db, "o/r", 1, "a")
			}
			id, err := f.db.EnqueueJob(tc.kind, "o/r", 1, "a", request)
			if err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			canceled := make(chan struct{})
			release := make(chan struct{})
			f.svc.review = func(jobCtx context.Context, _ runner.Deps, _ runner.PRRequest) (runner.PRResult, error) {
				close(started)
				<-jobCtx.Done()
				close(canceled)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return runner.PRResult{}, jobCtx.Err()
			}
			if err := f.svc.WorkOnce(ctx); err != nil {
				t.Fatal(err)
			}
			waitForSignal(t, started, "original review start")
			if err := f.db.RequestCancel("o/r", 1, tc.reason); err != nil {
				t.Fatal(err)
			}
			// Let the cancellation tick finish before the original review can requeue.
			f.svc.Tick(ctx)
			waitForSignal(t, canceled, "review cancellation")
			close(release)
			f.svc.wg.Wait()
			if job, _ := f.db.GetJob(id); job.Status != store.JobStatusCanceled {
				t.Fatalf("original job %#v", job)
			}
			jobs, _ := f.db.ListJobs(0)
			if !tc.wantRestart {
				if len(jobs) != 1 {
					t.Fatalf("unexpected restart %#v", jobs)
				}
				return
			}
			if len(jobs) != 2 || jobs[0].Status != store.JobStatusQueued || jobs[0].Request != request {
				t.Fatalf("jobs %#v", jobs)
			}
			f.svc.review = func(_ context.Context, _ runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
				if req.Model != "m" {
					return runner.PRResult{}, fmt.Errorf("restart review model %q, want m", req.Model)
				}
				return runner.PRResult{}, nil
			}
			if err := f.svc.WorkOnce(ctx); err != nil {
				t.Fatal(err)
			}
			f.svc.wg.Wait()
			if job, _ := f.db.GetJob(jobs[0].ID); job.Status != store.JobStatusDone {
				t.Fatalf("restarted job %#v", job)
			}
		})
	}
}

func TestWorkerWatchRestartPollsAgain(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)
	jobs, _ := f.db.ListJobs(0)
	id := jobs[0].ID
	started := make(chan struct{})
	f.svc.review = func(ctx context.Context, d runner.Deps, r runner.PRRequest) (runner.PRResult, error) {
		close(started)
		<-ctx.Done()
		return runner.PRResult{}, ctx.Err()
	}
	_ = f.svc.WorkOnce(context.Background())
	<-started
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "bbb", false) + "]")
	f.poll(t)
	if job, err := f.db.GetJob(id); err != nil || job.CancelRequested != store.CancelRestart {
		t.Fatalf("cancel %#v: %v", job, err)
	}
	f.svc.Tick(context.Background())
	waitFor(t, func() bool { j, _ := f.db.GetJob(id); return j.Status == store.JobStatusCanceled })
	f.svc.wg.Wait()
	f.advance(4 * time.Minute)
	f.poll(t)
	jobs, _ = f.db.ListJobs(0)
	if len(jobs) != 2 || jobs[0].HeadSHA != "bbb" || jobs[0].Status != store.JobStatusQueued {
		t.Fatalf("jobs %#v", jobs)
	}
}

func TestWorkerLimitsAndShutdownRecovery(t *testing.T) {
	f := newFixture(t, "mine")
	cfg := store.Config{Model: "m", Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	cfg.Watch.Limits.PerHour = 1
	cfg.Watch.Limits.PerDay = 20
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
	seedWatchPull(t, f.db, "o/r", 1, "a")
	seedWatchPull(t, f.db, "o/r", 2, "a")
	w1, _ := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "a", "")
	w2, _ := f.db.EnqueueJob(store.JobKindWatch, "o/r", 2, "a", "")
	f.svc.review = func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
		return runner.PRResult{}, nil
	}
	_ = f.svc.WorkOnce(context.Background())
	waitFor(t, func() bool { j, _ := f.db.GetJob(w1); return j.Status == store.JobStatusDone })
	q, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 3, "a", "")
	_ = f.svc.WorkOnce(context.Background())
	waitFor(t, func() bool { j, _ := f.db.GetJob(q); return j.Status == store.JobStatusDone })
	_ = f.svc.WorkOnce(context.Background())
	if j, _ := f.db.GetJob(w2); j.Status != store.JobStatusQueued {
		t.Fatalf("limited watch %#v", j)
	}
	f.svc.wg.Wait()
	f.advance(time.Hour + time.Minute)
	_ = f.svc.WorkOnce(context.Background())
	waitFor(t, func() bool { j, _ := f.db.GetJob(w2); return j.Status == store.JobStatusDone })
	// Shutdown requeues running work with attempts unchanged and cancel cleared.
	id, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 9, "a", "")
	f.svc.review = func(ctx context.Context, d runner.Deps, r runner.PRRequest) (runner.PRResult, error) {
		<-ctx.Done()
		return runner.PRResult{}, ctx.Err()
	}
	parent, cancel := context.WithCancel(context.Background())
	_ = f.svc.WorkOnce(parent)
	waitFor(t, func() bool { j, _ := f.db.GetJob(id); return j.Status == store.JobStatusRunning })
	cancel()
	waitFor(t, func() bool { j, _ := f.db.GetJob(id); return j.Status == store.JobStatusQueued })
	j, _ := f.db.GetJob(id)
	if j.Attempts != 0 || j.CancelRequested != 0 {
		t.Fatalf("requeued %#v", j)
	}
}

func TestRunRecoversRunningServiceJobs(t *testing.T) {
	f := newFixture(t, "mine")
	id, _ := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "a", "")
	job, ok, err := f.db.ClaimNextJob(f.now(), true)
	if err != nil || !ok || job.ID != id {
		t.Fatalf("claim %v %v", ok, err)
	}
	f.svc.review = func(ctx context.Context, d runner.Deps, r runner.PRRequest) (runner.PRResult, error) {
		<-ctx.Done()
		return runner.PRResult{}, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.svc.Run(ctx) }()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	job, _ = f.db.GetJob(id)
	if job.Status != store.JobStatusQueued {
		t.Fatalf("recovered %#v", job)
	}
}

func TestTransientReviewTimeoutIsNonTransient(t *testing.T) {
	err := fmt.Errorf("review: %w", review.ErrReviewTimeout)
	if transient(err) {
		t.Fatal("review timeout must not be transient (no retry loop)")
	}
}

func TestRunRecoversWithConfiguredDebounceDespiteInvalidWatchSettings(t *testing.T) {
	for _, tt := range []struct {
		debounce string
		want     time.Duration
	}{{"10m", 10 * time.Minute}, {"0s", 0}, {"invalid", 3 * time.Minute}} {
		t.Run(tt.debounce, func(t *testing.T) {
			f := newFixture(t, "mine")
			cfg := store.Config{}
			cfg.Watch.Interval = "invalid"
			cfg.Watch.Debounce = tt.debounce
			f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
			now := f.now().Truncate(time.Millisecond)
			if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, HeadSHA: "bbb", State: "open", Eligible: true, HeadSeenAt: &now}); err != nil {
				t.Fatal(err)
			}
			id, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "aaa", "")
			if err != nil {
				t.Fatal(err)
			}
			if job, ok, err := f.db.ClaimNextJob(now, true); err != nil || !ok || job.ID != id {
				t.Fatalf("claim: %#v, %t, %v", job, ok, err)
			}
			if err := f.db.RequestCancel("o/r", 1, store.CancelRestart); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := f.svc.Run(ctx); err != nil {
				t.Fatal(err)
			}
			jobs, err := f.db.ListJobs(0)
			if err != nil || len(jobs) != 2 || jobs[0].Status != store.JobStatusQueued || jobs[0].HeadSHA != "bbb" || jobs[1].Status != store.JobStatusCanceled {
				t.Fatalf("recovery: %#v, %v", jobs, err)
			}
			got := jobs[0].NotBefore
			if (tt.want == 0 && got != nil) || (tt.want != 0 && (got == nil || !got.Equal(now.Add(tt.want)))) {
				t.Fatalf("replacement not_before: %v, debounce: %s", got, tt.want)
			}
		})
	}
}

func TestTransientJoinedReviewerFailure(t *testing.T) {
	err := fmt.Errorf("every reviewer failed: %w", errors.Join(&llm.HTTPError{StatusCode: 503}))
	if !transient(err) {
		t.Fatal("joined 503 not transient")
	}
	if transient(fmt.Errorf("every reviewer failed: %w", errors.Join(errors.New("bad output")))) {
		t.Fatal("plain joined error transient")
	}
}

func TestWorkerPerDayLimit(t *testing.T) {
	f := newFixture(t, "mine")
	cfg := store.Config{Model: "m", Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	cfg.Watch.Limits.PerHour = 99
	cfg.Watch.Limits.PerDay = 1
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
	seedWatchPull(t, f.db, "o/r", 1, "a")
	seedWatchPull(t, f.db, "o/r", 2, "a")
	w1, _ := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "a", "")
	w2, _ := f.db.EnqueueJob(store.JobKindWatch, "o/r", 2, "a", "")
	f.svc.review = func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
		return runner.PRResult{}, nil
	}
	_ = f.svc.WorkOnce(context.Background())
	waitFor(t, func() bool { j, _ := f.db.GetJob(w1); return j.Status == store.JobStatusDone })
	_ = f.svc.WorkOnce(context.Background())
	if j, _ := f.db.GetJob(w2); j.Status != store.JobStatusQueued {
		t.Fatalf("daily limited %#v", j)
	}
	f.svc.wg.Wait()
	f.advance(25 * time.Hour)
	_ = f.svc.WorkOnce(context.Background())
	waitFor(t, func() bool { j, _ := f.db.GetJob(w2); return j.Status == store.JobStatusDone })
}

func TestWorkerPassesRequestTimeout(t *testing.T) {
	f := newFixture(t, "mine")
	id, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 1, "a", `{"timeout":"10m"}`)
	seen := make(chan string, 1)
	f.svc.review = func(ctx context.Context, d runner.Deps, r runner.PRRequest) (runner.PRResult, error) {
		seen <- r.Timeout
		return runner.PRResult{}, nil
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-seen:
		if got != "10m" {
			t.Fatalf("timeout %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("review not called")
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(id); return j.Status == store.JobStatusDone })
}

func TestClosedPRDiscardsErrorServiceJobs(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.poll(t)
	id, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.FinishJob(id, store.JobStatusError, "boom"); err != nil {
		t.Fatal(err)
	}
	f.pulls.Store("[]")
	f.poll(t)
	job, err := f.db.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	pull, _ := f.db.GetPull("o/r", 1)
	if job.Status != store.JobStatusDiscarded || pull.State != "closed" {
		t.Fatalf("job=%#v pull=%#v", job, pull)
	}
}

func autoPostTestFinding() finding.Finding {
	return finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityHigh, Path: "x.go", StartLine: 1, EndLine: 1, Title: "bug title"}
}

func setupAutoPostWorkerTest(t *testing.T, kind string, autoPost bool, findings []finding.Finding) (*fixture, int64, store.Draft, chan string) {
	t.Helper()
	f := newFixture(t, "mine")
	cfg := store.Config{Model: "m", Repos: []store.RepoConfig{{Name: "O/R", Watch: true}}}
	cfg.Watch.AutoPost = autoPost
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, Title: "t", HTMLURL: "u", HeadSHA: "aaa", BaseSHA: "ccc", Model: "m", Language: "en", CreatedAt: time.Now(), Findings: findings}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	if kind == store.JobKindWatch {
		f.svc.user = "me"
		seedWatchPull(t, f.db, "o/r", 1, "aaa")
	}
	jobID, err := f.db.EnqueueJob(kind, "o/r", 1, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	f.svc.review = func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
		return runner.PRResult{Draft: draft}, nil
	}
	logs := make(chan string, 4)
	f.svc.logf = func(format string, args ...any) { logs <- fmt.Sprintf(format, args...) }
	return f, jobID, draft, logs
}

func TestWorkerAutoPostReportsPendingCommentReconciliation(t *testing.T) {
	inline := autoPostTestFinding()
	inline.Inline = true
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{inline})
	f.commentStatus.Store(http.StatusInternalServerError)
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	if got := f.reviewPosts.Load(); got != 1 {
		t.Fatalf("CreateReview calls %d", got)
	}
	job, err := f.db.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.PublishStatus != store.JobPublishFailed || !strings.Contains(job.PublishError, "draft publication needs reconciliation") ||
		!strings.Contains(job.PublishError, "margo post "+draft.ID+" --reconcile") ||
		len(job.PublishWarnings) != 2 ||
		!strings.Contains(job.PublishWarnings[0], "could not read posted review comments") ||
		!strings.Contains(job.PublishWarnings[1], "margo post "+draft.ID+" --reconcile") {
		t.Fatalf("publication: %+v", job.JobPublication)
	}
	loaded, err := f.db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted || loaded.Posted == nil || loaded.PublishIntent == nil {
		t.Fatalf("draft lacks receipt with pending reconciliation: %+v", loaded)
	}
}

func TestWorkerAutoPostCancelsInFlightOnDirectReview(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	entered, requestCanceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		close(release)
		f.svc.wg.Wait()
	}()
	f.beforePost.Store(func(requestCtx context.Context) {
		close(entered)
		select {
		case <-requestCtx.Done():
			close(requestCanceled)
		case <-release:
		}
	})
	if err := f.svc.WorkOnce(ctx); err != nil {
		t.Fatal(err)
	}
	waitForSignal(t, entered, "review publication request")
	if _, err := f.db.StartDirectJob("o/r", 1, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.cancelRequestedJobs(); err != nil {
		t.Fatal(err)
	}
	waitForSignal(t, requestCanceled, "review publication request cancellation")
	f.svc.wg.Wait()
	job, err := f.db.GetJob(jobID)
	if err != nil || job.Status != store.JobStatusCanceled || job.CancelRequested != 0 {
		t.Fatalf("canceled auto-post job: %#v, %v", job, err)
	}
	if saved, err := f.db.LoadDraft(draft.ID); err != nil || saved.Posted != nil {
		t.Fatalf("canceled auto-post draft: %#v, %v", saved, err)
	}
}

func TestWorkerAutoPostKeepsUnverifiedFindingsLocal(t *testing.T) {
	verified := autoPostTestFinding()
	verified.Severity = finding.SeverityLow
	verified.Inline = true
	verified.Evidence = []finding.Ref{{Path: "x.go", StartLine: 1, EndLine: 1, Note: "The loop skips the first item."}}
	hypothesis := finding.Finding{ID: "f2", Kind: finding.KindInvestigate, Severity: finding.SeverityHigh, Path: "x.go", StartLine: 1, EndLine: 1, Title: "Unverified Git behavior"}
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{verified, hypothesis})
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	request, ok := f.reviewRequest.Load().(gh.ReviewRequest)
	if !ok || len(request.Comments) != 1 || !strings.Contains(request.Comments[0].Body, verified.Title) {
		t.Fatalf("expected only the verified inline comment, got %#v", request)
	}
	if strings.Contains(request.Body, hypothesis.Title) || !strings.Contains(request.Body, "Review: approved") {
		t.Fatalf("unexpected public review body: %s", request.Body)
	}
	loaded, err := f.db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Findings) != 2 || loaded.Findings[1].Kind != finding.KindInvestigate || loaded.Findings[1].Title != hypothesis.Title {
		t.Fatalf("unverified finding was not retained in the draft: %#v", loaded.Findings)
	}
}

func TestWorkerAutoPostDisabledLeavesDraftOpen(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, false, []finding.Finding{autoPostTestFinding()})
	f.svc.loadForPost = func() (store.Config, error) {
		return store.Config{}, errors.New("config.json is missing")
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	if got := f.reviewPosts.Load(); got != 0 {
		t.Fatalf("CreateReview calls %d", got)
	}
	job, err := f.db.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.PublishStatus != store.JobPublishNone || job.PublishError != "" || len(job.PublishWarnings) != 0 {
		t.Fatalf("publication: %+v", job.JobPublication)
	}
	loaded, err := f.db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftOpen {
		t.Fatalf("draft status %q", loaded.Status)
	}
}

func TestWorkerManualQueueLeavesDraftOpenWithAutoPostEnabled(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindQueued, true, []finding.Finding{autoPostTestFinding()})
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	if got := f.reviewPosts.Load(); got != 0 {
		t.Fatalf("CreateReview calls %d", got)
	}
	job, err := f.db.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.PublishStatus != store.JobPublishNone || job.PublishError != "" || len(job.PublishWarnings) != 0 {
		t.Fatalf("publication: %+v", job.JobPublication)
	}
	loaded, err := f.db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftOpen {
		t.Fatalf("draft status %q", loaded.Status)
	}
}

func TestWorkerAutoPostSkipsRepoRemovedDuringReview(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	cfg, err := f.svc.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
	f.svc.review = func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
		cfg.Repos = nil
		return runner.PRResult{Draft: draft}, nil
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	if got := f.reviewPosts.Load(); got != 0 {
		t.Fatalf("CreateReview calls %d", got)
	}
	job, err := f.db.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.PublishStatus != store.JobPublishNone {
		t.Fatalf("publication: %+v", job.JobPublication)
	}
}

func TestWorkerAutoPostFollowsOwnerDiscoveryWithModelOverride(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fork        bool
		postCalls   int32
		publication string
		draftStatus string
	}{
		{"owner-watched", false, 1, store.JobPublishPosted, store.DraftPosted},
		{"excluded-fork", true, 0, store.JobPublishNone, store.DraftOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
			cfg := store.Config{
				Model: "m",
				Repos: []store.RepoConfig{{Name: "O/R", Model: "override"}},
				Watch: store.WatchConfig{AutoPost: true, Owners: []string{"o"}},
			}
			f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
			f.svc.discovered["o"] = []gh.Repo{{Name: "r", Fork: false}}
			if tc.fork {
				origReview := f.svc.review
				f.svc.review = func(ctx context.Context, d runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
					f.svc.mu.Lock()
					f.svc.discovered["o"] = []gh.Repo{{Name: "r", Fork: true}}
					f.svc.mu.Unlock()
					return origReview(ctx, d, req)
				}
			}
			if err := f.svc.WorkOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
			job, err := f.db.GetJob(jobID)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.reviewPosts.Load(); got != tc.postCalls || job.PublishStatus != tc.publication {
				t.Fatalf("CreateReview calls %d, publication: %+v", got, job.JobPublication)
			}
			loaded, err := f.db.LoadDraft(draft.ID)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Status != tc.draftStatus {
				t.Fatalf("draft status %q", loaded.Status)
			}
		})
	}
}

func TestWorkerAutoPostsRecoveredOwnerWatchJobWhilePollingPaused(t *testing.T) {
	f, jobID, _, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	cfg := store.Config{Model: "m", Watch: store.WatchConfig{AutoPost: true, Owners: []string{" O "}}}
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
	if _, ok, err := f.db.ClaimNextJob(f.now(), true); err != nil || !ok {
		t.Fatalf("claim watch job: ok=%t err=%v", ok, err)
	}
	if err := f.db.RecoverRunningServiceJobs(0); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if got := f.count.Load(); got != 0 {
		t.Fatalf("GitHub requests while polling paused: %d", got)
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	job, err := f.db.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.reviewPosts.Load(); got != 1 || job.PublishStatus != store.JobPublishPosted {
		t.Fatalf("CreateReview calls %d, publication: %+v", got, job.JobPublication)
	}
}

func TestWorkerAutoPostReportsConfigReloadFailure(t *testing.T) {
	f, jobID, draft, logs := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	loadConfig := f.svc.loadConfig
	loads := 0
	f.svc.loadConfig = func() (store.Config, error) {
		loads++
		if loads > 1 {
			return store.Config{}, errors.New("invalid config JSON: api_key=fake-config-token")
		}
		return loadConfig()
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	job, err := f.db.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	const wantError = "load config: invalid config JSON: api_key=[REDACTED]"
	if job.PublishStatus != store.JobPublishFailed || job.PublishError != wantError ||
		len(job.PublishWarnings) != 1 || !strings.Contains(job.PublishWarnings[0], "margo post "+draft.ID) {
		t.Fatalf("publication: %+v", job.JobPublication)
	}
	if got := f.count.Load(); got != 0 {
		t.Fatalf("GitHub requests: %d", got)
	}
	select {
	case line := <-logs:
		if !strings.HasSuffix(line, wantError) {
			t.Fatal("config failure log does not contain the sanitized error")
		}
	default:
		t.Fatal("auto-post config failure not logged")
	}
}

func TestWorkerAutoPostUsesStrictConfigLoader(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	f.svc.loadForPost = func() (store.Config, error) {
		return store.Config{}, errors.New("config.json is missing")
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	job, err := f.db.GetJob(jobID)
	if err != nil || job.PublishStatus != store.JobPublishFailed {
		t.Fatalf("completed job: %#v, %v", job, err)
	}
	retained, err := f.db.LoadDraft(draft.ID)
	if err != nil || retained.Status != store.DraftOpen {
		t.Fatalf("retained draft: %#v, %v", retained, err)
	}
	if got := f.count.Load(); got != 0 {
		t.Fatalf("GitHub requests: %d", got)
	}
}

func TestWorkerAutoPostDoesNotSuggestRetryingStaleDraft(t *testing.T) {
	for _, tc := range []struct{ name, response, publishError string }{
		{"closed", `{"state":"closed","head":{"sha":"aaa"}}`, "only open PRs can be reviewed"},
		{"new head", `{"state":"open","head":{"sha":"bbb"}}`, "draft is stale; run margo pr again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, nil)
			f.prResponse.Store(tc.response)
			if err := f.svc.WorkOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
			job, err := f.db.GetJob(jobID)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.reviewPosts.Load(); got != 0 || job.PublishStatus != store.JobPublishFailed ||
				!strings.Contains(job.PublishError, tc.publishError) || len(job.PublishWarnings) != 0 {
				t.Fatalf("CreateReview calls %d, publication: %+v", got, job.JobPublication)
			}
			loaded, err := f.db.LoadDraft(draft.ID)
			if err != nil || loaded.Status != store.DraftStale {
				t.Fatalf("draft status %q, err=%v", loaded.Status, err)
			}
		})
	}
}

func TestWorkerAutoPost422CleanupDoesNotReportPosted(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	f.reviewStatus.Store(http.StatusUnprocessableEntity)
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	job, err := f.db.GetJob(jobID)
	if err != nil || job.PublishStatus != store.JobPublishFailed || len(job.PublishWarnings) != 1 ||
		strings.Contains(job.PublishError, "margo post ") || !strings.Contains(job.PublishWarnings[0], "margo post "+draft.ID+" to preview and confirm") || f.reviewPosts.Load() != 1 {
		t.Fatalf("cleanup was not reported as an unposted draft: %+v, %v", job.JobPublication, err)
	}
}

func TestWorkerAutoPostDefinitiveRejectionDoesNotReportPossiblePublish(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	f.reviewStatus.Store(http.StatusForbidden)
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	job, err := f.db.GetJob(jobID)
	if err != nil || job.PublishStatus != store.JobPublishFailed || !strings.Contains(job.PublishError, "403") || len(job.PublishWarnings) != 1 ||
		!strings.Contains(job.PublishWarnings[0], "no review was sent; run margo post "+draft.ID+" to preview and confirm") {
		t.Fatalf("definitive rejection should explain that no review was sent: %+v, %v", job.JobPublication, err)
	}
}

func TestWorkerAutoPostFailureLeavesDraftOpenUnclaimedAndLogs(t *testing.T) {
	f, jobID, draft, logs := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	f.reviewStatus.Store(http.StatusInternalServerError)
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	if got := f.reviewPosts.Load(); got != 1 {
		t.Fatalf("CreateReview calls %d", got)
	}
	loaded, err := f.db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftOpen {
		t.Fatalf("draft status %q", loaded.Status)
	}
	_, token, err := f.db.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatalf("draft still claimed: %v", err)
	}
	if err := f.db.ReleaseDraft(draft.ID, token); err != nil {
		t.Fatal(err)
	}
	select {
	case line := <-logs:
		if !strings.Contains(line, "auto-post o/r#1 draft "+draft.ID+":") {
			t.Fatalf("log %q", line)
		}
		if !strings.HasSuffix(line, "review failed: Bearer [REDACTED]") {
			t.Fatal("GitHub failure log does not contain the sanitized error")
		}
	default:
		t.Fatal("auto-post failure not logged")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stateDir := t.TempDir()
	_, stop, err := api.ListenIn(ctx, api.NewServer(f.db, f.svc.github, f.svc.loadConfig, nil), "", stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client, err := api.DiscoverIn(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	checkJob := func(job store.Job) {
		t.Helper()
		if job.Status != store.JobStatusDone || job.Error != "" || job.PublishStatus != store.JobPublishFailed ||
			!strings.Contains(job.PublishError, "500") || len(job.PublishWarnings) != 1 ||
			!strings.Contains(job.PublishWarnings[0], "margo post "+draft.ID+" --reconcile") ||
			!strings.Contains(job.PublishError, "margo post "+draft.ID+" --reconcile") {
			t.Fatalf("status=%q error=%q publication=%+v", job.Status, job.Error, job.JobPublication)
		}
		if !strings.HasSuffix(job.PublishError, "review failed: Bearer [REDACTED]") {
			t.Fatal("job does not contain the sanitized GitHub error")
		}
	}
	job, err := client.Job(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	checkJob(job)
	jobs, err := client.Jobs(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%+v err=%v", jobs, err)
	}
	checkJob(jobs[0])
	status, err := client.Status(ctx)
	if err != nil || status.Jobs[store.JobStatusDone] != 1 || status.Publish[store.JobPublishFailed] != 1 {
		t.Fatalf("status=%+v err=%v", status, err)
	}
}

func TestWorkerAutoPostNothingPostableStillPosts(t *testing.T) {
	f, jobID, draft, logs := setupAutoPostWorkerTest(t, store.JobKindWatch, true, nil)
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := f.db.GetJob(jobID); return j.Status == store.JobStatusDone })
	if got := f.reviewPosts.Load(); got != 1 {
		t.Fatalf("CreateReview calls %d", got)
	}
	loaded, err := f.db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted {
		t.Fatalf("draft status %q", loaded.Status)
	}
	select {
	case line := <-logs:
		t.Fatalf("unexpected log %q", line)
	default:
	}
}

func TestOwnerDiscoveryPaginationFilteringRefreshAndFallback(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var discoveryCalls, pullCalls atomic.Int32
	var failDiscovery atomic.Bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/user/repos":
			fmt.Fprint(w, `[{"name":"affiliated-priv","full_name":"o/affiliated-priv","private":true}]`)
		case "/users/o/repos":
			discoveryCalls.Add(1)
			if failDiscovery.Load() {
				http.Error(w, "discovery failed", http.StatusInternalServerError)
				return
			}
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `[{"name":"discovered","full_name":"o/discovered","private":true}]`)
				return
			}
			w.Header().Set("Link", `<`+server.URL+`/users/o/repos?type=owner&per_page=100&page=2>; rel="next"`)
			fmt.Fprint(w, `[{"name":"fork","full_name":"o/fork","fork":true},{"name":"archived","full_name":"o/archived","archived":true},{"name":"disabled","full_name":"o/disabled","disabled":true}]`)
		case "/repos/o/discovered/pulls":
			pullCalls.Add(1)
			fmt.Fprint(w, `[`+prJSON(1, "me", "OWNER", "aaa", false)+`]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := store.Config{Model: "m"}
	cfg.Watch.Owners = []string{"o"}
	svc := New(Options{DB: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, Now: func() time.Time { return now }, LoadConfig: func() (store.Config, error) { return cfg, nil }})
	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if discoveryCalls.Load() != 2 || pullCalls.Load() != 1 {
		t.Fatalf("discovery=%d pulls=%d", discoveryCalls.Load(), pullCalls.Load())
	}
	if _, err := db.GetPull("o/discovered", 1); err != nil {
		t.Fatalf("discovered repo was not polled: %v", err)
	}
	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if discoveryCalls.Load() != 2 {
		t.Fatalf("discovery refreshed early: %d", discoveryCalls.Load())
	}
	now = now.Add(time.Hour + time.Second)
	failDiscovery.Store(true)
	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if discoveryCalls.Load() != 3 || pullCalls.Load() != 3 {
		t.Fatalf("failed discovery did not keep last repo list: discovery=%d pulls=%d", discoveryCalls.Load(), pullCalls.Load())
	}
}

func TestEffectiveWatchReposExplicitEntryWins(t *testing.T) {
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "O/a", Path: "/configured", Model: "model-a"}}}
	cfg.Watch.Owners = []string{"o"}
	svc := New(Options{})
	svc.discovered["o"] = []gh.Repo{{Name: "a", FullName: "o/a"}, {Name: "b", FullName: "o/b"}}
	repos := svc.effectiveWatchRepos(cfg)
	if len(repos) != 2 {
		t.Fatalf("repos %#v", repos)
	}
	if repos[0].Name != "O/a" || repos[0].Path != "/configured" || repos[0].Model != "model-a" || !repos[0].Watch {
		t.Fatalf("explicit entry did not win: %#v", repos[0])
	}
	if repos[1].Name != "o/b" || repos[1].Path != "" || !repos[1].Watch {
		t.Fatalf("discovered entry %#v", repos[1])
	}
}

func TestReconcileVanishedReposGuardsUnknownDiscovery(t *testing.T) {
	f := newFixture(t, "all")
	upsert := func(repo string) {
		if err := f.db.UpsertPull(store.Pull{Repo: repo, Number: 9, State: "open", HeadSHA: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	upsert("o/vanished")
	draft := store.Draft{
		Owner:     "o",
		Repo:      "vanished",
		Number:    9,
		HeadSHA:   "x",
		CreatedAt: time.Now(),
	}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	cfg.Watch.Owners = []string{"o"}

	// Owner discovery never succeeded: the pull must stay open.
	f.svc.reconcileVanishedRepos(context.Background(), []store.RepoConfig{{Name: "o/r", Watch: true}}, cfg)
	pull, err := f.db.GetPull("o/vanished", 9)
	if err != nil {
		t.Fatal(err)
	}
	if pull.State != "open" {
		t.Fatalf("unknown discovery must not close pulls, state=%s", pull.State)
	}

	// Authoritative discovery succeeded and the repo is absent: the pull closes
	// and its open draft is marked stale.
	f.svc.mu.Lock()
	f.svc.discovered["o"] = []gh.Repo{}
	f.svc.discoveryAuthoritative["o"] = true
	f.svc.mu.Unlock()
	f.svc.reconcileVanishedRepos(context.Background(), []store.RepoConfig{{Name: "o/r", Watch: true}}, cfg)
	pull, err = f.db.GetPull("o/vanished", 9)
	if err != nil {
		t.Fatal(err)
	}
	if pull.State != "closed" {
		t.Fatalf("vanished repo pull should close, state=%s", pull.State)
	}
	reloaded, err := f.db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Status != "stale" {
		t.Fatalf("vanished repo draft status = %q, want stale", reloaded.Status)
	}
}

func TestReconcileSkipsNonAuthoritativeDiscovery(t *testing.T) {
	f := newFixture(t, "all")
	if err := f.db.UpsertPull(store.Pull{Repo: "o/vanished", Number: 9, State: "open", HeadSHA: "x"}); err != nil {
		t.Fatal(err)
	}
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	cfg.Watch.Owners = []string{"o"}
	// Discovery succeeded but is partial (public-only listing of another
	// user): the missing repo must not be treated as vanished.
	f.svc.mu.Lock()
	f.svc.discovered["o"] = []gh.Repo{}
	f.svc.discoveryAuthoritative["o"] = false
	f.svc.mu.Unlock()
	f.svc.reconcileVanishedRepos(context.Background(), []store.RepoConfig{{Name: "o/r", Watch: true}}, cfg)
	pull, err := f.db.GetPull("o/vanished", 9)
	if err != nil {
		t.Fatal(err)
	}
	if pull.State != "open" {
		t.Fatalf("partial discovery must not close pulls, state=%s", pull.State)
	}
}

func TestWorkerGlobalPoolSharedA2B3(t *testing.T) {
	f := newFixture(t, "mine")
	cfg := store.Config{Model: "m", Concurrency: 5}
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }

	jobA, err := f.db.EnqueueJob(store.JobKindQueued, "o/r", 1, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	jobB, err := f.db.EnqueueJob(store.JobKindQueued, "o/r", 2, "b", "")
	if err != nil {
		t.Fatal(err)
	}

	var inFlight, peak, aActive, bActive atomic.Int32
	aReady := make(chan struct{})
	var aReadyOnce sync.Once
	mixObserved := make(chan struct{}, 1)
	releaseWorkers := make(chan struct{})
	var closeOnce sync.Once

	f.svc.review = func(ctx context.Context, d runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		if d.Pool != f.svc.Pool() {
			return runner.PRResult{}, fmt.Errorf("expected shared service pool")
		}
		workers := 2
		activeCounter := &aActive
		if req.Number == 2 {
			// Wait for job A to claim its 2 slots so A2+B3 overlap is deterministic.
			select {
			case <-aReady:
			case <-ctx.Done():
				return runner.PRResult{}, ctx.Err()
			}
			workers = 5
			activeCounter = &bActive
		}
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := d.Pool.Acquire(ctx); err != nil {
					return
				}
				defer d.Pool.Release()
				cur := inFlight.Add(1)
				for {
					p := peak.Load()
					if cur <= p || peak.CompareAndSwap(p, cur) {
						break
					}
				}
				active := activeCounter.Add(1)
				if req.Number == 1 && active == 2 {
					aReadyOnce.Do(func() { close(aReady) })
				}
				if aActive.Load() == 2 && bActive.Load() == 3 && inFlight.Load() == 5 {
					closeOnce.Do(func() {
						mixObserved <- struct{}{}
						close(releaseWorkers)
					})
				}
				select {
				case <-releaseWorkers:
				case <-ctx.Done():
				}
				activeCounter.Add(-1)
				inFlight.Add(-1)
			}()
		}
		wg.Wait()
		return runner.PRResult{}, nil
	}

	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-mixObserved:
	case <-time.After(3 * time.Second):
		closeOnce.Do(func() { close(releaseWorkers) })
		t.Fatalf("timed out waiting for A2+B3 overlap (peak=%d a=%d b=%d)", peak.Load(), aActive.Load(), bActive.Load())
	}
	waitFor(t, func() bool {
		ja, _ := f.db.GetJob(jobA)
		jb, _ := f.db.GetJob(jobB)
		return ja.Status == store.JobStatusDone && jb.Status == store.JobStatusDone
	})
	if got := peak.Load(); got != 5 {
		t.Fatalf("peak workers = %d, want 5", got)
	}
}

func TestWorkerGlobalPoolSaturatedAndWakeOnRelease(t *testing.T) {
	f := newFixture(t, "mine")
	cfg := store.Config{Model: "m", Concurrency: 2}
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }

	job1, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 1, "a", "")
	saturated := make(chan struct{})
	releaseOne := make(chan struct{})
	releaseAll := make(chan struct{})
	job2Acquired := make(chan struct{})

	f.svc.review = func(ctx context.Context, d runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		if req.Number == 1 {
			if err := d.Pool.Acquire(ctx); err != nil {
				return runner.PRResult{}, err
			}
			if err := d.Pool.Acquire(ctx); err != nil {
				d.Pool.Release()
				return runner.PRResult{}, err
			}
			close(saturated)
			<-releaseOne
			d.Pool.Release()
			<-releaseAll
			d.Pool.Release()
			return runner.PRResult{}, nil
		}
		if req.Number == 2 {
			// A small job admitted while the big job saturates the slots queues
			// for a worker and must win the next released slot (lane fairness).
			if err := d.Pool.Acquire(ctx); err != nil {
				return runner.PRResult{}, err
			}
			close(job2Acquired)
			d.Pool.Release()
		}
		return runner.PRResult{}, nil
	}

	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-saturated

	// Drain any stale wake signal before testing release wake.
	select {
	case <-f.svc.wakeCh:
	default:
	}

	// Admission is lane-based: job2 is claimed even though every slot is held,
	// because fewer lanes than the limit are open.
	job2, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 2, "b", "")
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j2, _ := f.db.GetJob(job2); return j2.Status == store.JobStatusRunning })

	// With both lanes open (at the pool limit), job3 cannot be admitted.
	job3, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 3, "c", "")
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if j3, _ := f.db.GetJob(job3); j3.Status != store.JobStatusQueued {
		t.Fatalf("job3 claimed while all lanes open: %#v", j3)
	}

	close(releaseOne)
	select {
	case <-f.svc.wakeCh:
	case <-time.After(2 * time.Second):
		close(releaseAll)
		t.Fatal("expected Wake() on pool Release()")
	}

	// Lane fairness: job2's waiter (empty lane) wins the released slot over the
	// saturated lane and finishes.
	select {
	case <-job2Acquired:
	case <-time.After(2 * time.Second):
		close(releaseAll)
		t.Fatal("job2 worker did not acquire the released slot")
	}
	waitFor(t, func() bool { j2, _ := f.db.GetJob(job2); return j2.Status == store.JobStatusDone })

	// Job2's lane closed at job end, so job3 can now be admitted.
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j3, _ := f.db.GetJob(job3); return j3.Status == store.JobStatusDone })
	close(releaseAll)
	waitFor(t, func() bool { j1, _ := f.db.GetJob(job1); return j1.Status == store.JobStatusDone })
}

func TestWorkerGlobalPoolDynamicResize(t *testing.T) {
	f := newFixture(t, "mine")
	var limit atomic.Int32
	limit.Store(2)
	f.svc.loadConfig = func() (store.Config, error) {
		return store.Config{Model: "m", Concurrency: int(limit.Load())}, nil
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.svc.Pool().Limit(); got != 2 {
		t.Fatalf("pool limit = %d, want 2", got)
	}
	limit.Store(5)
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.svc.Pool().Limit(); got != 5 {
		t.Fatalf("pool limit = %d, want 5", got)
	}
	var _ *review.WorkerPool = f.svc.Pool()
}

func TestWorkerGlobalPoolReservePreventsOverClaimDuringPrepare(t *testing.T) {
	f := newFixture(t, "mine")
	cfg := store.Config{Model: "m", Concurrency: 2}
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }

	job1, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 1, "a", "")
	job2, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 2, "b", "")
	job3, _ := f.db.EnqueueJob(store.JobKindQueued, "o/r", 3, "c", "")

	preparing := make(chan struct{}, 2)
	unblock := make(chan struct{})
	f.svc.review = func(ctx context.Context, d runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		if req.Number <= 2 {
			preparing <- struct{}{}
			<-unblock
		}
		return runner.PRResult{}, nil
	}

	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-preparing
	<-preparing
	// Both slots are reserved by job1 and job2 even before either calls Acquire().
	if got := f.svc.Pool().Available(); got != 0 {
		t.Fatalf("pool Available() = %d, want 0 while 2 jobs are preparing", got)
	}
	// Calling WorkOnce again must NOT claim job3.
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if j3, _ := f.db.GetJob(job3); j3.Status != store.JobStatusQueued {
		t.Fatalf("job3 claimed while slots reserved: %#v", j3)
	}
	close(unblock)
	waitFor(t, func() bool {
		j1, _ := f.db.GetJob(job1)
		j2, _ := f.db.GetJob(job2)
		return j1.Status == store.JobStatusDone && j2.Status == store.JobStatusDone
	})
	f.svc.wg.Wait()
	// Reservations must have been released on exit even though review never called Acquire().
	if got := f.svc.Pool().Available(); got != 2 {
		t.Fatalf("pool Available() after exit = %d, want 2", got)
	}
}

func TestOwnerDiscoveryRespectsExplicitExclude(t *testing.T) {
	f := newFixture(t, "all")
	excluded := store.RepoConfig{Name: "O/r"}
	excluded.SetWatchMode(store.RepoWatchExclude)
	cfg := store.Config{
		Model: "m",
		Repos: []store.RepoConfig{excluded, {Name: "o/other", Model: "override"}},
		Watch: store.WatchConfig{Owners: []string{"o"}, Who: "all", AutoPost: true},
	}
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }

	// Before discovery runs, explicit exclude still blocks configuredWatchRepo.
	if f.svc.configuredWatchRepo(cfg, "o/r") {
		t.Fatal("excluded repo must not be watched even before discovery")
	}

	// After owner discovery finds both o/r and o/other, o/r stays excluded while
	// o/other (legacy omission = inherit) stays watched with its model override.
	f.svc.mu.Lock()
	f.svc.discovered["o"] = []gh.Repo{{Name: "r", FullName: "o/r"}, {Name: "other", FullName: "o/other"}}
	f.svc.discoveryAuthoritative["o"] = true
	f.svc.discoveryAt["o"] = f.now()
	f.svc.mu.Unlock()

	repos := f.svc.effectiveWatchRepos(cfg)
	if len(repos) != 1 || repos[0].Name != "o/other" || repos[0].Model != "override" || !repos[0].Watch {
		t.Fatalf("effectiveWatchRepos = %#v, want only o/other", repos)
	}
	if f.svc.configuredWatchRepo(cfg, "o/r") {
		t.Fatal("excluded repo must not be watched after discovery")
	}

	// Reconciling an excluded repo cancels its watch jobs without touching manual jobs.
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 5, State: "open", Tracked: true, Eligible: true, HeadSHA: "aaa"}); err != nil {
		t.Fatal(err)
	}
	watchID, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 5, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	manualID, err := f.db.EnqueueJob(store.JobKindQueued, "o/r", 6, "bbb", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 6, State: "open", Tracked: true, Eligible: true, HeadSHA: "bbb"}); err != nil {
		t.Fatal(err)
	}
	f.svc.reconcileVanishedRepos(context.Background(), repos, cfg)
	wj, _ := f.db.GetJob(watchID)
	mj, _ := f.db.GetJob(manualID)
	if wj.Status != store.JobStatusCanceled {
		t.Fatalf("watch job status = %q, want canceled", wj.Status)
	}
	if mj.Status != store.JobStatusQueued {
		t.Fatalf("manual job status = %q, want queued (untouched)", mj.Status)
	}
	// Historical PRs of an excluded repo remain open and tracked for viewing,
	// while Eligible is cleared so automatic reviews do not run.
	exclPull, err := f.db.GetPull("o/r", 5)
	if err != nil {
		t.Fatal(err)
	}
	if exclPull.State != "open" || !exclPull.Tracked || exclPull.Eligible {
		t.Fatalf("excluded repo pull = %#v, want open+tracked+!eligible", exclPull)
	}
	openTracked, err := f.db.OpenTrackedPulls()
	if err != nil || len(openTracked) != 2 {
		t.Fatalf("OpenTrackedPulls = %#v, err=%v, want both historical PRs retained", openTracked, err)
	}
}

func TestNarrowingWatchWhoKeepsHistoryButBlocksNewHeadEnqueue(t *testing.T) {
	f := newFixture(t, "all")
	var mu sync.Mutex
	cfg := store.Config{Model: "m", Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	cfg.Watch.Who = "all"
	f.svc.loadConfig = func() (store.Config, error) {
		mu.Lock()
		defer mu.Unlock()
		return cfg, nil
	}

	// Under who=all, another user's PR is tracked and eligible.
	f.pulls.Store("[" + prJSON(1, "other", "MEMBER", "aaa", false) + "]")
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)
	pull, err := f.db.GetPull("o/r", 1)
	if err != nil || !pull.Tracked || !pull.Eligible {
		t.Fatalf("initial pull = %#v, err=%v", pull, err)
	}
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 || jobs[0].Status != store.JobStatusQueued {
		t.Fatalf("initial jobs = %#v", jobs)
	}

	// Narrow watch.who to mine and push a new head on the previously-tracked PR.
	mu.Lock()
	cfg.Watch.Who = "mine"
	mu.Unlock()
	f.pulls.Store("[" + prJSON(1, "other", "MEMBER", "bbb", false) + "]")
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)

	pull, err = f.db.GetPull("o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !pull.Tracked {
		t.Fatal("historical PR should remain tracked for viewing")
	}
	if pull.Eligible {
		t.Fatal("previously-tracked non-mine PR must not remain eligible under who=mine")
	}
	jobs, _ = f.db.ListJobs(0)
	if len(jobs) != 1 || jobs[0].Status != store.JobStatusCanceled {
		t.Fatalf("expected old watch job canceled and no new job enqueued, got %#v", jobs)
	}
}

func TestWorkerRevalidatesWatchJobBeforeStartAndLeavesManualJobsAlone(t *testing.T) {
	f := newFixture(t, "all")
	var mu sync.Mutex
	cfg := store.Config{Model: "m", Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	cfg.Watch.Who = "all"
	cfg.Watch.Limits.PerHour = 1
	cfg.Watch.Limits.PerDay = 1
	f.svc.loadConfig = func() (store.Config, error) {
		mu.Lock()
		defer mu.Unlock()
		return cfg, nil
	}

	// Poll two PRs under who=all so both are enqueued (PR 1 by other, PR 2 by me).
	f.pulls.Store("[" + prJSON(1, "other", "MEMBER", "aaa", false) + "," + prJSON(2, "me", "OWNER", "bbb", false) + "]")
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)

	// Also queue a manual review for PR 3 by other.
	manualID, err := f.db.EnqueueJob(store.JobKindQueued, "o/r", 3, "ccc", "")
	if err != nil {
		t.Fatal(err)
	}

	// Narrow watch.who to mine WITHOUT polling again, then run WorkOnce.
	mu.Lock()
	cfg.Watch.Who = "mine"
	mu.Unlock()

	var reviewed []int
	var revMu sync.Mutex
	f.svc.review = func(_ context.Context, _ runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		revMu.Lock()
		reviewed = append(reviewed, req.Number)
		revMu.Unlock()
		return runner.PRResult{}, nil
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.svc.wg.Wait()

	jobs, _ := f.db.ListJobs(0)
	var watch1, watch2 store.Job
	for _, j := range jobs {
		switch j.Number {
		case 1:
			watch1 = j
		case 2:
			watch2 = j
		}
	}
	if watch1.Status != store.JobStatusCanceled || watch1.StartedAt != nil {
		t.Fatalf("out-of-scope watch job 1 should be canceled unstarted (no quota used): %#v", watch1)
	}
	// Because watch1 did not consume the hourly quota (PerHour=1), watch2 (by me) must run.
	if watch2.Status != store.JobStatusDone {
		t.Fatalf("in-scope watch job 2 should run and finish: %#v", watch2)
	}
	mj, _ := f.db.GetJob(manualID)
	if mj.Status != store.JobStatusDone {
		t.Fatalf("manual job must not be affected by watch scope: %#v", mj)
	}
	revMu.Lock()
	defer revMu.Unlock()
	for _, num := range reviewed {
		if num == 1 {
			t.Fatalf("out-of-scope PR #1 should never have started review: reviewed=%v", reviewed)
		}
	}
}

func seedWatchPull(t *testing.T, db *store.DB, repo string, number int, head string) {
	t.Helper()
	seen := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := db.UpsertPull(store.Pull{
		Repo:              repo,
		Number:            number,
		Author:            "me",
		AuthorAssociation: "OWNER",
		HeadSHA:           head,
		HeadSeenAt:        &seen,
		Tracked:           true,
		Eligible:          true,
		State:             "open",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWatchJobScopeFailClosedOnMissingPullOrRequestedCache(t *testing.T) {
	f := newFixture(t, "requested")
	cfg := store.Config{
		Model: "m",
		Repos: []store.RepoConfig{{Name: "o/r", Watch: false, WatchMode: store.RepoWatchInclude}},
	}
	cfg.Watch.Who = "requested"
	f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }

	// watch=false + watch_mode=include is still explicitly watched.
	if !f.svc.configuredWatchRepo(cfg, "o/r") {
		t.Fatal("watch_mode=include with watch=false must still be watched")
	}

	// Missing pull row fails closed (canceled unstarted).
	missingPullJob, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 99, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	// Present pull row under who=requested without pulls_cache fails closed.
	seedWatchPull(t, f.db, "o/r", 1, "aaa")
	missingCacheJob, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	called := false
	f.svc.review = func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
		called = true
		return runner.PRResult{}, nil
	}
	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.svc.wg.Wait()
	if called {
		t.Fatal("out-of-scope jobs should not have started review")
	}
	for _, id := range []int64{missingPullJob, missingCacheJob} {
		j, _ := f.db.GetJob(id)
		if j.Status != store.JobStatusCanceled || j.StartedAt != nil {
			t.Fatalf("job %d = %#v, want canceled unstarted", id, j)
		}
	}
}

func TestRequestedScopeStaysStickyAfterPostedDraftOnNewHead(t *testing.T) {
	f := newFixture(t, "requested")
	// PR #1 was requested from me and previously posted by Margo; PR #2 was only manually posted without ever being requested.
	f.pulls.Store("[" + prJSON(1, "other", "MEMBER", "aaa", false, "me") + "," + prJSON(2, "other", "MEMBER", "aaa", false) + "]")
	f.poll(t)
	for _, num := range []int{1, 2} {
		draft := store.Draft{Owner: "o", Repo: "r", Number: num, HeadSHA: "aaa", CreatedAt: time.Now()}
		if err := f.db.SaveDraft(&draft); err != nil {
			t.Fatal(err)
		}
		if err := f.db.MarkDraftPosted(draft.ID, store.PostRecord{ReviewID: int64(num), PostedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	// Author pushes new head bbb without re-requesting review.
	f.pulls.Store("[" + prJSON(1, "other", "MEMBER", "bbb", false) + "," + prJSON(2, "other", "MEMBER", "bbb", false) + "]")
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)

	pull1, err := f.db.GetPull("o/r", 1)
	if err != nil || !pull1.Eligible {
		t.Fatalf("posted tracked PR under who=requested should remain eligible for follow-up head: %#v err=%v", pull1, err)
	}
	pull2, err := f.db.GetPull("o/r", 2)
	if err != nil || pull2.Eligible || pull2.Tracked {
		t.Fatalf("unrequested manually posted PR should stay ineligible under who=requested: %#v err=%v", pull2, err)
	}
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 || jobs[0].Number != 1 || jobs[0].Status != store.JobStatusQueued || jobs[0].HeadSHA != "bbb" {
		t.Fatalf("expected queued recheck job only for PR #1 new head, got %#v", jobs)
	}
}

func TestSwitchingRepoToInheritKeepsHistoryAndManualJobs(t *testing.T) {
	f := newFixture(t, "all")
	cfg := store.Config{
		Model: "m",
		Repos: []store.RepoConfig{{Name: "third/app"}}, // inherit with no matching owner
	}
	if err := f.db.UpsertPull(store.Pull{Repo: "third/app", Number: 3, State: "open", Tracked: true, Eligible: true, HeadSHA: "aaa"}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpsertPull(store.Pull{Repo: "third/app", Number: 4, State: "open", Tracked: true, Eligible: true, HeadSHA: "bbb"}); err != nil {
		t.Fatal(err)
	}
	watchID, _ := f.db.EnqueueJob(store.JobKindWatch, "third/app", 3, "aaa", "")
	manualID, _ := f.db.EnqueueJob(store.JobKindQueued, "third/app", 4, "bbb", "")

	f.svc.reconcileVanishedRepos(context.Background(), nil, cfg)
	wj, _ := f.db.GetJob(watchID)
	mj, _ := f.db.GetJob(manualID)
	pull, _ := f.db.GetPull("third/app", 3)
	if wj.Status != store.JobStatusCanceled {
		t.Fatalf("watch job = %#v, want canceled", wj)
	}
	if mj.Status != store.JobStatusQueued {
		t.Fatalf("manual job = %#v, want queued (untouched)", mj)
	}
	if pull.State != "open" || !pull.Tracked || pull.Eligible {
		t.Fatalf("pull = %#v, want open+tracked+!eligible", pull)
	}
}

func TestRemovingOwnerOrRepoConfigKeepsHistoryDraftsAndManualJobs(t *testing.T) {
	for _, tc := range []struct {
		name string
		repo string
		cfg  store.Config
	}{
		{name: "removed owner from watch.owners", repo: "acme/api", cfg: store.Config{Model: "m"}},
		{name: "deleted repo entry from config", repo: "third/app", cfg: store.Config{Model: "m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "all")
			owner, repoName, _ := strings.Cut(tc.repo, "/")
			if err := f.db.UpsertPull(store.Pull{Repo: tc.repo, Number: 3, State: "open", Tracked: true, Eligible: true, HeadSHA: "aaa"}); err != nil {
				t.Fatal(err)
			}
			if err := f.db.UpsertPull(store.Pull{Repo: tc.repo, Number: 4, State: "open", Tracked: true, Eligible: true, HeadSHA: "bbb"}); err != nil {
				t.Fatal(err)
			}
			draft := store.Draft{Owner: owner, Repo: repoName, Number: 3, HeadSHA: "aaa", CreatedAt: time.Now()}
			if err := f.db.SaveDraft(&draft); err != nil {
				t.Fatal(err)
			}
			watchID, _ := f.db.EnqueueJob(store.JobKindWatch, tc.repo, 3, "aaa", "")
			manualID, _ := f.db.EnqueueJob(store.JobKindQueued, tc.repo, 4, "bbb", "")

			f.svc.reconcileVanishedRepos(context.Background(), nil, tc.cfg)

			wj, _ := f.db.GetJob(watchID)
			mj, _ := f.db.GetJob(manualID)
			pull, _ := f.db.GetPull(tc.repo, 3)
			loadedDraft, err := f.db.LoadDraft(draft.ID)
			if err != nil {
				t.Fatal(err)
			}
			if wj.Status != store.JobStatusCanceled {
				t.Fatalf("watch job = %#v, want canceled", wj)
			}
			if mj.Status != store.JobStatusQueued {
				t.Fatalf("manual job = %#v, want queued (untouched)", mj)
			}
			if pull.State != "open" || !pull.Tracked || pull.Eligible {
				t.Fatalf("pull = %#v, want open+tracked+!eligible", pull)
			}
			if loadedDraft.Status != store.DraftOpen {
				t.Fatalf("draft status = %q, want open", loadedDraft.Status)
			}
		})
	}
}

func TestWorkerAutoPostSkipsLiveDraftPR(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	f.prResponse.Store(`{"number":1,"title":"t","state":"open","user":{"login":"me"},"html_url":"u","head":{"sha":"aaa"},"base":{"ref":"main"},"draft":true}`)

	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.svc.wg.Wait()

	if got := f.reviewPosts.Load(); got != 0 {
		t.Fatalf("review posts = %d, want 0 for live draft PR", got)
	}
	job, _ := f.db.GetJob(jobID)
	if job.PublishStatus != store.JobPublishNone {
		t.Fatalf("publish status = %q, want none", job.PublishStatus)
	}
	loaded, err := f.db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftOpen {
		t.Fatalf("draft status = %q, want open", loaded.Status)
	}
}

func TestWorkerAutoPostReportsScopeCheckError(t *testing.T) {
	f, jobID, draft, _ := setupAutoPostWorkerTest(t, store.JobKindWatch, true, []finding.Finding{autoPostTestFinding()})
	origReview := f.svc.review
	f.svc.review = func(ctx context.Context, deps runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		// Pre-start check already ran; clear cached user and break GitHub before autoPostDraft runs.
		f.svc.mu.Lock()
		f.svc.user = ""
		f.svc.mu.Unlock()
		f.server.Close()
		return origReview(ctx, deps, req)
	}

	if err := f.svc.WorkOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.svc.wg.Wait()

	if got := f.reviewPosts.Load(); got != 0 {
		t.Fatalf("review posts = %d, want 0 on scope check error", got)
	}
	job, _ := f.db.GetJob(jobID)
	if job.PublishStatus != store.JobPublishFailed || !strings.Contains(job.PublishError, "check watch scope") {
		t.Fatalf("job publication = %#v, want failed with scope check error", job.JobPublication)
	}
	if len(job.PublishWarnings) == 0 || !strings.Contains(job.PublishWarnings[0], "margo post "+draft.ID) {
		t.Fatalf("publish warnings = %#v, want margo post guidance", job.PublishWarnings)
	}
}
