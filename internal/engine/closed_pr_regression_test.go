package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

type probingFakeWatcher struct {
	*fakeWatcher
	probeMu    sync.Mutex
	probed     map[state.PRKey]watch.ProbedPR
	probeCalls [][]state.PRKey
}

func (w *probingFakeWatcher) ProbePRs(_ context.Context, keys []state.PRKey) map[state.PRKey]watch.ProbedPR {
	w.probeMu.Lock()
	defer w.probeMu.Unlock()
	copied := append([]state.PRKey(nil), keys...)
	w.probeCalls = append(w.probeCalls, copied)
	out := make(map[state.PRKey]watch.ProbedPR, len(keys))
	for _, k := range keys {
		if p, ok := w.probed[k]; ok {
			out[k] = p
		}
	}
	return out
}

func closedProbe(key state.PRKey) watch.ProbedPR {
	return watch.ClassifyPR(key, gh.PR{BaseRepo: key.FullName(), Number: key.Number, State: "closed"}, nil)
}

func (h *harness) verifyClosed(key state.PRKey) *probingFakeWatcher {
	pw := &probingFakeWatcher{fakeWatcher: h.watcher, probed: map[state.PRKey]watch.ProbedPR{key: closedProbe(key)}}
	h.engine.watcher = pw
	return pw
}

func findPRView(snap *Snapshot, key state.PRKey) (PRView, bool) {
	for _, pv := range snap.PRs {
		if pv.Key == key {
			return *pv, true
		}
	}
	return PRView{}, false
}

func TestStartupPollClosesRecoveredFailedPRWithoutOpenDrafts(t *testing.T) {
	h := newHarness(t)
	now := h.clock.Now()
	key := state.NewPRKey("o", "r", 104)
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvStarted, ID: "0000000000001104", At: now.Add(-10 * time.Minute),
		PR: key.String(), Head: "abc104", Trigger: "watch",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvFinished, ID: "0000000000001104", At: now.Add(-9 * time.Minute),
		Head: "abc104", Outcome: state.OutcomeFailed,
		ErrorClass: string(policy.ErrClassProviderRejected), Error: "HTTP 401 unauthorized",
	}); err != nil {
		t.Fatal(err)
	}
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r"),
	}
	pw := h.verifyClosed(key)
	delete(pw.probed, key)
	h.watcher.results = append(h.watcher.results, pullResult("o/r", "o", "r"))
	h.start()
	defer h.stop()

	h.releasePoll()
	if pv, _ := findPRView(h.engine.Snapshot(), key); !pv.VerificationPending || pv.State == "closed" {
		t.Fatalf("empty list closed PR: %+v", pv)
	}
	pw.probeMu.Lock()
	pw.probed[key] = closedProbe(key)
	pw.probeMu.Unlock()
	h.advance(10 * time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	pv, ok := findPRView(h.engine.Snapshot(), key)
	if !ok || pv.State != "closed" || pv.Reason != policy.ReasonClosed {
		t.Fatalf("PRView after startup poll = %+v (ok=%v), want State=closed Reason=closed", pv, ok)
	}
}

func TestStartupKeepsRefusalPendingWhilePaused(t *testing.T) {
	h := newHarness(t)
	now := h.clock.Now()
	key := state.NewPRKey("o", "r", 221)
	if err := h.store.SaveSettings(state.Settings{Paused: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvStarted, ID: "0000000000001221", At: now.Add(-5 * time.Minute),
		PR: key.String(), Head: "abc221", Trigger: "manual",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvFinished, ID: "0000000000001221", At: now.Add(-4 * time.Minute),
		Head: "abc221", Outcome: state.OutcomeFailed,
		ErrorClass: string(policy.ErrClassRefused),
		Error:      "refused: PR o/r#221 not found on GitHub (HTTP 404)",
	}); err != nil {
		t.Fatal(err)
	}
	h.start()
	defer h.stop()
	h.barrier()

	pv, ok := findPRView(h.engine.Snapshot(), key)
	if !ok || pv.State == "closed" || !pv.VerificationPending {
		t.Fatalf("expected paused refusal to remain pending: %+v", pv)
	}
}

