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
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestProbeMissingPullsWithBackoff(t *testing.T) {
	for _, final := range []string{"open", "closed"} {
		t.Run(final, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.Debounce = "24h"
			key := state.NewPRKey("o", "r", 1)
			if err := h.book.SaveDraft(draftFor("o", "r", 1, "head")); err != nil {
				t.Fatal(err)
			}
			pulls := make([]gh.Pull, 321)
			for i := range pulls {
				pulls[i] = openPull(i+1, "me", "head")
			}
			failed := pullResult("o/r", "o", "r")
			failed.Repos[0].Err = &gh.APIError{Status: http.StatusServiceUnavailable}
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", pulls...), failed}
			for range 5 {
				h.watcher.results = append(h.watcher.results, pullResult("o/r", "o", "r", pulls[1:]...))
			}

			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/1" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				status := final
				switch calls.Add(1) {
				case 1:
					status = "unknown"
				case 2:
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				fmt.Fprintf(w, `{"number":1,"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"head"},"state":%q}`, status)
			}))
			defer srv.Close()
			h.engine.watcher = &httpProbeWatcher{fakeWatcher: h.watcher, probe: watch.New(watch.Options{GitHub: &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}})}
			h.start()
			defer h.stop()

			checkPoll := func(wantCalls int32, wantState string, pending bool) {
				t.Helper()
				h.releasePoll()
				if got := calls.Load(); got != wantCalls {
					t.Fatalf("detail GETs = %d, want %d", got, wantCalls)
				}
				pv, ok := findPRView(h.engine.Snapshot(), key)
				if !ok || pv.State != wantState || pv.VerificationPending != pending {
					t.Fatalf("after %d GETs: %+v, want %s pending=%v", wantCalls, pv, wantState, pending)
				}
				if pending {
					delay := time.Duration(wantCalls) * time.Minute
					if !pv.At.Equal(h.clock.Now().Add(delay)) {
						t.Fatalf("GET %d: wait %s, want %s", wantCalls, pv.At.Sub(h.clock.Now()), delay)
					}
				}
				if wantState == "open" && !h.book.HasOpenDraft(key) {
					t.Fatalf("lost draft after %d GETs", wantCalls)
				}
				if len(h.exec.started) != 0 || pv.Running != nil {
					t.Fatalf("unexpected review after %d GETs", wantCalls)
				}
			}
			checkPoll(0, "open", false)
			if got := len(h.engine.Snapshot().PRs); got != len(pulls) {
				t.Fatalf("known PRs = %d, want %d", got, len(pulls))
			}
			h.advance(10 * time.Minute)
			checkPoll(0, "open", false)
			for _, count := range []int32{1, 2} {
				h.advance(10 * time.Minute)
				checkPoll(count, "open", true)
				if _, err := h.engine.RefreshWatch(h.ctx); err != nil {
					t.Fatal(err)
				}
				checkPoll(count, "open", true)
			}
			h.advance(10 * time.Minute)
			checkPoll(3, final, false)
			if final == "closed" && h.book.HasOpenDraft(key) {
				t.Fatal("confirmed close retained ordinary draft")
			}
			t.Logf("321 known, list 503: 0 detail reads; missing PR #1: unknown, 503, %s in %d GETs", final, calls.Load())
		})
	}
}

func TestProbeDoesNotExtendHistoricalFailure(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("ext", "r", 1)
	h.watcher.scopes[key.FullName()] = policy.RepoScope{}
	now := h.clock.Now()
	id := "0000000000000279"
	for _, event := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: now.Add(-7 * 24 * time.Hour), PR: key.String(), Head: "abc", Trigger: "manual"},
		{Ev: state.EvFinished, ID: id, At: now.Add(-7*24*time.Hour + time.Minute), Head: "abc", Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassInternal)},
	} {
		if err := h.store.AppendAttempt(event); err != nil {
			t.Fatal(err)
		}
	}
	pw := h.verifyClosed(key)
	pw.probed[key] = watch.ProbedPR{State: watch.ProbeUnknown, Reason: "http_404"}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(10 * time.Minute)
	h.releasePoll()
	pw.probeMu.Lock()
	defer pw.probeMu.Unlock()
	if len(pw.probeCalls) != 1 {
		t.Fatalf("probe calls across seven-day cutoff: %v", pw.probeCalls)
	}
}

