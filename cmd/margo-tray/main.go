package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/serve"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	trayapp "github.com/klarkxy/margo/internal/tray"
)

type clientHolder struct {
	mu        sync.RWMutex
	c         *api.Client
	lifecycle sync.Mutex
	child     *api.ServiceProcess
	closing   bool
}

// The tray asks for a pull request's own history through this holder. Keep the
// method set explicit so dropping it fails the build instead of silently
// falling back to the newest page.
var _ interface {
	PRAttempts(context.Context, state.PRKey, int) ([]engine.AttemptView, error)
} = (*clientHolder)(nil)

func (h *clientHolder) set(c *api.Client) { h.mu.Lock(); h.c = c; h.mu.Unlock() }
func (h *clientHolder) get() (*api.Client, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.c == nil {
		return nil, api.ErrNotRunning
	}
	return h.c, nil
}
func (h *clientHolder) Status(ctx context.Context) (api.Status, error) {
	c, e := h.get()
	if e != nil {
		return api.Status{}, e
	}
	return c.Status(ctx)
}
func (h *clientHolder) PRsWithInventory(ctx context.Context) ([]engine.PRView, string, error) {
	c, err := h.get()
	if err != nil {
		return nil, "", err
	}
	return c.PRsWithInventory(ctx)
}
func (h *clientHolder) PRs(ctx context.Context) ([]engine.PRView, error) {
	c, e := h.get()
	if e != nil {
		return nil, e
	}
	return c.PRs(ctx)
}
func (h *clientHolder) Attempts(ctx context.Context, limit int, before string) ([]engine.AttemptView, error) {
	c, e := h.get()
	if e != nil {
		return nil, e
	}
	return c.Attempts(ctx, limit, before)
}

// PRAttempts forwards one pull request's own history. Every tray read goes
// through this holder, so the method must exist here as well as on api.Client.
func (h *clientHolder) PRAttempts(ctx context.Context, key state.PRKey, limit int) ([]engine.AttemptView, error) {
	c, e := h.get()
	if e != nil {
		return nil, e
	}
	return c.PRAttempts(ctx, key, limit)
}

func (h *clientHolder) Attempt(ctx context.Context, id string) (engine.AttemptView, error) {
	c, e := h.get()
	if e != nil {
		return engine.AttemptView{}, e
	}
	return c.Attempt(ctx, id)
}
func (h *clientHolder) PreviewBatchRetry(ctx context.Context, filter engine.BatchFilter) (engine.BatchPreview, error) {
	c, err := h.get()
	if err != nil {
		return engine.BatchPreview{}, err
	}
	return c.PreviewBatchRetry(ctx, filter)
}
func (h *clientHolder) CommitBatchRetry(ctx context.Context, commit engine.BatchCommit) (engine.BatchProgress, error) {
	c, err := h.get()
	if err != nil {
		return engine.BatchProgress{}, err
	}
	return c.CommitBatchRetry(ctx, commit)
}
func (h *clientHolder) ActiveBatchRetries(ctx context.Context) (engine.BatchIndex, error) {
	c, e := h.get()
	if e != nil {
		return engine.BatchIndex{}, e
	}
	return c.ActiveBatchRetries(ctx)
}
func (h *clientHolder) BatchRetryProgress(ctx context.Context, id string) (engine.BatchProgress, error) {
	c, err := h.get()
	if err != nil {
		return engine.BatchProgress{}, err
	}
	return c.BatchRetryProgress(ctx, id)
}
func (h *clientHolder) StopBatchRetry(ctx context.Context, id string) (engine.BatchProgress, error) {
	c, err := h.get()
	if err != nil {
		return engine.BatchProgress{}, err
	}
	return c.StopBatchRetry(ctx, id)
}
func (h *clientHolder) RequestReview(ctx context.Context, pr string, params state.ReviewParams, via string) (state.PRKey, string, error) {
	c, e := h.get()
	if e != nil {
		return state.PRKey{}, "", e
	}
	return c.RequestReview(ctx, pr, params, via)
}
func (h *clientHolder) RetryReview(ctx context.Context, pr string, params state.ReviewParams, target engine.ReviewTarget) (state.PRKey, string, error) {
	c, err := h.get()
	if err != nil {
		return state.PRKey{}, "", err
	}
	return c.RetryReview(ctx, pr, params, target)
}
func (h *clientHolder) CancelReviewTarget(ctx context.Context, pr string, target engine.ReviewTarget) error {
	c, e := h.get()
	if e != nil {
		return e
	}
	return c.CancelReviewTarget(ctx, pr, target)
}
func (h *clientHolder) Drafts(ctx context.Context) ([]store.DraftSummary, error) {
	c, e := h.get()
	if e != nil {
		return nil, e
	}
	return c.DraftsForTray(ctx)
}
func (h *clientHolder) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	c, e := h.get()
	if e != nil {
		return store.Draft{}, "", e
	}
	return c.DraftPreview(ctx, id, drop)
}
func (h *clientHolder) PostDraftAs(ctx context.Context, id string, drop []string, login, head string) (runner.PostResult, error) {
	c, e := h.get()
	if e != nil {
		return runner.PostResult{}, e
	}
	return c.PostDraftAs(ctx, id, drop, login, head)
}
func (h *clientHolder) PostDraftConfirmed(ctx context.Context, id string, drop []string, login, head, digest string) (runner.PostResult, error) {
	c, err := h.get()
	if err != nil {
		return runner.PostResult{}, err
	}
	return c.PostDraftConfirmed(ctx, id, drop, login, head, digest)
}

