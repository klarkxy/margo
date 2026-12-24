package tray

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const (
	PageWorkbench = 0
	PageRuns      = 1
	PageRepos     = 2
	PageTelemetry = 3
	PageConfig    = 4

	ConfigSubModel   = 0
	ConfigSubReview  = 1
	ConfigSubPolling = 2
	ConfigSubPublish = 3
	ConfigSubUI      = 4

	wbModeInbox = 0
	wbModePRs   = 1
)

type Client interface {
	PreviewBatchRetry(context.Context, engine.BatchFilter) (engine.BatchPreview, error)
	CommitBatchRetry(context.Context, engine.BatchCommit) (engine.BatchProgress, error)
	BatchRetryProgress(context.Context, string) (engine.BatchProgress, error)
	StopBatchRetry(context.Context, string) (engine.BatchProgress, error)
	WatchRepos(context.Context) (api.WatchInventory, error)
	RefreshWatch(context.Context) (api.WatchRefresh, error)
	AcceptRepoInvitation(context.Context, string) (api.AcceptInvitationResult, error)
	PreviewWatch(context.Context, store.Config, string) (api.WatchPreview, error)
	Status(ctx context.Context) (api.Status, error)
	PRs(ctx context.Context) ([]engine.PRView, error)
	Attempts(ctx context.Context, limit int, before string) ([]engine.AttemptView, error)
	PRAttempts(ctx context.Context, key state.PRKey, limit int) ([]engine.AttemptView, error)
	Attempt(ctx context.Context, id string) (engine.AttemptView, error)
	RequestReview(ctx context.Context, pr string, params state.ReviewParams, via string) (state.PRKey, string, error)
	CancelReview(ctx context.Context, pr string) error
	Drafts(ctx context.Context) ([]store.DraftSummary, error)
	DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error)
	PostDraft(ctx context.Context, id string, drop []string) (runner.PostResult, error)
	ReconcileDraft(ctx context.Context, id, intentID string) (runner.PostResult, error)
	DiscardDraft(ctx context.Context, id string) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	Config(ctx context.Context) (api.ConfigSnapshot, error)
	ConfigEffective(ctx context.Context) (api.EffectiveConfig, error)
	GitHubIdentity(ctx context.Context) (string, error)
	GitHubAuth(ctx context.Context, verify, discoverGH bool) (api.GitHubAuthStatus, error)
	ImportDefaultGitHub(ctx context.Context, login string) (api.GitHubAuthStatus, error)
	LoginGitHubToken(ctx context.Context, token string) (api.GitHubAuthStatus, error)
	StartGitHubWebLogin(ctx context.Context) (api.GitHubAuthStatus, error)
	CancelGitHubWebLogin(ctx context.Context, sessionID string) (api.GitHubAuthStatus, error)
	SelectGitHubAccount(ctx context.Context, login string) (api.GitHubAuthStatus, error)
	DeleteGitHubAccount(ctx context.Context, login string) (api.GitHubAuthStatus, error)
	SaveConfig(ctx context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error)
	Metrics(ctx context.Context) (api.Metrics, error)
	MetricsRange(ctx context.Context, window string) (api.Metrics, error)
	Perf(ctx context.Context) (perf.Snapshot, error)
	Live(ctx context.Context) (api.LiveSnapshot, error)
	StreamWorker(ctx context.Context, workerID string, onPacket func(review.LiveStreamPacket)) error
	Providers(ctx context.Context) ([]api.ProviderStatus, error)
	SetProviderKey(ctx context.Context, name, key string) (api.ProviderStatus, error)
	DeleteProviderKey(ctx context.Context, name string) (api.ProviderStatus, error)
	ProviderModels(ctx context.Context, name string, refresh bool) ([]llm.ProviderModel, error)
	ProbeProvider(ctx context.Context, name, model string) ([]store.DoctorResult, string, error)
}

var _ Client = (*api.Client)(nil)

type Event interface{ trayEvent() }

type EventDraftReady struct {
	Repo      string
	Number    int
	DraftID   string
	Findings  int
	AttemptID string
}

type EventDraftPosted struct {
	Repo      string
	Number    int
	DraftID   string
	Findings  int
	AttemptID string
}

type EventReviewError struct {
	Repo      string
	Number    int
	AttemptID string
	Error     string
	Publish   bool
}

func (EventDraftReady) trayEvent()  {}
func (EventDraftPosted) trayEvent() {}
func (EventReviewError) trayEvent() {}

type notifyKey struct {
	attemptID string
	kind      string
}

type panelFreshness struct {
	lastSuccess time.Time
	err         error
}

const refreshTimeout = 3 * time.Second

