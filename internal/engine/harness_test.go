package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// fakeClock is a manual clock whose AfterFunc timers fire on Advance.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	seq    int
}

type fakeTimer struct {
	at   time.Time
	f    func()
	stop bool
	seq  int
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) (stop func() bool) {
	c.mu.Lock()
	if d <= 0 {
		c.mu.Unlock()
		f()
		return func() bool { return false }
	}
	c.seq++
	t := &fakeTimer{at: c.now.Add(d), f: f, seq: c.seq}
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if t.stop {
			return false
		}
		t.stop = true
		return true
	}
}

// Advance moves time forward, firing every due timer at its scheduled time
// so decisions observe the clock as of the timer deadline.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due *fakeTimer
		for _, t := range c.timers {
			if t.stop || t.at.After(target) {
				continue
			}
			if due == nil || t.at.Before(due.at) || (t.at.Equal(due.at) && t.seq < due.seq) {
				due = t
			}
		}
		if due == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		due.stop = true
		c.now = due.at
		f := due.f
		c.mu.Unlock()
		f()
	}
}

// fakeWatcher scripts poll results.
type fakeWatcher struct {
	mu              sync.Mutex
	results         []watch.Result
	err             error
	polls           int
	pausedPolls     int
	pollStarted     chan struct{}
	release         chan struct{}
	scopes          map[string]policy.RepoScope
	checksState     gh.ChecksState
	checksErr       error
	checksCalls     int
	checksKeys      []string
	savedCaches     int
	recorded        chan struct{}
	checksGate      chan struct{}
	checksGateSHA   string
	checksStarted   chan struct{}
	reconcileFailed []map[string]error
}

func newFakeWatcher() *fakeWatcher {
	return &fakeWatcher{
		pollStarted:   make(chan struct{}, 64),
		release:       make(chan struct{}, 64),
		scopes:        map[string]policy.RepoScope{},
		checksState:   gh.ChecksPassed,
		recorded:      make(chan struct{}, 64),
		checksStarted: make(chan struct{}, 64),
	}
}

func (w *fakeWatcher) Poll(ctx context.Context, cfg store.Config, openRepos map[string]bool) (watch.Result, error) {
	w.mu.Lock()
	w.polls++
	w.pollStarted <- struct{}{}
	var result watch.Result
	if len(w.results) > 0 {
		result = w.results[0]
		w.results = w.results[1:]
	}
	err := w.err
	release := w.release
	w.mu.Unlock()
	select {
	case <-release:
	case <-ctx.Done():
	}
	if result.Outcome == nil {
		result.Outcome = &watch.PollOutcome{}
	}
	return result, err
}

func (w *fakeWatcher) PausedPoll(ctx context.Context, cfg store.Config) {
	w.mu.Lock()
	w.pausedPolls++
	w.mu.Unlock()
}

func (w *fakeWatcher) RecordPoll(ctx context.Context, outcome watch.PollOutcome) {
	select {
	case w.recorded <- struct{}{}:
	default:
	}
}

func (w *fakeWatcher) ReconcileDone(watched, openRepos, vanished, unwatched map[string]bool, failed map[string]error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(failed) > 0 {
		w.reconcileFailed = append(w.reconcileFailed, failed)
	}
}

func (w *fakeWatcher) SavePullsCache(res watch.RepoPulls) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.savedCaches++
	return nil
}

func (w *fakeWatcher) Scope(cfg store.Config, repo string) policy.RepoScope {
	w.mu.Lock()
	defer w.mu.Unlock()
	if scope, ok := w.scopes[repo]; ok {
		return scope
	}
	return policy.RepoScope{Watched: true, WriteReview: true}
}

func (w *fakeWatcher) HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error) {
	w.mu.Lock()
	w.checksCalls++
	w.checksKeys = append(w.checksKeys, owner+"/"+repo+"@"+sha)
	gate := w.checksGate
	gateSHA := w.checksGateSHA
	state := w.checksState
	err := w.checksErr
	w.mu.Unlock()
	select {
	case w.checksStarted <- struct{}{}:
	default:
	}
	if gate != nil && (gateSHA == "" || gateSHA == sha) {
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}
	return state, err
}

func (w *fakeWatcher) pollsCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.polls
}