func (h *clientHolder) TakeOverDraft(ctx context.Context, id, head, login string) error {
	c, err := h.get()
	if err != nil {
		return err
	}
	return c.TakeOverDraft(ctx, id, head, login)
}

func (h *clientHolder) ReconcileDraftAs(ctx context.Context, id, intentID, login string) (runner.PostResult, error) {
	c, e := h.get()
	if e != nil {
		return runner.PostResult{}, e
	}
	return c.ReconcileDraftAs(ctx, id, intentID, login)
}
func (h *clientHolder) DiscardDraft(ctx context.Context, id string) error {
	c, e := h.get()
	if e != nil {
		return e
	}
	return c.DiscardDraft(ctx, id)
}
func (h *clientHolder) Pause(ctx context.Context) error {
	c, e := h.get()
	if e != nil {
		return e
	}
	return c.Pause(ctx)
}
func (h *clientHolder) Resume(ctx context.Context) error {
	c, e := h.get()
	if e != nil {
		return e
	}
	return c.Resume(ctx)
}
func (h *clientHolder) WatchRepos(ctx context.Context) (api.WatchInventory, error) {
	c, err := h.get()
	if err != nil {
		return api.WatchInventory{}, err
	}
	return c.WatchRepos(ctx)
}
func (h *clientHolder) RefreshWatch(ctx context.Context) (api.WatchRefresh, error) {
	c, err := h.get()
	if err != nil {
		return api.WatchRefresh{}, err
	}
	return c.RefreshWatch(ctx)
}
func (h *clientHolder) AcceptRepoInvitationAs(ctx context.Context, repo, login string) (api.AcceptInvitationResult, error) {
	c, err := h.get()
	if err != nil {
		return api.AcceptInvitationResult{}, err
	}
	return c.AcceptRepoInvitationAs(ctx, repo, login)
}
func (h *clientHolder) PreviewWatch(ctx context.Context, cfg store.Config, revision string) (api.WatchPreview, error) {
	c, err := h.get()
	if err != nil {
		return api.WatchPreview{}, err
	}
	return c.PreviewWatch(ctx, cfg, revision)
}
func (h *clientHolder) Config(ctx context.Context) (api.ConfigSnapshot, error) {
	c, e := h.get()
	if e != nil {
		return api.ConfigSnapshot{}, e
	}
	return c.Config(ctx)
}
func (h *clientHolder) ConfigEffective(ctx context.Context) (api.EffectiveConfig, error) {
	c, e := h.get()
	if e != nil {
		return api.EffectiveConfig{}, e
	}
	return c.ConfigEffective(ctx)
}
func (h *clientHolder) GitHubIdentity(ctx context.Context) (string, error) {
	c, e := h.get()
	if e != nil {
		return "", e
	}
	return c.GitHubIdentity(ctx)
}
func (h *clientHolder) GitHubAuth(ctx context.Context, verify, discoverGH bool) (api.GitHubAuthStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.GitHubAuthStatus{}, e
	}
	return c.GitHubAuth(ctx, verify, discoverGH)
}
func (h *clientHolder) ImportDefaultGitHub(ctx context.Context, login string) (api.GitHubAuthStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.GitHubAuthStatus{}, e
	}
	return c.ImportDefaultGitHub(ctx, login)
}
func (h *clientHolder) LoginGitHubToken(ctx context.Context, token string) (api.GitHubAuthStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.GitHubAuthStatus{}, e
	}
	return c.LoginGitHubToken(ctx, token)
}
func (h *clientHolder) StartGitHubWebLogin(ctx context.Context) (api.GitHubAuthStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.GitHubAuthStatus{}, e
	}
	return c.StartGitHubWebLogin(ctx)
}
func (h *clientHolder) CancelGitHubWebLogin(ctx context.Context, sessionID string) (api.GitHubAuthStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.GitHubAuthStatus{}, e
	}
	return c.CancelGitHubWebLogin(ctx, sessionID)
}
func (h *clientHolder) SelectGitHubAccount(ctx context.Context, login string) (api.GitHubAuthStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.GitHubAuthStatus{}, e
	}
	return c.SelectGitHubAccount(ctx, login)
}
func (h *clientHolder) DeleteGitHubAccount(ctx context.Context, login string) (api.GitHubAuthStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.GitHubAuthStatus{}, e
	}
	return c.DeleteGitHubAccount(ctx, login)
}
func (h *clientHolder) RetryProviderKeyCleanup(ctx context.Context, id string) (api.KeyCleanupResult, error) {
	c, err := h.get()
	if err != nil {
		return api.KeyCleanupResult{}, err
	}
	return c.RetryProviderKeyCleanup(ctx, id)
}

