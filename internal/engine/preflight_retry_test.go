package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestPreflightFailureStopsAndReplays(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	client := &gh.Client{HTTP: srv.Client(), BaseURL: srv.URL}
	h.engine.executor = queueExecutor{h.exec, client}
	h.engine.watcher = localReads{h.watcher, client}
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	for retry := 0; retry <= policy.MaxRetries; retry++ {
		if retry > 0 {
			h.advance(policy.Backoff(retry))
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			views := h.engine.Attempts("", 10)
			if len(views) == retry+1 && views[0].Retry == retry && views[0].ErrorClass == policy.ErrClassGitHubTransient {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("retry %d: %+v", retry, views)
			}
			time.Sleep(time.Millisecond)
		}
	}
	h.advance(policy.Backoff(policy.MaxRetries))
	if got := h.engine.Snapshot().PRs[0].Reason; got != policy.ReasonFailed || requests.Load() != policy.MaxRetries+1 {
		t.Fatalf("reason=%s requests=%d", got, requests.Load())
	}
	h.stop()
	replay, _ := recoverFinishForTest(t, h)
	replay.watcher = h.watcher
	replay.observeOpenPull(key, openPull(1, "me", "abc"), h.clock.Now())
	pr := replay.prs[key]
	if len(replay.watchStarts) != 0 || len(pr.summaries) != policy.MaxRetries+1 {
		t.Fatalf("starts=%v history=%+v", replay.watchStarts, pr.summaries)
	}
	in := replay.input(pr, h.clock.Now())

	if d := policy.Decide(in); d.Reason != policy.ReasonFailed {
		t.Fatalf("replayed: %+v", d)
	}
	in.Pull.HeadSHA = "new"
	if d := policy.Decide(in); d.Reason == policy.ReasonFailed || d.Retry != 0 {
		t.Fatalf("new head: %+v", d)
	}
}

func TestPreflightUnverifiedManualWaitsForConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		listed bool
	}{
		{"404", 404, "", false}, {"410", 410, "", false},
		{"listed-404", 404, "", true}, {"listed-410", 410, "", true},
		{"syntax", 200, `{bad}`, true},
		{"type", 200, `{"number":"one"}`, true},
		{"empty", 200, "", true},
		{"truncated", 200, `{"number":1`, true},
		{"short-read", 200, `{"number":1`, true},
		{"wrong-identity", 200, `{"number":1,"base":{"repo":{"full_name":"other/r"}},"state":"closed"}`, true},
		{"missing-head", 200, `{"number":1,"base":{"repo":{"full_name":"o/r"}},"state":"open"}`, true},
		{"unknown-state", 200, `{"number":1,"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"state":"unknown"}`, true},
	} {
		for _, confirmed := range []string{"open", "closed"} {
			t.Run(tc.name+"/"+confirmed, func(t *testing.T) {
				h := newHarness(t)
				key := state.NewPRKey("o", "r", 1)
				var available atomic.Bool
				var gets atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "GET" || r.URL.Path != "/repos/o/r/pulls/1" {
						t.Errorf("unexpected %s %s", r.Method, r.URL)
						http.NotFound(w, r)
						return
					}
					gets.Add(1)
					if !available.Load() {
						if tc.name == "short-read" {
							w.Header().Set("Content-Length", "100")
						}
						w.WriteHeader(tc.status)
						fmt.Fprint(w, tc.body)
						return
					}
					fmt.Fprintf(w, `{"number":1,"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"state":%q}`, confirmed)
				}))
				defer srv.Close()
				client := &gh.Client{HTTP: srv.Client(), BaseURL: srv.URL}
				h.engine.executor = queueExecutor{h.exec, client}
				h.engine.watcher = &httpProbeWatcher{fakeWatcher: h.watcher, probe: watch.New(watch.Options{GitHub: client, Now: h.clock.Now})}
				h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
				if tc.listed {
					for range policy.MaxRetries + 2 {
						h.watcher.results = append(h.watcher.results, pullResult("o/r", "o", "r", openPull(1, "me", "abc")))
					}
				}
				h.start()
				defer h.stop()
				h.releasePoll()
				if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{Fresh: true}, "tray"); err != nil {
					t.Fatal(err)
				}
				req := h.book.Request(key)
				deadline := time.Now().Add(5 * time.Second)
				for len(h.engine.Attempts("", 10)) == 0 {
					if time.Now().After(deadline) {
						t.Fatal("missing failure history")
					}
					time.Sleep(time.Millisecond)
				}
				checkHeld := func() {
					t.Helper()
					v, _ := findPRView(h.engine.Snapshot(), key)
					got := h.book.Request(key)
					history := h.engine.Attempts("", 10)
					if got == nil || got.ID != req.ID || !v.VerificationPending || v.Reason != policy.ReasonVerificationPending || v.State == "closed" || v.Running != nil || len(history) != 1 || history[0].ErrorClass != policy.ErrClassUnverified || history[0].Retry != 0 {
						t.Fatalf("request=%+v PR=%+v history=%+v", got, v, history)
					}
				}
				checkHeld()
				for retry := 1; retry <= policy.MaxRetries; retry++ {
					h.advance(policy.Backoff(retry))
					checkHeld()
				}
				if gets.Load() != 1 {
					t.Fatalf("GETs during backoff=%d", gets.Load())
				}
				for round := 0; round <= policy.MaxRetries; round++ {
					if round == 0 {
						h.advance(3 * time.Minute)
					} else {
						h.advance(10 * time.Minute)
					}
					h.releasePoll()
					checkHeld()
					if gets.Load() != int32(round+2) {
						t.Fatalf("round %d: GETs=%d", round, gets.Load())
					}
				}
				available.Store(true)
				h.advance(10 * time.Minute)
				h.releasePoll()
				if confirmed == "closed" {
					v, _ := findPRView(h.engine.Snapshot(), key)
					if v.State != "closed" || h.book.Request(key) != nil || len(h.engine.Attempts("", 10)) != 1 {
						t.Fatalf("closed PR=%+v request=%+v", v, h.book.Request(key))
					}
					return
				}
				a := h.awaitStarted()
				if a.Trigger != policy.TriggerManual || a.RequestID != req.ID || a.Head != "abc" || a.Retry != 1 || !a.Params.Fresh {
					t.Fatalf("resumed attempt=%+v", a)
				}
				if err := h.engine.call(h.ctx, func() error {
					running := h.engine.prs[key].running
					if running == nil || !review.FreshCheckpointPending(running.causeCtx) {
						return fmt.Errorf("fresh intent missing before first checkpoint after preflight")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				h.finishAndWait(a.ID, successResult("abc"))
			})
		}
	}
}
