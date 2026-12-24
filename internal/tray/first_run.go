package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

const (
	setupGuideMaxWidth   = 760
	setupArtworkMinWidth = 900
	setupArtworkWidth    = 120
	setupArtworkHeight   = 111
	setupGuideTotalSteps = 3
)

type firstRunState struct {
	progress                SetupProgress
	persist                 func(func(*SetupProgress)) (SetupProgress, error)
	started                 bool // A step was followed; only an explicit Settings reopen pins the guide.
	opened, escaped, failed bool
	expanded                bool // Sidebar disclosure; view-only and never persisted.
}

func (m *Model) openSetupGuide() {
	m.setup.opened, m.setup.escaped, m.setup.expanded = true, false, true
	m.returnToList()
	m.SetWBMode(wbModeInbox)
	m.navigate(navReviews)
}

func (m *Model) dismissSetupGuide() {
	m.setup.escaped, m.setup.opened, m.setup.expanded = true, false, false
}

func (m *Model) chooseSetup(change func(*SetupProgress)) bool {
	next := m.setup.progress
	if m.setup.persist != nil {
		var err error
		next, err = m.setup.persist(change)
		if err != nil {
			m.setup.failed = true
			return false
		}
	} else {
		change(&next)
	}
	m.setup.progress, m.setup.failed = next, false
	return true
}

func (m *Model) hideSetupGuide() {
	if m.chooseSetup(func(p *SetupProgress) { p.Hidden = true }) {
		m.setup.opened, m.setup.expanded = false, false
	}
}

type setupDecision struct {
	state, detail string
}

type firstRunGuide struct {
	model, scope, publish              setupDecision
	modelProvider, issueRepo, warning  string
	offline                            string
	watching, autoPost, identityFailed bool
}

func (m *Model) setupGuide() *firstRunGuide {
	p := m.setup.progress
	if m.setup.escaped || p.Hidden && !m.setup.opened {
		return nil
	}
	// Use one coherent status/config snapshot, not the staged settings form.
	m.mu.Lock()
	status, online, lastErr := m.status, m.online, m.lastErr
	providersReady := m.providerStatusLoaded && !m.providerStatusLoading
	snap, ready, loadErr := m.configSnap, m.configReady, m.configLoadErrorLocked()
	refresh := m.refresh
	m.mu.Unlock()
	cfg := snap.Config
	rows := repoRows(configForm{Repos: cfg.Repos}, status.WatchedRepos)
	watching := len(cfg.Watch.Owners) != 0 || slices.ContainsFunc(rows, func(r repoRow) bool { return r.Watched }) ||
		slices.ContainsFunc(cfg.Repos, func(r store.RepoConfig) bool { return r.EffectiveWatchMode() == store.RepoWatchInclude })
	offline := ""
	if !online {
		offline = refresh.offlineLabel(lastErr)
	}
	// Existing installations can explicitly open the guide but are never
	// enrolled just because a credential or an inventory is temporarily stale.
	if !m.setup.opened && !m.setup.started && p == (SetupProgress{}) && (cfg.Watch.AutoPost || watching && strings.TrimSpace(cfg.Model) != "") {
		return nil
	}
	g := &firstRunGuide{watching: watching, autoPost: cfg.Watch.AutoPost, offline: offline}
	switch {
	case !online && lastErr != nil:
		g.warning = "serviceOffline"
	case loadErr != nil:
		g.warning = "setupReadFailed"
	case !ready:
		if !m.setup.opened && lastErr == nil {
			return nil
		}
		g.warning = "serviceNotReady"
	case !online:
		g.warning = "serviceOffline"
	}
	if g.warning != "" {
		// A returning installation that already saved completed choices keeps
		// its normal empty state during a temporary outage instead of being
		// enrolled again: scope is settled by watching or manual-only, and
		// publishing by auto-post or keep-local.
		if !m.setup.opened && !m.setup.started && strings.TrimSpace(cfg.Model) != "" &&
			(watching || p.ManualOnly) && (cfg.Watch.AutoPost || p.KeepLocal) {
			return nil
		}
		return g
	}
	checks := make(map[string]setupStep)
	for _, step := range m.setupSteps(online, snap, status, rows) {
		checks[step.Key] = step
	}
	modelDecision, modelProvider, modelTransient := m.setupModelDecision(cfg, checks["setupModel"])
	g.model, g.modelProvider = modelDecision, modelProvider
	// A previous successful doctor run cannot attest to today's credentials.
	if !providersReady && g.model.state == "setupStateDone" {
		g.model.state = "setupStatePending"
	}
	g.scope, g.issueRepo = m.setupScopeDecision(snap, watching, checks["setupRepo"])
	g.publish = setupDecision{"setupStatePending", m.Text("setupDraftDefault")}
	if cfg.Watch.AutoPost {
		g.publish = setupDecision{"setupStateDone", m.Text("setupPostingOn")}
	} else if p.KeepLocal {
		g.publish.state = "setupStateDone"
	}
	identity := checks["setupGitHub"]
	if !identity.Done || snap.RestartRequired {
		g.identityFailed = !identity.Pending || snap.RestartRequired
		hint := "setupIdentityPending"
		if g.identityFailed {
			hint = "setupIdentityFailed"
			g.publish.state = "setupStateNotDone"
		} else {
			g.publish.state = "setupStatePending"
		}
		g.publish.detail += " · " + m.Text(hint)
	}
	if g.autoPost && watching && g.scope.state != "setupStateDone" && g.publish.state == "setupStateDone" {
		g.publish.state = g.scope.state
		g.publish.detail += " · " + m.Text("setupAccessIssue")
	}
	if p.SkipModel {
		g.model.state = "setupSkipped"
		modelTransient = false
	}
	if p.SkipScope {
		g.scope.state = "setupSkipped"
	}
	if p.SkipPublish {
		g.publish.state = "setupSkipped"
	}
	modelSettled := g.model.state == "setupStateDone" ||
		checks["setupModel"].Done && providersReady && modelTransient
	if !m.setup.opened && modelSettled && g.scope.state == "setupStateDone" && g.publish.state == "setupStateDone" {
		return nil
	}
	return g
}