func (h *clientHolder) SaveConfig(ctx context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error) {
	c, e := h.get()
	if e != nil {
		return api.ConfigSnapshot{}, e
	}
	return c.SaveConfig(ctx, cfg, revision)
}
func (h *clientHolder) Metrics(ctx context.Context) (api.Metrics, error) {
	c, e := h.get()
	if e != nil {
		return api.Metrics{}, e
	}
	return c.Metrics(ctx)
}

func (h *clientHolder) MetricsRange(ctx context.Context, window string) (api.Metrics, error) {
	c, e := h.get()
	if e != nil {
		return api.Metrics{}, e
	}
	return c.MetricsRange(ctx, window)
}

func (h *clientHolder) Perf(ctx context.Context) (perf.Snapshot, error) {
	c, e := h.get()
	if e != nil {
		return perf.Snapshot{}, e
	}
	return c.Perf(ctx)
}

func (h *clientHolder) Live(ctx context.Context) (api.LiveSnapshot, error) {
	c, e := h.get()
	if e != nil {
		return api.LiveSnapshot{}, e
	}
	return c.Live(ctx)
}

func (h *clientHolder) StreamWorker(ctx context.Context, workerID string, onPacket func(review.LiveStreamPacket)) error {
	c, e := h.get()
	if e != nil {
		return e
	}
	return c.StreamWorker(ctx, workerID, onPacket)
}

func (h *clientHolder) Workbench(ctx context.Context) ([]api.WorkbenchPull, string, error) {
	c, e := h.get()
	if e != nil {
		return nil, "", e
	}
	return c.Workbench(ctx)
}
func (h *clientHolder) PR(ctx context.Context, key state.PRKey) (engine.PRView, error) {
	c, e := h.get()
	if e != nil {
		return engine.PRView{}, e
	}
	return c.PR(ctx, key)
}
func (h *clientHolder) Timeline(ctx context.Context, key state.PRKey, before string) (api.Timeline, error) {
	c, e := h.get()
	if e != nil {
		return api.Timeline{}, e
	}
	return c.Timeline(ctx, key, before)
}
func (h *clientHolder) PRCache(ctx context.Context, key state.PRKey, attemptID string) (api.PRCacheDetail, error) {
	c, err := h.get()
	if err != nil {
		return api.PRCacheDetail{}, err
	}
	return c.PRCache(ctx, key, attemptID)
}
func (h *clientHolder) TestRules(ctx context.Context, in api.RuleTest) ([]store.EffectiveSetting, error) {
	c, e := h.get()
	if e != nil {
		return nil, e
	}
	return c.TestRules(ctx, in)
}

func (h *clientHolder) CompareRules(ctx context.Context, in api.RuleComparison) ([]api.RuleEffect, error) {
	c, err := h.get()
	if err != nil {
		return nil, err
	}
	return c.CompareRules(ctx, in)
}
func (h *clientHolder) DraftReview(ctx context.Context, id string, drop []string) (api.DraftReview, error) {
	c, e := h.get()
	if e != nil {
		return api.DraftReview{}, e
	}
	return c.DraftReview(ctx, id, drop)
}

