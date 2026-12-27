package engine

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func newPriorityHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	// Let the fake executor's two-second cancellation wait settle even on
	// assertion failure before leaving the synctest bubble.
	h.engine.shutdownGrace = 3 * time.Second
	return h
}

func queuedManual(t *testing.T, h *harness, repo, model string) state.PRKey {
	t.Helper()
	key := state.NewPRKey("o", repo, 1)
	if id, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: model}, "cli"); err != nil || id != "" {
		t.Fatalf("queue %s: id=%q err=%v", key, id, err)
	}
	synctest.Wait()
	return key
}

func TestPriorityAdmissionFailedHandoffKeepsNextPR(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, x, bg := startAdmissionFanout(t, 1, 1, nil, 2)
		first := queuedManual(t, h, "first", "up/a")
		h.advance(time.Millisecond)
		next := queuedManual(t, h, "next", "up/b")
		// Make the first PR fail the handoff policy check without rescanning
		// the actor's ready queue before the worker release.
		h.watcher.mu.Lock()
		scope := h.watcher.scopes[first.FullName()]
		scope.Blocked = true
		h.watcher.scopes[first.FullName()] = scope
		h.watcher.mu.Unlock()
		close(bg[0].release)
		manual := x.next(t, next.Repo)
		if err := h.engine.Cancel(h.ctx, next); err != nil {
			t.Fatal(err)
		}
		h.waitFinish(manual.attempt.ID)
		tail := x.next(t, "bg")
		close(tail.release)
		h.waitFinish(tail.attempt.ID)
	})
}

