package tray

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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

func relevantError(view engine.PRView, resolved map[string]bool) bool {
	if view.Last == nil || view.Running != nil || view.Action == policy.ActionRun || view.Reason == policy.ReasonRetryBackoff {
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

func canRetryAttempt(attempt engine.AttemptView, view engine.PRView, resolved map[string]bool) bool {
	return attemptError(attempt) && relevantError(view, resolved) && view.Last != nil && view.Last.ID == attempt.ID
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
	recovery    bool
	recovered   bool
	explicit    bool
	saved       bool
	matchesSave bool
	editRev     uint64
}

type cfgFieldEdit struct {
	key         string
	start       string
	value       *string
	commit      func()
	dirtyBefore bool
	seen        bool
}

type autoPostConfirmation struct {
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

	SelectedRepo   string
	SelectedNumber int
	notification   *notificationDetail
	drops          map[string]map[string]bool
	expanded       map[string]bool

	activePage   int
	cfgSubPage   int
	themeMode    int
	sidebarWidth float32
	searchQuery  string
	filterTab    int
	wbMode       int
	queueFilter  int

	enqueuePR           string
	enqueueModel        string
	enqueueEffort       string
	enqueueFull         bool
	enqueueAdvOpen      bool
	enqueueModeIdx      int
	enqueueIntensityIdx int
	rerunIntensityIdx   int
	selectedEnqRepo     string
	manualRepoOpen      bool
	customProvOpen      bool
	providerAddAdvanced bool
	customLabelOpen     bool
	advRepoRulesOpen    bool
	doctorOpen          bool
	poolAddOpen         bool
	routeAddOpen        bool
	routeEditing        map[string]bool

	cfgFormInit       bool
	cfgDirty          bool
	cfgEditRev        uint64
	cfgSavedKey       string
	providerAddDone   bool
	cfgBase           store.Config
	cfgRevision       string
	cfgRecovery       bool
	cfgForm           configForm
	editingRepoPaths  map[string]bool
	cfgActiveFields   map[string]*cfgFieldEdit
	cfgDiscardPressed bool
	confirmReload     bool
	advTimeoutsOpen   bool
	confirmAutoPost   *autoPostConfirmation

	confirmation       *publishConfirmation
	posting            *publishConfirmation
	draftGenerations   map[string]uint64
	previewGeneration  uint64
	postFeedback       runner.PostResult
	postFeedbackDraft  string
	postFeedbackRepo   string
	postFeedbackNumber int

	OnEvents      func([]Event)
	pendingEvents []Event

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
	providerAddLastName    string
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
		themeMode:                 2,
		sidebarWidth:              350,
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
	fetchConfig := fetchDetails || m.configConnectionErr != nil
	fetchPerf := m.windowVisible && m.activePage == PageTelemetry
	m.mu.Unlock()
	var attempts []engine.AttemptView
	var prs []engine.PRView
	var drafts []store.DraftSummary
	var cfgSnap api.ConfigSnapshot
	var metrics api.Metrics
	var perfSnap perf.Snapshot
	var effSnap api.EffectiveConfig
	var attemptsErr, prsErr, draftsErr, cfgErr, metricsErr, perfErr, effErr error
	var reads sync.WaitGroup
	reads.Go(func() {
		attempts, attemptsErr = refreshRead(ctx, func(ctx context.Context) ([]engine.AttemptView, error) {
			return m.client.Attempts(ctx, 200, "")
		})
	})
	reads.Go(func() {
		prs, prsErr = refreshRead(ctx, m.client.PRs)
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
			if attemptError(attempt) && (!seen || attemptRunning(old)) && !notified[errorKey] {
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
	return !publishing[draft.ID] && (draft.Status == store.DraftOpen || draft.HasPublishIntent)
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
	for _, view := range prs {
		if relevantError(view, resolved) {
			return StateError
		}
	}
	publishing := m.publishingDraftIDs(prs, drafts)
	for _, draft := range drafts {
		if actionableDraft(draft, publishing) {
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
		trackedOpen := item.View.Tracked && item.View.State == "open"
		include := trackedOpen || item.View.Running != nil || prQueuedOrRetrying(item.View) || relevantError(item.View, resolved) ||
			item.hasDraftWork() || len(item.publishingDrafts) != 0
		if !include {
			delete(items, key)
			continue
		}
		if item.HasDraft && item.hasPublishWorkAt(item.Summary.HeadSHA) {
			item.Summary = store.DraftSummary{}
			item.HasDraft = false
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
	if !item.Eligible {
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

func (m *Model) Retry(ctx context.Context, repo string, number int) error {
	m.beginAction()
	_, _, err := m.client.RequestReview(ctx, repo+"#"+fmt.Sprint(number), state.ReviewParams{}, "tray")
	return m.record(err)
}

func (m *Model) Cancel(ctx context.Context, repo string, number int) error {
	m.beginAction()
	return m.record(m.client.CancelReview(ctx, repo+"#"+fmt.Sprint(number)))
}

func (m *Model) DiscardDraft(ctx context.Context, id string) error {
	if m.isPostingDraft(id) {
		return nil
	}
	m.draftOpMu.Lock()
	defer m.draftOpMu.Unlock()
	m.beginAction()
	if err := m.client.DiscardDraft(ctx, id); err != nil {
		return m.record(err)
	}
	m.mu.Lock()
	m.finishDraftLocked(id)
	m.mu.Unlock()
	return nil
}

func (m *Model) finishDraftLocked(id string) {
	delete(m.drops, id)
	m.draftGenerations[id]++
	if m.confirmation != nil && m.confirmation.draftID == id {
		m.confirmation = nil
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

func (m *Model) hasRelevantErrorPR() bool {
	_, _, prs, drafts, _, _, _ := m.refreshSnapshot()
	resolved := resolvedDrafts(drafts)
	for _, view := range prs {
		if relevantError(view, resolved) {
			return true
		}
	}
	return false
}

func (m *Model) RetryAll(ctx context.Context) error {
	m.beginAction()
	prs, err := m.client.PRs(ctx)
	if err != nil {
		return m.record(err)
	}
	_, _, _, drafts, _, _, _ := m.refreshSnapshot()
	resolved := resolvedDrafts(drafts)
	var errs []error
	for _, view := range prs {
		if !relevantError(view, resolved) {
			continue
		}
		if _, _, err := m.client.RequestReview(ctx, view.Key.String(), state.ReviewParams{}, "tray"); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", view.Key.String(), err))
		}
	}
	return m.record(errors.Join(errs...))
}

func (m *Model) PreparePublish(ctx context.Context, draftID string) error {
	return m.preparePublish(ctx, draftID, "")
}

func (m *Model) preparePublish(ctx context.Context, draftID, intentID string) error {
	return m.publishPreviewAction(draftID, intentID)(ctx)
}

func (m *Model) publishPreviewAction(draftID, intentID string) func(context.Context) error {
	m.mu.Lock()
	m.actionErr = nil
	m.confirmation = nil
	m.previewGeneration++
	generation := m.previewGeneration
	draftGeneration := m.draftGenerations[draftID]
	m.mu.Unlock()
	return func(ctx context.Context) error {
		return m.loadPublishPreview(ctx, draftID, intentID, generation, draftGeneration)
	}
}

func (m *Model) loadPublishPreview(ctx context.Context, draftID, intentID string, generation, draftGeneration uint64) error {
	drop := m.DropList(draftID)
	previewDraft, preview, err := m.client.DraftPreview(ctx, draftID, drop)
	unavailable := errors.New(m.Text("publishClosed"))
	m.mu.Lock()
	defer m.mu.Unlock()
	if generation != m.previewGeneration || draftGeneration != m.draftGenerations[draftID] {
		return nil
	}
	if err != nil {
		m.actionErr = err
		return err
	}
	m.postFeedback.Warnings = nil
	if previewDraft.Posting || (m.posting != nil && m.posting.draftID == draftID) {
		m.actionErr = store.ErrDraftBusy
		return m.actionErr
	}
	if intentID != "" && (previewDraft.PublishIntent == nil || previewDraft.PublishIntent.ID != intentID) {
		m.actionErr = fmt.Errorf("publish intent changed; refresh the draft before trying again")
		return m.actionErr
	}
	effectiveDrops := drop
	if previewDraft.PublishIntent != nil {
		intentID = previewDraft.PublishIntent.ID
		effectiveDrops = previewDraft.PublishIntent.Dropped
	} else if previewDraft.Status != store.DraftOpen || previewDraft.Posted != nil {
		m.actionErr = unavailable
		return m.actionErr
	} else if effectiveDrops == nil {
		effectiveDrops = previewDraft.RetryDrops
	}
	kept, total := postableCounts(previewDraft.Findings, dropSet(effectiveDrops))
	m.confirmation = &publishConfirmation{
		draftID: draftID, intentID: intentID, repo: strings.ToLower(previewDraft.Owner + "/" + previewDraft.Repo),
		number: previewDraft.Number, headSHA: previewDraft.HeadSHA, kept: kept, total: total,
		preview: preview, drops: drop, generation: draftGeneration, posted: previewDraft.Posted,
	}
	return nil
}

func (m *Model) publishState() *publishConfirmation {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.confirmation
}

func (m *Model) publishDialogState() (*publishConfirmation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.posting != nil && !m.posting.canceled {
		return m.posting, true
	}
	return m.confirmation, false
}

func (m *Model) isPostingDraft(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.posting != nil && m.posting.draftID == id
}

func (m *Model) ConfirmState() (bool, string, string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.confirmation == nil {
		return false, "", "", append([]string(nil), m.postFeedback.Warnings...)
	}
	return true, m.confirmation.draftID, m.confirmation.preview, append([]string(nil), m.postFeedback.Warnings...)
}

func (m *Model) WarningsForPR(repo string, number int) []string {
	_, result := m.recentPublishFeedback(repo, number)
	return result.Warnings
}

func (m *Model) recentPublishFeedback(repo string, number int) (string, runner.PostResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.postFeedbackRepo != strings.ToLower(repo) || m.postFeedbackNumber != number {
		return "", runner.PostResult{}
	}
	return m.postFeedbackDraft, m.publishFeedbackLocked(m.postFeedbackDraft, nil)
}

func (m *Model) publishFeedbackForDraft(draft store.DraftSummary) runner.PostResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	var posted *store.PostRecord
	if draft.PostedReviewID != 0 || draft.PostedHTMLURL != "" {
		posted = &store.PostRecord{ReviewID: draft.PostedReviewID, HTMLURL: draft.PostedHTMLURL}
	}
	return m.publishFeedbackLocked(draft.ID, posted)
}

func (m *Model) publishFeedbackLocked(draftID string, posted *store.PostRecord) runner.PostResult {
	var result runner.PostResult
	if draftID != "" && draftID == m.postFeedbackDraft {
		result = m.postFeedback
		result.Warnings = append([]string(nil), result.Warnings...)
	}
	if posted != nil && result.ReviewID == 0 {
		result.ReviewID, result.HTMLURL = posted.ReviewID, posted.HTMLURL
	}
	return result
}

func (m *Model) publishDialogReceipt(confirm *publishConfirmation) (int64, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if confirm == nil || (confirm != m.confirmation && confirm != m.posting) {
		return 0, ""
	}
	result := m.publishFeedbackLocked(confirm.draftID, confirm.posted)
	return result.ReviewID, result.HTMLURL
}

func (m *Model) CancelPublish() {
	confirm, _ := m.publishDialogState()
	m.cancelPublish(confirm)
}

func (m *Model) cancelPublish(confirm *publishConfirmation) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if confirm != nil && m.confirmation == confirm && (m.posting != confirm || confirm.intentID != "") {
		confirm.canceled = true
		m.confirmation = nil
		m.previewGeneration++
	}
}

func (m *Model) ConfirmPublish(ctx context.Context, confirm *publishConfirmation) error {
	m.beginAction()
	if confirm == nil || confirm.draftID == "" {
		return fmt.Errorf("publish was not confirmed")
	}
	m.mu.Lock()
	if confirm.canceled || confirm.used {
		m.mu.Unlock()
		return fmt.Errorf("publish confirmation is no longer available")
	}
	confirm.used = true
	m.mu.Unlock()

	m.draftOpMu.Lock()
	defer m.draftOpMu.Unlock()
	m.mu.Lock()
	if confirm.canceled {
		m.mu.Unlock()
		return fmt.Errorf("publish confirmation was canceled")
	}
	if m.draftGenerations[confirm.draftID] != confirm.generation {
		m.mu.Unlock()
		return fmt.Errorf("draft %s is no longer open", confirm.draftID)
	}
	m.posting = confirm
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
		defer m.Redraw()
	}

	var result runner.PostResult
	var err error
	if confirm.intentID != "" {
		result, err = m.client.ReconcileDraft(ctx, confirm.draftID, confirm.intentID)
	} else {
		result, err = m.client.PostDraft(ctx, confirm.draftID, confirm.drops)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.posting = nil
	if err == nil || result.ReviewID != 0 {
		result.Warnings = append([]string(nil), result.Warnings...)
		m.postFeedback = result
		m.postFeedbackDraft = confirm.draftID
		m.postFeedbackRepo = confirm.repo
		m.postFeedbackNumber = confirm.number
	}
	if err != nil {
		confirm.used = false
		m.actionErr = err
		return err
	}
	m.finishDraftLocked(confirm.draftID)
	return nil
}

type configForm struct {
	Model              string
	EffortIdx          int
	LangIdx            int
	PlanIdx            int
	IntensityIdx       int
	Concurrency        string
	IdleTimeout        string
	Timeout            string
	WatchInterval      string
	WatchWhoIdx        int
	WatchAuthors       string
	WatchOwners        string
	WatchDebounce      string
	WatchTimeout       string
	WatchAutoPost      bool
	WatchWaitForChecks bool
	LimitPerHour       string
	LimitPerDay        string
	LogsKeepDays       string
	LabelApproved      string
	LabelChanges       string
	LabelDecision      string
	LabelReReview      string
	LabelReviewer      string
	Repos              []store.RepoConfig
	Providers          []store.ProviderConfig
	People             []store.PersonConfig
	Models             map[string]store.ModelSettings
	Pools              map[string]store.PoolConfig
	Routes             []store.RouteConfig
	NewRepoName        string
	NewRepoPath        string
	NewRepoWatch       bool
	NewProvName        string
	NewProvProto       string
	NewProvURL         string
	NewProvKeyEnv      string
	NewPersonLogin     string
	NewPersonModel     string
	NewPoolName        string
	NewPoolStrategy    string
	NewPoolMember      string
	NewPoolMembers     []string
	NewRouteName       string
	NewRouteRepos      string
	NewRouteAuthors    string
	NewRouteModel      string
	NewRouteIntensity  string
	NewRouteEffort     string
}

var (
	effortValues     = []string{"", "low", "medium", "high"}
	langValues       = []string{"zh", "ja", "en"}
	planValues       = []string{"survey", "groups"}
	intensityValues  = []string{store.IntensityLight, store.IntensityMedium, store.IntensityHeavy}
	intensityChoices = []string{"", store.IntensityLight, store.IntensityMedium, store.IntensityHeavy}
	whoValues        = []string{"mine", "requested", "all"}
	knownRoles       = []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "NONE"}
)

func intensityChoice(idx int) string {
	return intensityChoices[max(0, min(idx, len(intensityChoices)-1))]
}

func (m *Model) intensityChoiceLabels() []string {
	return []string{m.Text("intensityDefault"), m.Text("intensityLight"), m.Text("intensityMedium"), m.Text("intensityHeavy")}
}

func indexOfStr(list []string, val string) int {
	for i, s := range list {
		if s == val {
			return i
		}
	}
	return 0
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func toggleCSVRole(raw, role string) string {
	list := splitCSV(raw)
	target := strings.ToUpper(strings.TrimSpace(role))
	var next []string
	found := false
	for _, item := range list {
		if strings.EqualFold(item, target) {
			found = true
			continue
		}
		next = append(next, strings.ToUpper(item))
	}
	if !found {
		next = append(next, target)
	}
	return strings.Join(next, ", ")
}

func hasCSVRole(raw, role string) bool {
	for _, item := range splitCSV(raw) {
		if strings.EqualFold(item, role) {
			return true
		}
	}
	return false
}

func newConfigForm(cfg store.Config) configForm {
	authors := cfg.Watch.Authors
	if authors == nil {
		authors = []string{"OWNER", "MEMBER", "COLLABORATOR"}
	}
	f := configForm{
		Model:              cfg.Model,
		EffortIdx:          indexOfStr(effortValues, cfg.Effort),
		LangIdx:            indexOfStr(langValues, cfg.Language),
		PlanIdx:            indexOfStr(planValues, cfg.Plan),
		IntensityIdx:       indexOfStr(intensityValues, cfg.Intensity),
		Concurrency:        intToStr(cfg.Concurrency),
		IdleTimeout:        cfg.IdleTimeout,
		Timeout:            cfg.Timeout,
		WatchInterval:      cfg.Watch.Interval,
		WatchWhoIdx:        indexOfStr(whoValues, cfg.Watch.Who),
		WatchAuthors:       strings.Join(authors, ", "),
		WatchOwners:        strings.Join(cfg.Watch.Owners, ", "),
		WatchDebounce:      cfg.Watch.Debounce,
		WatchTimeout:       cfg.Watch.JobTimeout,
		WatchAutoPost:      cfg.Watch.AutoPost,
		WatchWaitForChecks: cfg.Watch.WaitForChecks == nil || *cfg.Watch.WaitForChecks,
		LimitPerHour:       intToStr(cfg.Watch.Limits.PerHour),
		LimitPerDay:        intToStr(cfg.Watch.Limits.PerDay),
		LogsKeepDays:       intToStr(cfg.Logs.KeepDays),
		LabelApproved:      cfg.Labels.Approved,
		LabelChanges:       cfg.Labels.ChangesRequested,
		LabelDecision:      cfg.Labels.NeedsDecision,
		LabelReReview:      cfg.Labels.ReReview,
		LabelReviewer:      cfg.Labels.Reviewer,
		Repos:              append([]store.RepoConfig(nil), cfg.Repos...),
		Providers:          append([]store.ProviderConfig(nil), cfg.Providers...),
		People:             append([]store.PersonConfig(nil), cfg.People...),
		Pools:              clonePoolsMap(cfg.Pools),
		Routes:             cloneRoutesSlice(cfg.Routes),
		NewRepoWatch:       true,
		NewProvProto:       "openai-responses",
		NewPoolStrategy:    store.PoolStrategyFailover,
	}
	if len(cfg.Models) > 0 {
		f.Models = make(map[string]store.ModelSettings, len(cfg.Models))
		for k, v := range cfg.Models {
			f.Models[k] = v
		}
	}
	return f
}

func intToStr(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func parseOptInt(s, field string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q", field, s)
	}
	return n, nil
}

func (f configForm) toConfig(base store.Config) (store.Config, error) {
	concurrency, err := parseOptInt(f.Concurrency, "concurrency")
	if err != nil {
		return store.Config{}, err
	}
	perHour, err := parseOptInt(f.LimitPerHour, "watch.limits.per_hour")
	if err != nil {
		return store.Config{}, err
	}
	perDay, err := parseOptInt(f.LimitPerDay, "watch.limits.per_day")
	if err != nil {
		return store.Config{}, err
	}
	keepDays, err := parseOptInt(f.LogsKeepDays, "logs.keep_days")
	if err != nil {
		return store.Config{}, err
	}
	authors := splitCSV(f.WatchAuthors)
	if authors == nil {
		authors = []string{}
	}
	owners := splitCSV(f.WatchOwners)

	cfg := base
	cfg.Model = strings.TrimSpace(f.Model)
	cfg.Effort = effortValues[max(0, min(f.EffortIdx, len(effortValues)-1))]
	cfg.Language = langValues[max(0, min(f.LangIdx, len(langValues)-1))]
	cfg.Plan = planValues[max(0, min(f.PlanIdx, len(planValues)-1))]
	cfg.Intensity = intensityValues[max(0, min(f.IntensityIdx, len(intensityValues)-1))]
	cfg.Concurrency = concurrency
	cfg.IdleTimeout = strings.TrimSpace(f.IdleTimeout)
	cfg.Timeout = strings.TrimSpace(f.Timeout)
	if len(f.Models) > 0 {
		cfg.Models = make(map[string]store.ModelSettings, len(f.Models))
		for k, v := range f.Models {
			cfg.Models[k] = v
		}
	} else {
		cfg.Models = nil
	}
	cfg.Pools = clonePoolsMap(f.Pools)
	cfg.Routes = cloneRoutesSlice(f.Routes)
	cfg.Providers = append([]store.ProviderConfig(nil), f.Providers...)
	repos := make([]store.RepoConfig, len(f.Repos))
	for i, r := range f.Repos {
		r.Name = strings.TrimSpace(r.Name)
		r.Path = strings.TrimSpace(r.Path)
		repos[i] = r
	}
	cfg.Repos = repos
	cfg.People = append([]store.PersonConfig(nil), f.People...)
	cfg.Watch.Interval = strings.TrimSpace(f.WatchInterval)
	cfg.Watch.Who = whoValues[max(0, min(f.WatchWhoIdx, len(whoValues)-1))]
	cfg.Watch.Authors = authors
	cfg.Watch.Owners = owners
	cfg.Watch.Debounce = strings.TrimSpace(f.WatchDebounce)
	cfg.Watch.JobTimeout = strings.TrimSpace(f.WatchTimeout)
	cfg.Watch.AutoPost = f.WatchAutoPost
	waitForChecks := f.WatchWaitForChecks
	cfg.Watch.WaitForChecks = &waitForChecks
	cfg.Watch.Limits.PerHour = perHour
	cfg.Watch.Limits.PerDay = perDay
	cfg.Logs.KeepDays = keepDays
	cfg.Labels = store.LabelsConfig{
		Approved:         strings.TrimSpace(f.LabelApproved),
		ChangesRequested: strings.TrimSpace(f.LabelChanges),
		NeedsDecision:    strings.TrimSpace(f.LabelDecision),
		ReReview:         strings.TrimSpace(f.LabelReReview),
		Reviewer:         strings.TrimSpace(f.LabelReviewer),
	}
	return cfg, nil
}

func (m *Model) ConfigAndMetrics() (api.ConfigSnapshot, api.Metrics) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configSnap, m.metrics
}

func (m *Model) metricsLoadState() panelFreshness {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refresh.metrics.withConnectionError(m.lastErr)
}

func (m *Model) metricsSnapshot() (api.Metrics, panelFreshness) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.metrics, m.refresh.metrics.withConnectionError(m.lastErr)
}

func (m *Model) perfSnapshot() (perf.Snapshot, panelFreshness) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.perf, m.refresh.perf.withConnectionError(m.lastErr)
}

func (m *Model) configLoadError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refresh.config.err
}

func (m *Model) configLoadState() (panelFreshness, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	freshness := m.refresh.config
	freshness.err = m.configLoadErrorLocked()
	return freshness, m.configSnap.Path
}

func (m *Model) configLoadErrorLocked() error {
	return m.refresh.config.withConnectionError(m.configConnectionErr).withConnectionError(m.lastErr).err
}

func (m *Model) canRepairConfigLocked(revision string) bool {
	return m.configRepair && m.lastErr == nil && m.configConnectionErr == nil && revision == m.configSnap.Revision
}

func (m *Model) canRepairConfigForm() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfgRecovery && m.canRepairConfigLocked(m.cfgRevision)
}

func (m *Model) ActivePage() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.activePage
}

func (m *Model) SetActivePage(page int) {
	m.mu.Lock()
	m.activePage = max(PageWorkbench, min(PageConfig, page))
	m.mu.Unlock()
}

func (m *Model) ConfigSubPage() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfgSubPage
}

func (m *Model) SetConfigSubPage(sub int) {
	m.mu.Lock()
	m.cfgSubPage = max(ConfigSubModel, min(ConfigSubUI, sub))
	m.mu.Unlock()
}

func (m *Model) WBMode() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wbMode
}

func (m *Model) SetWBMode(mode int) {
	m.mu.Lock()
	m.wbMode = max(0, min(wbModeJobs, mode))
	if m.wbMode == wbModeJobs {
		m.notification = m.notification.prOnly()
	}
	m.mu.Unlock()
}

func (m *Model) JumpToPR(repo string, number int) {
	m.Select(repo, number)
	m.mu.Lock()
	m.activePage = PageWorkbench
	m.wbMode = wbModePRs
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToLimits() {
	m.mu.Lock()
	m.activePage = PageConfig
	m.cfgSubPage = ConfigSubPolling
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToModelSettings() {
	m.mu.Lock()
	m.activePage = PageConfig
	m.cfgSubPage = ConfigSubModel
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToReviewSettings() {
	m.mu.Lock()
	m.activePage = PageConfig
	m.cfgSubPage = ConfigSubReview
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToPublishSettings() {
	m.mu.Lock()
	m.activePage = PageConfig
	m.cfgSubPage = ConfigSubPublish
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) configReadySnapshot() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configReady
}

func (m *Model) configSaveInFlight() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfgSaveInFlight > 0
}

func (m *Model) EnqueueCustom(ctx context.Context, pr, model, effort, intensity string, full bool) error {
	m.beginAction()
	params := state.ReviewParams{
		Model:     strings.TrimSpace(model),
		Effort:    strings.TrimSpace(effort),
		Intensity: intensity,
		Full:      full,
	}
	_, _, err := m.client.RequestReview(ctx, strings.TrimSpace(pr), params, "tray")
	return m.record(err)
}

func (m *Model) syncConfigFormUI() (ready bool, savedKey string) {
	m.mu.Lock()
	ready = m.configReady
	pending := m.pendingCfg
	confirmation := m.confirmAutoPost
	enabling := confirmation != nil && confirmation.enabling
	if enabling && pending != nil && !pending.explicit {
		pending = nil
	} else {
		m.pendingCfg = nil
	}
	enabled := pending != nil && pending.saved && pending.Config.Watch.AutoPost &&
		confirmation != nil && (enabling || confirmation.enableDone && confirmation.enableErr == nil)
	apply := pending != nil && (pending.explicit && pending.editRev == m.cfgEditRev ||
		!pending.explicit && (pending.recovered || !m.cfgFormInit || !m.cfgDirty))
	if apply {
		m.cfgFormGen++
	}
	m.mu.Unlock()

	if pending != nil && (pending.explicit || pending.recovered) {
		m.cfgSavedKey = ""
	}
	if apply || (pending != nil && (pending.saved || pending.matchesSave)) {
		m.cfgBase = pending.Config
		m.cfgRevision = pending.Revision
		if apply || pending.saved {
			m.cfgRecovery = pending.recovery
		}
	}
	if apply {
		prev := m.cfgForm
		hadInit := m.cfgFormInit
		m.cfgForm = newConfigForm(pending.Config)
		if hadInit && (!pending.explicit || pending.saved) {
			m.cfgForm.NewRepoName = prev.NewRepoName
			m.cfgForm.NewRepoPath = prev.NewRepoPath
			m.cfgForm.NewRepoWatch = prev.NewRepoWatch
			m.cfgForm.NewProvName = prev.NewProvName
			m.cfgForm.NewProvProto = prev.NewProvProto
			m.cfgForm.NewProvURL = prev.NewProvURL
			m.cfgForm.NewProvKeyEnv = prev.NewProvKeyEnv
			m.cfgForm.NewPersonLogin = prev.NewPersonLogin
			m.cfgForm.NewPersonModel = prev.NewPersonModel
			m.cfgForm.NewPoolName = prev.NewPoolName
			m.cfgForm.NewPoolStrategy = prev.NewPoolStrategy
			m.cfgForm.NewPoolMember = prev.NewPoolMember
			m.cfgForm.NewPoolMembers = append([]string(nil), prev.NewPoolMembers...)
			m.cfgForm.NewRouteName = prev.NewRouteName
			m.cfgForm.NewRouteRepos = prev.NewRouteRepos
			m.cfgForm.NewRouteAuthors = prev.NewRouteAuthors
			m.cfgForm.NewRouteModel = prev.NewRouteModel
			m.cfgForm.NewRouteIntensity = prev.NewRouteIntensity
			m.cfgForm.NewRouteEffort = prev.NewRouteEffort
		}
		m.cfgFormInit = true
		clear(m.cfgActiveFields)
		if pending.explicit || pending.recovered {
			m.cfgDirty = false
			clear(m.editingRepoPaths)
		}
		if pending.explicit && !pending.saved {
			m.customProvOpen = false
			m.poolAddOpen = false
			m.routeAddOpen = false
			m.providerAddKey = ""
			clear(m.providerKeyEditing)
			clear(m.providerKeyInputs)
			clear(m.routeEditing)
		}
		if pending.saved {
			m.cfgSavedKey = "configSaved"
		}
	} else if enabled {
		m.cfgForm.WatchAutoPost = true
	}
	return ready, m.cfgSavedKey
}

func (m *Model) prepareConfigSave(cfg store.Config, revision string) func(context.Context) error {
	editRev := m.cfgEditRev
	m.cfgSavedKey = ""
	m.mu.Lock()
	m.cfgSaveSeq++
	m.cfgSaveInFlight++
	seq := m.cfgSaveSeq
	formGen := m.cfgFormGen
	if m.pendingCfg != nil && m.pendingCfg.saved {
		m.pendingCfg = nil
	}
	m.mu.Unlock()
	return func(ctx context.Context) error { return m.saveConfig(ctx, cfg, revision, seq, formGen, editRev) }
}

func (m *Model) saveConfig(ctx context.Context, cfg store.Config, revision string, seq, formGen, editRev uint64) error {
	defer func() {
		m.mu.Lock()
		if m.cfgSaveInFlight > 0 {
			m.cfgSaveInFlight--
		}
		m.mu.Unlock()
	}()
	m.cfgOpMu.Lock()
	defer m.cfgOpMu.Unlock()
	m.mu.Lock()
	if seq != m.cfgSaveSeq {
		m.mu.Unlock()
		return nil
	}
	expected := revision
	if m.cfgSaveTip != "" && m.cfgSaveFormGen == formGen {
		expected = m.cfgSaveTip
	}
	m.actionErr = nil
	loadErr := m.configLoadErrorLocked()
	repair := m.canRepairConfigLocked(expected)
	m.mu.Unlock()
	if loadErr != nil && !repair {
		return m.record(loadErr)
	}
	snap, err := m.client.SaveConfig(ctx, cfg, expected)
	if err != nil {
		return m.record(err)
	}
	m.mu.Lock()
	m.cfgGen++
	m.configSnap = snap
	m.configReady = true
	m.configRepair = false
	m.configConnectionErr = nil
	m.refresh.config.record(nil)
	m.cfgSaveFormGen = formGen
	m.cfgSaveTip = snap.Revision
	if seq == m.cfgSaveSeq && formGen == m.cfgFormGen {
		m.pendingCfg = &pendingConfig{ConfigSnapshot: snap, explicit: true, saved: true, editRev: editRev}
	}
	m.mu.Unlock()
	return nil
}

func (m *Model) prepareConfigReload() func(context.Context) error {
	editRev := m.cfgEditRev
	return func(ctx context.Context) error { return m.reloadConfig(ctx, editRev) }
}

func (m *Model) requestConfigReload() func(context.Context) error {
	if m.confirmAutoPost != nil || m.confirmReload {
		return nil
	}
	f := m.cfgForm
	if m.cfgDirty || f.NewRepoName != "" || f.NewRepoPath != "" || (m.cfgFormInit && !f.NewRepoWatch) ||
		f.NewProvName != "" || f.NewProvURL != "" || f.NewProvKeyEnv != "" || (m.cfgFormInit && f.NewProvProto != "" && f.NewProvProto != "openai-responses") ||
		f.NewPersonLogin != "" || f.NewPersonModel != "" {
		m.confirmReload = true
		return nil
	}
	return m.prepareConfigReload()
}

func (m *Model) prepareAutoPostConfirmation() func(context.Context) error {
	if m.confirmReload || m.confirmAutoPost != nil {
		return nil
	}
	identity := &autoPostConfirmation{}
	m.confirmAutoPost = identity
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
		defer cancel()
		login, err := m.client.GitHubIdentity(ctx)
		m.mu.Lock()
		if err == nil {
			identity.login = login
		}
		identity.done = true
		m.mu.Unlock()
		return nil
	}
}

func (m *Model) autoPostState() autoPostConfirmation {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.confirmAutoPost == nil {
		return autoPostConfirmation{}
	}
	return *m.confirmAutoPost
}

func (m *Model) enableAutoPost() {
	state := m.autoPostState()
	if state.login == "" || state.enabling {
		return
	}
	confirmation := m.confirmAutoPost
	var cfg store.Config
	var err error
	switch {
	case m.cfgRecovery:
		err = errors.New(m.Text("cfgAutoPostRecovery"))
	case m.hasIncompleteWatchedRepo():
		err = errors.New(m.Text("cfgAutoPostRepoPath"))
	default:
		cfg, err = m.cfgForm.toConfig(m.cfgBase)
	}
	m.mu.Lock()
	confirmation.enableErr = err
	confirmation.enabling = err == nil
	confirmation.enableDone = false
	m.mu.Unlock()
	if err != nil {
		return
	}

	cfg.Watch.AutoPost = true
	save := m.prepareConfigSave(cfg, m.cfgRevision)
	m.Run(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := save(ctx)
		m.mu.Lock()
		confirmation.enabling = false
		confirmation.enableDone = true
		confirmation.enableErr = err
		m.mu.Unlock()
		return err
	})
}

func (f configForm) watchedRepoNames() []string {
	watch := f.repoWatchConfig()
	var repos []string
	for _, repo := range f.Repos {
		if name := strings.TrimSpace(repo.Name); repo.EffectivelyWatched(watch) && name != "" {
			repos = append(repos, name)
		}
	}
	return repos
}

func (m *Model) reloadConfig(ctx context.Context, editRev uint64) error {
	m.cfgOpMu.Lock()
	defer m.cfgOpMu.Unlock()
	m.beginAction()
	snap, err := m.client.Config(ctx)
	m.mu.Lock()
	m.cfgGen++
	if !m.applyConfigReadLocked(snap, err, &editRev) {
		m.mu.Unlock()
		return m.record(err)
	}
	m.cfgSaveSeq++
	m.cfgSaveTip = ""
	m.mu.Unlock()
	return m.record(err)
}

func isConfigConnectionError(err error) bool {
	var netErr net.Error
	return errors.Is(err, api.ErrNotRunning) || errors.Is(err, context.Canceled) ||
		errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func (m *Model) applyConfigReadLocked(snap api.ConfigSnapshot, err error, reloadRev *uint64) bool {
	if isConfigConnectionError(err) {
		m.configConnectionErr = err
		return false
	}
	repair := err != nil && snap.Revision != ""
	recovered := err == nil && !m.configRepair && m.refresh.config.err != nil
	m.configRepair = repair
	m.configConnectionErr = nil
	m.refresh.config.record(err)
	if err != nil && snap.Revision == "" {
		if snap.Path != "" {
			m.configSnap.Path = snap.Path
		}
		return false
	}
	m.configSnap = snap
	m.configReady = true
	if reloadRev != nil {
		matchesSave := err == nil && m.cfgSaveTip != "" && snap.Revision == m.cfgSaveTip && m.cfgSaveFormGen == m.cfgFormGen
		m.pendingCfg = &pendingConfig{ConfigSnapshot: snap, recovery: repair, explicit: true, matchesSave: matchesSave, editRev: *reloadRev}
	} else if pending := m.pendingCfg; pending == nil || !pending.explicit && (!pending.recovered || err == nil) {
		m.pendingCfg = &pendingConfig{ConfigSnapshot: snap, recovery: repair, recovered: recovered || pending != nil && pending.recovered}
	}
	return true
}

func isPositiveDigits(s string) bool {
	if s == "" {
		return false
	}
	allZero := true
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		if s[i] != '0' {
			allZero = false
		}
	}
	return !allZero
}

func normalizePRRef(raw, defaultRepo string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	if idx := strings.Index(lower, "github.com/"); idx >= 0 {
		rest := s[idx+len("github.com/"):]
		parts := strings.Split(rest, "/")
		if len(parts) >= 4 && strings.EqualFold(parts[2], "pull") {
			numPart := parts[3]
			if q := strings.IndexAny(numPart, "?#"); q >= 0 {
				numPart = numPart[:q]
			}
			if isPositiveDigits(numPart) {
				return parts[0] + "/" + parts[1] + "#" + numPart
			}
		}
	}
	numCandidate := strings.TrimPrefix(s, "#")
	if isPositiveDigits(numCandidate) && strings.TrimSpace(defaultRepo) != "" {
		return strings.TrimSpace(defaultRepo) + "#" + numCandidate
	}
	return s
}

func (m *Model) SetAllDroppedExceptBugs(draftID string, findings []finding.Finding, bugsOnly bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := map[string]bool{}
	if bugsOnly {
		for _, f := range findings {
			if f.Kind != finding.KindBug && f.Kind != finding.KindSecurity {
				next[f.ID] = true
			}
		}
	}
	m.drops[draftID] = next
}

func isPostableKind(k finding.Kind) bool {
	return k == finding.KindBug || k == finding.KindSecurity
}

func (f configForm) repoWatchConfig() store.WatchConfig {
	return store.WatchConfig{Owners: splitCSV(f.WatchOwners)}
}

func (f configForm) repoNeedsPath(repo store.RepoConfig) bool {
	owner, _, _ := strings.Cut(strings.TrimSpace(repo.Name), "/")
	watch := f.repoWatchConfig()
	return repo.EffectiveWatchMode() == store.RepoWatchInclude && strings.TrimSpace(repo.Path) == "" && !watch.HasOwner(owner)
}

func (m *Model) hasIncompleteWatchedRepo() bool {
	for _, r := range m.cfgForm.Repos {
		if r.EffectiveWatchMode() != store.RepoWatchInclude {
			continue
		}
		name := strings.TrimSpace(r.Name)
		if m.editingRepoPaths[strings.ToLower(name)] || m.cfgForm.repoNeedsPath(r) {
			return true
		}
	}
	return false
}

func (m *Model) markConfigEdited() {
	m.cfgEditRev++
	m.cfgDirty = true
	m.cfgSavedKey = ""
}

func (m *Model) autoSaveForm() {
	m.markConfigEdited()
	if m.cfgRecovery || m.hasIncompleteWatchedRepo() {
		return
	}
	m.saveForm()
}

func (m *Model) saveRepoPath(repo store.RepoConfig) {
	if m.cfgForm.repoNeedsPath(repo) {
		return
	}
	delete(m.editingRepoPaths, strings.ToLower(strings.TrimSpace(repo.Name)))
	m.cfgDirty = true
	if !m.hasIncompleteWatchedRepo() {
		m.saveForm()
	}
}

func (m *Model) saveRepoPathByName(name string) {
	for _, repo := range m.cfgForm.Repos {
		if strings.EqualFold(strings.TrimSpace(repo.Name), strings.TrimSpace(name)) {
			m.saveRepoPath(repo)
			return
		}
	}
}

func (m *Model) beginCfgFieldsFrame() {
	m.cfgDiscardPressed = false
	for _, entry := range m.cfgActiveFields {
		entry.seen = false
	}
}

func (m *Model) finishCfgFieldEdit(entry *cfgFieldEdit, value string) {
	if !m.cfgDiscardPressed && !m.confirmReload && m.confirmAutoPost == nil && value != entry.start {
		entry.commit()
		return
	}
	if value == entry.start && !entry.dirtyBefore && !m.hasIncompleteWatchedRepo() && !m.cfgRecovery {
		m.cfgDirty = false
	}
}

func (m *Model) flushUnmountedCfgFields() {
	for key, entry := range m.cfgActiveFields {
		if entry.seen {
			continue
		}
		delete(m.cfgActiveFields, key)
		if entry.value != nil {
			m.finishCfgFieldEdit(entry, *entry.value)
		}
	}
}

func (m *Model) saveForm() {
	if state := m.autoPostState(); state.enabling || state.enableDone && state.enableErr == nil && !m.cfgForm.WatchAutoPost {
		return
	}
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		_ = m.record(err)
		return
	}
	m.cfgDirty = true
	m.Run(m.prepareConfigSave(cfg, m.cfgRevision))
}

