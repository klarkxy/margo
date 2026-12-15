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

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const (
	PageWorkbench = 0
	PageRepos     = 1
	PageTelemetry = 2
	PageConfig    = 3

	ConfigSubModel   = 0
	ConfigSubReview  = 1
	ConfigSubPolling = 2
	ConfigSubPublish = 3
	ConfigSubUI      = 4

	wbModeInbox = 0
	wbModePRs   = 1
	wbModeJobs  = 2
)

type Client interface {
	WatchRepos(context.Context) (api.WatchInventory, error)
	RefreshWatch(context.Context) (api.WatchRefresh, error)
	PreviewWatch(context.Context, store.Config, string) (api.WatchPreview, error)
	Status(ctx context.Context) (api.Status, error)
	PRs(ctx context.Context) ([]engine.PRView, error)
	Attempts(ctx context.Context, limit int, before string) ([]engine.AttemptView, error)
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
	SaveConfig(ctx context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error)
	Metrics(ctx context.Context) (api.Metrics, error)
	Perf(ctx context.Context) (perf.Snapshot, error)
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

func resolvedDrafts(drafts []store.DraftSummary) map[string]bool {
	resolved := map[string]bool{}
	for _, draft := range drafts {
		if (draft.Status == store.DraftPosted && !draft.HasPublishIntent) || draft.Status == store.DraftDiscarded {
			resolved[draft.ID] = true
		}
	}
	return resolved
}

func attemptRunning(a engine.AttemptView) bool {
	return a.Outcome == ""
}

func attemptDone(a engine.AttemptView) bool {
	return a.Outcome == state.OutcomeSucceeded
}

func attemptError(a engine.AttemptView) bool {
	return a.Outcome == state.OutcomeFailed || a.Outcome == state.OutcomeTimedOut
}

func attemptCanceled(a engine.AttemptView) bool {
	return a.Outcome == state.OutcomeSuperseded || a.Outcome == state.OutcomeStopped || a.Outcome == state.OutcomeInterrupted
}

func attemptHistory(a engine.AttemptView) bool {
	return attemptDone(a) || attemptCanceled(a)
}

func publishFailed(a engine.AttemptView) bool {
	return a.Publish != nil && a.Publish.Status == "failed"
}

func publishPosted(a engine.AttemptView) bool {
	return a.Publish != nil && a.Publish.Status == "posted"
}

func draftOriginFor(attempt engine.AttemptView, summary store.DraftSummary) draftOrigin {
	if publishPosted(attempt) {
		return draftOriginUnknown
	}
	if attempt.Trigger != policy.TriggerWatch {
		return draftOriginManual
	}
	if publishFailed(attempt) {
		return draftOriginAutoFailed
	}
	if summary.Incomplete {
		return draftOriginIncomplete
	}
	return draftOriginNotPosted
}

func (m *Model) draftOriginLabel(origin draftOrigin) string {
	switch origin {
	case draftOriginManual:
		return m.Text("draftOriginManual")
	case draftOriginAutoFailed:
		return m.Text("draftOriginAutoFailed")
	case draftOriginIncomplete:
		return m.Text("draftOriginIncomplete")
	case draftOriginNotPosted:
		return m.Text("draftOriginNotPosted")
	}
	return ""
}

func draftOriginTone(origin draftOrigin) tone {
	switch origin {
	case draftOriginAutoFailed:
		return toneDanger
	case draftOriginIncomplete:
		return toneWarning
	}
	return toneNeutral
}

func prQueued(view engine.PRView) bool {
	return view.Running == nil && (view.Action == policy.ActionRun || (view.Request != nil && view.Reason != policy.ReasonRetryBackoff))
}

func prRetrying(view engine.PRView) bool {
	return view.Running == nil && view.Reason == policy.ReasonRetryBackoff
}

func prCanCancel(view engine.PRView) bool {
	return view.Running != nil || view.Request != nil
}

func prQueuedOrRetrying(view engine.PRView) bool {
	return prQueued(view) || prRetrying(view)
}

func attemptPRParts(a engine.AttemptView) (string, int) {
	key, err := state.ParsePRKey(a.PR)
	if err != nil {
		return "", 0
	}
	return key.FullName(), key.Number
}

func prIsClosed(view engine.PRView) bool {
	return view.State == "closed" || view.Reason == policy.ReasonClosed
}

func verifyingPR(view engine.PRView) bool {
	return view.VerificationPending || view.Reason == policy.ReasonVerificationPending
}

// A closed PR can still carry an uncertain publish receipt. Keep it in All PRs
// for reconciliation, but not in the inbox. Require both lifecycle signals:
// a missing observation, an old error or a stale decision alone is not closure.
func closedForInbox(view engine.PRView) bool {
	return view.State == "closed" && view.Reason == policy.ReasonClosed &&
		!prCanCancel(view) && !prQueuedOrRetrying(view) && !view.Publishing
}

func relevantError(view engine.PRView, resolved map[string]bool) bool {
	if prIsClosed(view) || verifyingPR(view) || view.Last == nil || view.Last.ErrorClass == policy.ErrClassUnverified ||
		view.Running != nil || view.Action == policy.ActionRun || view.Reason == policy.ReasonRetryBackoff {
		return false
	}
	last := view.Last
	if view.Head != "" && !strings.EqualFold(last.Head, view.Head) {
		return false
	}
	if last.FinishedAt.IsZero() || time.Since(last.FinishedAt) >= 7*24*time.Hour {
		return false
	}
	return attemptError(*last) || (publishFailed(*last) && !resolved[last.DraftID])
}

// A failure can need attention without another model run being appropriate.
// Publishing recovery works on the existing draft; a refusal needs its cause fixed.
func canRetryPR(view engine.PRView) bool {
	last := view.Last
	return last != nil && attemptError(*last) && !publishFailed(*last) &&
		last.ErrorClass != policy.ErrClassRefused && !prQueuedOrRetrying(view) && relevantError(view, nil)
}

func canRetryAttempt(attempt engine.AttemptView, view engine.PRView) bool {
	return canRetryPR(view) && view.Last.ID == attempt.ID
}

func reviewedCurrentHead(view engine.PRView) bool {
	return view.Last != nil && view.Head != "" && attemptDone(*view.Last) && strings.EqualFold(view.Last.Head, view.Head)
}

type State int

const (
	StateOffline State = iota
	StateIdle
	StateBusy
	StatePending
	StateError
)

type Badge string

const (
	BadgeNone    Badge = ""
	BadgeRunning Badge = "running"
	BadgeQueued  Badge = "queued"
	BadgePending Badge = "pending"
	BadgeError   Badge = "error"
	BadgeManual  Badge = "manual"
)

type draftOrigin int

const (
	draftOriginUnknown    draftOrigin = iota
	draftOriginManual                 // producing attempt Trigger != policy.TriggerWatch
	draftOriginAutoFailed             // watch, Publish != nil && Status == "failed"
	draftOriginIncomplete             // watch, not failed, summary.Incomplete
	draftOriginNotPosted              // watch, anything else (Publish nil or "skipped" for other reasons)
)

type PRItem struct {
	Repo                string
	Number              int
	Title               string
	Author              string
	HTMLURL             string
	HeadSHA             string
	Eligible            bool
	Tracked             bool
	ReviewedCurrentHead bool
	Badge               Badge
	Attempts            []engine.AttemptView
	View                engine.PRView
	Summary             store.DraftSummary
	Draft               store.Draft
	HasDraft            bool
	DraftOrigin         draftOrigin
	HasFullDraft        bool
	PendingDrafts       []store.DraftSummary
	publishingDrafts    []store.DraftSummary
}

func (item PRItem) hasDraftWork() bool {
	return item.HasDraft || len(item.PendingDrafts) != 0
}

func (item PRItem) hasCurrentHeadDraftWork() bool {
	if item.HeadSHA == "" {
		return item.hasDraftWork() || len(item.publishingDrafts) != 0
	}
	if item.HasDraft && strings.EqualFold(item.Summary.HeadSHA, item.HeadSHA) {
		return true
	}
	return item.hasPublishWorkAt(item.HeadSHA)
}

func (item PRItem) hasPublishWorkAt(head string) bool {
	for _, drafts := range [][]store.DraftSummary{item.PendingDrafts, item.publishingDrafts} {
		for _, draft := range drafts {
			if strings.EqualFold(draft.HeadSHA, head) {
				return true
			}
		}
	}
	return false
}

func (item PRItem) canRerunDraft() bool {
	if prIsClosed(item.View) || verifyingPR(item.View) {
		return false
	}
	if item.HeadSHA == "" {
		return len(item.PendingDrafts) == 0 && len(item.publishingDrafts) == 0
	}
	return !item.hasPublishWorkAt(item.HeadSHA)
}

type RepoGroup struct {
	Repo  string
	Items []PRItem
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
	configSnap       api.ConfigSnapshot
	configReady      bool
	configRepair     bool
	cfgGen           uint64
	cfgSaveSeq       uint64
	cfgSaveInFlight  int
	cfgReloads       int
	stopAutoPostBusy bool
	stopAutoPostErr  error
	cfgFormGen       uint64
	cfgSaveFormGen   uint64
	cfgSaveTip       string
	pendingCfg       *pendingConfig
	metrics          api.Metrics
	perf             perf.Snapshot
	lastErr          error
	actionErr        error
	online           bool
	windowVisible    bool

	configConnectionErr error
	effectiveSettings   map[string]store.EffectiveSetting
	unknownConfigKeys   []store.UnknownKey
	effectiveErr        error

	refresh                   refreshState
	notified                  map[notifyKey]bool
	attemptNotificationsReady bool
	draftNotificationAttempts map[string]engine.AttemptView

	setup firstRunState

	SelectedRepo   string
	SelectedNumber int
	notification   *notificationDetail
	drops          map[string]map[string]bool
	expanded       map[string]bool

	repoTab           int
	modelTab          int
	telemetryTab      int
	lastSettingsSub   int
	historyDraft      string
	selectedAttempt   string
	activePage        int
	cfgSubPage        int
	themeMode         int
	sidebarWidth      float32
	searchQuery       string
	repoQuery         string
	inventoryFilter   int
	removeRepo        *store.RepoConfig
	repoShortcutQuery bool
	filterTab         int
	wbMode            int
	queueFilter       int
	compactDetail     bool
	dismissedReceipt  string
	enqueueSuccess    string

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
	customProvOpen         bool
	providerAddAdvanced    bool
	providerAddTemplate    string
	providerAddingName     string // guarded by mu
	providerDetailAdvanced bool
	providerDetailTarget   store.ProviderConfig
	providerKeyGeneration  uint64
	customLabelOpen        bool
	advRepoRulesOpen       bool
	poolAddOpen            bool
	routeAddOpen           bool
	routeEditing           map[string]bool
	routeMove              routeReorder
	prPreview              prPreviewPicker
	runPreviewRepo         string
	runPreviewAuthor       string
	runPreviewRoleIdx      int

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
	openRepoPath      string // Visible without an edit; never a draft or auto-post blocker.
	editingRepoPaths  map[string]bool
	cfgActiveFields   map[string]*cfgFieldEdit
	cfgDiscardPressed bool
	confirmReload     bool
	executionOpen     bool
	changesOpen       bool
	focusConfigKey    string
	advReviewOpen     bool
	advPollingOpen    bool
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

	OnEvents          func([]Event)
	OnThemeChange     func(int)
	OpenPath          func(string) error
	PickRepoDirectory func(string) (string, error)
	folderResult      <-chan folderSelection
	pendingEvents     []Event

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
		editingRepoPaths:          map[string]bool{},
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
		modelProbeResults:         map[string][]store.DoctorResult{},
		modelProbeSelected:        map[string]string{},
		modelProbeErrs:            map[string]error{},
		modelProbeRunning:         map[string]bool{},
		probeDetailsOpen:          map[string]bool{},
		routeEditing:              map[string]bool{},
		expanded:                  map[string]bool{},
		activePage:                PageWorkbench,
		cfgSubPage:                ConfigSubModel,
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
	m.mu.Unlock()
	var attempts []engine.AttemptView
	var prs []engine.PRView
	var pullsVersion string
	var drafts []store.DraftSummary
	var cfgSnap api.ConfigSnapshot
	var metrics api.Metrics
	var perfSnap perf.Snapshot
	var effSnap api.EffectiveConfig
	var attemptsErr, prsErr, draftsErr, cfgErr, metricsErr, perfErr, effErr error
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
			metrics, metricsErr = refreshRead(ctx, m.client.Metrics)
		})
	}
	if fetchPerf {
		reads.Go(func() {
			perfSnap, perfErr = refreshRead(ctx, m.client.Perf)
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
			if attemptError(attempt) && attempt.ErrorClass != policy.ErrClassUnverified &&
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
		}
	}
	if fetchDetails {
		m.refresh.metrics.record(metricsErr)
		if metricsErr == nil {
			m.metrics = metrics
		}
	}
	if fetchPerf {
		m.refresh.perf.record(perfErr)
		if perfErr == nil {
			m.perf = perfSnap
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
	return m.status, append([]engine.AttemptView(nil), m.attempts...), append([]engine.PRView(nil), m.prs...), append([]store.DraftSummary(nil), m.drafts...), m.lastErr, m.online, refresh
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

func (m *Model) Groups() []RepoGroup {
	_, attempts, prs, drafts, _, _ := m.Snapshot()
	return m.groupsFor(attempts, prs, drafts)
}

func (m *Model) groupsFor(attempts []engine.AttemptView, prs []engine.PRView, drafts []store.DraftSummary) []RepoGroup {
	resolved := resolvedDrafts(drafts)
	items := map[string]*PRItem{}
	ensure := func(repo string, number int) *PRItem {
		k := prKeyForParts(repo, number)
		if items[k] == nil {
			items[k] = &PRItem{Repo: strings.ToLower(repo), Number: number, Eligible: true}
		}
		return items[k]
	}
	for _, view := range prs {
		item := ensure(view.Key.FullName(), view.Key.Number)
		item.Title = view.Title
		item.Author = view.Author
		item.HTMLURL = view.HTMLURL
		item.HeadSHA = view.Head
		item.Eligible = view.Eligible
		item.Tracked = view.Tracked
		item.View = view
		item.ReviewedCurrentHead = reviewedCurrentHead(view)
	}
	publishing := m.publishingDraftIDs(prs, drafts)
	for _, draft := range drafts {
		if publishing[draft.ID] {
			item := ensure(draft.Owner+"/"+draft.Repo, draft.Number)
			item.publishingDrafts = append(item.publishingDrafts, draft)
			continue
		}
		if draft.Status == store.DraftPosted && !draft.HasPublishIntent {
			if item := items[prKeyForParts(draft.Owner+"/"+draft.Repo, draft.Number)]; item != nil && item.HeadSHA != "" && strings.EqualFold(draft.HeadSHA, item.HeadSHA) {
				item.ReviewedCurrentHead = true
			}
			continue
		}
		if !actionableDraft(draft, publishing) {
			continue
		}
		item := ensure(draft.Owner+"/"+draft.Repo, draft.Number)
		if draft.HasPublishIntent {
			item.PendingDrafts = append(item.PendingDrafts, draft)
		} else if !item.HasDraft || draft.CreatedAt.After(item.Summary.CreatedAt) {
			item.Summary = draft
			item.HasDraft = true
		}
		if item.Title == "" {
			item.Title = draft.Title
		}
		if item.HTMLURL == "" {
			item.HTMLURL = draft.HTMLURL
		}
	}
	for _, attempt := range attempts {
		repo, number := attemptPRParts(attempt)
		if repo == "" {
			continue
		}
		if item := items[prKeyForParts(repo, number)]; item != nil {
			item.Attempts = append(item.Attempts, attempt)
		}
	}
	groups := map[string][]PRItem{}
	const maxTrackedHistoryAttempts = 3
	for key, item := range items {
		// Visibility must not promote an observation into tracked work.
		include := item.View.State == "open" || verifyingPR(item.View) || item.View.Running != nil || prQueuedOrRetrying(item.View) || relevantError(item.View, resolved) ||
			item.hasDraftWork() || len(item.publishingDrafts) != 0
		if !include {
			delete(items, key)
			continue
		}
		if item.HasDraft && item.hasPublishWorkAt(item.Summary.HeadSHA) {
			item.Summary = store.DraftSummary{}
			item.HasDraft = false
		}
		if item.HasDraft {
			for _, attempt := range item.Attempts {
				if attempt.DraftID == item.Summary.ID {
					item.DraftOrigin = draftOriginFor(attempt, item.Summary)
					break
				}
			}
		}
		if len(item.Attempts) > maxTrackedHistoryAttempts {
			filtered := item.Attempts[:0]
			historyCount := 0
			for _, attempt := range item.Attempts {
				if attemptHistory(attempt) && !(publishFailed(attempt) && !resolved[attempt.DraftID]) {
					if historyCount >= maxTrackedHistoryAttempts {
						continue
					}
					historyCount++
				}
				filtered = append(filtered, attempt)
			}
			item.Attempts = filtered
		}
		item.Badge = badgeFor(*item, resolved)
		groups[item.Repo] = append(groups[item.Repo], *item)
	}
	out := make([]RepoGroup, 0, len(groups))
	for repo, list := range groups {
		sort.Slice(list, func(i, j int) bool {
			ri, rj := badgeRank(list[i].Badge), badgeRank(list[j].Badge)
			if ri != rj {
				return ri < rj
			}
			return list[i].Number > list[j].Number
		})
		out = append(out, RepoGroup{Repo: repo, Items: list})
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := groupRank(out[i]), groupRank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].Repo < out[j].Repo
	})
	return out
}

func badgeRank(b Badge) int {
	switch b {
	case BadgeError:
		return 0
	case BadgePending:
		return 1
	case BadgeRunning:
		return 2
	case BadgeQueued:
		return 3
	case BadgeManual:
		return 4
	}
	return 5
}

func groupRank(g RepoGroup) int {
	best := 99
	for _, item := range g.Items {
		if r := badgeRank(item.Badge); r < best {
			best = r
		}
	}
	return best
}

func badgeFor(item PRItem, resolved map[string]bool) Badge {
	if relevantError(item.View, resolved) {
		return BadgeError
	}
	if item.hasDraftWork() {
		return BadgePending
	}
	if len(item.publishingDrafts) != 0 || item.View.Running != nil {
		return BadgeRunning
	}
	if prQueuedOrRetrying(item.View) {
		return BadgeQueued
	}
	if !item.Eligible && !prIsClosed(item.View) && !verifyingPR(item.View) {
		return BadgeManual
	}
	return BadgeNone
}

func (m *Model) Select(repo string, number int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.SelectedRepo = strings.ToLower(repo)
	m.SelectedNumber = number
	m.notification = nil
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
		_, _, err := m.client.RequestReview(ctx, view.Key.String(), retryReviewParams(*last), "tray")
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
	var errs []error
	for _, view := range prs {
		if !canRetryPR(view) {
			continue
		}
		if _, _, err := m.client.RequestReview(ctx, view.Key.String(), retryReviewParams(*view.Last), "tray"); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", view.Key.String(), err))
		}
	}
	return m.record(errors.Join(errs...))
}