type accountProbeWatcher struct {
	*httpProbeWatcher
	client *gh.Client
}

func (w *accountProbeWatcher) GitHub() *gh.Client { return w.client }

func TestProbeIgnoresOldAccountClose(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	if err := h.book.SaveDraft(draftFor("o", "r", 1, "a")); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `{"number":1,"state":"closed","base":{"repo":{"full_name":"o/r"}}}`)
	}))
	defer srv.Close()
	client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client(), User: "a"}
	pw := &accountProbeWatcher{&httpProbeWatcher{fakeWatcher: h.watcher, probe: watch.New(watch.Options{GitHub: client})}, client}
	h.engine.watcher = pw
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	h.watcher.release <- struct{}{}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("missing detail read")
	}
	if err := h.engine.call(h.ctx, func() error { pw.client = &gh.Client{BaseURL: srv.URL, HTTP: srv.Client(), User: "b"}; return nil }); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case <-h.watcher.recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not finish")
	}
	h.barrier()
	if v, _ := findPRView(h.engine.Snapshot(), key); v.State == "closed" || !h.book.HasOpenDraft(key) {
		t.Fatalf("old account removed work: %+v", v)
	}
}

func TestProbeRejectsIncompleteOrForeignList(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "24h"
	key := state.NewPRKey("o", "r", 1)
	pw := h.verifyClosed(key)
	foreign := pullResult("o/r", "o", "r", openPull(1, "me", "foreign"))
	foreign.Repos[0].Reviewer = "another-account"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "original")),
		pullResult("o/r", "o", "r", gh.Pull{Number: 2, State: "open"}),
		foreign,
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	for range 2 {
		h.advance(10 * time.Minute)
		h.releasePoll()
		if v, _ := findPRView(h.engine.Snapshot(), key); v.Head != "original" || v.VerificationPending {
			t.Fatalf("untrusted list changed PR: %+v", v)
		}
	}
	pw.probeMu.Lock()
	defer pw.probeMu.Unlock()
	if len(pw.probeCalls) != 0 {
		t.Fatalf("unexpected detail requests: %v", pw.probeCalls)
	}
}

func TestExplicitProbeDuringListFailure(t *testing.T) {
	for _, source := range []string{"execution", "publication"} {
		for _, final := range []string{"open", "closed", "cancel"} {
			t.Run(source+"/"+final, func(t *testing.T) {
				h := newHarness(t)
				key := state.NewPRKey("o", "r", 1)
				h.cfg.Watch.Debounce = "24h"
				if source == "publication" {
					h.cfg.Watch.AutoPost = true
					h.cfg.Watch.Debounce = "1ms"
					h.publisher.publication = state.Publication{Status: "failed", Error: "PR not found"}
				}
				sibling := openPull(2, "me", "other")
				sibling.Draft = true
				h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc123"), sibling)}
				for range 3 {
					failed := pullResult("o/r", "o", "r")
					failed.Repos[0].Err = &gh.APIError{Status: 503}
					h.watcher.results = append(h.watcher.results, failed)
				}
				pw := h.verifyClosed(key)
				pw.probed[key] = watch.ProbedPR{State: watch.ProbeUnknown, Reason: "http_503"}
				h.start()
				defer h.stop()
				h.releasePoll()
				if source == "execution" {
					if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
						t.Fatal(err)
					}
					h.finishAndWait(h.awaitStarted().ID, ExecResult{Err: fmt.Errorf("%w: PR not found", runner.ErrRefused)})
				} else {
					h.advance(2 * time.Millisecond)
					h.finishAndWait(h.awaitStarted().ID, ExecResult{Draft: draftFor("o", "r", 1, "abc123")})
				}
				for deadline := time.Now().Add(5 * time.Second); ; {
					v, _ := findPRView(h.engine.Snapshot(), key)
					if v.VerificationReason == source+"_unverified" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("missing explicit verification: %+v", v)
					}
					time.Sleep(time.Millisecond)
				}
				check := func(n int) {
					t.Helper()
					h.releasePoll()
					pw.probeMu.Lock()
					defer pw.probeMu.Unlock()
					if len(pw.probeCalls) != n {
						t.Fatalf("want %d calls, got %v", n, pw.probeCalls)
					}
					for _, keys := range pw.probeCalls {
						if len(keys) != 1 || keys[0] != key {
							t.Fatalf("unexpected targets: %v", keys)
						}
					}
				}
				h.advance(10 * time.Minute)
				check(1)
				if _, err := h.engine.RefreshWatch(h.ctx); err != nil {
					t.Fatal(err)
				}
				check(1)
				if final == "cancel" {
					if err := h.engine.Cancel(h.ctx, key); err != nil {
						t.Fatal(err)
					}
					h.advance(10 * time.Minute)
					check(1)
					return
				}
				pw.probeMu.Lock()
				pw.probed[key] = watch.ClassifyPR(key, gh.PR{Number: 1, BaseRepo: "o/r", State: final, HeadSHA: "abc123"}, nil)
				pw.probeMu.Unlock()
				h.advance(10 * time.Minute)
				check(2)
				v, _ := findPRView(h.engine.Snapshot(), key)
				if v.State != final || v.VerificationPending {
					t.Fatalf("unresolved: %+v", v)
				}
			})
		}
	}
}

