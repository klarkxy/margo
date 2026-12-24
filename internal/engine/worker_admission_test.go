package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestWorkerPoolAdmissionCapsPRStartup(t *testing.T) {
	h := newHarness(t)
	defer h.stop()
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Concurrency = 4
	h.cfg.WorkerConcurrency = 2
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r",
			openPull(1, "me", "s1"),
			openPull(2, "me", "s2"),
			openPull(3, "me", "s3"),
			openPull(4, "me", "s4"),
		),
	}
	h.start()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	a1 := h.awaitStarted()
	a2 := h.awaitStarted()
	// PR concurrency allows 4, but worker pool only has 2 slots so PR #3/#4 must not start.
	h.expectNoStart()

	h.finishAndWait(a1.ID, ExecResult{})
	a3 := h.awaitStarted()
	h.expectNoStart()

	h.finishAndWait(a2.ID, ExecResult{})
	a4 := h.awaitStarted()
	h.finishAndWait(a3.ID, ExecResult{})
	h.finishAndWait(a4.ID, ExecResult{})
}

func TestWorkerPoolAdmissionStartsNextPRWhenOneWorkerFrees(t *testing.T) {
	h := newHarness(t)
	defer h.stop()
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Concurrency = 4
	h.cfg.WorkerConcurrency = 3
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "s1")),
		pullResult("o/r", "o", "r", openPull(1, "me", "s1"), openPull(2, "me", "s2")),
	}
	h.start()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	a1 := h.awaitStarted()
	// Simulate PR #1 saturating all 3 workers in the global pool (e.g. fanout reviewers).
	// Because fakeExecutor's lane still has active==0, 2 workers + 1 idle lane == 3 saturates the pool;
	// releasing 1 worker frees 1 slot while PR #1 is still running.
	rel1 := h.engine.pool.TryAcquire("m")
	rel2 := h.engine.pool.TryAcquire("m")
	if rel1 == nil || rel2 == nil {
		t.Fatalf("expected to occupy 2 extra worker slots, got rel1=%v rel2=%v", rel1 != nil, rel2 != nil)
	}
	defer func() {
		if rel1 != nil {
			rel1()
		}
		if rel2 != nil {
			rel2()
		}
	}()

	// Discover PR #2 while worker pool is full: must not force-start.
	h.advance(10 * time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	h.expectNoStart()

	// Releasing 1 worker while PR #1 is STILL running wakes the engine and starts PR #2 immediately.
	rel1()
	rel1 = nil
	a2 := h.awaitStarted()
	if a2.PR.Number != 2 {
		t.Fatalf("started PR #%d, want #2", a2.PR.Number)
	}
	rel2()
	rel2 = nil
	h.finishAndWait(a1.ID, ExecResult{})
	h.finishAndWait(a2.ID, ExecResult{})
}

func TestWorkerPoolAdmissionPerModelCapDoesNotBlockOtherModel(t *testing.T) {
	h := newHarness(t)
	defer h.stop()
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Concurrency = 4
	h.cfg.WorkerConcurrency = 4
	h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
	h.cfg.Models = map[string]store.ModelSettings{
		"up/limited": {MaxConcurrency: 1},
	}
	h.cfg.Repos = []store.RepoConfig{
		{Name: "o/a", Watch: true, Model: "up/limited"},
		{Name: "o/b", Watch: true, Model: "up/unlimited"},
	}
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "o/a", Owner: "o", RepoName: "a", Pulls: []gh.Pull{openPull(1, "me", "a1"), openPull(2, "me", "a2")}},
			{Repo: "o/b", Owner: "o", RepoName: "b", Pulls: []gh.Pull{openPull(1, "me", "b1")}},
		}},
	}
	h.start()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	first := h.awaitStarted()
	second := h.awaitStarted()
	// One PR from o/a (capped at 1) and one from o/b (unlimited) start; second o/a PR waits.
	h.expectNoStart()
	repos := map[string]Attempt{first.PR.FullName(): first, second.PR.FullName(): second}
	if _, ok := repos["o/a"]; !ok {
		t.Fatalf("expected one o/a attempt started, got %v", repos)
	}
	if _, ok := repos["o/b"]; !ok {
		t.Fatalf("expected o/b attempt started while up/limited was full, got %v", repos)
	}

	h.finishAndWait(repos["o/a"].ID, ExecResult{})
	third := h.awaitStarted()
	if third.PR.FullName() != "o/a" || third.PR.Number != 2 {
		t.Fatalf("third started = %s#%d, want o/a#2", third.PR.FullName(), third.PR.Number)
	}
	h.finishAndWait(repos["o/b"].ID, ExecResult{})
	h.finishAndWait(third.ID, ExecResult{})
}

func TestEngineNewSharesPoolWithRunnerExecutor(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: RunnerExecutor provides Pool, Engine adopts it.
	shared := review.NewWorkerPool(3)
	rxPtr := &RunnerExecutor{Book: book, Pool: shared}
	e1, err := New(Options{Store: st, Book: book, Executor: rxPtr})
	if err != nil {
		t.Fatal(err)
	}
	if e1.pool != shared {
		t.Fatal("Engine.New did not adopt RunnerExecutor.Pool")
	}

	// Case 2: RunnerExecutor (pointer) has nil Pool, Engine injects its Pool.
	rxNil := &RunnerExecutor{Book: book}
	e2, err := New(Options{Store: st, Book: book, Executor: rxNil})
	if err != nil {
		t.Fatal(err)
	}
	if rxNil.Pool != e2.pool {
		t.Fatal("Engine.New did not inject its Pool into *RunnerExecutor")
	}

	// Case 3: RunnerExecutor (value) has nil Pool, Engine injects its Pool.
	e3, err := New(Options{Store: st, Book: book, Executor: RunnerExecutor{Book: book}})
	if err != nil {
		t.Fatal(err)
	}
	if val, ok := e3.executor.(RunnerExecutor); !ok || val.Pool != e3.pool {
		t.Fatal("Engine.New did not inject its Pool into value RunnerExecutor")
	}
}