func TestExecutionClosedPRImmediatelyTransitionsPRToClosedAndRefusesRetry(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r"),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	key := state.NewPRKey("unwatched", "repo", 77)
	h.watcher.mu.Lock()
	h.watcher.scopes["unwatched/repo"] = policy.RepoScope{Watched: false, WriteReview: true}
	h.watcher.mu.Unlock()

	ctx := context.Background()
	id, err := h.engine.Request(ctx, key, state.ReviewParams{}, "tray")
	if err != nil || id == "" {
		t.Fatalf("initial Request() = (%q, %v), want started attempt", id, err)
	}
	started := h.awaitStarted()
	h.finishAndWait(started.ID, ExecResult{
		ClosedPR: &gh.PR{BaseRepo: key.FullName(), Number: key.Number, State: "closed"},
		Err:      fmt.Errorf("%w: PR unwatched/repo#77 is closed; only open PRs can be reviewed", runner.ErrRefused),
	})

	pv, ok := findPRView(h.engine.Snapshot(), key)
	if !ok || pv.State != "closed" || pv.Reason != policy.ReasonClosed {
		t.Fatalf("PRView after closed execution = %+v (ok=%v), want State=closed Reason=closed", pv, ok)
	}

	retryID, retryErr := h.engine.Request(ctx, key, state.ReviewParams{}, "tray")
	if !errors.Is(retryErr, runner.ErrRefused) || retryID != "" {
		t.Fatalf("Request() on closed PR = (%q, %v), want ErrRefused", retryID, retryErr)
	}
	if req := h.book.Request(key); req != nil {
		t.Fatalf("book retained request on closed PR: %+v", req)
	}
	h.expectNoStart()
}

