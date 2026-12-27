// Package tray is the Margo desktop window: a thin client of the local
// service API, built with mygo's native UI toolkit.
//
// Threading model: every field under "main-thread state" is read and written
// only while the view builds (on the UI thread). Background goroutines never
// touch it directly; they hand closures to post, which the next frame runs
// before building. The refresh goroutine owns its own copy of the last
// snapshot and publishes a fresh immutable *Snapshot through post as well.
package tray

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Client is the subset of the local service API the window uses.
type Client interface {
	Status(ctx context.Context) (api.Status, error)
	Workbench(ctx context.Context) ([]api.WorkbenchPull, string, error)
	Timeline(ctx context.Context, key state.PRKey, before string) (api.Timeline, error)
	Attempts(ctx context.Context, limit int, before string) ([]engine.AttemptView, error)
	DraftReview(ctx context.Context, id string, drop []string) (api.DraftReview, error)
	TestRules(ctx context.Context, in api.RuleTest) ([]store.EffectiveSetting, error)
	BatchRetryProgress(ctx context.Context, id string) (engine.BatchProgress, error)
	StopBatchRetry(ctx context.Context, id string) (engine.BatchProgress, error)
	PRAttempts(ctx context.Context, key state.PRKey, limit int) ([]engine.AttemptView, error)
	Attempt(ctx context.Context, id string) (engine.AttemptView, error)
	RequestReview(ctx context.Context, pr string, params state.ReviewParams, via string) (state.PRKey, string, error)
	RetryReview(ctx context.Context, pr string, params state.ReviewParams, target engine.ReviewTarget) (state.PRKey, string, error)
	CancelReviewTarget(ctx context.Context, pr string, target engine.ReviewTarget) error
	PreviewBatchRetry(ctx context.Context, filter engine.BatchFilter) (engine.BatchPreview, error)
	CommitBatchRetry(ctx context.Context, commit engine.BatchCommit) (engine.BatchProgress, error)
	Drafts(ctx context.Context) ([]store.DraftSummary, error)
	DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error)
	PostDraftAs(ctx context.Context, id string, drop []string, login, head string) (runner.PostResult, error)
	PostDraftConfirmed(ctx context.Context, id string, drop []string, login, head, digest string) (runner.PostResult, error)
	TakeOverDraft(ctx context.Context, id, head, login string) error
	ReconcileDraftAs(ctx context.Context, id, intentID, login string) (runner.PostResult, error)
	DiscardDraft(ctx context.Context, id string) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	WatchRepos(ctx context.Context) (api.WatchInventory, error)
	RefreshWatch(ctx context.Context) (api.WatchRefresh, error)
	AcceptRepoInvitationAs(ctx context.Context, repo, login string) (api.AcceptInvitationResult, error)
	PreviewWatch(ctx context.Context, cfg store.Config, revision string) (api.WatchPreview, error)
	Config(ctx context.Context) (api.ConfigSnapshot, error)
	ConfigEffective(ctx context.Context) (api.EffectiveConfig, error)
	SaveConfig(ctx context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error)
	GitHubAuth(ctx context.Context, verify, discoverGH bool) (api.GitHubAuthStatus, error)
	ImportDefaultGitHub(ctx context.Context, login string) (api.GitHubAuthStatus, error)
	LoginGitHubToken(ctx context.Context, token string) (api.GitHubAuthStatus, error)
	StartGitHubWebLogin(ctx context.Context) (api.GitHubAuthStatus, error)
	CancelGitHubWebLogin(ctx context.Context, sessionID string) (api.GitHubAuthStatus, error)
	SelectGitHubAccount(ctx context.Context, login string) (api.GitHubAuthStatus, error)
	DeleteGitHubAccount(ctx context.Context, login string) (api.GitHubAuthStatus, error)
	Metrics(ctx context.Context) (api.Metrics, error)
	MetricsRange(ctx context.Context, window string) (api.Metrics, error)
	Perf(ctx context.Context) (perf.Snapshot, error)
	Live(ctx context.Context) (api.LiveSnapshot, error)
	StreamWorker(context.Context, string, func(review.LiveStreamPacket)) error
	Providers(ctx context.Context) ([]api.ProviderStatus, error)
	SetProviderKey(ctx context.Context, name, key string) (api.ProviderStatus, error)
	DeleteProviderKey(ctx context.Context, name string) (api.ProviderStatus, error)
	ProviderModels(ctx context.Context, name string, refresh bool) ([]llm.ProviderModel, error)
	ProbeProvider(ctx context.Context, name, model string) ([]store.DoctorResult, string, error)
	Assistant(ctx context.Context) (assistant.Snapshot, error)
	StreamAssistant(ctx context.Context, onEvent func(assistant.StreamEvent)) error
	SendAssistantMessage(ctx context.Context, text, model string) (assistant.Snapshot, error)
	ConfirmAssistantAction(ctx context.Context, id string, approved bool) (assistant.Snapshot, error)
	StopAssistant(ctx context.Context) (assistant.Snapshot, error)
	ClearAssistant(ctx context.Context) (assistant.Snapshot, error)
	SetAssistantModel(ctx context.Context, model string) (assistant.Snapshot, error)
}

