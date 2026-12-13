package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type firstRunState struct {
	progress                SetupProgress
	persist                 func(func(*SetupProgress)) (SetupProgress, error)
	started                 bool // A step was followed; only an explicit Settings reopen pins the guide.
	opened, escaped, failed bool
}

func (m *Model) openSetupGuide() {
	m.setup.opened, m.setup.escaped = true, false
	m.returnToList()
	m.SetWBMode(wbModeInbox)
	m.navigate(navReviews)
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

type setupDecision struct {
	state, detail string
}

type firstRunGuide struct {
	model, scope, publish              setupDecision
	modelProvider, issueRepo, warning  string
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
	m.mu.Unlock()
	cfg := snap.Config
	rows := repoRows(configForm{Repos: cfg.Repos}, status.WatchedRepos)
	watching := len(cfg.Watch.Owners) != 0 || slices.ContainsFunc(rows, func(r repoRow) bool { return r.Watched }) ||
		slices.ContainsFunc(cfg.Repos, func(r store.RepoConfig) bool { return r.EffectiveWatchMode() == store.RepoWatchInclude })
	// Existing installations can explicitly open the guide but are never
	// enrolled just because a credential or an inventory is temporarily stale.
	if !m.setup.opened && !m.setup.started && p == (SetupProgress{}) && (cfg.Watch.AutoPost || watching && strings.TrimSpace(cfg.Model) != "") {
		return nil
	}
	g := &firstRunGuide{watching: watching, autoPost: cfg.Watch.AutoPost}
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
		return g
	}
	checks := make(map[string]setupStep)
	for _, step := range m.setupSteps(online, snap, status, rows) {
		checks[step.Key] = step
	}
	g.model, g.modelProvider = m.setupModelDecision(cfg, checks["setupModel"])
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
	}
	if p.SkipScope {
		g.scope.state = "setupSkipped"
	}
	if p.SkipPublish {
		g.publish.state = "setupSkipped"
	}
	if !m.setup.opened && g.model.state == "setupStateDone" && g.scope.state == "setupStateDone" && g.publish.state == "setupStateDone" {
		return nil
	}
	return g
}

func (m *Model) setupModelDecision(cfg store.Config, model setupStep) (setupDecision, string) {
	if !model.Done {
		return setupDecision{"setupStateNotDone", m.Text("setupModel")}, ""
	}
	statuses, statusErr := m.providerStateSnapshot()
	members, _, _, err := store.ExpandModelCandidates(cfg, model.Detail)
	if err != nil {
		return setupDecision{"setupStateNotDone", m.Text("setupModel")}, ""
	}
	metrics, freshness := m.metricsSnapshot()
	if freshness.err != nil {
		metrics = api.Metrics{}
	}
	passed, failed := 0, 0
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
			target, reason = provider, "setupReadFailed"
		case known && (status.KeyStoreError != "" || status.KeySource == "none" && status.APIKeyEnv != "" && !status.EnvSet):
			failed++
			target, reason = provider, "providerKeyMissing"
		case running:
			if failed == 0 {
				target, reason = provider, "probeRunning"
			}
		case probeErr != nil || !ok && !pending:
			failed++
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
	return decision, target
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

// The guide is an inbox projection, never an editor. Only explicit local
// decisions write preferences. All configuration actions open existing editors.
func (m *Model) setupChecklist(c *ui.Context) {
	g := m.setupGuide()
	if g == nil {
		return
	}
	if !m.enqueueAdvOpen && c.Shortcut(0, ui.KeyEscape) {
		m.setup.escaped, m.setup.opened = true, false
		return
	}
	if g.warning == "" {
		m.ensureProviderStatuses()
	}
	colors := pal(c)
	p := m.setup.progress
	ui.Column(c).Key("setup-checklist").FillWidth().Padding(10).Gap(7).Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, colors.Surface, colors.Border) }).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, m.Text("setupTitle")).FontSize(13).Bold().TextColor(colors.Text).Grow(1)
			if uiButtonSmall(c, m.Text("setupHide"), btnSecondary).Clicked() {
				if m.chooseSetup(func(p *SetupProgress) { p.Hidden = true }) {
					m.setup.opened = false
				}
			}
		})
		if m.setup.failed {
			ui.Text(c, m.Text("setupSaveFailed")).TextColor(colors.Danger).FontSize(12)
		}
		if g.warning != "" {
			ui.Text(c, m.Text(g.warning)).TextColor(colors.TextMuted).FontSize(12)
			return
		}
		row := func(title string, decision setupDecision, toggle func(*SetupProgress, bool), actions func()) {
			skipped := decision.state == "setupSkipped"
			ui.Column(c).Key(title).FillWidth().Gap(4).Children(func() {
				ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, m.Text(title)).FontSize(12).Bold().TextColor(colors.Text).Grow(1)
					color := colors.TextMuted
					if decision.state == "setupStateDone" {
						color = colors.Success
					}
					ui.Text(c, m.Text(decision.state)).FontSize(12).TextColor(color)
				})
				if !skipped && decision.detail != "" {
					ui.Text(c, decision.detail).FontSize(12).TextColor(colors.TextMuted).FillWidth()
				}
				ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
					if !skipped {
						actions()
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
		row("setupModelTitle", g.model, func(p *SetupProgress, skip bool) { p.SkipModel = skip }, func() {
			if uiButtonSmall(c, m.suggestionLabel(suggestModel), btnSecondary).Clicked() {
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
					m.modelTab = modelsPools
				}
			}
		})
		row("setupScopeTitle", g.scope, func(p *SetupProgress, skip bool) { p.SkipScope = skip }, func() {
			if !g.watching && !p.ManualOnly && uiButtonSmall(c, m.Text("setupManual"), btnSecondary).Clicked() {
				m.chooseSetup(func(p *SetupProgress) { p.ManualOnly = true })
			}
			if uiButtonSmall(c, m.Text("setupPicker"), btnSecondary).Clicked() {
				m.setup.started = true
				if g.watching {
					m.openRepoList(g.issueRepo)
				} else {
					m.openRepositoryPicker()
				}
			}
		})
		row("setupPublishTitle", g.publish, func(p *SetupProgress, skip bool) { p.SkipPublish = skip }, func() {
			if !g.autoPost && !p.KeepLocal && uiButtonSmall(c, m.Text("setupKeepLocal"), btnSecondary).Clicked() {
				m.chooseSetup(func(p *SetupProgress) { p.KeepLocal = true })
			}
			if uiButtonSmall(c, m.Text("setupPosting"), btnSecondary).Clicked() {
				m.setup.started = true
				m.JumpToPublishSettings()
			}
		})
	})
}