func refreshRead[T any](ctx context.Context, read func(context.Context) (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	return read(ctx)
}

func (p *panelFreshness) record(err error) {
	p.err = err
	if err == nil {
		p.lastSuccess = time.Now()
	}
}

func (p panelFreshness) withConnectionError(err error) panelFreshness {
	if err != nil {
		p.err = err
	}
	return p
}

type refreshState struct {
	attempts, prs, drafts, metrics panelFreshness
	perf                           panelFreshness
	config                         panelFreshness
	starting, startFailed          bool
	startDiscovered                bool
}

func (s refreshState) offlineLabel(err error) string {
	switch {
	case s.starting:
		return "serviceStarting"
	case s.startFailed:
		return "serviceStartFailed"
	case err == nil:
		return "serviceNotReady"
	default:
		return "serviceOffline"
	}
}

type pendingConfig struct {
	api.ConfigSnapshot
	recovery         bool
	recovered        bool
	explicit         bool
	saved            bool
	matchesSave      bool
	disabledAutoPost bool
	editRev          uint64
}

type cfgFieldEdit struct {
	key         string
	start       string
	value       *string
	commit      func()
	dirtyBefore bool
	lastEditRev uint64
	seen        bool
}

type autoPostConfirmation struct {
	scope      watchConfirmation
	previewErr error
	done       bool
	login      string
	enabling   bool
	enableDone bool
	enableErr  error
	applied    bool
}

type publishConfirmation struct {
	draftID  string
	intentID string
	repo     string
	number   int
	headSHA  string
	kept     int
	total    int
	preview  string
	login    string
	drops    []string
	posted   *store.PostRecord

	generation uint64
	canceled   bool
	used       bool
}

type WindowControls struct {
	Minimize       func()
	ToggleMaximize func()
	Close          func()
	IsMaximized    func() bool
}

type Model struct {
	batch            batchRetryState
	batchForm        batchFilterForm
	mu               sync.Mutex
	refreshMu        sync.Mutex
	cfgOpMu          sync.Mutex
	draftOpMu        sync.Mutex
	client           Client
	Redraw           func()
	StartService     func()
	WindowControls   *WindowControls
	status           api.Status
	discovery        discoveryRead
	pullsVersion     string
	rediscovery      api.WatchRefresh
	attempts         []engine.AttemptView
	prs              []engine.PRView
	drafts           []store.DraftSummary
	fullDrafts       map[string]store.Draft
	fullDraftKeys    map[string]string
	fullDraftErr     map[string]error
	fullDraftErrKeys map[string]string
	fullDraftLoad    map[string]bool

	// Per-PR attempt history, so a detail view keeps its own records when the
	// newest global page ends before them.
	detailAttempts           map[string][]engine.AttemptView
	detailAttemptsKeys       map[string]string
	detailAttemptsErr        map[string]error
	detailAttemptsErrKey     map[string]string
	detailAttemptsErrAt      map[string]time.Time
	detailAttemptsLoad       map[string]bool
	detailAttemptsRetryAfter time.Duration
	configSnap               api.ConfigSnapshot
	configReady              bool
	configRepair             bool
	cfgGen                   uint64
	cfgSaveSeq               uint64
	cfgSaveInFlight          int
	cfgReloads               int
	reconcilingAll           bool
	stopAutoPostBusy         bool
	stopAutoPostErr          error
	cfgFormGen               uint64
	modelEditorGen           uint64 // guarded by mu; resets model editor temp inputs
	cfgSaveFormGen           uint64
	cfgSaveTip               string
	pendingCfg               *pendingConfig
	metrics                  api.Metrics
	usageRange               string
	metricsLoadedRange       string
	metricsReqSeq            uint64
	metricsRangeLoading      bool
	usageRangeUnsupported    bool
	perf                     perf.Snapshot
	live                     api.LiveSnapshot
	liveFresh                panelFreshness
	liveUnsupported          bool
	liveFilterPR             string
	stream                   workerStreamState
	streamScroll             ui.ScrollState
	streamScrollGen          uint64
	streamScrollRev          uint64
	streamFollow             bool
	streamPinned             bool
	streamScrollLastY        float32
	streamScrollLastMaxY     float32
	streamInlineRevealKey    string
	lastErr                  error
	actionErr                error
	online                   bool
	windowVisible            bool

	configConnectionErr error
	effectiveSettings   map[string]store.EffectiveSetting
	unknownConfigKeys   []store.UnknownKey
	configNotices       []store.ConfigNotice
	effectiveErr        error

	refresh                   refreshState
	notified                  map[notifyKey]bool
	attemptNotificationsReady bool
	draftNotificationAttempts map[string]engine.AttemptView

	setup       firstRunState
	ghAuth      gitHubAuthUIState
	inviteState repoInviteUIState

	SelectedRepo   string
	SelectedNumber int
	notification   *notificationDetail
	drops          map[string]map[string]bool
	expanded       map[string]bool

	customAuthorSelection bool
	repoTab               int
	autoDiscoveryOpen     bool
	justAddedRepo         string
	rulePreviewKey        string
	rulePreviewAttemptKey string
	rulePreviewBusy       bool
	rulePreviewValid      bool
	rulePreviewErr        error
	rulePreview           api.WatchPreview
	repoScroll            ui.ScrollState
	repoDetailScroll      ui.ScrollState
	repoSelection         string
	repoReturn            *repoReturnState
	repoResume            *repoReturnState
	repoMissing           string
	modelTab              int
	runsTab               int
	telemetryTab          int
	lastSettingsSub       int
	historyDraft          string
	selectedAttempt       engine.AttemptView
	activePage            int
	cfgSubPage            int
	themeMode             int
	notificationsSet      bool
	notificationsEnabled  bool
	sidebarWidth          float32
	searchQuery           string
	repoQuery             string
	inventoryFilter       int
	repoAction            *pendingRepoAction
	legacyNoticesOpen     bool
	repoShortcutQuery     bool
	filterTab             int
	wbMode                int
	inboxKindFilter       AttentionKind
	queueFilter           int
	runsPRTarget          *notificationDetail // Explicit Runs overview, independent of the selected queue row.
	runPage               runHistoryPage
	compactDetail         bool
	dismissedReceipt      string
	enqueueSuccess        string

	manualInput
	suspendedInput         *manualInput
	enqueueAdvOpen         bool
	enqueueFormSession     uint64 // Binds form results to one visible form session.
	enqueueFormRevision    uint64 // Owned by the view; async results are handed back under mu.
	enqueueFormError       error
	enqueueEarlierAccepted state.PRKey
	enqueueRowAccepted     state.PRKey
	enqueueRepeatAllowed   bool // One explicit retry of the retained draft; owned by the view.
	enqueueInFlight        bool
	enqueueResult          *manualEnqueueResult
	manualRepoOpen         bool
	repoChoices            map[string]*repoChoices
	repoCopyOpen           bool
	repoResolutions        map[string]repoResolution
	customProvOpen         bool
	providerAddAdvanced    bool
	providerAddTemplate    string
	providerAddingName     string // guarded by mu
	providerDetailAdvanced bool
	providerDetailTarget   store.ProviderConfig
	providerKeyGeneration  uint64
	customLabelOpen        bool
	poolAddOpen            bool
	routeAddOpen           bool
	routeEditing           map[string]bool
	routeMove              routeReorder
	prPreview              prPreviewPicker
	routePreviewState

	cfgFormInit       bool
	cfgDirty          bool
	cfgEditRev        uint64 // protects all form inputs from stale snapshots
	cfgDraftRev       uint64 // tracks only changes to the configuration submitted by Apply
	cfgSavedKey       string
	cfgApplyErr       error  // guarded by mu
	cfgApplyErrRev    uint64 // guarded by mu
	cfgBase           store.Config
	cfgRevision       string
	cfgRecovery       bool
	cfgForm           configForm
	cfgActiveFields   map[string]*cfgFieldEdit
	cfgDiscardPressed bool
	confirmReload     bool
	executionOpen     bool
	changesOpen       bool
	focusConfigKey    string
	advReviewOpen     bool
	advPollingOpen    bool
	warningsOpen      bool
	statusHealthOpen  bool
	confirmAutoPost   *autoPostConfirmation

	confirmation       *publishConfirmation
	discardPrompt      *discardConfirmation
	posting            *publishConfirmation
	draftGenerations   map[string]uint64
	previewGeneration  uint64
	postFeedback       runner.PostResult
	postFeedbackDraft  string
	postFeedbackRepo   string
	postFeedbackNumber int

	OnEvents              func([]Event)
	OnThemeChange         func(int)
	OnNotificationsChange func(bool)
	OpenPath              func(string) error
	pendingEvents         []Event

	providerStatuses       []api.ProviderStatus
	providerStatusesErr    error
	providerStatusLoaded   bool
	providerStatusLoading  bool
	providerStatusGen      uint64
	providerModelGen       map[string]uint64
	modelProbeGen          map[string]uint64
	providerKeyEditing     map[string]bool
	providerKeyInputs      map[string]string
	providerKeySaved       map[string]bool
	providerKeySaving      map[string]bool   // guarded by mu
	providerKeyFailures    map[string]string // guarded by mu
	providerAddErr         error             // guarded by mu
	providerAddAttempt     uint64            // guarded by mu
	providerAddKey         string
	providerModelCache     map[string][]llm.ProviderModel
	providerModelErrs      map[string]error
	providerModelRequested map[string]bool
	providerModelLoading   map[string]bool
	modelPickerOpen        map[string]bool
	modelPickerText        map[string]string
	modelEditors           map[string]*modelEditorState
	modelProbeResults      map[string][]store.DoctorResult
	modelProbeSelected     map[string]string
	modelProbeErrs         map[string]error
	modelProbeRunning      map[string]bool
	selectedProvider       string
	providerPaneExpanded   bool
	providerAddLastName    string // guarded by mu
	probeDetailsOpen       map[string]bool
}

func NewModel(client Client) *Model {
	return &Model{
		client:                    client,
		notified:                  map[notifyKey]bool{},
		draftNotificationAttempts: map[string]engine.AttemptView{},
		drops:                     map[string]map[string]bool{},
		draftGenerations:          map[string]uint64{},
		detailAttempts:            map[string][]engine.AttemptView{},
		detailAttemptsKeys:        map[string]string{},
		detailAttemptsErr:         map[string]error{},
		detailAttemptsErrKey:      map[string]string{},
		detailAttemptsErrAt:       map[string]time.Time{},
		detailAttemptsLoad:        map[string]bool{},
		detailAttemptsRetryAfter:  defaultDetailAttemptsRetryAfter,
		cfgActiveFields:           map[string]*cfgFieldEdit{},
		providerKeyEditing:        map[string]bool{},
		providerKeyInputs:         map[string]string{},
		providerKeySaved:          map[string]bool{},
		providerKeySaving:         map[string]bool{},
		providerModelCache:        map[string][]llm.ProviderModel{},
		providerModelErrs:         map[string]error{},
		providerModelRequested:    map[string]bool{},
		providerModelLoading:      map[string]bool{},
		providerModelGen:          map[string]uint64{},
		modelProbeGen:             map[string]uint64{},
		modelPickerOpen:           map[string]bool{},
		modelPickerText:           map[string]string{},
		modelEditors:              map[string]*modelEditorState{},
		modelProbeResults:         map[string][]store.DoctorResult{},
		modelProbeSelected:        map[string]string{},
		modelProbeErrs:            map[string]error{},
		modelProbeRunning:         map[string]bool{},
		probeDetailsOpen:          map[string]bool{},
		routeEditing:              map[string]bool{},
		expanded:                  map[string]bool{},
		activePage:                PageWorkbench,
		cfgSubPage:                ConfigSubModel,
		modelTab:                  modelsDefault,
		themeMode:                 0,
		sidebarWidth:              380,
	}
}

func (m *Model) Run(action func(context.Context) error) {
	go func() {
		m.mu.Lock()
		m.actionErr = nil
		m.mu.Unlock()
		if action != nil {
			_ = action(context.Background())
		}
		events, _ := m.Refresh(context.Background())
		if len(events) > 0 {
			if m.OnEvents != nil {
				m.OnEvents(events)
			} else {
				m.mu.Lock()
				m.pendingEvents = append(m.pendingEvents, events...)
				m.mu.Unlock()
			}
		}
		if m.Redraw != nil {
			m.Redraw()
		}
	}()
}

func countPostable(findings []finding.Finding) int {
	count := 0
	for _, f := range findings {
		if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
			count++
		}
	}
	return count
}