func (w *fakeWatcher) checksCallCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.checksCalls
}

func (w *fakeWatcher) BlockedInterval() time.Duration { return time.Minute }

// fakeExecutor blocks each run until the test releases it or the attempt is
// canceled.
type fakeExecutor struct {
	mu       sync.Mutex
	started  chan Attempt
	release  map[string]chan ExecResult
	canceled map[string]chan struct{}
	progress map[string]func(Progress)
	running  map[string]bool
	order    []string
}

func newFakeExecutor() *fakeExecutor {
	return &fakeExecutor{
		started:  make(chan Attempt, 64),
		release:  map[string]chan ExecResult{},
		canceled: map[string]chan struct{}{},
		progress: map[string]func(Progress){},
		running:  map[string]bool{},
	}
}

func (x *fakeExecutor) Run(ctx context.Context, cfg store.Config, a Attempt, progress func(Progress)) ExecResult {
	x.mu.Lock()
	ch := x.release[a.ID]
	if ch == nil {
		ch = make(chan ExecResult, 1)
		x.release[a.ID] = ch
	}
	cancelCh := x.canceled[a.ID]
	if cancelCh == nil {
		cancelCh = make(chan struct{})
		x.canceled[a.ID] = cancelCh
	}
	x.progress[a.ID] = progress
	x.running[a.ID] = true
	x.order = append(x.order, a.ID)
	x.mu.Unlock()
	x.started <- a
	select {
	case result := <-ch:
		x.mu.Lock()
		delete(x.running, a.ID)
		x.mu.Unlock()
		return result
	case <-ctx.Done():
		close(cancelCh)
		x.mu.Lock()
		delete(x.running, a.ID)
		x.mu.Unlock()
		select {
		case result := <-ch:
			return result
		case <-time.After(2 * time.Second):
			return ExecResult{Err: ctx.Err()}
		}
	}
}

func (x *fakeExecutor) emitProgress(id string, p Progress) {
	x.mu.Lock()
	fn := x.progress[id]
	x.mu.Unlock()
	if fn != nil {
		fn(p)
	}
}

func (x *fakeExecutor) waitCanceled(t *testing.T, id string) {
	t.Helper()
	x.mu.Lock()
	ch := x.canceled[id]
	if ch == nil {
		ch = make(chan struct{})
		x.canceled[id] = ch
	}
	x.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("attempt %s was not canceled", id)
	}
}

// finish completes one attempt with the result.
func (x *fakeExecutor) finish(id string, result ExecResult) {
	x.mu.Lock()
	ch := x.release[id]
	x.mu.Unlock()
	if ch != nil {
		ch <- result
	}
}

// awaitStarted waits for the next started attempt.
func (h *harness) awaitStarted() Attempt {
	h.t.Helper()
	select {
	case a := <-h.exec.started:
		return a
	case <-time.After(5 * time.Second):
		h.t.Fatal("no attempt started")
		return Attempt{}
	}
}

func (h *harness) expectNoStart() {
	h.t.Helper()
	select {
	case a := <-h.exec.started:
		h.t.Fatalf("unexpected attempt start: %+v", a)
	case <-time.After(200 * time.Millisecond):
	}
}

// waitFinish blocks until the attempt's finish event has been processed.
func (h *harness) waitFinish(id string) AttemptView {
	h.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		view, ok := h.engine.Attempt(id)
		if ok && view.Outcome != "" {
			return view
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("attempt %s never finished", id)
	return AttemptView{}
}

// finishAndWait releases one attempt and waits for its finish processing.
func (h *harness) finishAndWait(id string, result ExecResult) AttemptView {
	h.t.Helper()
	h.exec.finish(id, result)
	return h.waitFinish(id)
}

// fakePublisher records auto-posts and reconciles.
type fakePublisher struct {
	mu           sync.Mutex
	posts        chan string
	reconciles   chan string
	publication  state.Publication
	reconcileErr error
	reconcileFn  func(ctx context.Context, draftID, intentID string) error
	postGate     chan struct{}
}

func newFakePublisher() *fakePublisher {
	return &fakePublisher{
		posts:       make(chan string, 64),
		reconciles:  make(chan string, 64),
		publication: state.Publication{Status: "posted", ReviewID: 42},
	}
}

func (p *fakePublisher) AutoPost(ctx context.Context, draftID string) state.Publication {
	p.mu.Lock()
	pub := p.publication
	gate := p.postGate
	p.mu.Unlock()
	p.posts <- draftID
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}
	return pub
}