// setupModelDecision separates temporary read or verification failures from a
// definitive configuration problem. Existing installations that already chose
// scope and publishing are not enrolled again just because a credential read
// failed temporarily.
func (m *Model) setupModelDecision(cfg store.Config, model setupStep) (setupDecision, string, bool) {
	if !model.Done {
		return setupDecision{"setupStateNotDone", m.Text("setupModel")}, "", false
	}
	statuses, statusErr := m.providerStateSnapshot()
	members, _, _, err := store.ExpandModelCandidates(cfg, model.Detail)
	if err != nil {
		return setupDecision{"setupStateNotDone", m.Text("setupModel")}, "", false
	}
	metrics, freshness := m.metricsSnapshot()
	if freshness.err != nil {
		metrics = api.Metrics{}
	}
	passed, failed := 0, 0
	transient, permanent := false, false
	target, reason := "", "setupProbePending"
	for _, member := range members {
		provider, id := splitSelectionDefault(cfg.Providers, statuses, cfg.AllowLocalMagpie, member)
		status, known := m.providerStatus(provider)
		probes, _, probeErr, running := m.probeSnapshot(provider, id)
		results := metrics
		if len(probes) != 0 {
			results = api.Metrics{Doctor: probes}
		}
		ok, pending := doctorStepState(member, results)
		switch {
		case statusErr != nil:
			failed++
			transient = true
			target, reason = provider, "setupReadFailed"
		case known && (status.KeyStoreError != "" || status.KeySource == "none" && status.APIKeyEnv != "" && !status.EnvSet):
			failed++
			target, reason = provider, "providerKeyMissing"
			if status.KeyStoreError != "" {
				transient = true
			} else {
				permanent = true
			}
		case running:
			if failed == 0 {
				target, reason = provider, "probeRunning"
			}
		case probeErr != nil || !ok && !pending:
			failed++
			permanent = true
			target, reason = provider, "setupProbeFailed"
		case ok:
			passed++
		default:
			if target == "" {
				target = provider
			}
		}
	}
	decision := setupDecision{"setupStateDone", model.Detail}
	if passed != len(members) {
		decision.state = "setupStatePending"
		if failed != 0 {
			decision.state = "setupStateNotDone"
		}
		if len(members) > 1 {
			decision.detail += fmt.Sprintf(m.Text("setupPoolCount"), passed, len(members))
		}
		decision.detail += " · " + m.Text(reason)
	}
	verifiable := decision.state != "setupStateDone" && !permanent && (transient || failed == 0)
	return decision, target, verifiable
}