func TestInvalidPullRowKeepsValidObservationsOnly(t *testing.T) {
	for _, invalid := range []gh.Pull{{Number: 1, State: "open"}, {Number: 1, State: "open", HeadSHA: " "}, {Number: 0, State: "open", HeadSHA: "bad"}, {Number: 1, State: "closed", HeadSHA: "bad"}} {
		h := newHarness(t)
		h.cfg.Watch.Debounce = "24h"
		key := state.NewPRKey("o", "r", 1)
		pw := h.verifyClosed(key)
		h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "trusted"), openPull(2, "me", "old"), openPull(3, "me", "absent")), pullResult("o/r", "o", "r", invalid, openPull(2, "me", "new"))}
		h.start()
		h.releasePoll()
		h.advance(10 * time.Minute)
		h.releasePoll()
		snap := h.engine.Snapshot()
		h.stop()
		for n, head := range []string{"trusted", "new", "absent"} {
			v, ok := findPRView(snap, state.NewPRKey("o", "r", n+1))
			if !ok || v.Head != head || v.VerificationPending {
				t.Fatalf("invalid=%+v view=%+v", invalid, v)
			}
		}
		if h.watcher.savedCaches != 1 || len(pw.probeCalls) != 0 {
			t.Fatalf("invalid=%+v writes=%d probes=%v", invalid, h.watcher.savedCaches, pw.probeCalls)
		}
	}
}

func TestProbeDuplicatePageOnlyExplicitTarget(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "24h"
	var details atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls":
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `[{"number":1,"state":"open"}]`)
				return
			}
			w.Header().Set("Link", `</repos/o/r/pulls?page=2>; rel="next"`)
			fmt.Fprint(w, `[{"number":1,"state":"open","head":{"sha":"new"}}]`)
		case "/repos/o/r/pulls/3":
			details.Add(1)
			fmt.Fprint(w, `{"number":3,"state":"open","head":{"sha":"verified"},"base":{"repo":{"full_name":"o/r"}}}`)
		default:
			t.Errorf("unexpected detail GET %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	pulls, pages, err := c.ListOpenPulls(t.Context(), "o", "r", gh.PullsCache{})
	if err != nil {
		t.Fatal(err)
	}
	partial := pullResult("o/r", "o", "r", pulls...)
	partial.Repos[0].UpdatedCache = pages
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "old"), openPull(2, "me", "absent"), openPull(3, "me", "check")), partial}
	h.engine.watcher = &httpProbeWatcher{fakeWatcher: h.watcher, probe: watch.New(watch.Options{GitHub: c})}
	h.start()
	defer h.stop()
	h.releasePoll()
	if err := h.engine.call(h.ctx, func() error {
		h.engine.pr(state.NewPRKey("o", "r", 3)).requireVerification("execution_unverified")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.advance(10 * time.Minute)
	h.releasePoll()
	for i, head := range []string{"new", "absent", "verified"} {
		v, ok := findPRView(h.engine.Snapshot(), state.NewPRKey("o", "r", i+1))
		if !ok || v.Head != head || v.VerificationPending {
			t.Errorf("want head %s, got %+v", head, v)
		}
	}
	if details.Load() != 1 || h.watcher.savedCaches != 1 {
		t.Fatalf("explicit GETs=%d cache writes=%d", details.Load(), h.watcher.savedCaches)
	}
}