func (m *Model) Refresh(ctx context.Context) ([]Event, error) {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	statusCtx, cancelStatus := context.WithTimeout(ctx, refreshTimeout)
	status, err := refreshRead(statusCtx, m.client.Status)
	cancelStatus()
	if err != nil {
		m.setOffline(err)
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	m.mu.Lock()
	cfgGen := m.cfgGen
	fetchDetails := m.windowVisible || !m.configReady
	// A changed generation can also mean a different account. Refresh the
	// inventory once rather than reusing old private names or blanking the
	// first frame after the window becomes visible.
	fetchInventory := fetchDetails || status.InventoryVersion != "" && status.InventoryVersion != m.discovery.inventory.InventoryVersion
	refreshID := m.rediscovery.RefreshID
	fetchConfig := fetchDetails || m.configConnectionErr != nil
	fetchPerf := m.windowVisible && m.activePage == PageTelemetry
	serviceChanged := !m.online || status.Version != m.status.Version || status.APIVersion != m.status.APIVersion
	if serviceChanged && m.liveUnsupported {
		m.liveUnsupported = false
	}
	if serviceChanged && m.usageRangeUnsupported {
		m.usageRangeUnsupported = false
	}
	metricsRange := normalizeUsageRange(m.usageRange)
	if fetchDetails || serviceChanged {
		m.metricsReqSeq++
	}
	metricsSeq := m.metricsReqSeq
	fetchLive := m.windowVisible && (m.activePage == PageRuns || m.activePage == PageTelemetry) && !m.liveUnsupported
	m.mu.Unlock()
	var attempts []engine.AttemptView
	var prs []engine.PRView
	var pullsVersion string
	var drafts []store.DraftSummary
	var cfgSnap api.ConfigSnapshot
	var metrics api.Metrics
	var perfSnap perf.Snapshot
	var liveSnap api.LiveSnapshot
	var effSnap api.EffectiveConfig
	var attemptsErr, prsErr, draftsErr, cfgErr, metricsErr, perfErr, liveErr, effErr error
	var discovery discoveryRead
	var reads sync.WaitGroup
	reads.Go(func() {
		attempts, attemptsErr = refreshRead(ctx, func(ctx context.Context) ([]engine.AttemptView, error) {
			return m.client.Attempts(ctx, 200, "")
		})
	})
	reads.Go(func() {
		if versioned, ok := m.client.(interface {
			PRsWithInventory(context.Context) ([]engine.PRView, string, error)
		}); ok {
			prs, pullsVersion, prsErr = versioned.PRsWithInventory(ctx)
		} else {
			prs, prsErr = refreshRead(ctx, m.client.PRs)
		}
	})
	reads.Go(func() {
		drafts, draftsErr = refreshRead(ctx, m.client.Drafts)
	})
	if fetchConfig {
		reads.Go(func() {
			cfgSnap, cfgErr = refreshRead(ctx, m.client.Config)
		})
		reads.Go(func() {
			effSnap, effErr = refreshRead(ctx, m.client.ConfigEffective)
		})
	}
	if fetchInventory {
		reads.Go(func() {
			discovery.inventory, discovery.err = refreshRead(ctx, m.client.WatchRepos)
		})
	}
	if fetchDetails {
		reads.Go(func() {
			metrics, metricsErr = refreshRead(ctx, func(ctx context.Context) (api.Metrics, error) {
				return m.fetchMetrics(ctx, metricsRange)
			})
		})
	}
	if fetchPerf {
		reads.Go(func() {
			perfSnap, perfErr = refreshRead(ctx, m.client.Perf)
		})
	}
	if fetchLive {
		reads.Go(func() {
			liveSnap, liveErr = refreshRead(ctx, m.client.Live)
		})
	}
	reads.Wait()

	m.mu.Lock()
	attemptsFresh := attemptsErr == nil
	draftsFresh := draftsErr == nil
	oldAttempts := map[string]engine.AttemptView{}
	if attemptsFresh && m.attemptNotificationsReady {
		for _, attempt := range m.attempts {
			oldAttempts[attempt.ID] = attempt
		}
	}
	attemptNotificationsReady := m.attemptNotificationsReady
	draftNotificationAttempts := m.draftNotificationAttempts
	notified := make(map[notifyKey]bool, len(m.notified))
	for key, value := range m.notified {
		notified[key] = value
	}
	m.mu.Unlock()

	openDrafts := map[string]store.DraftSummary{}
	draftSummaries := map[string]store.DraftSummary{}
	publishing := m.publishingDraftIDs(prs, drafts)
	for _, draft := range drafts {
		draftSummaries[draft.ID] = draft
		if actionableDraft(draft, publishing) {
			openDrafts[draft.ID] = draft
		}
	}
	type postedCandidate struct {
		attempt engine.AttemptView
		key     notifyKey
	}
	var events []Event
	var markKeys []notifyKey
	var postedCandidates []postedCandidate
	mark := func(key notifyKey) {
		markKeys = append(markKeys, key)
		notified[key] = true
	}
	if attemptsFresh && attemptNotificationsReady {
		resolved := resolvedDrafts(drafts)
		for _, attempt := range attempts {
			draftKey := notifyKey{attemptID: attempt.ID, kind: "draft"}
			postedKey := notifyKey{attemptID: attempt.ID, kind: "posted"}
			errorKey := notifyKey{attemptID: attempt.ID, kind: "error"}
			repo, number := attemptPRParts(attempt)
			old, seen := oldAttempts[attempt.ID]
			if attemptError(attempt) && attempt.ErrorClass != policy.ErrClassUnverified && attempt.ErrorClass != policy.ErrClassTooLarge &&
				(!seen || attemptRunning(old)) && !notified[errorKey] {
				events = append(events, EventReviewError{Repo: repo, Number: number, AttemptID: attempt.ID, Error: attempt.Error})
				mark(errorKey)
			}
			if !draftsFresh {
				continue
			}
			oldDraft, draftSeen := draftNotificationAttempts[attempt.ID]
			if publishFailed(attempt) && (!draftSeen || !publishFailed(oldDraft)) && !resolved[attempt.DraftID] && !notified[errorKey] {
				events = append(events, EventReviewError{Repo: repo, Number: number, AttemptID: attempt.ID, Error: attempt.Publish.Error, Publish: true})
				mark(errorKey)
				continue
			}
			if attemptDone(attempt) && (!draftSeen || !attemptDone(oldDraft)) && attempt.DraftID != "" {
				if draft, ok := openDrafts[attempt.DraftID]; ok && !notified[draftKey] {
					events = append(events, EventDraftReady{Repo: repo, Number: number, DraftID: attempt.DraftID, Findings: draft.PostableCount, AttemptID: attempt.ID})
					mark(draftKey)
				}
			}
			if publishPosted(attempt) && (!draftSeen || !publishPosted(oldDraft)) && !notified[postedKey] {
				if summary, ok := draftSummaries[attempt.DraftID]; ok {
					events = append(events, EventDraftPosted{Repo: repo, Number: number, DraftID: attempt.DraftID, Findings: summary.PostableCount, AttemptID: attempt.ID})
					mark(postedKey)
				} else if attempt.DraftID != "" {
					postedCandidates = append(postedCandidates, postedCandidate{attempt: attempt, key: postedKey})
				}
			}
		}
	}
	draftNotificationsComplete := draftsFresh
	for _, candidate := range postedCandidates {
		if ctx.Err() != nil {
			draftNotificationsComplete = false
			break
		}
		draft, _, err := m.client.DraftPreview(ctx, candidate.attempt.DraftID, nil)
		if err != nil && ctx.Err() != nil {
			draftNotificationsComplete = false
			break
		}
		if err != nil {
			continue
		}
		repo, number := attemptPRParts(candidate.attempt)
		events = append(events, EventDraftPosted{Repo: repo, Number: number, DraftID: candidate.attempt.DraftID, Findings: countPostable(draft.Findings), AttemptID: candidate.attempt.ID})
		mark(candidate.key)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range markKeys {
		m.notified[key] = true
	}
	m.status = status
	if fetchInventory {
		discovery.updating = prsErr != nil || pullsVersion != "" && pullsVersion != discovery.inventory.InventoryVersion
		m.discovery = discovery
		if discovery.err == nil && refreshID == m.rediscovery.RefreshID {
			m.updateRefreshProgress(discovery.inventory)
		}
	} else if m.discovery.inventory.InventoryVersion != status.InventoryVersion {
		m.discovery = discoveryRead{}
	}
	m.refresh.attempts.record(attemptsErr)
	m.refresh.prs.record(prsErr)
	m.refresh.drafts.record(draftsErr)
	if attemptsErr == nil {
		m.attempts = append([]engine.AttemptView(nil), attempts...)
		if !attemptNotificationsReady {
			m.attemptNotificationsReady = true
		}
	}
	if prsErr == nil {
		m.prs = append([]engine.PRView(nil), prs...)
		m.pullsVersion = pullsVersion
	}
	if draftsErr == nil {
		m.drafts = append([]store.DraftSummary(nil), drafts...)
	}
	if attemptsFresh && (!attemptNotificationsReady || (draftsFresh && draftNotificationsComplete)) {
		next := make(map[string]engine.AttemptView, len(attempts))
		for _, attempt := range attempts {
			if attempt.DraftID != "" && publishing[attempt.DraftID] {
				if prev, ok := draftNotificationAttempts[attempt.ID]; ok {
					next[attempt.ID] = prev
				}
				continue
			}
			next[attempt.ID] = attempt
		}
		m.draftNotificationAttempts = next
	}
	if fetchConfig && m.cfgGen == cfgGen {
		m.applyConfigReadLocked(cfgSnap, cfgErr, nil)
		m.effectiveErr = effErr
		if effErr == nil {
			effective := map[string]store.EffectiveSetting{}
			for _, setting := range effSnap.Settings {
				effective[setting.Key] = setting
			}
			m.effectiveSettings = effective
			m.unknownConfigKeys = effSnap.UnknownKeys
			m.configNotices = effSnap.Notices
		}
	}
	// Config and inventory reads can straddle an account switch.
	active, login := m.configSnap.ActiveGitHubUser, m.discovery.inventory.Login
	if fetchInventory && (cfgGen != m.cfgGen || active != "" && login != "" && !strings.EqualFold(active, login)) {
		m.clearDiscoveryLocked()
	}
	if fetchDetails && m.metricsReqSeq == metricsSeq && normalizeUsageRange(m.usageRange) == metricsRange {
		m.applyMetricsReadLocked(metricsRange, metrics, metricsErr)
	}
	if fetchPerf {
		m.refresh.perf.record(perfErr)
		if perfErr == nil {
			m.perf = perfSnap
		}
	}
	if fetchLive {
		if isNotFoundAPIError(liveErr) {
			m.liveUnsupported = true
			m.live = api.LiveSnapshot{}
			m.liveFresh.err = nil
		} else {
			m.liveFresh.record(liveErr)
			if liveErr == nil {
				m.liveUnsupported = false
				m.live = liveSnap
			}
		}
	}
	wasOnline := m.online
	m.lastErr = nil
	m.online = true
	m.refresh.startFailed = false
	if m.refresh.startDiscovered {
		m.refresh.starting = false
		m.refresh.startDiscovered = false
	}
	if !wasOnline {
		if draftsFresh && len(m.fullDraftErr) > 0 {
			clear(m.fullDraftErr)
			clear(m.fullDraftErrKeys)
		}
		// A failed per-PR history read must be reachable again after the
		// service returns, even when the revision did not move.
		if len(m.detailAttemptsErr) > 0 {
			clear(m.detailAttemptsErr)
			clear(m.detailAttemptsErrKey)
			clear(m.detailAttemptsErrAt)
		}
		if m.providerStatusesErr != nil {
			m.providerStatusLoaded = false
		}
	}
	if len(m.pendingEvents) > 0 {
		combined := make([]Event, 0, len(m.pendingEvents)+len(events))
		combined = append(combined, m.pendingEvents...)
		combined = append(combined, events...)
		m.pendingEvents = nil
		events = combined
	}
	return events, nil
}

func (m *Model) BeginServiceStart() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refresh.starting {
		return false
	}
	m.refresh.starting = true
	m.refresh.startFailed = false
	return true
}

func (m *Model) FinishServiceStart(err error, attemptedStart bool) {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil && !m.online {
		m.refresh.startDiscovered = true
		return
	}
	m.refresh.starting = false
	m.refresh.startFailed = err != nil && !m.online && attemptedStart
	if err != nil && !m.online && !attemptedStart {
		m.lastErr = err
	}
}

func (m *Model) setOffline(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.online = false
	m.liveUnsupported = false
	m.discovery = discoveryRead{err: err}
	m.rediscovery = api.WatchRefresh{}
	if !errors.Is(err, api.ErrNotRunning) || m.lastErr == nil {
		m.lastErr = err
	}
	if m.refresh.startDiscovered {
		m.refresh.starting = false
		m.refresh.startDiscovered = false
		m.refresh.startFailed = true
	}
}

func (m *Model) Snapshot() (api.Status, []engine.AttemptView, []engine.PRView, []store.DraftSummary, error, bool) {
	status, attempts, prs, drafts, err, online, _ := m.refreshSnapshot()
	return status, attempts, prs, drafts, err, online
}

func (m *Model) refreshSnapshot() (api.Status, []engine.AttemptView, []engine.PRView, []store.DraftSummary, error, bool, refreshState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	refresh := m.refresh
	refresh.attempts = refresh.attempts.withConnectionError(m.lastErr)
	refresh.prs = refresh.prs.withConnectionError(m.lastErr)
	refresh.drafts = refresh.drafts.withConnectionError(m.lastErr)
	refresh.metrics = refresh.metrics.withConnectionError(m.lastErr)
	refresh.perf = refresh.perf.withConnectionError(m.lastErr)
	refresh.config.err = m.configLoadErrorLocked()
	prs := append([]engine.PRView(nil), m.prs...)
	// Retain the last observation for navigation, never a stale decision for actions or counts.
	if refresh.prs.err != nil || m.pullsVersion != "" && m.status.InventoryVersion != "" && m.pullsVersion != m.status.InventoryVersion {
		for i := range prs {
			if prs[i].Current != nil {
				prs[i].Current = &engine.RunStatus{State: "unknown"}
			}
		}
	}
	return m.status, append([]engine.AttemptView(nil), m.attempts...), prs, append([]store.DraftSummary(nil), m.drafts...), m.lastErr, m.online, refresh
}

func prKeyForParts(repo string, number int) string {
	return strings.ToLower(repo) + "#" + fmt.Sprint(number)
}

func (m *Model) publishingDraftIDs(prs []engine.PRView, drafts []store.DraftSummary) map[string]bool {
	ids := make(map[string]bool)
	m.mu.Lock()
	if m.posting != nil {
		ids[m.posting.draftID] = true
	}
	m.mu.Unlock()
	views := make(map[string]engine.PRView, len(prs))
	for _, view := range prs {
		views[prKeyForParts(view.Key.FullName(), view.Key.Number)] = view
		if view.Publishing && view.Last != nil && view.Last.DraftID != "" {
			ids[view.Last.DraftID] = true
		}
	}
	for _, draft := range drafts {
		if draft.Posting {
			ids[draft.ID] = true
			continue
		}
		view, ok := views[prKeyForParts(draft.Owner+"/"+draft.Repo, draft.Number)]
		if !ok || !view.Publishing {
			continue
		}
		if draft.HasPublishIntent || (view.Last != nil && view.Last.DraftID == draft.ID) {
			ids[draft.ID] = true
		}
	}
	return ids
}

func fullDraftVersion(sum store.DraftSummary) string {
	return strings.Join([]string{sum.Status, sum.HeadSHA, sum.PublishIntentID, sum.CreatedAt.String(),
		strconv.FormatBool(sum.Posting), strconv.FormatBool(sum.HasPublishIntent), strconv.FormatInt(sum.PostedReviewID, 10)}, "|")
}

func (m *Model) cachedFullDraft(sum store.DraftSummary) (store.Draft, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fullDrafts == nil {
		return store.Draft{}, false, nil
	}
	version := fullDraftVersion(sum)
	if m.fullDraftKeys[sum.ID] == version {
		if draft, ok := m.fullDrafts[sum.ID]; ok {
			return draft, true, nil
		}
	}
	if m.fullDraftErrKeys[sum.ID] == version {
		return store.Draft{}, false, m.fullDraftErr[sum.ID]
	}
	return store.Draft{}, false, nil
}

func (m *Model) requestFullDraft(sum store.DraftSummary) {
	version := fullDraftVersion(sum)
	m.mu.Lock()
	if m.fullDrafts == nil {
		m.fullDrafts = map[string]store.Draft{}
		m.fullDraftKeys = map[string]string{}
		m.fullDraftErr = map[string]error{}
		m.fullDraftErrKeys = map[string]string{}
		m.fullDraftLoad = map[string]bool{}
	}
	if m.fullDraftKeys[sum.ID] == version {
		if _, ok := m.fullDrafts[sum.ID]; ok {
			m.mu.Unlock()
			return
		}
	}
	if m.fullDraftLoad[sum.ID] {
		m.mu.Unlock()
		return
	}
	m.fullDraftLoad[sum.ID] = true
	delete(m.fullDraftErr, sum.ID)
	delete(m.fullDraftErrKeys, sum.ID)
	m.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
		draft, _, err := m.client.DraftPreview(ctx, sum.ID, nil)
		cancel()
		m.mu.Lock()
		delete(m.fullDraftLoad, sum.ID)
		if err != nil {
			m.fullDraftErr[sum.ID] = err
			m.fullDraftErrKeys[sum.ID] = version
		} else {
			m.fullDrafts[sum.ID] = draft
			m.fullDraftKeys[sum.ID] = version
			delete(m.fullDraftErr, sum.ID)
			delete(m.fullDraftErrKeys, sum.ID)
		}
		m.mu.Unlock()
		if m.Redraw != nil {
			m.Redraw()
		}
	}()
}

