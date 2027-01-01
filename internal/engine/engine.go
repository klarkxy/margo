package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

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

type PRProber interface {
	ProbePRs(ctx context.Context, keys []state.PRKey) map[state.PRKey]watch.ProbedPR
}

var ErrStopped = errors.New("engine stopped")

// ErrHandoffBusy means a writer must finish before the caller retries.
var ErrHandoffBusy = errors.New("engine is completing a publish or reply write")

type Attempt struct {
	retryBinding       *gh.ReadBinding
	cliRetry           bool
	replyLogin         string
	replyViewer        int64
	RefreshPending     func(context.Context) ([]followup.Recheck, error)
	Preflight          *gh.PR
	closedRequests     map[int64]bool
	Pending            []followup.Recheck
	ExpectedHead       string
	ID                 string
	PR                 state.PRKey
	Head               string
	Trigger            policy.Trigger
	Priority           bool
	JobTimeout         time.Duration
	Retry              int
	RequestID          string
	Params             state.ReviewParams
	Gen                uint64
	Me                 string
	ReviewersKnown     bool
	RequestedReviewers []string
	HasPostedDraft     bool
}

type Progress struct{ Stage, Head, Model, ModelSource string }

type ExecResult struct {
	retryIfTime    *review.IncompleteRetryableError
	endpointLimits map[string]error
	failoverLimits map[string]error
	rejected       map[state.RecheckKey]bool
	closedRequests map[int64]bool
	RecheckInput   []followup.Recheck
	Language       string
	Rechecks       []finding.Recheck
	Warnings       []string
	Draft          *store.Draft
	Usage          *state.Usage
	Perf           *state.Perf
	Model          string
	ModelSource    string
	LogDir         string
	ClosedPR       *gh.PR
	PRUnverified   bool
	Pull           *gh.Pull
	SkippedNoOp    bool
	Err            error
}

type Executor interface {
	Run(ctx context.Context, cfg store.Config, a Attempt, progress func(Progress)) ExecResult
}

type Publisher interface {
	// Supply the live pull and a strict config read at the point of publication.
	// Both must pass the engine's gate before creating an automatic intent.
	AutoPost(ctx context.Context, draftID string, allow func(gh.PR, store.Config) bool) state.Publication
	Reconcile(ctx context.Context, draftID, intentID string) error
}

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
	LoadActive    func() (store.Config, string, error)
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
	InitialLogin  string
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
	endpointConfig    store.Config // Resolve shorthand against the provider selected at dispatch.
	selection         string
	resolved          resolvedTarget
	activeModel       string
	activeModelSource string
	admissionGens     map[string]uint64 // Monotonic breaker generations captured at request admission.
	admissionSoftGens map[string]uint64 // Monotonic soft-degrade generations captured at request admission.
	initialLease      policy.ProbeLease // Initial single-candidate half-open probe lease claimed at dispatch, if any.
	obsoleteAt        time.Time         // First observation superseding this worker, never its exit time.
	stopAfterHold     bool
	awaitingHandoff   bool
	target            *targetJob
	lane              *review.PoolLane
	version           pullVersion
	pendingScope      uint64 // Only for the pending-reply read after review directions finish.
	pendingRevoked    bool
	attempt           Attempt
	cancel            context.CancelFunc
	startedAt         time.Time
	stage             string
	stageAt           time.Time
	cause             cancelCause
	causeCtx          context.Context
}