// A and B each take longer than the detail lifetime. C responds immediately.
func slowPriorityReads(h *harness) *[3]atomic.Int32 {
	var reads [3]atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
		repo := r.PathValue("repo")
		n := reads[repo[0]-'a'].Add(1)
		if repo != "c" {
			select {
			case <-time.After(6 * time.Second):
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"h%d"},"user":{"login":"me"},"base":{"repo":{"full_name":"o/%s"}}}`, n, repo)
	})
	h.engine.executor = queueExecutor{h.exec, admissionClient(mux)}
	return &reads
}

func TestPriorityPreflightSlowReadsDoNotCycleOnBusyModels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		h.cfg.Concurrency, h.cfg.WorkerConcurrency = 1, 3
		h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
		h.cfg.Models = map[string]store.ModelSettings{"up/a": {MaxConcurrency: 1}, "up/b": {MaxConcurrency: 1}}
		reads := slowPriorityReads(h)
		h.start()
		defer h.stop()
		h.releasePoll()
		a, b := h.engine.pool.TryAcquire("up/a"), h.engine.pool.TryAcquire("up/b")
		defer a()
		defer b()
		for _, repo := range []string{"a", "b", "c"} {
			queuedManual(t, h, repo, "up/"+repo)
			h.advance(time.Millisecond)
		}
		// B finishes after A's detail has expired. A and B are both capped.
		time.Sleep(6 * time.Second)
		synctest.Wait()
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if reads[0].Load() != 1 || reads[1].Load() != 1 || reads[2].Load() != 1 {
			t.Fatalf("want one read per model, got %d/%d/%d", reads[0].Load(), reads[1].Load(), reads[2].Load())
		}
		c := h.awaitStarted()
		if c.PR.Repo != "c" {
			t.Fatalf("started %s, want C", c.PR)
		}
		h.finishAndWait(c.ID, successResult(c.Head))
		synctest.Wait()
		if reads[0].Load() != 1 {
			t.Fatal("refreshed A while it was still capped")
		}
		a()
		synctest.Wait()
		time.Sleep(6 * time.Second)
		first := h.awaitStarted()
		if first.PR.Repo != "a" || first.Head != "h2" {
			t.Fatalf("expected refreshed A, got %+v", first)
		}
		h.finishAndWait(first.ID, successResult(first.Head))
	})
}

func TestPriorityPreflightFullPoolBoundsSlowRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		h.cfg.Concurrency, h.cfg.WorkerConcurrency = 1, 1
		reads := slowPriorityReads(h)
		h.start()
		defer h.stop()
		h.releasePoll()
		release := h.engine.pool.TryAcquire("other")
		defer release()
		first := state.NewPRKey("o", "a", 1)
		for _, repo := range []string{"a", "b", "c"} {
			queuedManual(t, h, repo, "up/"+repo)
			h.advance(time.Millisecond)
		}
		advance := func(d time.Duration) {
			time.Sleep(d)
			synctest.Wait()
		}
		check := func(a, b, c int32) {
			t.Helper()
			if reads[0].Load() != a || reads[1].Load() != b || reads[2].Load() != c {
				t.Fatalf("reads=%d/%d/%d, want %d/%d/%d", reads[0].Load(), reads[1].Load(), reads[2].Load(), a, b, c)
			}
		}
		// A expires while B is being read. C still gets its first turn,
		// and completions alone cannot keep the refresh loop running.
		advance(6 * time.Second)
		advance(6 * time.Second)
		advance(30 * time.Second)
		check(1, 1, 1)
		// An independent dispatch can refresh one stale result ahead of
		// release. The next such opportunity goes to the oldest response.
		h.engine.DocChanged(first)
		synctest.Wait()
		advance(6 * time.Second)
		check(2, 1, 1)
		advance(6 * time.Second)
		h.engine.DocChanged(first)
		synctest.Wait()
		advance(6 * time.Second)
		check(2, 2, 1)
		release()
		got := h.awaitStarted()
		if got.PR.Repo != "b" || got.Head != "h2" {
			t.Fatalf("want the fresh B, got %+v", got)
		}
		h.finishAndWait(got.ID, successResult(got.Head))
	})
}

func TestExpiredPriorityPreflightDoesNotLoseTheOpening(t *testing.T) {
	for _, slow := range []bool{false, true} {
		admissionTest(t, fmt.Sprintf("slow=%t", slow), func(t *testing.T) {
			var reads atomic.Int32
			respond := make(chan struct{})
			mux := http.NewServeMux()
			mux.HandleFunc("GET /repos/o/{repo}/pulls/{num}", func(w http.ResponseWriter, r *http.Request) {
				if r.PathValue("repo") == "local" && reads.Add(1) > 1 {
					select {
					case <-respond:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprintf(w, `{"number":%s,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/%s"}}}`, r.PathValue("num"), r.PathValue("repo"))
			})
			h, x, bg := startAdmissionFanout(t, 1, 1, admissionClient(mux), 2)
			key := queuedManual(t, h, "local", "up/bg")
			time.Sleep(6 * time.Second)
			close(bg[0].release)
			synctest.Wait()
			if reads.Load() != 2 || len(x.calls) != 0 {
				t.Fatalf("background took a released worker ahead of revalidation: reads=%d calls=%d", reads.Load(), len(x.calls))
			}
			if slow {
				// A stalled refresh must not starve the existing review.
				time.Sleep(2 * time.Second)
				tail := x.next(t, "bg")
				close(respond)
				synctest.Wait()
				close(tail.release)
			} else {
				close(respond)
			}
			started := x.next(t, "local")
			if err := h.engine.Cancel(h.ctx, key); err != nil {
				t.Fatal(err)
			}
			h.waitFinish(started.attempt.ID)
			if !slow {
				tail := x.next(t, "bg")
				close(tail.release)
			}
			h.waitFinish(bg[0].attempt.ID)
		})
	}
}