func allDisplayRoles(raw string) []string {
	out := make([]string, 0, len(knownRoles)+2)
	seen := map[string]bool{}
	for _, r := range knownRoles {
		up := strings.ToUpper(r)
		seen[up] = true
		out = append(out, up)
	}
	for _, tok := range splitCSV(raw) {
		up := strings.ToUpper(tok)
		if !seen[up] {
			seen[up] = true
			out = append(out, up)
		}
	}
	return out
}

func (m *Model) postableCounts(draft store.Draft) (kept, total int) {
	return postableCounts(draft.Findings, dropSet(m.draftDropList(draft)))
}

func dropSet(ids []string) map[string]bool {
	dropped := make(map[string]bool, len(ids))
	for _, id := range ids {
		dropped[id] = true
	}
	return dropped
}

func postableCounts(findings []finding.Finding, dropped map[string]bool) (kept, total int) {
	for _, f := range findings {
		if !isPostableKind(f.Kind) {
			continue
		}
		total++
		if !dropped[f.ID] {
			kept++
		}
	}
	return kept, total
}

func (m *Model) SetWindowVisible(visible bool) {
	m.mu.Lock()
	m.windowVisible = visible
	m.mu.Unlock()
}

func (m *Model) WindowVisible() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.windowVisible
}

func (m *Model) EffectiveFallback(key, literal string) (value, source string) {
	m.mu.Lock()
	setting, ok := m.effectiveSettings[key]
	err := m.effectiveErr
	m.mu.Unlock()
	if !ok || err != nil {
		return literal, ""
	}
	return setting.Value, setting.Source
}

func (m *Model) UnknownConfigKeys() []store.UnknownKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.UnknownKey(nil), m.unknownConfigKeys...)
}