type prState struct {
	refreshChecks           bool
	rechecks                []followup.Recheck
	recovery                *recoveryPlan
	observationSeq          uint64
	explicitProbeSeq        uint64
	verificationPending     bool
	verificationReason      string
	lastProbe               time.Time
	probeRetry              probeRetry
	preflight               *preparedPull
	fastNoOpCheckedHead     string
	fastNoOpCheckedBaseline string
	cleanup                 *closeCleanup
	key                     state.PRKey
	title                   string
	htmlURL                 string
	obs                     *policy.Observation
	gen                     uint64
	checks                  *policy.Checks
	checksSha               string
	checksHeldUntil         time.Time
	checksCancel            context.CancelFunc

	requestOrigin      *pullVersion // in-process identity until a CLI request has a verified login
	runs               runIndex
	historyRev         uint64
	summaries          []policy.AttemptSummary
	lastFinishedID     string
	decision           policy.Decision
	running            *runningAttempt
	publishing         bool
	ready              bool
	readyAt            time.Time
	timerStop          func() bool
	timerEpoch         uint64
	detail             *detailRead
	view               *PRView
	dirty              bool
	hasDispatchSig     bool
	dispatchSig        dispatchSignature
	dispatchSince      time.Time
	dispatchVersion    uint64
	dispatchScopeRev   uint64
	dispatchEvents     []storedDispatchEvent
	dispatchEventsSnap []DispatchEvent
}

type previewPR struct {
	Number             int
	Repo               string
	Author             string
	AuthorAssociation  string
	Draft              bool
	ReviewersKnown     bool
	RequestedReviewers []string
	HasPostedDraft     bool
}

type Snapshot struct {
	PublishedAt    time.Time
	metrics        *statusMetrics
	Watch          WatchInventory
	config         store.Config
	openPRs        []previewPR
	dispatchEvents map[state.PRKey][]DispatchEvent

	Version          uint64
	Readiness        string
	Paused           bool
	Me               string
	Concurrency      int
	Running          int
	BreakerOpenUntil time.Time
	BreakerDetails   []policy.BreakerDetail
	PRs              []*PRView
}

type PRView struct {
	Current             *RunStatus     `json:"current,omitempty"`
	VerificationPending bool           `json:"verification_pending,omitempty"`
	VerificationReason  string         `json:"verification_reason,omitempty"`
	Key                 state.PRKey    `json:"pr"`
	Title               string         `json:"title,omitempty"`
	HTMLURL             string         `json:"html_url,omitempty"`
	Author              string         `json:"author,omitempty"`
	Head                string         `json:"head,omitempty"`
	State               string         `json:"state,omitempty"`
	Tracked             bool           `json:"tracked"`
	HasPostedDraft      *bool          `json:"has_posted_draft,omitempty"`
	Eligible            bool           `json:"eligible"`
	Action              policy.Action  `json:"action,omitempty"`
	Reason              policy.Reason  `json:"reason,omitempty"`
	RuleReason          policy.Reason  `json:"rule_reason,omitempty"`
	MatchedRuleIndex    *int           `json:"matched_rule_index,omitempty"`
	MatchedRuleName     string         `json:"matched_rule_name,omitempty"`
	At                  time.Time      `json:"at,omitempty,omitzero"`
	Dispatch            *DispatchView  `json:"dispatch,omitempty"`
	Request             *state.Request `json:"request,omitempty"`
	Running             *AttemptView   `json:"running,omitempty"`
	Last                *AttemptView   `json:"last,omitempty"`
	Publishing          bool           `json:"publishing"`
	AuthorAssociation   string         `json:"author_association,omitempty"`
	// AttemptsRevision changes whenever any attempt of this pull request
	// changes, including a deferred publication that later posts or is
	// skipped. A detail view uses it to refresh its own history.
	AttemptsRevision uint64 `json:"attempts_revision,omitempty"`
}

type AttemptView struct {
	jobTimeout  time.Duration       // Effective execution cap from the start event, including shortened retries.
	login       string              // Journal owner, used only to scope the current run.
	boundLogin  string              // In-process owner bound once initial discovery verifies the live client.
	client      *gh.Client          // Live GitHub client when started before identity discovery.
	token       string              // Active client token snapshot when client was captured.
	ReviewLogin string              `json:"review_login,omitempty"` // Read-only attribution on API snapshots.
	ID          string              `json:"id"`
	RequestID   string              `json:"request_id,omitempty"`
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
	DraftKind   store.DraftKind     `json:"draft_kind,omitempty"`
	Model       string              `json:"model,omitempty"`
	ModelSource string              `json:"model_source,omitempty"`
	LogDir      string              `json:"log_dir,omitempty"`
	Usage       *state.Usage        `json:"usage,omitempty"`
	Perf        *state.Perf         `json:"perf,omitempty"`
	Publish     *state.Publication  `json:"publish,omitempty"`
}