var _ trayapp.Client = (*clientHolder)(nil)

func (h *clientHolder) Providers(ctx context.Context) ([]api.ProviderStatus, error) {
	c, e := h.get()
	if e != nil {
		return nil, e
	}
	return c.Providers(ctx)
}
func (h *clientHolder) SetProviderKey(ctx context.Context, name, key string) (api.ProviderStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.ProviderStatus{}, e
	}
	return c.SetProviderKey(ctx, name, key)
}
func (h *clientHolder) DeleteProviderKey(ctx context.Context, name string) (api.ProviderStatus, error) {
	c, e := h.get()
	if e != nil {
		return api.ProviderStatus{}, e
	}
	return c.DeleteProviderKey(ctx, name)
}
func (h *clientHolder) ProviderModels(ctx context.Context, name string, refresh bool) ([]llm.ProviderModel, error) {
	c, e := h.get()
	if e != nil {
		return nil, e
	}
	return c.ProviderModels(ctx, name, refresh)
}
func (h *clientHolder) ProbeProvider(ctx context.Context, name, model string) ([]store.DoctorResult, string, error) {
	c, e := h.get()
	if e != nil {
		return nil, "", e
	}
	return c.ProbeProvider(ctx, name, model)
}
func (h *clientHolder) Assistant(ctx context.Context) (assistant.Snapshot, error) {
	c, e := h.get()
	if e != nil {
		return assistant.Snapshot{}, e
	}
	return c.Assistant(ctx)
}
func (h *clientHolder) StreamAssistant(ctx context.Context, onEvent func(assistant.StreamEvent)) error {
	c, e := h.get()
	if e != nil {
		return e
	}
	return c.StreamAssistant(ctx, onEvent)
}
func (h *clientHolder) ComposeAssistant(ctx context.Context, in assistant.ComposeRequest) (assistant.Snapshot, error) {
	c, e := h.get()
	if e != nil {
		return assistant.Snapshot{}, e
	}
	return c.ComposeAssistant(ctx, in)
}

func (h *clientHolder) ResolveAssistantProposal(ctx context.Context, in assistant.ProposalDecision) (assistant.ProposalResult, error) {
	c, err := h.get()
	if err != nil {
		return assistant.ProposalResult{}, err
	}
	return c.ResolveAssistantProposal(ctx, in)
}
func (h *clientHolder) ConfirmAssistantAction(ctx context.Context, id string, approved bool) (assistant.Snapshot, error) {
	c, e := h.get()
	if e != nil {
		return assistant.Snapshot{}, e
	}
	return c.ConfirmAssistantAction(ctx, id, approved)
}
func (h *clientHolder) StopAssistant(ctx context.Context) (assistant.Snapshot, error) {
	c, e := h.get()
	if e != nil {
		return assistant.Snapshot{}, e
	}
	return c.StopAssistant(ctx)
}
func (h *clientHolder) ClearAssistant(ctx context.Context) (assistant.Snapshot, error) {
	c, e := h.get()
	if e != nil {
		return assistant.Snapshot{}, e
	}
	return c.ClearAssistant(ctx)
}
func (h *clientHolder) SetAssistantModel(ctx context.Context, model string) (assistant.Snapshot, error) {
	c, e := h.get()
	if e != nil {
		return assistant.Snapshot{}, e
	}
	return c.SetAssistantModel(ctx, model)
}

func (h *clientHolder) discoverOrStart(ctx context.Context) (bool, error) {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.closing || ctx.Err() != nil {
		return false, context.Canceled
	}
	client, err := api.DiscoverContext(ctx)
	if err == nil {
		h.set(client)
		return false, nil
	}
	if !errors.Is(err, api.ErrNotRunning) {
		return false, err
	}
	exe, exeErr := os.Executable()
	if exeErr != nil {
		return true, exeErr
	}
	if !h.child.Running() {
		h.child, err = api.StartTrayService(exe)
		if err != nil {
			return true, err
		}
	}
	return true, h.connectChild(ctx)
}