func TestCappedPreparedModelDoesNotSuppressOtherRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		h.cfg.Concurrency, h.cfg.WorkerConcurrency = 1, 1
		h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
		h.cfg.Models = map[string]store.ModelSettings{"up/busy": {MaxConcurrency: 1}}
		var reads atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
			repo := r.PathValue("repo")
			if repo == "free" {
				reads.Add(1)
			}
			fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"base":{"repo":{"full_name":"o/%s"}}}`, repo)
		})
		h.engine.executor = queueExecutor{h.exec, admissionClient(mux)}
		h.start()
		defer h.stop()
		h.releasePoll()
		release := h.engine.pool.TryAcquire("up/busy")
		defer release()
		free := queuedManual(t, h, "free", "up/free")
		time.Sleep(4 * time.Second)
		queuedManual(t, h, "busy", "up/busy")
		time.Sleep(2 * time.Second)
		h.engine.DocChanged(free)
		synctest.Wait()
		if reads.Load() != 2 {
			t.Fatalf("unexpected free-model preflight count %d, want 2", reads.Load())
		}
	})
}

func TestPriorityPreflightAgeAtAdmission(t *testing.T) {
	for _, tc := range []struct {
		name  string
		age   time.Duration
		reads int32
		head  string
	}{
		{"fresh", 5*time.Second - time.Nanosecond, 1, "old"},
		{"expired", 5 * time.Second, 2, "new"},
	} {
		admissionTest(t, tc.name, func(t *testing.T) {
			h := newPriorityHarness(t)
			h.cfg.Concurrency, h.cfg.WorkerConcurrency = 1, 1
			var reads atomic.Int32
			refresh := make(chan struct{})
			client := admissionClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				head := "old"
				if reads.Add(1) > 1 {
					select {
					case <-refresh:
					case <-r.Context().Done():
						return
					}
					head = "new"
				}
				fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":%q},"user":{"login":"me"},"base":{"repo":{"full_name":"o/local"}}}`, head)
			}))
			h.engine.executor = queueExecutor{h.exec, client}
			h.start()
			defer h.stop()
			h.releasePoll()
			release := h.engine.pool.TryAcquire("other")
			defer release()
			key := queuedManual(t, h, "local", "up/a")
			// A dispatch in the middle of the wait must not renew the original response.
			time.Sleep(time.Second)
			h.engine.DocChanged(key)
			synctest.Wait()
			time.Sleep(tc.age - time.Second)
			release()
			synctest.Wait()
			if reads.Load() != tc.reads {
				t.Fatalf("GETs=%d want %d at %v", reads.Load(), tc.reads, tc.age)
			}
			if tc.reads > 1 && (len(h.engine.Attempts("", 5)) != 0 || h.engine.pool.AvailableSlots() != 1) {
				t.Fatal("stale detail started an attempt or held a worker during refresh")
			}
			close(refresh)
			a := h.awaitStarted()
			if a.Head != tc.head || a.ExpectedHead != tc.head || a.Preflight == nil || a.Preflight.HeadSHA != tc.head {
				t.Fatalf("attempt=%+v, want preflight and execution pinned to %s", a, tc.head)
			}
			got := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "local", 1, tc.head)})
			if got.Outcome != state.OutcomeSucceeded || got.Head != tc.head || reads.Load() != tc.reads {
				t.Fatalf("finished=%+v reads=%d", got, reads.Load())
			}
			var events int
			_, err := h.store.ScanAttempts(func(ev state.AttemptEvent) error {
				if ev.ID == a.ID && (ev.Ev == state.EvStarted || ev.Ev == state.EvFinished) {
					events++
					if ev.Head != tc.head {
						return fmt.Errorf("journal %s on %s, want %s", ev.Ev, ev.Head, tc.head)
					}
				}
				return nil
			})
			if err != nil || events != 2 {
				t.Fatalf("attempt events=%d err=%v", events, err)
			}
		})
	}
}