type StatusSummary struct {
	Attempts            map[string]int
	Publish             map[string]int
	WatchHour           int
	WatchDay            int
	DayTokens           int64
	RepoDayTokens       map[string]int64
	OwnerDayTokens      map[string]int64
	OwnerDayTokenLimits map[string]int64
}

type attemptIndexMeta struct {
	pr            string
	outcome       string
	publishStatus string
	metricDay     int64
	metricSlot    int
	watchDay      int64
	watchSlot     int
	hasPublish    bool
	hasMetricDay  bool
	hasWatchDay   bool
}

type tokenSpend struct {
	at     time.Time
	repo   string
	tokens int64
}

type Engine struct {
	batchCleanup      map[state.PRKey]string
	batches           map[string]*retryBatch
	previews          map[string]BatchPreview
	batchTimer        func() bool
	lastBatchStart    time.Time
	nextBatch         time.Time
	preparing         map[string]*detailRead
	preparingPriority map[state.PRKey]*detailRead
	lastRepo          string
	lastModel         string
	preferFresh       bool
	scopeRevision     uint64
	draftMetaRev      atomic.Uint64
	discovery         discoveryCoordinator
	loadActive        func() (store.Config, string, error)
	store             *state.Store
	book              *state.Book
	watcher           Watcher
	executor          Executor
	checkpointGC      checkpointCleanup
	refGC             pullRefCleanup
	publisher         Publisher
	loadConfig        func() (store.Config, error)
	pool              *review.WorkerPool
	clock             Clock
	logf              func(format string, args ...any)
	onPriority        func(cfg store.Config)
	shutdownGrace     time.Duration

	events   chan func()
	snapshot atomic.Pointer[Snapshot]

	cfg                  store.Config
	settings             store.WatchSettings
	haveConfig           bool
	paused               bool
	me                   string
	initialLogin         string
	breakers             *policy.BreakerSet
	prs                  map[state.PRKey]*prState
	attempts             map[string]*AttemptView
	order                []string
	attemptPositions     map[string]int
	attemptsByPR         map[string][]int
	attemptMeta          []attemptIndexMeta
	metricsDirty         bool
	outcomeCounts        map[string]int
	publishCounts        map[string]int
	metricByDay          map[int64][]int
	watchStartByDay      map[int64][]int
	hasWatchDay          bool
	maxWatchDay          int64
	replayedAttempts     int
	lastByDraft          map[string]string
	lastByRequest        map[string]string // latest manual attempt in start order, including preflight failures
	deferred             map[string]deferredPublication
	watchStarts          []time.Time
	tokenSpends          []tokenSpend
	polling              bool
	pollTimer            func() bool
	replies              replySchedule
	checkWindow          checkWindow
	readProbe            *prState
	reads                *policy.GitHubReadGate
	readChanged          <-chan struct{}
	poolReady            chan struct{}
	readStop             func() bool
	readAt               time.Time
	readEpoch            uint64
	degradeTimer         func() bool
	degradeTimerAt       time.Time
	loggedOnce           map[string]string
	recoveryFailed       bool
	shutdown             bool
	handoff              bool
	shutdownGraceExpired bool
	shutdownGraceTimer   *time.Timer
	inFlightPubs         int
	reconciles           []pendingReconcile
	reconciling          bool
	recheckReceipts      bool
	loopDone             chan struct{}

	bgCtx              context.Context
	bgCancel           context.CancelFunc
	pubCtx             context.Context
	pubCancel          context.CancelFunc
	bgWG               sync.WaitGroup
	pubWG              sync.WaitGroup
	cleaningLogs       atomic.Bool
	dispatchEventSeq   uint64
	dispatchEventTotal int
	dispatchEventRing  []globalDispatchRef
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
		switch rx := opts.Executor.(type) {
		case *RunnerExecutor:
			if rx != nil && rx.Pool != nil {
				opts.Pool = rx.Pool
			}
		case RunnerExecutor:
			if rx.Pool != nil {
				opts.Pool = rx.Pool
			}
		}
	}
	if opts.Pool == nil {
		opts.Pool = review.NewWorkerPool(store.DefaultWorkerConcurrency)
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
		loadActive:    opts.LoadActive,
		pool:          opts.Pool,
		poolReady:     make(chan struct{}, 1),
		clock:         opts.Clock,
		reads:         policy.NewGitHubReadGate(opts.Clock.Now, nil),
		refGC:         pullRefCleanup{queues: make(map[string][]*closeCleanup), remove: removePullRef},
		logf:          opts.Logf,
		onPriority:    opts.OnPriority,
		shutdownGrace: shutdownGrace,
		initialLogin:  strings.TrimSpace(opts.InitialLogin),
		events:        make(chan func(), 512),
		breakers:      policy.NewBreakerSet(),
		prs:           map[state.PRKey]*prState{},
		attempts:      map[string]*AttemptView{},
		loggedOnce:    map[string]string{},
		loopDone:      make(chan struct{}),
		bgCtx:         bgCtx,
		bgCancel:      bgCancel,
		pubCtx:        pubCtx,
		pubCancel:     pubCancel,
	}
	e.pool.SetOnAvailable(func() {
		select {
		case e.poolReady <- struct{}{}:
		default:
		}
	})
	switch rx := opts.Executor.(type) {
	case *RunnerExecutor:
		if rx != nil {
			rx.bindEngine(e)
		}
	case RunnerExecutor:
		rx.bindEngine(e)
		e.executor = rx
	}
	e.publishSnapshot("starting")
	return e, nil
}