var _ Client = (*api.Client)(nil)

// Page is a top-level destination of the sidebar.
type Page string

const (
	PagePRs       Page = "/prs"
	PageAssistant Page = "/assistant"
	PageHistory   Page = "/history"
	PageRepos     Page = "/repos"
	PageUsage     Page = "/usage"
	PageSettings  Page = "/settings"
)

const actionTimeout = 30 * time.Second

// App is the whole window: data snapshot, page state and actions.
type App struct {
	client Client

	// Host hooks. All optional.
	Redraw       func()             // ask the window for a frame
	Wake         func()             // ask the poller to refresh now
	StartService func()             // discover or start the background service
	OpenPath     func(string) error // open a local folder or file
	OpenURL      func(string) error

	mu              sync.Mutex
	pending         []func()
	lastWasSnapshot bool
	visible         bool
	workerFeed      *workerFeed
	lang            string
	uiLang          string
	notifyOn        bool
	summary         traySummary
	hints           fetchHints
	reload          reloadFlags
	starting        bool
	startErr        bool

	refreshMu sync.Mutex
	last      *Snapshot // protected by mu, also invalidated by account actions
	notify    notifyTracker
	prefs     prefsBinding

	// Main-thread state.
	targetEpoch uint64
	frameHints  fetchHints

	snap      *Snapshot
	page      string
	exiting   bool
	theme     int // 0 system, 1 light, 2 dark
	busy      map[string]bool
	toasts    []string
	prs       prsPage
	assistant assistantPage
	repos     reposPage
	usage     usagePage
	settings  settingsPage
	models    modelsState
	setup     setupPage
	cfg       configDraft

	dismissedBatches batchDismissals
	resumeBatches    engine.BatchIndex
}

// NewApp creates the window state for a service client.
func NewApp(client Client) *App {
	a := &App{
		client: client,
		lang:   "zh",
		snap:   &Snapshot{},
		page:   string(PagePRs),
		busy:   map[string]bool{},
	}
	a.hints.page = PagePRs
	a.hints.metricsRange = api.MetricsRangeToday
	a.usage.rangeIdx = 0
	return a
}

// post queues fn to run on the UI thread before the next frame builds.
func (a *App) post(fn func()) {
	a.mu.Lock()
	a.pending = append(a.pending, fn)
	a.lastWasSnapshot = false
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) requestRedraw() {
	if a.Redraw != nil {
		a.Redraw()
	}
}

func (a *App) wake() {
	if a.Wake != nil {
		a.Wake()
	}
}

// drain runs the queued closures on the UI thread.
func (a *App) drain() {
	a.mu.Lock()
	queued := a.pending
	a.pending = nil
	a.lastWasSnapshot = false
	a.mu.Unlock()
	for _, fn := range queued {
		fn()
	}
}

// do runs an action off the UI thread. The key marks the action busy while
// it runs so the button that started it can be disabled; done runs on the UI
// thread with the action's error. A successful action also refreshes data.
func (a *App) do(key string, fn func(ctx context.Context) error, done func(err error)) {
	switch key {
	case "pr.action", "invitation", "scan":
		done = a.accountCallback(done)
	}
	a.runAction(key, fn, done, true)
}

// query loads one panel without starting another poll on every response.
func (a *App) query(key string, fn func(context.Context) error, done func(error)) {
	switch key {
	case "history", "batch", "batch.index", "pr.preview", "config.preview", "rule.preview", "rule.test":
		done = a.accountCallback(done)
	}
	a.runAction(key, fn, done, false)
}

// Reject obsolete reads even when the new connection uses the same login.
// Completed writes such as config saves and batch receipts reconcile their
// own results. They must not be discarded just because a preview was stale.
func (a *App) accountCallback(done func(error)) func(error) {
	epoch := a.snap.accountEpoch
	return func(err error) {
		if done != nil && epoch == a.snap.accountEpoch && a.currentAccount(epoch) {
			done(err)
		}
	}
}