func TestPriorityPreflightHeadMovesDuringRunnerSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		var reads atomic.Int32
		client := admissionClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"h%d"},"user":{"login":"me"},"base":{"repo":{"full_name":"o/local"}}}`, reads.Add(1))
		}))
		h.engine.executor = queueExecutor{h.exec, client}
		h.start()
		defer h.stop()
		h.releasePoll()
		key := state.NewPRKey("o", "local", 1)
		if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "up/a", Fresh: true}, "cli"); err != nil {
			t.Fatal(err)
		}
		a := h.awaitStarted()
		if a.ExpectedHead != "h1" || !a.Params.Fresh {
			t.Fatalf("missing execution guard: %+v", a)
		}
		// The response expired after admission. The runner's live GET found h2
		// and refused the guarded commit before starting a review.
		live := openPull(1, "me", "h2")
		got := h.finishAndWait(a.ID, ExecResult{Err: runner.ErrRefused, Pull: &live})
		if got.Outcome != state.OutcomeSuperseded || got.ErrorClass != policy.ErrClassRefused {
			t.Fatalf("first attempt=%+v", got)
		}
		b := h.awaitStarted()
		if b.RequestID != a.RequestID || b.Head != "h2" || b.ExpectedHead != "h2" || !b.Params.Fresh || b.Retry != 0 || reads.Load() != 2 {
			t.Fatalf("did not re-evaluate the original request on h2: %+v reads=%d", b, reads.Load())
		}
		h.finishAndWait(b.ID, successResult("h2"))
	})
}

func TestPriorityPreflightFailureAfterHeadChangeKeepsRetry(t *testing.T) {
	for _, maxRetries := range []int{1, 2} {
		admissionTest(t, fmt.Sprintf("limit=%d", maxRetries), func(t *testing.T) {
			h := newPriorityHarness(t)
			h.cfg.Watch.MaxRetries = &maxRetries
			var reads atomic.Int32
			client := admissionClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := reads.Add(1)
				if n > 3 {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				// The initial attempt and its retry see h1. The runner then
				// observes two successive pushes before opening a checkpoint.
				fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"h%d"},"user":{"login":"me"},"base":{"repo":{"full_name":"o/local"}}}`, max(1, n-1))
			}))
			h.engine.executor = queueExecutor{h.exec, client}
			h.start()
			defer h.stop()
			h.releasePoll()
			key := state.NewPRKey("o", "local", 1)
			if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "up/a", Fresh: true}, "cli"); err != nil {
				t.Fatal(err)
			}
			first := h.awaitStarted()
			if !first.Params.Fresh || first.Retry != 0 {
				t.Fatalf("initial attempt: %+v", first)
			}
			h.finishAndWait(first.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 503}})
			h.advance(policy.Backoff(1))
			for i, head := range []string{"h1", "h2"} {
				retry := h.awaitStarted()
				if retry.Retry != 1 || retry.RequestID != first.RequestID || retry.Params.Fresh || retry.ExpectedHead != head {
					t.Fatalf("retry on %s: %+v", head, retry)
				}
				live := openPull(1, "me", fmt.Sprintf("h%d", i+2))
				h.finishAndWait(retry.ID, ExecResult{Err: runner.ErrRefused, Pull: &live})
			}
			synctest.Wait()
			h.stop()
			replay, book := recoverFinishForTest(t, h)
			pr := replay.prs[key]
			if len(pr.summaries) != 4 {
				t.Fatalf("unexpected history: %+v", pr.summaries)
			}
			last := pr.summaries[3]
			if last.RequestID != first.RequestID || last.Retry != 1 || last.Head != "h3" || last.ErrorClass != policy.ErrClassGitHubTransient || replay.attempts[last.ID].Stage != "prepare" {
				t.Fatalf("replayed preflight reset the retry budget: %+v", last)
			}
			if maxRetries == 1 {
				if req := book.Request(key); req != nil {
					t.Fatalf("exhausted request still pending: %+v", req)
				}
				return
			}
			replay.watcher = h.watcher
			replay.observeOpenPull(key, openPull(1, "me", "h3"), h.clock.Now())
			d := policy.Decide(replay.input(pr, h.clock.Now()))
			if d.Reason != policy.ReasonRetryBackoff || d.Retry != 2 || d.RequestID != first.RequestID || !d.At.Equal(last.FinishedAt.Add(policy.Backoff(2))) {
				t.Fatalf("expected second retry with its original deadline, got %+v", d)
			}
		})
	}
}