func (e *Engine) Book() *state.Book { return e.book }

func (e *Engine) logOnce(key, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if e.loggedOnce[key] == msg {
		return
	}
	e.loggedOnce[key] = msg
	e.logf("%s", msg)
}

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

func prKeyOrder(keys []state.PRKey) {
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].FullName() != keys[j].FullName() {
			return keys[i].FullName() < keys[j].FullName()
		}
		return keys[i].Number < keys[j].Number
	})
}

// Breakers follow the actual provider target. Keep its address private
// and leave the public model name and worker concurrency bucket unchanged.
func breakerKeyFor(cfg store.Config, selection string) string {
	key := store.CanonicalModelEndpoint(cfg, selection)
	if key == "" || store.IsPoolSyntax(key) {
		return key
	}
	name, _, err := store.ParseModelSelection(key)
	if err != nil {
		return key
	}
	for _, provider := range cfg.Providers {
		if provider.Name == name && provider.BaseURL != "" {
			// Match the URL joining rules for /v1 requests.
			base := strings.TrimSuffix(strings.TrimRight(provider.BaseURL, "/"), "/v1")
			target := sha256.Sum256([]byte(base))
			return key + "\x00" + hex.EncodeToString(target[:])
		}
	}
	return key
}

// Callbacks can run outside the actor. Read the published configuration
// for bare names, never the actor's mutable config.
func (e *Engine) breakerKey(endpoint string) string {
	return breakerKeyFor(e.Snapshot().config, endpoint)
}

func (e *Engine) IsEndpointHealthy(endpoint string) bool {
	return e.healthyKey(e.breakerKey(endpoint))
}

// Worker callbacks already resolved the key with the dispatch config.
// Reinterpreting a bare key after a reload could affect a new provider.
func (e *Engine) healthyKey(key string) bool {
	return e.breakers.IsHealthy(key, e.clock.Now())
}

func (e *Engine) healthyKeyForAttempt(key, attemptID string) bool {
	return e.breakers.IsAvailableFor(key, attemptID, e.clock.Now())
}

func (e *Engine) recordEndpointAuth(key string, success bool) {
	if e.breakers.RecordAuth(key, success, e.clock.Now()) {
		e.send(func() { e.decideAndDispatch(nil) })
	}
}