func (m *Model) setupScopeDecision(snap api.ConfigSnapshot, watching bool, repo setupStep) (setupDecision, string) {
	if len(snap.Issues) > 0 || len(store.ConfigIssues(snap.Config)) > 0 {
		return setupDecision{"setupStateNotDone", m.Text("discoverySetupInvalid")}, ""
	}
	if !watching {
		if m.setup.progress.ManualOnly {
			return setupDecision{"setupStateDone", m.Text("setupManual")}, ""
		}
		return setupDecision{"setupStateNotDone", m.Text("setupPickScope")}, ""
	}
	d := m.discoverySnapshot()
	inv := d.inventory
	if missingWatchRoute(d.err) {
		state := "setupStateNotDone"
		if repo.Done {
			state = "setupStateDone"
		}
		return setupDecision{state, m.Text("discoveryLegacy")}, ""
	}
	if d.err != nil {
		return setupDecision{"setupStateNotDone", m.Text("discoverySetupFailed")}, ""
	}
	staleRevision := snap.Revision != "" && snap.Revision != inv.ConfigRevision
	staleLogin := snap.ActiveGitHubUser != "" && inv.Login != "" && !strings.EqualFold(snap.ActiveGitHubUser, inv.Login)
	if d.updating || inv.State == "" || inv.State == "loading" || staleRevision || staleLogin {
		return setupDecision{"setupStatePending", m.Text("discoverySetupPending")}, ""
	}
	for _, r := range inv.Repos {
		if r.InScope && issueRepo(r) {
			return setupDecision{"setupStateNotDone", r.Name + " · " + m.Text("setupAccessIssue")}, r.Name
		}
	}
	if inv.Summary.Failed+inv.Summary.Blocked+inv.Summary.RateLimited > 0 {
		return setupDecision{"setupStateNotDone", m.Text("discoverySetupFailed")}, ""
	}
	if inv.State == "partial" && !inv.Paused {
		return setupDecision{"setupStatePending", m.Text("discoverySetupPartial")}, ""
	}
	if !repo.Done || inv.State != "complete" || inv.Paused {
		return setupDecision{"setupStateNotDone", m.discoveryState(d)}, ""
	}
	if inv.Summary.PendingProbes+inv.Summary.NotAttempted > 0 || inv.Summary.Success < inv.Summary.InScope {
		return setupDecision{"setupStatePending", m.Text("discoverySetupPending")}, ""
	}
	return setupDecision{"setupStateDone", repo.Detail}, ""
}

// workbenchPriorityTarget reports whether a notification target or the
// manual editor owns Escape and the workbench surface.
func (m *Model) workbenchPriorityTarget() bool {
	return m.notificationView() != nil || m.enqueueAdvOpen
}

// workbenchGuideSurface reports whether the guide owns the whole workbench.
// Notification targets, the manual editor, explicit selected content and
// pending items always keep their surface. An explicit reopen owns the full
// guide even when an older selection is still remembered, and a compact list
// does not display a selection at all.
func (m *Model) workbenchGuideSurface(g *firstRunGuide, attention []Attention, groups []RepoGroup, compact bool) bool {
	if g == nil || m.WBMode() != wbModeInbox || len(attention) != 0 {
		return false
	}
	if m.workbenchPriorityTarget() {
		return false
	}
	if m.setup.opened || compact && !m.compactDetail {
		return true
	}
	if repo, number := m.Selection(); repo != "" && number > 0 {
		if _, ok := findPRItem(groups, repo, number); ok {
			return false
		}
	}
	return true
}

func setupPrimaryStep(g *firstRunGuide) string {
	for _, step := range []struct{ key, state string }{
		{"setupModel", g.model.state},
		{"setupScope", g.scope.state},
		{"setupPublish", g.publish.state},
	} {
		if step.state != "setupStateDone" && step.state != "setupSkipped" {
			return step.key
		}
	}
	return ""
}