func TestPollProbesUnwatchedFailedPRAndClosesOrUpdatesHead(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeClock()
	now := clock.Now()

	closedKey := state.NewPRKey("ext", "repo", 10)
	movedKey := state.NewPRKey("ext", "repo", 11)
	for i, key := range []state.PRKey{closedKey, movedKey} {
		id := fmt.Sprintf("000000000000200%d", i+1)
		if err := st.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: id, At: now.Add(-5 * time.Minute),
			PR: key.String(), Head: "oldhead", Trigger: "manual",
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: id, At: now.Add(-4 * time.Minute),
			Head: "oldhead", Outcome: state.OutcomeFailed,
			ErrorClass: string(policy.ErrClassInternal), Error: "boom",
		}); err != nil {
			t.Fatal(err)
		}
	}

	baseWatcher := newFakeWatcher()
	baseWatcher.scopes["ext/repo"] = policy.RepoScope{Watched: false}
	baseWatcher.results = []watch.Result{
		{Me: "me", Watched: map[string]bool{"o/r": true}, Repos: []watch.RepoPulls{{Repo: "o/r", Owner: "o", RepoName: "r"}}},
	}
	pw := &probingFakeWatcher{
		fakeWatcher: baseWatcher,
		probed: map[state.PRKey]watch.ProbedPR{
			closedKey: closedProbe(closedKey),
			movedKey:  {State: watch.ProbeOpen, Pull: gh.Pull{Number: 11, State: "open", HeadSHA: "newhead999", Title: "Moved"}},
		},
	}
	exec := newFakeExecutor()
	pub := newFakePublisher()
	noChecks := false
	cfg := store.Config{
		Watch: store.WatchConfig{
			Who:           "all",
			Debounce:      "5m",
			Interval:      "10m",
			JobTimeout:    "30m",
			WaitForChecks: &noChecks,
		},
	}
	eng, err := New(Options{
		Store: st, Book: book, Watcher: pw, Executor: exec, Publisher: pub,
		LoadConfig: func() (store.Config, error) { return cfg, nil },
		Clock:      clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	<-baseWatcher.pollStarted
	baseWatcher.release <- struct{}{}
	<-baseWatcher.recorded
	_ = eng.call(context.Background(), func() error { return nil })

	snap := eng.Snapshot()
	pvClosed, ok := findPRView(snap, closedKey)
	if !ok || pvClosed.State != "closed" || pvClosed.Reason != policy.ReasonClosed {
		t.Fatalf("closedKey PRView = %+v (ok=%v), want closed", pvClosed, ok)
	}
	pvMoved, ok := findPRView(snap, movedKey)
	if !ok || pvMoved.State != "open" || pvMoved.Head != "newhead999" || pvMoved.Reason != policy.ReasonNotWatched {
		t.Fatalf("movedKey PRView = %+v (ok=%v), want open at newhead999 with ReasonNotWatched", pvMoved, ok)
	}
}

// F58 inventory after owner-source deduplication. This test covers PR
// reconciliation, not source pagination or assignment eligibility.
func forkInventory() []gh.Repo {
	repos := []gh.Repo{{Name: "DeepSeek-Bot", Fork: true}, {Name: "margo"}, {Name: "dsh-spaces"}, {Name: "ds-dot"}, {Name: "dsh-plugins"}}
	for i := 1; i <= 20; i++ {
		repos = append(repos, gh.Repo{Name: fmt.Sprintf("archive-%02d", i), Archived: true, Fork: i == 1})
	}
	for i := 1; i <= 15; i++ {
		repos = append(repos, gh.Repo{Name: fmt.Sprintf("fork-%02d", i), Fork: true})
	}
	for i := 1; i <= 18; i++ {
		repos = append(repos, gh.Repo{Name: fmt.Sprintf("empty-%02d", i), Private: i > 14})
	}
	return repos
}

// T01: synthetic DeepSeek-Bot #13. All execution and publication are fake.
func TestForkRemovedKeepsManualReview(t *testing.T) {
	key := state.NewPRKey("klarkxy", "DeepSeek-Bot", 13)
	for _, scenario := range []string{"new_fork", "include_removed", "excluded"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.Owners = []string{key.Owner}
			h.cfg.Watch.Who = "mine"
			h.cfg.Watch.AutoPost = false
			if scenario != "new_fork" {
				h.cfg.Repos = []store.RepoConfig{{Name: key.FullName(), Watch: true}}
			}
			after := h.cfg
			after.Repos = nil
			if scenario == "excluded" {
				after.Repos = []store.RepoConfig{{Name: key.FullName(), WatchMode: store.RepoWatchExclude}}
			}
			inventory := watch.New(watch.Options{Now: h.clock.Now})
			inventory.UpdateDebugState(func(st *watch.DebugState) {
				repos := forkInventory()
				if scenario == "new_fork" {
					repos = repos[1:]
				}
				st.Discovered = map[string][]gh.Repo{key.Owner: repos}
				st.DiscoveryAuthoritative = map[string]bool{key.Owner: true}
			})
			watched := inventory.EffectiveWatchRepos(after)
			if len(watched) != 22 {
				t.Fatalf("watching %d repos", len(watched))
			}
			next := watch.Result{Me: key.Owner, Watched: watch.WatchedRepos(watched)}
			next.Vanished, next.Unwatched = inventory.ClassifyOpenRepos(after, watched, map[string]bool{key.FullName(): true})
			if (len(next.Vanished) == 1) != (scenario == "new_fork") || len(next.Vanished)+len(next.Unwatched) != 1 {
				t.Fatal("filtered fork misclassified")
			}
			pull := openPull(13, key.Owner, "e38fde92")
			pull.AuthorAssociation = "OWNER"
			pull.HTMLURL = "https://github.com/klarkxy/DeepSeek-Bot/pull/13"
			pw := &probingFakeWatcher{fakeWatcher: h.watcher, probed: map[state.PRKey]watch.ProbedPR{key: {State: watch.ProbeOpen, Pull: pull}}}
			h.engine.watcher = pw
			first := pullResult(key.FullName(), key.Owner, key.Repo, pull)
			first.Me = key.Owner
			h.watcher.results = []watch.Result{first, next}
			h.start()
			defer h.stop()
			h.releasePoll()
			ctx := context.Background()
			if err := h.book.SaveDraft(draftFor(key.Owner, key.Repo, key.Number, pull.HeadSHA)); err != nil {
				t.Fatal(err)
			}
			id, err := h.engine.Request(ctx, key, state.ReviewParams{}, "tray")
			if err != nil || id == "" {
				t.Fatalf("request: %s %v", id, err)
			}
			h.awaitStarted()
			req := h.book.Request(key)
			if err := h.engine.call(ctx, func() error {
				h.cfg = after
				h.watcher.mu.Lock()
				defer h.watcher.mu.Unlock()
				h.watcher.scopes[key.FullName()] = inventory.Scope(after, key.FullName())
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			h.advance(10 * time.Minute)
			h.releasePoll()
			pv, _ := findPRView(h.engine.Snapshot(), key)
			got := h.book.Request(key)
			if len(pw.probeCalls) != 1 || len(pw.probeCalls[0]) != 1 || pw.probeCalls[0][0] != key {
				t.Fatalf("wrong probe calls: %v", pw.probeCalls)
			}
			if pv.State != "open" || got == nil || got.ID != req.ID || !h.book.HasOpenDraft(key) {
				t.Fatalf("after fork left watch: state=%s request=%v openDraft=%v", pv.State, got, h.book.HasOpenDraft(key))
			}
			if err := h.engine.call(ctx, func() error {
				if h.engine.pr(key).cleanup != nil {
					return errors.New("unexpected closure cleanup")
				}
				if r := h.engine.pr(key).running; r == nil || r.cause != "" {
					return errors.New("manual review interrupted")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(h.publisher.posts) != 0 {
				t.Fatal("unexpected automatic publication")
			}
		})
	}
}

// T02 and T03: unavailable access must not finalize a manual request.
func TestUnverifiedManualReviewWaitsForAccessAndRecovers(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	other := state.NewPRKey("o", "r", 2)
	h.cfg.Watch.Debounce = "24h"
	old := openPull(1, "me", "oldhead")
	live := openPull(2, "me", "other")
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", old, live)}
	reasons := []string{"http_404", "http_410", "http_403", "timeout", "invalid_state", ""}
	for range reasons {
		h.watcher.results = append(h.watcher.results, pullResult("o/r", "o", "r", live))
	}
	pw := h.verifyClosed(key)
	h.start()
	defer h.stop()
	h.releasePoll()
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
		t.Fatal(err)
	}
	started := h.awaitStarted()
	req := h.book.Request(key)
	h.finishAndWait(started.ID, ExecResult{Err: fmt.Errorf("%w: PR o/r#1 not found on GitHub (HTTP 404)", runner.ErrRefused)})
	for _, reason := range reasons {
		pw.probeMu.Lock()
		pw.probed[key] = watch.ProbedPR{State: watch.ProbeUnknown, Reason: reason}
		if reason == "" {
			pw.probed[key] = watch.ProbedPR{State: watch.ProbeOpen, Pull: openPull(1, "me", "newhead")}
		}
		pw.probeMu.Unlock()
		h.advance(10 * time.Minute)
		h.releasePoll()
		pv, _ := findPRView(h.engine.Snapshot(), key)
		if got := h.book.Request(key); got == nil || got.ID != req.ID {
			t.Fatalf("lost request for %s", reason)
		}
		if reason != "" {
			if !pv.VerificationPending || pv.VerificationReason != reason || pv.Head != "oldhead" || pv.Reason != policy.ReasonVerificationPending {
				t.Fatalf("%s: %+v", reason, pv)
			}
			if sibling, _ := findPRView(h.engine.Snapshot(), other); sibling.VerificationPending || sibling.Head != "other" {
				t.Fatalf("unrelated PR affected: %+v", sibling)
			}
			if len(h.exec.started) != 0 || pv.Running != nil {
				t.Fatalf("unexpected immediate retry for %s", reason)
			}
		} else if pv.VerificationPending || pv.Head != "newhead" {
			t.Fatalf("recovered observation: %+v", pv)
		}
	}
	if a := h.awaitStarted(); a.RequestID != req.ID || a.Head != "newhead" {
		t.Fatalf("wrong resumed attempt: %+v", a)
	}
}

func TestPublicationNotFoundLeavesDraftPending(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.publisher.publication = state.Publication{Status: "failed", Error: "GitHub GET /repos/o/r/pulls/1: HTTP 404: Not Found"}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc123"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc123")})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pv, _ := findPRView(h.engine.Snapshot(), key)
		if pv.Last != nil && pv.Last.Publish != nil {
			if pv.State != "open" || !pv.VerificationPending || !h.book.HasOpenDraft(key) {
				t.Fatalf("publication cleared work: %+v", pv)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("publication callback missing")
}

// T04: verify once, preserve publication intents, and allow a later real reopen.
func TestConfirmedClosePreservesIntentAndAllowsReopen(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 13)
	intent := draftFor("o", "r", 13, "abc123")
	if err := h.book.SaveDraft(intent); err != nil {
		t.Fatal(err)
	}
	_, tok, err := h.book.ClaimDraft(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.book.BeginPublish(intent.ID, tok, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	if err = h.book.ReleaseDraft(intent.ID, tok); err != nil {
		t.Fatal(err)
	}
	ordinary := draftFor("o", "r", 13, "abc123")
	if err = h.book.SaveDraft(ordinary); err != nil {
		t.Fatal(err)
	}
	if err = h.book.SetRequest(key, state.Request{ID: "manual", RequestedAt: h.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r"), pullResult("o/r", "o", "r"), pullResult("o/r", "o", "r", openPull(13, "me", "abc123"))}
	pw := h.verifyClosed(key)
	delete(pw.probed, key)
	h.start()
	defer h.stop()
	h.releasePoll()
	h.awaitStarted()
	if req := h.book.Request(key); req == nil || !h.book.HasOpenDraft(key) {
		t.Fatal("lost work before verification")
	}
	pw.probeMu.Lock()
	pw.probed[key] = closedProbe(key)
	pw.probeMu.Unlock()
	h.advance(10 * time.Minute)
	h.releasePoll()
	if err := h.engine.call(h.ctx, func() error {
		seq := h.engine.pr(key).observationSeq
		if err := h.engine.closePull(key); err != nil {
			return err
		}
		if h.engine.pr(key).observationSeq != seq {
			return errors.New("duplicate closure repeated cleanup")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, err := h.book.LoadDraft(ordinary.ID)
	if err != nil || a.Status != store.DraftStale || h.book.Request(key) != nil {
		t.Fatalf("normal cleanup: %v %+v", err, a)
	}
	b, err := h.book.LoadDraft(intent.ID)
	if err != nil || b.Status != store.DraftOpen || b.PublishIntent == nil {
		t.Fatalf("lost intent: %v %+v", err, b)
	}
	select {
	case <-h.publisher.reconciles:
	case <-time.After(3 * time.Second):
		t.Fatal("intent not reconciled")
	}
	h.advance(10 * time.Minute)
	h.releasePoll()
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
		t.Fatal(err)
	}
}

type httpProbeWatcher struct {
	*fakeWatcher
	probe *watch.Watcher
}

func (w *httpProbeWatcher) ProbePRs(ctx context.Context, keys []state.PRKey) map[state.PRKey]watch.ProbedPR {
	return w.probe.ProbePRs(ctx, keys)
}

// T05: production probe batch with an actual local HTTP barrier. All 17
// requests have work. The late closed response must not erase new work.
func TestProbeBudgetRotationAndStaleResult(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	for n := 1; n <= 17; n++ {
		if err := h.book.SaveDraft(draftFor("o", "r", n, "samehead")); err != nil {
			t.Fatal(err)
		}
	}
	h.watcher.scopes["o/r"] = policy.RepoScope{WriteReview: true}
	var mu sync.Mutex
	calls := map[int]int{}
	first := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/repos/o/r/pulls/%d", &n); err != nil || r.Method != "GET" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls[n]++
		delayed := n == 1 && calls[n] == 1
		mu.Unlock()
		state := "open"
		if delayed {
			close(first)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			state = "closed"
		}
		fmt.Fprintf(w, `{"number":%d,"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"samehead"},"state":%q}`, n, state)
	}))
	defer srv.Close()
	h.engine.watcher = &httpProbeWatcher{fakeWatcher: h.watcher, probe: watch.New(watch.Options{GitHub: &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}})}
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	h.watcher.release <- struct{}{}
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("no probe")
	}
	if err := h.engine.call(h.ctx, func() error {
		h.engine.observeOpenPull(key, openPull(1, "me", "samehead"), h.clock.Now())
		h.cfg.Watch.Debounce = "8m"
		h.engine.reloadConfig()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
		t.Fatal(err)
	}
	req := h.book.Request(key)
	close(release)
	h.awaitPollStarted()
	mu.Lock()
	count := len(calls)
	mu.Unlock()
	if count != 16 {
		t.Fatalf("first round: %d, want 16", count)
	}
	h.watcher.release <- struct{}{}
	select {
	case <-h.watcher.recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("second poll")
	}
	h.barrier()
	mu.Lock()
	defer mu.Unlock()
	total := 0
	for _, n := range calls {
		total += n
	}
	if len(calls) != 17 || total > 32 {
		t.Fatalf("total %d; coverage %v", total, calls)
	}
	if got := h.book.Request(key); got == nil || got.ID != req.ID || !h.book.HasOpenDraft(key) {
		t.Fatal("stale close removed request or draft")
	}
}

func TestVerificationRequiresACompleteWatchedListOrLocalWork(t *testing.T) {
	for _, tc := range []string{"excluded", "removed", "blocked", "skipped", "failed"} {
		t.Run(tc, func(t *testing.T) {
			h := newHarness(t)
			key := state.NewPRKey("o", "r", 1)
			h.cfg.Watch.Debounce = "24h"
			next := watch.Result{Me: "me", Watched: map[string]bool{"o/r": true}}
			scope := policy.RepoScope{Watched: true}
			switch tc {
			case "excluded", "removed":
				scope.Watched = tc != "excluded"
				next.Watched = map[string]bool{}
				next.Unwatched = []string{"o/r"}
			case "blocked":
				scope.Blocked = true
			case "skipped":
				next.Repos = []watch.RepoPulls{{Repo: "o/r", Skipped: true}}
			case "failed":
				next.Repos = []watch.RepoPulls{{Repo: "o/r", Err: &gh.APIError{Status: 503}}}
			}
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "head")), next, next}
			pw := h.verifyClosed(key)
			h.start()
			defer h.stop()
			h.releasePoll()
			h.watcher.mu.Lock()
			h.watcher.scopes["o/r"] = scope
			h.watcher.mu.Unlock()
			for range 2 {
				h.advance(10 * time.Minute)
				h.releasePoll()
				pv, ok := findPRView(h.engine.Snapshot(), key)
				if !ok || pv.VerificationPending || pv.State != "open" || (scope.Blocked && pv.Reason != policy.ReasonAccessBlocked) {
					t.Fatalf("bad list transition: %+v", pv)
				}
			}
			pw.probeMu.Lock()
			defer pw.probeMu.Unlock()
			if len(pw.probeCalls) != 0 {
				t.Fatalf("probes %v", pw.probeCalls)
			}
		})
	}
}

func TestVerificationSameHeadListRefreshDoesNotResetAttempts(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	h.cfg.Watch.Debounce = "1ms"
	for range policy.MaxRetries + 3 {
		h.watcher.results = append(h.watcher.results, pullResult("o/r", "o", "r", openPull(1, "me", "head")))
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	for i := 0; i <= policy.MaxRetries; i++ {
		a := h.awaitStarted()
		if a.Retry != i || a.Head != "head" {
			t.Fatalf("run %d: %+v", i, a)
		}
		h.finishAndWait(a.ID, ExecResult{Err: &gh.APIError{Status: 404}, PRUnverified: true})
		pv, _ := findPRView(h.engine.Snapshot(), key)
		if !pv.VerificationPending || pv.Reason != policy.ReasonVerificationPending {
			t.Fatalf("before recheck: %+v", pv)
		}
		h.advance(10 * time.Minute)
		h.releasePoll()
	}
	h.advance(10 * time.Minute)
	h.releasePoll()
	pv, _ := findPRView(h.engine.Snapshot(), key)
	if pv.VerificationPending || pv.Reason != policy.ReasonFailed || pv.Running != nil || len(h.exec.started) != 0 {
		t.Fatalf("unbounded same-head retry: %+v", pv)
	}
}
