// Package engine is the single-owner reconciler of the margo runtime: one
// actor goroutine owns all mutable runtime state, everything else enters as
// events. Decisions come from policy.Decide, observations from watch, durable
// state from state.Book and the attempt log.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// Watcher is the observation seam of the engine.
type Watcher interface {
	Poll(ctx context.Context, cfg store.Config, openRepos map[string]bool) (watch.Result, error)
	PausedPoll(ctx context.Context, cfg store.Config)
	RecordPoll(ctx context.Context, outcome watch.PollOutcome)
	ReconcileDone(watched, openRepos, vanished, unwatched map[string]bool, failed map[string]error)
	SavePullsCache(res watch.RepoPulls) error
	Scope(cfg store.Config, repo string) policy.RepoScope
	HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error)
	BlockedInterval() time.Duration
}

// ErrStopped is returned by engine control calls made during or after shutdown.
var ErrStopped = errors.New("engine stopped")

// Attempt is one unit of review work.
type Attempt struct {
	ID        string
	PR        state.PRKey
	Head      string
	Trigger   policy.Trigger
	Retry     int
	RequestID string
	Params    state.ReviewParams
	Gen       uint64
}

// Progress reports executor progress.
type Progress struct{ Stage, Head string }

// ExecResult is the outcome of one executor run.
type ExecResult struct {
	Draft       *store.Draft
	Usage       *state.Usage
	Perf        *state.Perf
	Model       string
	ModelSource string
	LogDir      string
	Err         error
}

// Executor runs one attempt.
type Executor interface {
	Run(ctx context.Context, cfg store.Config, a Attempt, progress func(Progress)) ExecResult
}

// Publisher posts and reconciles drafts.
type Publisher interface {
	AutoPost(ctx context.Context, draftID string) state.Publication
	Reconcile(ctx context.Context, draftID, intentID string) error
}

// Clock abstracts time for deterministic tests.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) AfterFunc(d time.Duration, f func()) (stop func() bool) {
	t := time.AfterFunc(d, f)
	return func() bool { return t.Stop() }
}

type Options struct {
	Store         *state.Store
	Book          *state.Book
	Watcher       Watcher
	Executor      Executor
	Publisher     Publisher
	LoadConfig    func() (store.Config, error)
	Pool          *review.WorkerPool
	Clock         Clock
	Logf          func(format string, args ...any)
	OnPriority    func(cfg store.Config)
	ShutdownGrace time.Duration
}

type cancelCause string

const (
	causeStopped      cancelCause = "stopped"
	causeUserCanceled cancelCause = "user_canceled"
	causeSuperseded   cancelCause = "superseded"
	causeShutdown     cancelCause = "shutdown"
)

type runningAttempt struct {
	attempt   Attempt
	cancel    context.CancelFunc
	startedAt time.Time
	stage     string
	stageAt   time.Time
	cause     cancelCause
	causeCtx  context.Context // the attempt context, to detect wall timeout
}

type prState struct {
	key            state.PRKey
	title          string
	htmlURL        string
	obs            *policy.Observation
	gen            uint64
	checks         *policy.Checks
	checksSha      string
	checksAt       time.Time
	checksInFlight bool

	summaries  []policy.AttemptSummary
	decision   policy.Decision
	running    *runningAttempt
	publishing bool
	ready      bool
	readyAt    time.Time
	timerStop  func() bool
	view       *PRView
	dirty      bool
}

// Snapshot is the immutable published view of the runtime.
type Snapshot struct {
	Version          uint64
	Readiness        string // starting|ready|recovery_failed
	Paused           bool
	Me               string
	Concurrency      int
	Running          int
	BreakerOpenUntil time.Time
	PRs              []*PRView
}

type PRView struct {
	Key        state.PRKey    `json:"pr"`
	Title      string         `json:"title,omitempty"`
	HTMLURL    string         `json:"html_url,omitempty"`
	Author     string         `json:"author,omitempty"`
	Head       string         `json:"head,omitempty"`
	State      string         `json:"state,omitempty"`
	Tracked    bool           `json:"tracked"`
	Eligible   bool           `json:"eligible"`
	Action     policy.Action  `json:"action,omitempty"`
	Reason     policy.Reason  `json:"reason,omitempty"`
	At         time.Time      `json:"at,omitempty,omitzero"`
	Request    *state.Request `json:"request,omitempty"`
	Running    *AttemptView   `json:"running,omitempty"`
	Last       *AttemptView   `json:"last,omitempty"`
	Publishing bool           `json:"publishing"`
}