func TestPriorityPreflightFreshOnReplay(t *testing.T) {
	for _, tc := range []struct {
		name, outcome    string
		class            policy.ErrorClass
		priorFresh, want bool
		retry, wantRetry int
	}{
		{"guard", state.OutcomeSuperseded, policy.ErrClassRefused, true, true, 0, 0},
		{"already-consumed", state.OutcomeSuperseded, policy.ErrClassRefused, false, false, 0, 0},
		{"retry-guard", state.OutcomeSuperseded, policy.ErrClassRefused, false, false, 2, 2},
		{"running", state.OutcomeSuperseded, "", true, false, 0, 0},
		{"interrupted", state.OutcomeInterrupted, "", true, false, 0, 0},
	} {
		admissionTest(t, tc.name, func(t *testing.T) {
			h := newPriorityHarness(t)
			key := state.NewPRKey("o", "local", 1)
			req := state.Request{ID: "queued", RequestedAt: h.clock.Now(), Via: "cli", Params: state.ReviewParams{Fresh: true}}
			if err := h.book.SetRequest(key, req); err != nil {
				t.Fatal(err)
			}
			start := state.AttemptEvent{Ev: state.EvStarted, ID: "0000000000001aaaa", At: h.clock.Now(), PR: key.String(), Head: "h1", Trigger: "manual", RequestID: req.ID, Params: &state.ReviewParams{Fresh: tc.priorFresh}}
			start.Retry = tc.retry
			if err := h.store.AppendAttempt(start); err != nil {
				t.Fatal(err)
			}
			if err := h.store.AppendAttempt(state.AttemptEvent{Ev: state.EvFinished, ID: start.ID, At: h.clock.Now(), Head: "h1", Outcome: tc.outcome, ErrorClass: string(tc.class)}); err != nil {
				t.Fatal(err)
			}
			h.engine.executor = queueExecutor{h.exec, admissionClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"h2"},"user":{"login":"me"},"base":{"repo":{"full_name":"o/local"}}}`)
			}))}
			h.start()
			defer h.stop()
			h.releasePoll()
			a := h.awaitStarted()
			if a.RequestID != req.ID || a.Head != "h2" || a.Params.Fresh != tc.want || a.Retry != tc.wantRetry {
				t.Fatalf("replayed attempt=%+v, want fresh=%t retry=%d", a, tc.want, tc.wantRetry)
			}
			h.finishAndWait(a.ID, successResult(a.Head))
		})
	}
}

func TestPriorityAdmissionCountsOutstandingReads(t *testing.T) {
	for _, background := range []bool{true, false} {
		admissionTest(t, fmt.Sprintf("background=%t", background), func(t *testing.T) {
			h := newPriorityHarness(t)
			h.cfg.Concurrency, h.cfg.WorkerConcurrency = 1, 2
			releaseRead := make(chan struct{})
			var laterReads atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
				repo := r.PathValue("repo")
				if repo == "a" && laterReads.Add(1) == 1 {
					select {
					case <-releaseRead:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"base":{"repo":{"full_name":"o/%s"}}}`, repo)
			})
			h.engine.executor = queueExecutor{h.exec, admissionClient(mux)}
			h.start()
			defer h.stop()
			h.releasePoll()
			var bg Attempt
			if background {
				if _, err := h.engine.Request(h.ctx, state.NewPRKey("o", "bg", 1), state.ReviewParams{}, "script"); err != nil {
					t.Fatal(err)
				}
				bg = h.awaitStarted()
			} else {
				// Occupy the same worker without charging a running PR.
				held := h.engine.pool.TryAcquire("held")
				defer held()
			}
			release := h.engine.pool.TryAcquire("extra")
			defer release()
			first := queuedManual(t, h, "z", "up/first")
			h.advance(time.Millisecond)
			later := queuedManual(t, h, "a", "up/later")
			release()
			synctest.Wait()
			if running := h.engine.Snapshot().Running; running != 1 || laterReads.Load() != 1 {
				t.Fatalf("want one running and one read within 1+1 slots: running=%d later GETs=%d", running, laterReads.Load())
			}
			// With no background PR, the read-ahead and the prepared request
			// fit together. Its completed detail must survive a full PR budget.
			if !background && len(h.exec.started) != 1 {
				t.Fatal("read-ahead blocked a ready manual PR")
			}
			close(releaseRead)
			synctest.Wait()
			a := h.awaitStarted()
			if a.PR != first {
				t.Fatalf("first=%s want %s", a.PR, first)
			}
			h.finishAndWait(a.ID, successResult("abc"))
			b := h.awaitStarted()
			if b.PR != later || laterReads.Load() != 1 {
				t.Fatalf("lost completed read: %s GETs=%d", b.PR, laterReads.Load())
			}
			h.finishAndWait(b.ID, successResult("abc"))
			if background {
				h.finishAndWait(bg.ID, successResult("abc"))
			}
		})
	}
}

