package enginetest

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// FinishImmediate configures the executor to complete every run at once with
// a canned successful draft instead of blocking.
func (x *Executor) FinishImmediate() {
	x.Mu.Lock()
	defer x.Mu.Unlock()
	x.immediate = true
}

// Harness is a running engine wired to the fakes over a fresh state store.
type Harness struct {
	T         testing.TB
	Engine    *engine.Engine
	Clock     *Clock
	Watcher   *Watcher
	Executor  *Executor
	Publisher *Publisher
	Book      *state.Book
	Store     *state.Store
	Cfg       store.Config
	Dir       string

	cancel  context.CancelFunc
	done    chan error
	ctx     context.Context
	startFn func()
}

// Options customizes New.
type Options struct {
	// Config mutates the default config (debounce 5m, interval 10m, who all).
	Config func(*store.Config)
	// Now overrides the clock start.
	Now time.Time
	// NoAutoStart leaves the engine unstarted so the test can seed the
	// attempt log first; call Start explicitly.
	NoAutoStart bool
}

// New builds and starts an engine over a fresh state store in t.TempDir();
// it is stopped via t.Cleanup.
func New(t testing.TB, opts Options) *Harness {
	t.Helper()
	store.IsolateUserDirsForTest(t)
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	clock := NewClock()
	if !opts.Now.IsZero() {
		clock.SetNow(opts.Now)
	}
	book, err := state.OpenBook(st, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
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
	cfg.Watch.Limits.PerHour = 20
	cfg.Watch.Limits.PerDay = 100
	if opts.Config != nil {
		opts.Config(&cfg)
	}
	h := &Harness{
		T:         t,
		Clock:     clock,
		Watcher:   NewWatcher(),
		Executor:  NewExecutor(),
		Publisher: NewPublisher(),
		Book:      book,
		Store:     st,
		Cfg:       cfg,
		Dir:       dir,
	}
	e, err := engine.New(engine.Options{
		Store:         st,
		Book:          book,
		Watcher:       h.Watcher,
		Executor:      h.Executor,
		Publisher:     h.Publisher,
		ShutdownGrace: 100 * time.Millisecond,
		LoadConfig: func() (store.Config, error) {
			return h.Cfg, nil
		},
		Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.Engine = e
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan error, 1)
	h.ctx = ctx
	started := false
	h.startFn = func() {
		if started {
			return
		}
		started = true
		go func() { h.done <- e.Run(ctx) }()
	}
	if !opts.NoAutoStart {
		h.startFn()
		started = true
	}
	t.Cleanup(func() {
		cancel()
		if !started {
			return
		}
		select {
		case <-h.done:
		case <-time.After(10 * time.Second):
			t.Fatal("engine did not stop")
		}
	})
	return h
}

// Start launches the engine after a NoAutoStart construction.
func (h *Harness) Start() {
	h.T.Helper()
	h.startFn()
}

// Stop halts the engine early; cleanup is idempotent.
func (h *Harness) Stop() {
	h.T.Helper()
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(10 * time.Second):
		h.T.Fatal("engine did not stop")
	}
}

// Barrier waits until the actor processed everything posted so far: Attempt
// is an actor round-trip.
func (h *Harness) Barrier() {
	h.T.Helper()
	h.Engine.Attempt("__barrier__")
}

// ReleasePoll releases the in-flight poll and waits for its processing.
func (h *Harness) ReleasePoll() {
	h.T.Helper()
	select {
	case <-h.Watcher.PollStarted:
	case <-time.After(5 * time.Second):
		h.T.Fatal("poll did not start")
	}
	h.Watcher.Release <- struct{}{}
	select {
	case <-h.Watcher.Recorded:
	case <-time.After(5 * time.Second):
		h.T.Fatal("poll result was not processed")
	}
	h.Barrier()
}

// Advance moves the clock and waits for the actor to settle.
func (h *Harness) Advance(d time.Duration) {
	h.T.Helper()
	h.Clock.Advance(d)
	h.Barrier()
}

// SeedDraft saves one open draft for the PR.
func (h *Harness) SeedDraft(owner, repo string, number int, head string) store.Draft {
	h.T.Helper()
	draft := store.Draft{Owner: owner, Repo: repo, Number: number, HeadSHA: head, Title: "review"}
	if err := h.Book.SaveDraft(&draft); err != nil {
		h.T.Fatal(err)
	}
	return draft
}

// SeedAttempt appends one started event without a finish (interrupted at
// recovery).
func (h *Harness) SeedAttempt(id, pr, head, trigger string, at time.Time) {
	h.T.Helper()
	if err := h.Store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvStarted, ID: id, At: at, PR: pr, Head: head, Trigger: trigger,
	}); err != nil {
		h.T.Fatal(err)
	}
}

// AwaitStarted waits for the next started attempt.
func (h *Harness) AwaitStarted() engine.Attempt {
	h.T.Helper()
	select {
	case a := <-h.Executor.Started:
		return a
	case <-time.After(5 * time.Second):
		h.T.Fatal("no attempt started")
		return engine.Attempt{}
	}
}

// WaitFinish blocks until the attempt's finish event has been processed.
func (h *Harness) WaitFinish(id string) engine.AttemptView {
	h.T.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		view, ok := h.Engine.Attempt(id)
		if ok && view.Outcome != "" {
			return view
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.T.Fatalf("attempt %s never finished", id)
	return engine.AttemptView{}
}

// FinishAndWait releases one attempt and waits for its finish processing.
func (h *Harness) FinishAndWait(id string, result engine.ExecResult) engine.AttemptView {
	h.T.Helper()
	h.Executor.Finish(id, result)
	return h.WaitFinish(id)
}