type AttemptView struct {
	ID          string              `json:"id"`
	PR          string              `json:"pr"`
	Head        string              `json:"head,omitempty"`
	Trigger     policy.Trigger      `json:"trigger,omitempty"`
	Retry       int                 `json:"retry,omitempty"`
	Params      *state.ReviewParams `json:"params,omitempty"`
	Stage       string              `json:"stage,omitempty"`
	StageAt     time.Time           `json:"stage_at,omitempty,omitzero"`
	StartedAt   time.Time           `json:"started_at,omitempty,omitzero"`
	FinishedAt  time.Time           `json:"finished_at,omitempty,omitzero"`
	Outcome     string              `json:"outcome"`
	ErrorClass  policy.ErrorClass   `json:"error_class,omitempty"`
	Error       string              `json:"error,omitempty"`
	DraftID     string              `json:"draft_id,omitempty"`
	Model       string              `json:"model,omitempty"`
	ModelSource string              `json:"model_source,omitempty"`
	LogDir      string              `json:"log_dir,omitempty"`
	Usage       *state.Usage        `json:"usage,omitempty"`
	Perf        *state.Perf         `json:"perf,omitempty"`
	Publish     *state.Publication  `json:"publish,omitempty"`
}

// Engine is the runtime actor.
type Engine struct {
	store         *state.Store
	book          *state.Book
	watcher       Watcher
	executor      Executor
	publisher     Publisher
	loadConfig    func() (store.Config, error)
	pool          *review.WorkerPool
	clock         Clock
	logf          func(format string, args ...any)
	onPriority    func(cfg store.Config)
	shutdownGrace time.Duration

	events   chan func()
	snapshot atomic.Pointer[Snapshot]

	// actor-owned state
	cfg                  store.Config
	settings             store.WatchSettings
	haveConfig           bool
	paused               bool
	me                   string
	breaker              *policy.Breaker
	prs                  map[state.PRKey]*prState
	attempts             map[string]*AttemptView // all views by ID
	order                []string                // attempt IDs in start order
	watchStarts          []time.Time
	polling              bool
	pollTimer            func() bool
	loggedOnce           map[string]string
	recoveryFailed       bool
	shutdown             bool
	shutdownGraceExpired bool
	shutdownGraceTimer   *time.Timer
	inFlightPubs         int
	loopDone             chan struct{}

	bgCtx        context.Context
	bgCancel     context.CancelFunc
	pubCtx       context.Context
	pubCancel    context.CancelFunc
	bgWG         sync.WaitGroup
	pubWG        sync.WaitGroup
	cleaningLogs atomic.Bool
}

func New(opts Options) (*Engine, error) {
	if opts.Store == nil || opts.Book == nil {
		return nil, fmt.Errorf("engine requires store and book")
	}
	if opts.Clock == nil {
		opts.Clock = realClock{}
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.LoadConfig == nil {
		opts.LoadConfig = store.LoadConfig
	}
	if opts.Pool == nil {
		opts.Pool = review.NewWorkerPool(2)
	}
	shutdownGrace := opts.ShutdownGrace
	if shutdownGrace <= 0 {
		shutdownGrace = 15 * time.Second
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	pubCtx, pubCancel := context.WithCancel(context.Background())
	e := &Engine{
		store:         opts.Store,
		book:          opts.Book,
		watcher:       opts.Watcher,
		executor:      opts.Executor,
		publisher:     opts.Publisher,
		loadConfig:    opts.LoadConfig,
		pool:          opts.Pool,
		clock:         opts.Clock,
		logf:          opts.Logf,
		onPriority:    opts.OnPriority,
		shutdownGrace: shutdownGrace,
		events:        make(chan func(), 512),
		breaker:       policy.NewBreaker(),
		prs:           map[state.PRKey]*prState{},
		attempts:      map[string]*AttemptView{},
		loggedOnce:    map[string]string{},
		loopDone:      make(chan struct{}),
		bgCtx:         bgCtx,
		bgCancel:      bgCancel,
		pubCtx:        pubCtx,
		pubCancel:     pubCancel,
	}
	e.publishSnapshot("starting")
	return e, nil
}

// Book returns the durable document store.
func (e *Engine) Book() *state.Book { return e.book }

func (e *Engine) logOnce(key, format string, args ...any) {
	// called from the actor only
	msg := fmt.Sprintf(format, args...)
	if e.loggedOnce[key] == msg {
		return
	}
	e.loggedOnce[key] = msg
	e.logf("%s", msg)
}

// Snapshot returns the latest published snapshot; it never blocks.
func (e *Engine) Snapshot() *Snapshot {
	return e.snapshot.Load()
}

func newAttemptID(now time.Time) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("%013x%s", now.UnixMilli(), hex.EncodeToString(buf[:]))
}

func newRequestID(now time.Time) string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("%013x%s", now.UnixMilli(), hex.EncodeToString(buf[:]))
}

// prKeyOrder sorts keys by repo then number.
func prKeyOrder(keys []state.PRKey) {
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].FullName() != keys[j].FullName() {
			return keys[i].FullName() < keys[j].FullName()
		}
		return keys[i].Number < keys[j].Number
	})
}
