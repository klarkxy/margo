package engine

import (
	"context"
	"errors"
	"fmt"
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
	h.start()
	defer h.stop()

	h.releasePoll()
	h.advance(2 * time.Millisecond)

	pv, ok := findPRView(h.engine.Snapshot(), key)
	if !ok || pv.State != "closed" || pv.Reason != policy.ReasonClosed {
		t.Fatalf("PRView after startup poll = %+v (ok=%v), want State=closed Reason=closed", pv, ok)
	}
}

func TestStartupRecoversClosedPRRefusalImmediatelyEvenWhilePaused(t *testing.T) {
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
		Error:      "refused: PR o/r#221 is closed; only open PRs can be reviewed",
	}); err != nil {
		t.Fatal(err)
	}
	h.start()
	defer h.stop()
	h.barrier()

	pv, ok := findPRView(h.engine.Snapshot(), key)
	if !ok || pv.State != "closed" || pv.Reason != policy.ReasonClosed {
		t.Fatalf("PRView while paused = %+v (ok=%v), want State=closed Reason=closed", pv, ok)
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
		PRClosed: true,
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
			closedKey: {Closed: true},
			movedKey:  {Pull: gh.Pull{Number: 11, State: "open", HeadSHA: "newhead999", Title: "Moved"}},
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