func (p *fakePublisher) Reconcile(ctx context.Context, draftID, intentID string) error {
	p.reconciles <- draftID + "/" + intentID
	p.mu.Lock()
	fn := p.reconcileFn
	err := p.reconcileErr
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, draftID, intentID)
	}
	return err
}

// harness bundles an engine with fakes.
type harness struct {
	t         *testing.T
	engine    *Engine
	clock     *fakeClock
	watcher   *fakeWatcher
	exec      *fakeExecutor
	publisher *fakePublisher
	book      *state.Book
	store     *state.Store
	cfg       store.Config
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan error
	stopped   bool
	dir       string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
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
	h := &harness{
		t:         t,
		dir:       dir,
		clock:     clock,
		watcher:   newFakeWatcher(),
		exec:      newFakeExecutor(),
		publisher: newFakePublisher(),
		book:      book,
		store:     st,
	}
	noChecks := false
	h.cfg = store.Config{
		Watch: store.WatchConfig{
			Who:           "all",
			Debounce:      "5m",
			Interval:      "10m",
			JobTimeout:    "30m",
			WaitForChecks: &noChecks,
		},
	}
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	e, err := New(Options{
		Store:         st,
		Book:          book,
		Watcher:       h.watcher,
		Executor:      h.exec,
		Publisher:     h.publisher,
		ShutdownGrace: 100 * time.Millisecond,
		LoadConfig: func() (store.Config, error) {
			return h.cfg, nil
		},
		Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = e
	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.done = make(chan error, 1)
	return h
}

func (h *harness) start() {
	h.t.Helper()
	go func() { h.done <- h.engine.Run(h.ctx) }()
}

// barrier waits until the actor processed everything posted so far.
func (h *harness) barrier() {
	h.t.Helper()
	done := make(chan struct{})
	select {
	case h.engine.events <- func() { close(done) }:
	case <-h.engine.loopDone:
		return
	}
	select {
	case <-done:
	case <-h.engine.loopDone:
	case <-time.After(10 * time.Second):
		h.t.Fatal("engine barrier timeout")
	}
}

// releasePoll releases the in-flight poll and waits until its result event
// is fully processed.
func (h *harness) releasePoll() {
	h.t.Helper()
	select {
	case <-h.watcher.pollStarted:
	case <-time.After(5 * time.Second):
		h.t.Fatal("poll did not start")
	}
	h.watcher.release <- struct{}{}
	select {
	case <-h.watcher.recorded:
	case <-time.After(5 * time.Second):
		h.t.Fatal("poll result was not processed")
	}
	h.barrier()
}

// awaitPollStarted waits for a poll to begin.
func (h *harness) awaitPollStarted() {
	h.t.Helper()
	select {
	case <-h.watcher.pollStarted:
	case <-time.After(5 * time.Second):
		h.t.Fatal("poll did not start")
	}
}

// advance moves the clock and then waits for the actor to settle.
func (h *harness) advance(d time.Duration) {
	h.t.Helper()
	h.clock.Advance(d)
	h.barrier()
}

func (h *harness) stop() {
	h.t.Helper()
	if h.stopped {
		return
	}
	h.stopped = true
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(10 * time.Second):
		h.t.Fatal("engine did not stop")
	}
}

// pullResult scripts one repo fetch in a poll result.
func pullResult(repo, owner, repoName string, pulls ...gh.Pull) watch.Result {
	return watch.Result{
		Me: "me",
		Repos: []watch.RepoPulls{{
			Repo: repo, Owner: owner, RepoName: repoName,
			Pulls: pulls,
		}},
		Outcome: &watch.PollOutcome{},
	}
}

func openPull(number int, author, head string) gh.Pull {
	return gh.Pull{
		Number: number, Author: author, AuthorAssociation: "MEMBER",
		HeadSHA: head, Title: "pull", HTMLURL: "https://x",
	}
}

func successResult(head string) ExecResult {
	return ExecResult{
		Draft: &store.Draft{Owner: "o", Repo: "r", HeadSHA: head},
	}
}