func (m *Model) fullDraftFor(sum store.DraftSummary) (store.Draft, bool, error) {
	draft, loaded, err := m.cachedFullDraft(sum)
	if loaded || err != nil {
		return draft, loaded, err
	}
	m.requestFullDraft(sum)
	return store.Draft{}, false, nil
}

func actionableDraft(draft store.DraftSummary, publishing map[string]bool) bool {
	return !publishing[draft.ID] && store.NeedsDraftAttention(draft.Status, draft.HasPublishIntent)
}

func (m *Model) TrayState() State {
	status, attempts, prs, drafts, _, online := m.Snapshot()
	if !online {
		return StateOffline
	}
	if health := status.Health; health != nil {
		switch health.Readiness {
		case api.DaemonReady:
		case api.DaemonRecoveryFailed:
			return StateError
		default:
			return StateOffline
		}
	}
	resolved := resolvedDrafts(drafts)
	closed := make(map[state.PRKey]bool)
	for _, view := range prs {
		if relevantError(view, resolved) {
			return StateError
		}
		if closedForInbox(view) {
			closed[view.Key] = true
		}
	}
	publishing := m.publishingDraftIDs(prs, drafts)
	for _, draft := range drafts {
		if actionableDraft(draft, publishing) && !closed[state.NewPRKey(draft.Owner, draft.Repo, draft.Number)] {
			return StatePending
		}
	}
	for _, access := range status.RepoAccess {
		if repoAccessActionable(access) {
			return StatePending
		}
	}
	for _, attempt := range attempts {
		if attemptRunning(attempt) {
			return StateBusy
		}
	}
	for _, view := range prs {
		if view.Running != nil || prQueuedOrRetrying(view) {
			return StateBusy
		}
	}
	if len(publishing) != 0 {
		return StateBusy
	}
	return StateIdle
}

