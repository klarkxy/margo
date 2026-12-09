// Package enginetest provides scripted fakes for the engine seams (clock,
// watcher, executor, publisher) plus a harness wiring a real engine over a
// fresh state store for integration-style tests.
package enginetest

import (
	"context"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// Clock is a manual clock whose AfterFunc timers fire on Advance.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*timer
	seq    int
}

type timer struct {
	at   time.Time
	f    func()
	stop bool
	seq  int
}

func NewClock() *Clock {
	return &Clock{now: time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// SetNow moves the clock without firing timers.
func (c *Clock) SetNow(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (c *Clock) AfterFunc(d time.Duration, f func()) (stop func() bool) {
	c.mu.Lock()
	if d <= 0 {
		c.mu.Unlock()
		f()
		return func() bool { return false }
	}
	c.seq++
	t := &timer{at: c.now.Add(d), f: f, seq: c.seq}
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
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due *timer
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

// Watcher scripts poll results.
type Watcher struct {
	Mu              sync.Mutex
	Results         []watch.Result
	Err             error
	Polls           int
	PausedPolls     int
	PollStarted     chan struct{}
	Release         chan struct{}
	Scopes          map[string]policy.RepoScope
	ChecksState     gh.ChecksState
	ChecksErr       error
	ChecksCalls     int
	ChecksKeys      []string
	SavedCaches     int
	Recorded        chan struct{}
	ChecksGate      chan struct{}
	ChecksGateSHA   string
	ChecksStarted   chan struct{}
	ReconcileFailed []map[string]error
}

func NewWatcher() *Watcher {
	return &Watcher{
		PollStarted:   make(chan struct{}, 64),
		Release:       make(chan struct{}, 64),
		Scopes:        map[string]policy.RepoScope{},
		ChecksState:   gh.ChecksPassed,
		Recorded:      make(chan struct{}, 64),
		ChecksStarted: make(chan struct{}, 64),
	}
}

func (w *Watcher) Poll(ctx context.Context, cfg store.Config, openRepos map[string]bool) (watch.Result, error) {
	w.Mu.Lock()
	w.Polls++
	w.PollStarted <- struct{}{}
	release := w.Release
	w.Mu.Unlock()
	select {
	case <-release:
	case <-ctx.Done():
	}
	w.Mu.Lock()
	var result watch.Result
	if len(w.Results) > 0 {
		result = w.Results[0]
		w.Results = w.Results[1:]
	}
	err := w.Err
	w.Mu.Unlock()
	if result.Outcome == nil {
		result.Outcome = &watch.PollOutcome{}
	}
	return result, err
}

func (w *Watcher) PausedPoll(ctx context.Context, cfg store.Config) {
	w.Mu.Lock()
	w.PausedPolls++
	w.Mu.Unlock()
}

func (w *Watcher) RecordPoll(ctx context.Context, outcome watch.PollOutcome) {
	select {
	case w.Recorded <- struct{}{}:
	default:
	}
}

func (w *Watcher) ReconcileDone(watched, openRepos, vanished, unwatched map[string]bool, failed map[string]error) {
	w.Mu.Lock()
	defer w.Mu.Unlock()
	if len(failed) > 0 {
		w.ReconcileFailed = append(w.ReconcileFailed, failed)
	}
}

func (w *Watcher) SavePullsCache(res watch.RepoPulls) error {
	w.Mu.Lock()
	defer w.Mu.Unlock()
	w.SavedCaches++
	return nil
}

func (w *Watcher) Scope(cfg store.Config, repo string) policy.RepoScope {
	w.Mu.Lock()
	defer w.Mu.Unlock()
	if scope, ok := w.Scopes[repo]; ok {
		return scope
	}
	return policy.RepoScope{Watched: true, WriteReview: true}
}

func (w *Watcher) HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error) {
	w.Mu.Lock()
	w.ChecksCalls++
	w.ChecksKeys = append(w.ChecksKeys, owner+"/"+repo+"@"+sha)
	gate := w.ChecksGate
	gateSHA := w.ChecksGateSHA
	state := w.ChecksState
	err := w.ChecksErr
	w.Mu.Unlock()
	select {
	case w.ChecksStarted <- struct{}{}:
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

func (w *Watcher) BlockedInterval() time.Duration { return time.Minute }

// Executor blocks each run until the test releases it or the attempt is
// canceled.
type Executor struct {
	Mu           sync.Mutex
	Started      chan engine.Attempt
	ReleaseChans map[string]chan engine.ExecResult
	Running      map[string]bool
	Order        []string
	immediate    bool
}

func NewExecutor() *Executor {
	return &Executor{
		Started:      make(chan engine.Attempt, 64),
		ReleaseChans: map[string]chan engine.ExecResult{},
		Running:      map[string]bool{},
	}
}

func (x *Executor) Run(ctx context.Context, cfg store.Config, a engine.Attempt, progress func(engine.Progress)) engine.ExecResult {
	x.Mu.Lock()
	ch := x.ReleaseChans[a.ID]
	if ch == nil {
		ch = make(chan engine.ExecResult, 1)
		x.ReleaseChans[a.ID] = ch
	}
	x.Running[a.ID] = true
	x.Order = append(x.Order, a.ID)
	immediate := x.immediate
	x.Mu.Unlock()
	x.Started <- a
	if immediate {
		x.Mu.Lock()
		delete(x.Running, a.ID)
		x.Mu.Unlock()
		return engine.ExecResult{Draft: &store.Draft{Owner: a.PR.Owner, Repo: a.PR.Repo, Number: a.PR.Number, HeadSHA: a.Head, Title: "review"}}
	}
	select {
	case result := <-ch:
		x.Mu.Lock()
		delete(x.Running, a.ID)
		x.Mu.Unlock()
		return result
	case <-ctx.Done():
		x.Mu.Lock()
		delete(x.Running, a.ID)
		x.Mu.Unlock()
		select {
		case result := <-ch:
			return result
		case <-time.After(2 * time.Second):
			return engine.ExecResult{Err: ctx.Err()}
		}
	}
}

// Finish completes one attempt with the result.
func (x *Executor) Finish(id string, result engine.ExecResult) {
	x.Mu.Lock()
	ch := x.ReleaseChans[id]
	x.Mu.Unlock()
	if ch != nil {
		ch <- result
	}
}

// Publisher records auto-posts and reconciles.
type Publisher struct {
	Mu           sync.Mutex
	Posts        chan string
	Reconciles   chan string
	Publication  state.Publication
	ReconcileErr error
	PostGate     chan struct{}
}

func NewPublisher() *Publisher {
	return &Publisher{
		Posts:       make(chan string, 64),
		Reconciles:  make(chan string, 64),
		Publication: state.Publication{Status: "posted", ReviewID: 42},
	}
}

func (p *Publisher) AutoPost(ctx context.Context, draftID string) state.Publication {
	p.Mu.Lock()
	pub := p.Publication
	gate := p.PostGate
	p.Mu.Unlock()
	p.Posts <- draftID
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}
	return pub
}

func (p *Publisher) Reconcile(ctx context.Context, draftID, intentID string) error {
	p.Reconciles <- draftID + "/" + intentID
	p.Mu.Lock()
	err := p.ReconcileErr
	p.Mu.Unlock()
	return err
}

// PullResult scripts one repo fetch in a poll result.
func PullResult(repo, owner, repoName string, pulls ...gh.Pull) watch.Result {
	return watch.Result{
		Me: "me",
		Repos: []watch.RepoPulls{{
			Repo: repo, Owner: owner, RepoName: repoName,
			Pulls: pulls,
		}},
		Outcome: &watch.PollOutcome{},
	}
}

func OpenPull(number int, author, head string) gh.Pull {
	return gh.Pull{
		Number: number, Author: author, AuthorAssociation: "MEMBER",
		HeadSHA: head, Title: "pull", HTMLURL: "https://x",
	}
}

func successResult(head string) engine.ExecResult {
	return engine.ExecResult{
		Draft: &store.Draft{Owner: "o", Repo: "r", HeadSHA: head},
	}
}