func (e *Engine) recordEndpointLimit(key string, err error) {
	if e.breakers.RecordLimit(key, err, e.clock.Now()) {
		e.send(func() { e.decideAndDispatch(nil) })
	}
}

type engineProbeController struct {
	engine       *Engine
	cfg          store.Config
	attemptID    string
	softGens     map[string]uint64
	mu           sync.Mutex
	initialLease policy.ProbeLease
}

func (e *Engine) newEndpointProbeController(cfg store.Config, attemptID string, initial policy.ProbeLease, softGens map[string]uint64) review.EndpointProbeController {
	return &engineProbeController{
		engine:       e,
		cfg:          cfg,
		attemptID:    attemptID,
		softGens:     softGens,
		initialLease: initial,
	}
}

func (c *engineProbeController) Admit(endpoint string) review.EndpointAdmission {
	key := breakerKeyFor(c.cfg, endpoint)
	adm := c.engine.breakers.AdmitEndpoint(key, c.attemptID, c.engine.clock.Now())
	if adm.Allowed {
		c.mu.Lock()
		if c.initialLease.Endpoint == key {
			c.initialLease = policy.ProbeLease{}
		}
		c.mu.Unlock()
	}
	return review.EndpointAdmission{
		Allowed:         adm.Allowed,
		Probing:         adm.Lease.Valid(),
		Generation:      adm.Generation,
		LeaseGeneration: adm.Lease.Generation,
	}
}

func (c *engineProbeController) Release(endpoint string, generation uint64) {
	key := breakerKeyFor(c.cfg, endpoint)
	lease := policy.ProbeLease{
		Endpoint:   key,
		AttemptID:  c.attemptID,
		Generation: generation,
	}
	c.mu.Lock()
	if c.initialLease.Endpoint == key && c.initialLease.Generation == generation {
		c.initialLease = policy.ProbeLease{}
	}
	c.mu.Unlock()
	if c.engine.breakers.ReleaseProbeLease(lease) {
		c.engine.send(func() { c.engine.decideAndDispatch(nil) })
	}
}

func (c *engineProbeController) ReleaseInitial(keepEndpoint string) {
	keepKey := ""
	if keepEndpoint != "" {
		keepKey = breakerKeyFor(c.cfg, keepEndpoint)
	}
	c.mu.Lock()
	initial := c.initialLease
	if !initial.Valid() || (keepKey != "" && initial.Endpoint == keepKey) {
		c.mu.Unlock()
		return
	}
	c.initialLease = policy.ProbeLease{}
	c.mu.Unlock()
	if c.engine.breakers.ReleaseProbeLease(initial) {
		c.engine.send(func() { c.engine.decideAndDispatch(nil) })
	}
}

func (c *engineProbeController) RecordValidatedTurn(endpoint string, generation uint64) {
	key := breakerKeyFor(c.cfg, endpoint)
	now := c.engine.clock.Now()
	changed := c.engine.breakers.RecordValidatedTurnSuccess(key, generation, now)
	var softGen uint64
	if c.softGens != nil {
		softGen = c.softGens[key]
	}
	if c.engine.breakers.ClearSoftDegradeForGeneration(key, softGen, now) {
		changed = true
	}
	if changed {
		c.engine.send(func() { c.engine.decideAndDispatch(nil) })
	}
}

func (e *Engine) RecordEndpointFailure(endpoint string, err error) {
	e.recordFailureForKey(e.breakerKey(endpoint), err)
}

func (e *Engine) recordFailureForKey(endpoint string, err error) {
	if err == nil {
		return
	}
	class := policy.ClassifyError(err)
	// Rejections can contain a typed HTTP 401 that affects the endpoint.
	// RecordError keeps other request-specific rejections out of the breaker.
	if !policy.TripsBreaker(class) && class != policy.ErrClassProviderRejected {
		return
	}
	e.send(func() {
		now := e.clock.Now()
		prev := e.breakers.OpenUntil(endpoint, now)
		e.breakers.RecordError(endpoint, err, class, now)
		if !e.breakers.OpenUntil(endpoint, now).Equal(prev) {
			e.decideAndDispatch(nil)
		}
	})
}