func (m *Model) setupProgressLabel(g *firstRunGuide) string {
	done := 0
	for _, state := range []string{g.model.state, g.scope.state, g.publish.state} {
		if state == "setupStateDone" {
			done++
		}
	}
	return fmt.Sprintf(m.Text("setupCollapsed"), done, setupGuideTotalSteps)
}

func (m *Model) setupGuideStatusAndSteps(c *ui.Context, g *firstRunGuide) {
	colors := pal(c)
	if m.setup.failed {
		ui.Text(c, m.Text("setupSaveFailed")).TextColor(colors.Danger).FontSize(12)
	}
	if g.warning != "" {
		label := m.Text(g.warning)
		if g.warning == "serviceOffline" && g.offline != "" {
			label = m.Text(g.offline)
		}
		ui.Text(c, label).FontSize(13).Bold().TextColor(colors.TextMuted)
		if g.warning == "serviceOffline" {
			ui.Text(c, m.Text("offlineHint")).FontSize(12).TextColor(colors.TextMuted).FillWidth()
			if m.StartService != nil && g.offline != "serviceStarting" {
				if uiButtonSmall(c, m.Text("startService"), btnPrimary).AlignSelf(ui.Start).Clicked() {
					go m.StartService()
				}
			}
		} else if g.warning == "setupReadFailed" {
			ui.Text(c, m.Text("setupConfigHint")).FontSize(layoutMetaSize).TextColor(colors.TextMuted).FillWidth()
			if uiButtonSmall(c, m.Text("navConfig"), btnPrimary).AlignSelf(ui.Start).Clicked() {
				m.navigate(navSettings)
			}
		}
		return
	}
	p := m.setup.progress
	primary := setupPrimaryStep(g)
	row := func(key, titleKey string, decision setupDecision, toggle func(*SetupProgress, bool), actions func(primary bool)) {
		skipped := decision.state == "setupSkipped"
		stateColor := colors.TextMuted
		switch decision.state {
		case "setupStateDone":
			stateColor = colors.Success
		case "setupStatePending":
			stateColor = colors.Warning
		}
		active := primary == key
		step := ui.Column(c).Key(key).FillWidth().Gap(6).Padding(8, 10)
		if active {
			step.Background(colors.AccentSoft).Radius(layoutGroupRadius)
		}
		step.Children(func() {
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text(titleKey)).FontSize(13.5).Bold().TextColor(colors.Text).Grow(1).MinWidth(0)
				ui.Text(c, m.Text(decision.state)).FontSize(12).TextColor(stateColor).Shrink(0)
			})
			if !skipped && decision.detail != "" {
				ui.Text(c, decision.detail).FontSize(12).TextColor(colors.TextMuted).FillWidth()
			}
			ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
				if !skipped {
					actions(active)
				}
				if decision.state == "setupStateDone" {
					return
				}
				label := "setupSkip"
				if skipped {
					label = "setupResume"
				}
				if uiButtonSmall(c, m.Text(label), btnSecondary).Clicked() {
					m.chooseSetup(func(p *SetupProgress) { toggle(p, !skipped) })
				}
			})
		})
	}
	row("setupModel", "setupModelTitle", g.model, func(p *SetupProgress, skip bool) { p.SkipModel = skip }, func(isPrimary bool) {
		variant := btnSecondary
		if isPrimary {
			variant = btnPrimary
		}
		if uiButtonSmall(c, m.suggestionLabel(suggestModel), variant).Clicked() {
			m.setup.started = true
			m.JumpToModelSettings()
			if m.customProvOpen || len(m.providerKeyInputs) > 0 {
				// Never switch the destination of a pending credential edit.
				return
			}
			if g.modelProvider != "" {
				m.selectedProvider = g.modelProvider
				m.providerPaneExpanded = true
			} else if snap, _ := m.ConfigAndMetrics(); store.IsPoolSyntax(snap.Config.Model) {
				m.setModelSection(modelsPools)
			}
		}
	})
	row("setupScope", "setupScopeTitle", g.scope, func(p *SetupProgress, skip bool) { p.SkipScope = skip }, func(isPrimary bool) {
		if !g.watching && !p.ManualOnly && uiButtonSmall(c, m.Text("setupManual"), btnSecondary).Clicked() {
			m.chooseSetup(func(p *SetupProgress) { p.ManualOnly = true })
		}
		variant := btnSecondary
		if isPrimary {
			variant = btnPrimary
		}
		if uiButtonSmall(c, m.Text("setupPicker"), variant).Clicked() {
			m.setup.started = true
			if g.watching {
				m.openRepoList(g.issueRepo)
			} else {
				m.openRepositoryPicker()
			}
		}
	})
	row("setupPublish", "setupPublishTitle", g.publish, func(p *SetupProgress, skip bool) { p.SkipPublish = skip }, func(isPrimary bool) {
		if !g.autoPost && !p.KeepLocal && uiButtonSmall(c, m.Text("setupKeepLocal"), btnSecondary).Clicked() {
			m.chooseSetup(func(p *SetupProgress) { p.KeepLocal = true })
		}
		variant := btnSecondary
		if isPrimary {
			variant = btnPrimary
		}
		if uiButtonSmall(c, m.Text("setupPosting"), variant).Clicked() {
			m.setup.started = true
			m.JumpToPublishSettings()
		}
	})
}