func (m *Model) Tooltip() string {
	status, attempts, prs, drafts, err, online, refresh := m.refreshSnapshot()
	if !online {
		label := refresh.offlineLabel(err)
		tip := "Margo: " + m.Text(label)
		if label == "serviceStartFailed" {
			tip += "\n" + m.Text("serviceStartHelp")
		}
		return tip
	}
	var running, queued int
	for _, attempt := range attempts {
		if attemptRunning(attempt) {
			running++
		}
	}
	for _, view := range prs {
		if prQueuedOrRetrying(view) {
			queued++
		}
	}
	attentionCount := len(attentionItems(m.groupsFor(attempts, prs, drafts), status.RepoAccess))
	var lines []string
	health := status.Health
	if health != nil {
		if label := daemonReadinessLabel(health); label != "" {
			lines = append(lines, m.Text(label))
		}
	}
	lines = append(lines, fmt.Sprintf(m.Text("tipCounts"), running, queued, attentionCount))
	if health != nil {
		lines = append(lines, m.discoveryHealthLabels(health)...)
	}
	if refresh.attempts.err != nil || refresh.prs.err != nil || refresh.drafts.err != nil || refresh.config.err != nil ||
		(m.WindowVisible() && refresh.metrics.err != nil) {
		lines = append(lines, m.Text("refreshDegraded"))
	}
	return strings.Join(lines, "\n")
}