func TestPriorityReadDoesNotBlockNormalPreflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		h.cfg.Concurrency, h.cfg.WorkerConcurrency = 2, 2
		h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
		h.cfg.Models = map[string]store.ModelSettings{"up/busy": {MaxConcurrency: 1}}
		slow := make(chan struct{})
		var reads atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
			repo := r.PathValue("repo")
			if repo == "slow" {
				reads.Add(1)
				select {
				case <-slow:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"base":{"repo":{"full_name":"o/%s"}}}`, repo)
		})
		h.engine.executor = queueExecutor{h.exec, admissionClient(mux)}
		h.start()
		defer h.stop()
		h.releasePoll()
		normal := func(repo, model string) Attempt {
			t.Helper()
			key := state.NewPRKey("o", repo, 1)
			if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: model}, "script"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			select {
			case a := <-h.exec.started:
				if a.PR != key || a.Priority {
					t.Fatalf("wanted normal %s, got %+v", key, a)
				}
				return a
			default:
				t.Fatalf("normal %s stalled behind an interactive read", key)
				return Attempt{}
			}
		}
		bg := normal("bg", "up/busy")
		manual := queuedManual(t, h, "slow", "up/busy")
		if reads.Load() != 1 {
			t.Fatal("interactive preflight did not run")
		}
		free := normal("free", "up/free")
		close(slow)
		synctest.Wait()
		if got := h.engine.Snapshot().Running; got != 2 {
			t.Fatalf("started on capped model: %d", got)
		}
		h.finishAndWait(bg.ID, successResult("abc"))
		local := h.awaitStarted()
		if local.PR != manual || reads.Load() != 1 {
			t.Fatalf("manual=%s reads=%d", local.PR, reads.Load())
		}
		h.finishAndWait(local.ID, successResult("abc"))
		h.finishAndWait(free.ID, successResult("abc"))
	})
}

func TestPriorityAdmissionProtectsOldestFeasibleModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		h.cfg.Concurrency, h.cfg.WorkerConcurrency = 1, 2
		h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
		h.cfg.Models = map[string]store.ModelSettings{"up/a": {MaxConcurrency: 1}, "up/b": {MaxConcurrency: 1}}
		h.start()
		defer h.stop()
		h.releasePoll()
		p := h.engine.pool
		a, b := p.TryAcquire("up/a"), p.TryAcquire("up/b")
		defer a()
		defer b()
		first := queuedManual(t, h, "z", "up/a")
		h.advance(time.Millisecond)
		second := queuedManual(t, h, "a", "up/b")
		resume := make(chan struct{})
		h.engine.send(func() { <-resume })
		synctest.Wait()
		a()
		b()
		stolen := p.TryAcquire("up/a")
		surplus := p.TryAcquire("up/b")
		close(resume)
		if stolen != nil {
			stolen()
			t.Fatal("later ready PR displaced the oldest eligible PR")
		}
		if surplus == nil {
			t.Fatal("FIFO held a second model for a single PR slot")
		}
		started := h.awaitStarted()
		if started.PR != first {
			t.Fatalf("started %s before %s", started.PR, first)
		}
		surplus()
		h.finishAndWait(started.ID, successResult("abc"))
		next := h.awaitStarted()
		if next.PR != second {
			t.Fatalf("later=%s want %s", next.PR, second)
		}
		h.finishAndWait(next.ID, successResult("abc"))
	})
}