func (h *clientHolder) connectChild(ctx context.Context) error {
	for {
		client, err := api.DiscoverContext(ctx)
		if err == nil {
			h.set(client)
			return nil
		}
		if !h.child.Running() || !errors.Is(err, api.ErrNotRunning) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func pollRefresh(ctx context.Context, refresh func(context.Context) ([]trayapp.Event, error), rediscover func(context.Context) error) []trayapp.Event {
	events, err := refresh(ctx)
	if err != nil && ctx.Err() == nil && rediscover(ctx) == nil {
		events, _ = refresh(ctx)
	}
	return events
}

func dispatchNotifications(ctx context.Context, enabled func() bool, language func() string, events []trayapp.Event, send func(id, title, body string, event trayapp.Event)) {
	if ctx.Err() != nil || len(events) == 0 || !enabled() {
		return
	}
	lang := language()
	for _, event := range events {
		title, body, id := trayapp.NotificationText(lang, event)
		send(id, title, body, event)
	}
}

func runTrayServe(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: margo-tray serve")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve.Run(ctx, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "serve" {
		os.Exit(runTrayServe(os.Args[2:]))
	}
	log.SetFlags(log.LstdFlags)
	app := mygo.App
	app.SetName("Margo")
	if !app.RequestSingleInstanceLock() {
		return
	}
	closeTrayLog := initTrayLog()
	defer closeTrayLog()
	holder := &clientHolder{}
	model := trayapp.NewApp(holder)
	if prefsPath := trayapp.DefaultPrefsPath(); prefsPath != "" {
		model.BindPrefsFile(prefsPath)
	} else {
		model.BindPrefsUnavailable(errors.New("preferences directory unavailable"))
	}
	model.OpenPath = mygo.Shell.OpenPath
	model.OpenURL = mygo.Shell.OpenExternal
	pollCtx, stopPoll := context.WithCancel(context.Background())
	wakePoll := make(chan struct{}, 1)
	triggerPoll := func() {
		select {
		case wakePoll <- struct{}{}:
		default:
		}
	}
	model.Wake = triggerPoll
	var win *mygo.Window
	var trayIcon *mygo.Tray
	var targetsMu sync.Mutex
	targets := map[string]trayapp.Event{}
	var targetOrder []string
	quitting := false
	showWindow := func() {
		model.SetWindowVisible(true)
		triggerPoll()
		if win != nil {
			win.Update(model.SyncUI)
			win.Show()
			win.Focus()
		}
	}
	app.OnSecondInstance(func([]string, string) { showWindow() })
	app.OnWindowAllClosed(func() {})
	requestQuit := installQuitHandler(app, holder, model, &quitting, stopPoll)
	app.OnNotificationClick(func(id string) {
		targetsMu.Lock()
		event := targets[id]
		targetsMu.Unlock()
		model.OpenNotification(event)
		showWindow()
	})
	app.WhenReady(func() {
		width, height := 1180, 760
		area := mygo.Screen.PrimaryDisplay().WorkArea
		if area.Width > 0 && area.Height > 0 {
			width, height = min(width, area.Width), min(height, area.Height)
		}
		win = mygo.NewWindow(mygo.WindowOptions{
			Title: "Margo", Width: width, Height: height,
			MinWidth: 800, MinHeight: 560, Hidden: true,
			Content: ui.View(model.View),
		})
		model.Redraw = func() {
			if win != nil && model.WindowVisible() {
				win.Update(model.SyncUI)
			}
		}
		win.OnClose(func(e *mygo.CloseEvent) {
			if !quitting {
				e.PreventDefault()
				if trayIcon == nil {
					app.Quit()
					return
				}
				model.SetWindowVisible(false)
				win.Hide()
			}
		})
		makeMenu := func() *mygo.Menu {
			paused, online := model.Paused()
			status, inbox := model.MenuStatus()
			pauseLabel := model.Text("tray.pause")
			if paused {
				pauseLabel = model.Text("tray.resume")
			}
			quitItems := holder.quitMenu(model, requestQuit)
			return mygo.NewMenu([]*mygo.MenuItem{
				{Label: model.Text("tray.open"), Click: func(*mygo.MenuItem, *mygo.Window) { showWindow() }},
				{Label: status, Disabled: true},
				{Label: inbox, Click: func(*mygo.MenuItem, *mygo.Window) { model.OpenInbox(); showWindow() }},
				{Label: pauseLabel, Disabled: !online, Click: func(*mygo.MenuItem, *mygo.Window) {
					model.Run(func(ctx context.Context) error {
						if paused {
							return model.Resume(ctx)
						}
						return model.Pause(ctx)
					})
				}},
				{Label: model.Text("tray.openAtLogin"), Type: mygo.MenuItemCheckbox, Checked: app.OpenAtLogin(), Click: func(item *mygo.MenuItem, _ *mygo.Window) { _ = app.SetOpenAtLogin(item.IsChecked()) }},
				{Label: model.Text("tray.notify"), Type: mygo.MenuItemCheckbox, Checked: model.NotificationsEnabled(), Click: func(item *mygo.MenuItem, _ *mygo.Window) {
					model.SetNotificationsEnabled(item.IsChecked())
				}},
				mygo.Separator(),
				quitItems[0],
				quitItems[1],
			})
		}
		menu := makeMenu()
		var err error
		trayIcon, err = mygo.NewTray(mygo.TrayOptions{ID: "margo", Icon: trayapp.StatusIcon(trayapp.StateOffline, false), IconIsTemplate: false, ToolTip: model.Tooltip()})
		if err != nil {
			log.Println("tray:", err)
			showWindow()
		}
		if trayIcon != nil {
			trayIcon.OnAppearanceChange(func() { updateTray(trayIcon, model) })
			updateTray(trayIcon, model)
			if runtime.GOOS == "linux" {
				trayIcon.SetMenu(menu)
			} else {
				trayIcon.OnClick(showWindow)
				trayIcon.OnRightClick(func() { trayIcon.SetMenu(makeMenu()); defer trayIcon.SetMenu(nil); trayIcon.PopUpMenu() })
			}
		}
		startService := func() {
			if !model.BeginServiceStart() {
				return
			}
			model.Redraw()
			ctx, cancel := context.WithTimeout(pollCtx, 15*time.Second)
			defer cancel()
			attemptedStart, err := holder.discoverOrStart(ctx)
			model.FinishServiceStart(err, attemptedStart)
			if err == nil {
				triggerPoll()
			}
			model.Redraw()
			if trayIcon != nil {
				updateTray(trayIcon, model)
			}
		}
		notifyEvents := func(events []trayapp.Event) {
			dispatchNotifications(pollCtx, model.NotificationsEnabled, model.Language, events, func(id, title, body string, event trayapp.Event) {
				targetsMu.Lock()
				if _, present := targets[id]; !present {
					targetOrder = append(targetOrder, id)
					if len(targetOrder) > 256 {
						delete(targets, targetOrder[0])
						targetOrder = targetOrder[1:]
					}
				}
				targets[id] = event
				targetsMu.Unlock()
				_ = mygo.NewNotification(mygo.NotificationOptions{ID: id, Title: title, Body: body}).Show()
			})
		}
		model.StartService = startService
		if len(os.Args) == 2 && os.Args[1] == "--show" && trayIcon != nil {
			showWindow()
		}
		go startService()
		go func() {
			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			refresh := func() {
				events := pollRefresh(pollCtx, model.Refresh, func(ctx context.Context) error {
					client, err := api.DiscoverContext(ctx)
					if err == nil {
						holder.set(client)
					}
					return err
				})
				if pollCtx.Err() != nil {
					return
				}
				notifyEvents(events)
				if trayIcon != nil {
					updateTray(trayIcon, model)
					if runtime.GOOS == "linux" {
						trayIcon.SetMenu(makeMenu())
					}
				}
				if win != nil && model.WindowVisible() {
					win.Update(model.SyncUI)
				}
			}
			for {
				select {
				case <-pollCtx.Done():
					return
				case <-timer.C:
				case <-wakePoll:
				}
				refresh()
				delay := 15 * time.Second
				if model.WindowVisible() {
					delay = 3 * time.Second
				}
				timer.Reset(delay)
			}
		}()
	})
	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}

var (
	trayUpdateMu    sync.Mutex
	trayIconSet     bool
	lastTrayState   trayapp.State
	lastTrayDark    bool
	lastTrayTooltip string
)

func updateTray(t *mygo.Tray, model *trayapp.App) {
	// SetIcon and SetToolTip force Windows Explorer to redraw the tray area.
	trayUpdateMu.Lock()
	defer trayUpdateMu.Unlock()
	state := model.TrayState()
	dark := t.Dark()
	if !trayIconSet || state != lastTrayState || dark != lastTrayDark {
		if err := t.SetIcon(trayapp.StatusIcon(state, dark), false); err == nil {
			trayIconSet = true
			lastTrayState = state
			lastTrayDark = dark
		}
	}
	if tip := model.Tooltip(); tip != lastTrayTooltip {
		t.SetToolTip(tip)
		lastTrayTooltip = tip
	}
}