func (m *Model) Select(repo string, number int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.SelectedRepo = strings.ToLower(repo)
	m.SelectedNumber = number
	m.notification = nil
	m.runsPRTarget = nil
}

func (m *Model) Selection() (string, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.SelectedRepo, m.SelectedNumber
}

func (m *Model) SetDropped(draftID, findingID string, dropped bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drops[draftID] == nil {
		m.drops[draftID] = map[string]bool{}
		for _, draft := range m.drafts {
			if draft.ID == draftID {
				for _, id := range draft.RetryDrops {
					m.drops[draftID][id] = true
				}
				break
			}
		}
	}
	if dropped {
		m.drops[draftID][findingID] = true
	} else {
		delete(m.drops[draftID], findingID)
	}
}

func (m *Model) DropList(draftID string) []string {
	m.mu.Lock()
	if m.drops[draftID] == nil {
		m.mu.Unlock()
		return nil
	}
	ids := make([]string, 0, len(m.drops[draftID]))
	for id, dropped := range m.drops[draftID] {
		if dropped {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	sort.Strings(ids)
	return ids
}

func (m *Model) draftDropList(draft store.Draft) []string {
	if drops := m.DropList(draft.ID); drops != nil {
		return drops
	}
	return draft.RetryDrops
}

func (m *Model) summaryDropList(sum store.DraftSummary) []string {
	if drops := m.DropList(sum.ID); drops != nil {
		return drops
	}
	return sum.RetryDrops
}

func (m *Model) postableCountsSummary(sum store.DraftSummary) (kept, total int) {
	total = sum.PostableCount
	kept = total - len(dropSet(m.summaryDropList(sum)))
	if kept < 0 {
		kept = 0
	}
	return kept, total
}

func (m *Model) IsExpanded(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.expanded[id]
}

func (m *Model) SetExpanded(id string, open bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key, ok := strings.CutPrefix(id, "inventory:"); ok {
		if open {
			m.selectRepoLocked(key)
		} else if key == m.repoSelection {
			m.selectRepoLocked("")
		}
		return
	}
	if m.expanded == nil {
		m.expanded = make(map[string]bool)
	}
	m.expanded[id] = open
}

func (m *Model) beginAction() {
	m.mu.Lock()
	m.actionErr = nil
	m.mu.Unlock()
}

func (m *Model) record(err error) error {
	if err != nil {
		m.mu.Lock()
		m.actionErr = err
		m.mu.Unlock()
	}
	return err
}

func (m *Model) ActionError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.actionErr
}

func (m *Model) Enqueue(ctx context.Context, repo string, number int, intensity string) error {
	m.beginAction()
	_, _, err := m.client.RequestReview(ctx, repo+"#"+fmt.Sprint(number), state.ReviewParams{Intensity: intensity}, "tray")
	return m.record(err)
}

func retryReviewParams(attempt engine.AttemptView) state.ReviewParams {
	if attempt.Params == nil {
		return state.ReviewParams{}
	}
	params := *attempt.Params
	// Like CLI retry without --fresh, let the interrupted work resume.
	params.Fresh = false
	return params
}

func (m *Model) Retry(ctx context.Context, repo string, number int, expectedID string) error {
	return m.retryFailedReview(ctx, repo, number, expectedID, false)
}

func (m *Model) runRetryWithCurrentSettings(repo string, number int, expectedID string) {
	m.Run(func(ctx context.Context) error {
		return m.retryFailedReview(ctx, repo, number, expectedID, true)
	})
}

func (m *Model) retryFailedReview(ctx context.Context, repo string, number int, expectedID string, currentSettings bool) error {
	m.beginAction()
	prs, err := m.client.PRs(ctx)
	if err != nil {
		return m.record(err)
	}
	for _, view := range prs {
		if !strings.EqualFold(view.Key.FullName(), repo) || view.Key.Number != number {
			continue
		}
		last := view.Last
		if !canRetryPR(view) || (expectedID != "" && last.ID != expectedID) {
			break
		}
		params := state.ReviewParams{}
		if !currentSettings {
			params = retryReviewParams(*last)
		}
		_, _, err := m.client.RequestReview(ctx, view.Key.String(), params, "tray")
		return m.record(err)
	}
	return m.record(errors.New(m.Text("retryNoLongerAvailable")))
}

func (m *Model) Cancel(ctx context.Context, repo string, number int) error {
	m.beginAction()
	return m.record(m.client.CancelReview(ctx, repo+"#"+fmt.Sprint(number)))
}

func (m *Model) DiscardDraft(ctx context.Context, id string) error {
	return m.discardDraft(ctx, id, nil)
}

func (m *Model) finishDraftLocked(id string) {
	delete(m.drops, id)
	m.draftGenerations[id]++
	if m.confirmation != nil && m.confirmation.draftID == id {
		m.confirmation = nil
	}
	if m.discardPrompt != nil && m.discardPrompt.draftID == id {
		m.discardPrompt = nil
	}
}

func (m *Model) Pause(ctx context.Context) error {
	m.beginAction()
	return m.record(m.client.Pause(ctx))
}

func (m *Model) Resume(ctx context.Context) error {
	m.beginAction()
	return m.record(m.client.Resume(ctx))
}

func (m *Model) RetryAll(ctx context.Context) error {
	m.beginAction()
	prs, err := m.client.PRs(ctx)
	if err != nil {
		return m.record(err)
	}
	var ids []string
	for _, view := range prs {
		if id := batchRetryAttemptID(view); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return m.previewBatch(ctx, engine.BatchFilter{AttemptIDs: ids})
}