// The guide is an inbox projection, never an editor. Only explicit local
// decisions write preferences. All configuration actions open existing editors.
func (m *Model) setupGuideSurface(c *ui.Context, g *firstRunGuide) {
	if c.Shortcut(0, ui.KeyEscape) {
		m.dismissSetupGuide()
		return
	}
	if g.warning == "" {
		m.ensureProviderStatuses()
	}
	colors := pal(c)
	width, _ := c.Size()
	pad := float32(24)
	if width < compactWidth {
		pad = 14
	}
	ui.Scroll(c).Grow(1).MinHeight(0).Key("setup-guide").Children(func() {
		ui.Column(c).FillWidth().Padding(pad).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Key("setup-guide-panel").FillWidth().MaxWidth(setupGuideMaxWidth).Padding(20).Gap(12).
				Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, colors.Surface, colors.Border) }).Children(func() {
				ui.Row(c).FillWidth().Gap(16).AlignItems(ui.Start).Children(func() {
					ui.Column(c).Grow(1).Basis(0).MinWidth(0).Gap(12).Children(func() {
						ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
							ui.Text(c, m.Text("setupTitle")).FontSize(22).Bold().TextColor(colors.Text).Grow(1).MinWidth(0)
							if uiButtonSmall(c, m.Text("setupHide"), btnSecondary).Clicked() {
								m.hideSetupGuide()
							}
						})
						ui.Text(c, m.Text("setupIntro")).FontSize(12).TextColor(colors.TextMuted).FillWidth()
						if g.warning == "" {
							ui.Text(c, m.setupProgressLabel(g)).FontSize(layoutMetaSize).TextColor(colors.TextMuted)
						}
						m.setupGuideStatusAndSteps(c, g)
					})
					if width >= setupArtworkMinWidth {
						if img := margoArtwork(); img != nil {
							ui.Image(c, img).Size(setupArtworkWidth, setupArtworkHeight).Shrink(0)
						}
					}
				})
			})
		})
	})
}

func (m *Model) setupGuidePrompt(c *ui.Context, g *firstRunGuide) {
	colors := pal(c)
	if !m.setup.expanded {
		if uiDisclosure(c, m.setupProgressLabel(g), false).AlignSelf(ui.Start).Clicked() {
			m.setup.expanded = true
		}
		return
	}
	if !m.workbenchPriorityTarget() && c.Shortcut(0, ui.KeyEscape) {
		m.dismissSetupGuide()
		return
	}
	if g.warning == "" {
		m.ensureProviderStatuses()
	}
	ui.Column(c).Key("setup-checklist").FillWidth().Padding(10).Gap(7).Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, colors.Surface, colors.Border) }).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
			if uiDisclosure(c, m.Text("setupTitle"), true).Clicked() {
				m.setup.expanded = false
			}
			ui.Spacer(c)
			if uiButtonSmall(c, m.Text("setupHide"), btnSecondary).Clicked() {
				m.hideSetupGuide()
			}
		})
		m.setupGuideStatusAndSteps(c, g)
	})
}