func (a *App) runAction(key string, fn func(context.Context) error, done func(error), refresh bool) {
	if key != "" {
		if a.busy[key] {
			return
		}
		a.busy[key] = true
	}
	go func() {
		timeout := actionTimeout
		if key == "provider.probe" {
			timeout = 125 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		err := fn(ctx)
		cancel()
		a.post(func() {
			if key != "" {
				delete(a.busy, key)
			}
			if done != nil {
				done(err)
			}
		})
		if refresh {
			a.wake()
		}
	}()
}

// isBusy reports whether the action with this key is running.
func (a *App) isBusy(key string) bool { return a.busy[key] }

// toast shows a short message at the bottom of the window.
func (a *App) toast(msg string) {
	if msg != "" {
		a.toasts = append(a.toasts, msg)
	}
}

// toastErr shows the first line of an error.
func (a *App) toastErr(err error) {
	if err != nil {
		a.toast(a.T("common.failed") + ": " + firstLine(errText(err)))
	}
}

func errText(err error) string {
	var apiErr *api.Error
	if errors.As(err, &apiErr) && apiErr.Message != "" {
		return apiErr.Message
	}
	if errors.Is(err, api.ErrNotRunning) {
		return "service is not running"
	}
	return err.Error()
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	const limit = 240
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit]) + "..."
	}
	return s
}

// SetWindowVisible tells the app whether the window shows, which decides how
// much it fetches.
func (a *App) SetWindowVisible(v bool) {
	a.mu.Lock()
	a.visible = v
	if !v {
		a.closeWorkerLocked()
	}
	a.mu.Unlock()
}

// WindowVisible reports whether the window shows.
func (a *App) WindowVisible() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.visible
}

// Language is the UI language: zh, en or ja.
func (a *App) Language() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lang
}

// Text returns a localized string by key. Safe from any goroutine.
func (a *App) Text(key string) string { return tr(a.Language(), key) }

// NotificationsEnabled reports the local desktop notification preference.
func (a *App) NotificationsEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.notifyOn
}

// SetNotificationsEnabled changes and persists the notification preference.
func (a *App) SetNotificationsEnabled(on bool) {
	a.mu.Lock()
	a.notifyOn = on
	a.mu.Unlock()
	a.prefs.update(func(p *Prefs) { p.Notifications = &on })
	a.requestRedraw()
}

// Paused reports whether watching is paused and whether the service is online.
func (a *App) Paused() (paused, online bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.summary.paused, a.summary.online
}

// Pause stops starting new automatic reviews.
func (a *App) Pause(ctx context.Context) error { return a.client.Pause(ctx) }

// Resume starts automatic reviews again.
func (a *App) Resume(ctx context.Context) error { return a.client.Resume(ctx) }

// Run runs fn in the background and refreshes afterwards.
func (a *App) Run(fn func(ctx context.Context) error) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		err := fn(ctx)
		cancel()
		if err != nil {
			a.post(func() { a.toastErr(err) })
		}
		a.wake()
	}()
}

// BeginServiceStart marks a service start as in progress. It returns false
// when one already runs.
func (a *App) BeginServiceStart() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.starting {
		return false
	}
	a.starting, a.startErr = true, false
	return true
}

// FinishServiceStart records the outcome of a service start.
func (a *App) FinishServiceStart(err error, attemptedStart bool) {
	a.mu.Lock()
	a.starting = false
	a.startErr = err != nil && attemptedStart
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) serviceStartState() (starting, failed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.starting, a.startErr
}

// OpenNotification shows the pull request an event is about.
func (a *App) OpenNotification(event Event) {
	if event == nil {
		return
	}
	repo, number := event.pr()
	if repo == "" || number <= 0 {
		return
	}
	a.post(func() { a.openPR(repo, number) })
}

// openPR navigates to a pull request's detail. UI thread only.
func (a *App) openPR(repo string, number int) {
	a.navigate(PagePRs)
	a.prs.filter = prFilterAll
	a.prs.filterChosen = true
	a.setup.hidden = true
	a.setup.force = false
	a.prs.dialog = reviewDialog{}
	a.prs.manual = manualForm{}
	a.prs.query = ""
	a.prs.selected = prKey(repo, number)
	a.prs.target = a.prs.selected
	a.prs.scrollToSelected = true
}

// navigate switches the sidebar page. UI thread only.
func (a *App) navigate(p Page) {
	a.closeWorkerStream()
	a.invalidateTargets()
	if p == PagePRs {
		a.prs.scope = ""
	}
	a.page = string(p)
}

// View builds the window. It is the window's content function.
func (a *App) View(c *ui.Context) {
	a.drain()
	a.applyTheme(c)
	for _, msg := range a.toasts {
		c.Toast(msg)
	}
	a.toasts = nil
	a.shell(c)
}

func (a *App) HasUnsavedInput() bool {
	return a.cfg.dirty() || a.assistant.input != "" || a.models.provider.secret != "" || a.settings.github.token != "" ||
		a.models.poolOpen || a.models.individualOpen || a.models.provider.edit || a.repos.rule.edit || a.repos.rule.person ||
		a.repos.adding && a.repos.name != "" || a.repos.discovery || a.prs.manual.open && (a.prs.manual.repo != "" || a.prs.manual.number != "")
}

func (a *App) SetExiting(exiting bool) {
	a.exiting = exiting
	if exiting {
		a.closeWorkerStream()
		a.stopAssistantStream()
	}
	a.requestRedraw()
}
