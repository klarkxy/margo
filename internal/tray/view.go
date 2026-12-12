package tray

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func badgeText(m *Model, badge Badge) string {
	switch badge {
	case BadgeRunning:
		return m.Text("running")
	case BadgeQueued:
		return m.Text("queued")
	case BadgePending:
		return m.Text("pending")
	case BadgeError:
		return m.Text("error")
	case BadgeManual:
		return m.Text("manual")
	}
	return ""
}

func selectedItem(m *Model, groups []RepoGroup) (PRItem, bool) {
	repo, number := m.Selection()
	if item, ok := findPRItem(groups, repo, number); ok {
		return item, true
	}
	for _, group := range groups {
		if len(group.Items) > 0 {
			return group.Items[0], false
		}
	}
	return PRItem{}, false
}

func findPRItem(groups []RepoGroup, repo string, number int) (PRItem, bool) {
	for _, group := range groups {
		for _, item := range group.Items {
			if item.Repo == repo && item.Number == number {
				return item, true
			}
		}
	}
	return PRItem{}, false
}

func (m *Model) filteredGroups(groups []RepoGroup) []RepoGroup {
	query := strings.ToLower(strings.TrimSpace(m.searchQuery))
	tab := m.filterTab
	if query == "" && tab == 0 {
		return groups
	}
	var out []RepoGroup
	for _, group := range groups {
		var items []PRItem
		for _, item := range group.Items {
			if !matchesTab(item, tab) {
				continue
			}
			if query != "" && !matchesQuery(item, query) {
				continue
			}
			items = append(items, item)
		}
		if len(items) > 0 {
			out = append(out, RepoGroup{Repo: group.Repo, Items: items})
		}
	}
	return out
}

const pendingPRFilter = 1

func matchesTab(item PRItem, tab int) bool {
	switch tab {
	case pendingPRFilter:
		return item.hasDraftWork() || len(item.publishingDrafts) != 0
	case 2:
		return item.View.Running != nil || prQueuedOrRetrying(item.View)
	case 3:
		return item.Badge == BadgeError
	default:
		return true
	}
}

func matchesQuery(item PRItem, q string) bool {
	if strings.Contains(strings.ToLower(item.Repo), q) {
		return true
	}
	if strings.Contains(strings.ToLower(item.Title), q) {
		return true
	}
	if strings.Contains(strings.ToLower(item.Author), q) {
		return true
	}
	fullRef := strings.ToLower(fmt.Sprintf("%s#%d", item.Repo, item.Number))
	if strings.Contains(fullRef, q) {
		return true
	}
	numStr := fmt.Sprintf("#%d", item.Number)
	return strings.Contains(numStr, q) || strings.Contains(fmt.Sprint(item.Number), q)
}

func (m *Model) View(c *ui.Context) {
	status, attempts, prs, drafts, lastErr, online, refresh := m.refreshSnapshot()
	offlineLabel := ""
	if !online {
		offlineLabel = refresh.offlineLabel(lastErr)
	}
	allGroups := m.groupsFor(attempts, prs, drafts)
	if m.sidebarWidth <= 0 {
		m.sidebarWidth = 350
	} else if m.sidebarWidth < 240 {
		m.sidebarWidth = 240
	}

	dark := c.Theme() != nil && c.Theme().Dark
	switch m.themeMode {
	case 1:
		dark = false
	case 2:
		dark = true
	}
	colors := paletteFor(dark)

	ui.Themed(c, uiTheme(dark)).Fill().Background(colors.Canvas).Children(func() {
		ui.Column(c).Fill().Children(func() {
			m.topBar(c, status, online, offlineLabel, allGroups)
			m.compactNavRow(c, allGroups, status.RepoAccess)
			warnings := m.refreshWarningMessages(online, refresh)
			if online {
				if warning := m.serviceVersionWarning(status); warning != "" {
					warnings = append([]string{warning}, warnings...)
				}
			}
			m.warningsBanner(c, warnings)
			m.sectionTabs(c)
			m.beginCfgFieldsFrame()
			page := m.ActivePage()
			if page != PageWorkbench {
				m.setManualReviewOpen(false)
			}
			switch page {
			case PageRepos:
				m.reposPage(c)
			case PageTelemetry:
				m.telemetryPage(c)
			case PageConfig:
				m.settingsPage(c)
			default:
				m.workbench(c, attempts, prs, allGroups, drafts, status.RepoAccess)
			}
			m.statusBar(c, status, attempts, online, offlineLabel, lastErr)
			m.flushUnmountedCfgFields()
			m.publishDialog(c)
			m.discardDialog(c)
			m.configConfirmDialog(c)
		})
	})
}

func (m *Model) topBar(c *ui.Context, status api.Status, online bool, offlineLabel string, groups []RepoGroup) {
	colors := pal(c)
	width, _ := c.Size()
	compact := width < compactWidth
	ui.Row(c).FillWidth().Height(44).Background(colors.Surface).
		BorderWidth(0, 0, 1, 0).BorderColor(colors.Border).
		DragWindow().
		PaddingX(12).
		Gap(10).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Shrink(0).Children(func() {
				ui.Box(c).
					Size(22, 22).
					Center().
					Shrink(0).
					Background(colors.Accent).
					Radius(5).
					Children(func() {
						ui.Text(c, "M").FontSize(13).Bold().TextColor(colors.AccentText)
					})
				if !compact {
					ui.Text(c, "Margo").FontSize(14).Bold().TextColor(colors.Text).NoWrap()
				}
			})

			if !compact {
				ui.Box(c).Width(10).Shrink(0)
				m.primaryNav(c, groups, status.RepoAccess, 44)
			}

			ui.Spacer(c)
			if !online {
				uiBadge(c, m.Text(offlineLabel), toneDanger)
				if offlineLabel != "serviceStarting" && m.StartService != nil && uiButtonSmall(c, m.Text("startService"), btnPrimary).Clicked() {
					go m.StartService()
				}
			} else {
				pauseLabel := m.Text("pause")
				if status.Paused {
					pauseLabel = m.Text("resume")
					if uiButtonSmallText(c, pauseLabel, btnSecondary, colors.Warning).Clicked() {
						m.Run(func(ctx context.Context) error { return m.Resume(ctx) })
					}
				} else if uiButtonSmall(c, pauseLabel, btnQuiet).Clicked() {
					m.Run(func(ctx context.Context) error { return m.Pause(ctx) })
				}
			}
			m.windowButtons(c)
		})
}

func (m *Model) compactNavRow(c *ui.Context, groups []RepoGroup, access []gh.RepoAccess) {
	width, _ := c.Size()
	if width >= compactWidth {
		return
	}
	colors := pal(c)
	ui.Row(c).FillWidth().Background(colors.Surface).
		BorderWidth(0, 0, 1, 0).BorderColor(colors.Border).
		PaddingX(8).
		Shrink(0).
		Children(func() {
			m.primaryNav(c, groups, access, 38)
		})
}

func (m *Model) primaryNav(c *ui.Context, groups []RepoGroup, access []gh.RepoAccess, barHeight float32) {
	colors := pal(c)
	wbBadge := len(attentionItems(groups, access))
	items := []struct {
		label string
		badge int
	}{
		{m.Text("navWorkbench"), wbBadge},
		{m.Text("wbModeJobs"), 0},
		{m.Text("navRepos"), 0},
		{m.Text("subModel"), 0},
		{m.Text("navTelemetry"), 0},
		{m.Text("navConfig"), 0},
	}

	original := m.destination()
	activePage := original
	tabs := ui.TabsBase(c.Key("primary-nav"), &activePage, len(items))
	tabs.List.Wrap().Gap(2).AlignItems(ui.Center).Shrink(1).MinWidth(0).Children(func() {
		for i, it := range items {
			active := activePage == i
			tab := tabs.Tab(i).
				Height(barHeight).
				PaddingX(9).
				Gap(5).
				AlignItems(ui.Center).
				Cursor(ui.CursorPointer)
			fg := colors.TextMuted
			if active {
				fg = colors.Text
				tab.Draw(func(p *ui.Painter, r ui.Rect) {
					p.Fill(ui.Rect{X: r.X, Y: r.Y + r.H - 2, W: r.W, H: 2}, colors.Accent, 0)
				})
			} else if tab.Hovered() {
				fg = colors.Text
			}
			tab.Children(func() {
				text := ui.Text(c, it.label).FontSize(13.5).TextColor(fg).NoWrap()
				if active {
					text.Bold()
				}
				if it.badge > 0 {
					ui.Row(c).
						PaddingX(5).
						PaddingY(1.5).
						AlignItems(ui.Center).
						Background(colors.Accent).
						Radius(4).
						Children(func() {
							ui.Text(c, fmt.Sprint(it.badge)).
								FontSize(11.5).
								Bold().
								TextColor(colors.AccentText).
								ContentTransition(ui.ContentTransition{Numeric: true})
						})
				}
			})
		}
	})
	if activePage != original {
		m.navigate(activePage)
	}
}

func (m *Model) windowButtons(c *ui.Context) {
	controls := m.WindowControls
	if controls == nil {
		return
	}
	colors := pal(c)
	maximized := controls.IsMaximized != nil && controls.IsMaximized()
	maximizeLabel := "maximizeWindow"
	if maximized {
		maximizeLabel = "restoreWindow"
	}
	ui.Row(c).Gap(2).AlignItems(ui.Center).Shrink(0).Children(func() {
		for i, control := range []struct {
			label string
			click func()
		}{
			{"minimizeWindow", controls.Minimize},
			{maximizeLabel, controls.ToggleMaximize},
			{"hideWindow", controls.Close},
		} {
			button := ui.ButtonBase(c).Size(30, 30).
				Label(m.Text(control.label)).Tooltip(m.Text(control.label)).
				Disabled(control.click == nil)
			if i == 1 {
				button.MaximizeButton()
			}
			hovered := button.Hovered()
			button.Draw(func(p *ui.Painter, r ui.Rect) {
				icon := colors.TextMuted
				if hovered {
					bg := colors.SurfaceHover
					if i == 2 {
						bg = colors.Danger
						icon = ui.Hex("#FFFFFF")
					}
					p.Fill(r, bg, 6)
				}
				x, y := r.X+r.W/2-5, r.Y+r.H/2-5
				var path ui.Path
				switch i {
				case 0:
					path.MoveTo(x, y+6)
					path.LineTo(x+10, y+6)
				case 1:
					if maximized {
						path.MoveTo(x+3, y+2)
						path.LineTo(x+3, y)
						path.LineTo(x+10, y)
						path.LineTo(x+10, y+7)
						path.LineTo(x+8, y+7)
						x, y = x-1, y+3
					}
					path.MoveTo(x, y)
					path.LineTo(x+8, y)
					path.LineTo(x+8, y+8)
					path.LineTo(x, y+8)
					path.Close()
				case 2:
					path.MoveTo(x, y)
					path.LineTo(x+10, y+10)
					path.MoveTo(x+10, y)
					path.LineTo(x, y+10)
				}
				p.StrokePath(&path, 1.3, icon)
			})
			if button.Clicked() && control.click != nil {
				control.click()
			}
		}
	})
}

func (m *Model) serviceBuildLabel(status api.Status) string {
	build := status.Version
	if build == "" || build == "unknown" {
		build = m.Text("serviceUnknownVersion")
	}
	if status.APIVersion > 0 {
		return fmt.Sprintf(m.Text("serviceBuildAPI"), build, status.APIVersion)
	}
	return fmt.Sprintf(m.Text("serviceBuild"), build)
}

func (m *Model) serviceVersionWarning(status api.Status) string {
	switch status.Compatibility() {
	case api.ServiceSchemaOlder:
		return m.Text("serviceOlderSchema")
	case api.ServiceSchemaNewer:
		return m.Text("serviceNewerSchema")
	case api.LegacyServiceBuild:
		return fmt.Sprintf(m.Text("serviceLegacyBuild"), status.Version)
	case api.ServiceBuildUnreported:
		return m.Text("serviceNoBuild")
	default:
		return ""
	}
}

func (m *Model) statusBar(c *ui.Context, status api.Status, attempts []engine.AttemptView, online bool, offlineLabel string, lastErr error) {
	colors := pal(c)
	running := 0
	for _, attempt := range attempts {
		if attemptRunning(attempt) {
			running++
		}
	}

	statusKey, pulse := statusServiceState(status, online, offlineLabel, running > 0, m.WindowVisible())
	dotColor := colors.Success
	switch {
	case !online || statusKey == "serviceRecoveryFailed":
		dotColor = colors.Danger
	case statusKey == "paused" || statusKey == "daemonStarting":
		dotColor = colors.Warning
	case running > 0:
		dotColor = colors.Info
	}

	showHealth := online && status.Health != nil
	width, _ := c.Size()
	actions := func() {
		if statusTextButton(c, fmt.Sprintf("%s %d/%d", m.Text("statusQuotaHour"), status.Watch.Hour, status.Watch.HourLimit)).Clicked() {
			m.JumpToLimits()
		}
		if statusTextButton(c, fmt.Sprintf("%s %d/%d", m.Text("statusQuotaDay"), status.Watch.Day, status.Watch.DayLimit)).Clicked() {
			m.JumpToLimits()
		}
		if m.configReadySnapshot() {
			cfgSnap, _ := m.ConfigAndMetrics()
			autoPostLabel := m.Text("topAutoPostOff")
			if cfgSnap.Config.Watch.AutoPost {
				autoPostLabel = m.Text("topAutoPostOn")
			}
			if statusTextButton(c, autoPostLabel).Clicked() {
				m.JumpToPublishSettings()
			}
		}

		errMsg := m.statusBarError(offlineLabel, lastErr)
		if errMsg != "" {
			invalidModel := m.invalidModelSelectionNotice() != ""
			if invalidModel {
				btn := ui.ButtonBase(c).
					Shrink(1).
					MinWidth(0).
					PaddingX(6).
					PaddingY(2).
					Cursor(ui.CursorPointer).
					Radius(5)
				if btn.Hovered() {
					btn.Background(colors.SurfaceHover)
				}
				btn.Children(func() {
					ui.Text(c, errMsg).
						FontSize(12).
						TextColor(colors.Danger).
						Shrink(1).
						MinWidth(0).
						MaxWidth(320).
						MaxLines(1).
						Ellipsis("...")
				})
				if btn.Clicked() {
					m.JumpToModelSettings()
				}
			} else {
				ui.Text(c, errMsg).
					FontSize(12).
					TextColor(colors.Danger).
					Shrink(1).
					MinWidth(0).
					MaxWidth(320).
					MaxLines(1).
					Ellipsis("...")
			}
		}
	}
	ui.Row(c).
		FillWidth().
		Background(colors.SurfaceMuted).
		BorderWidth(1, 0, 0, 0).
		BorderColor(colors.Border).
		PaddingX(14).
		PaddingY(4).
		Gap(8).
		AlignItems(ui.Center).
		Wrap().
		Shrink(0).
		Children(func() {
			uiStatusDot(c, dotColor, pulse)
			ui.Text(c, m.Text(statusKey)).FontSize(12).TextColor(colors.Text).NoWrap()

			if showHealth {
				for _, text := range m.discoveryHealthLabels(status.Health) {
					ui.Text(c, text).FontSize(12).TextColor(colors.TextMuted).NoWrap()
				}
			}

			if width < 560 {
				actions()
			} else {
				ui.Spacer(c)
				ui.Row(c).Gap(3).AlignItems(ui.Center).Wrap().Shrink(0).Children(actions)
			}
		})
}

func statusTextButton(c *ui.Context, label string) ui.Element {
	colors := pal(c)
	btn := ui.ButtonBase(c).
		PaddingX(6).
		PaddingY(2).
		Cursor(ui.CursorPointer).
		Radius(5).
		Transition(uiColorTransition).
		Shrink(0)
	if btn.Hovered() {
		btn.Background(colors.SurfaceHover)
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(colors.TextMuted).NoWrap()
	})
	return btn
}

func statusLocalTime(at time.Time) string {
	local := at.Local()
	now := time.Now()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return local.Format("15:04")
	}
	return local.Format("01-02 15:04")
}

func statusServiceState(status api.Status, online bool, offlineLabel string, running, visible bool) (string, bool) {
	if !online {
		return offlineLabel, false
	}
	pulse := running && visible
	if health := status.Health; health != nil {
		if label := daemonReadinessLabel(health); label != "" {
			return label, pulse
		}
	} else if status.Paused {
		return "paused", false
	}
	return "online", pulse
}

func daemonReadinessLabel(health *api.DaemonHealth) string {
	switch health.Readiness {
	case api.DaemonReady:
		return ""
	case api.DaemonRecoveryFailed:
		return "serviceRecoveryFailed"
	default:
		return "daemonStarting"
	}
}

func (m *Model) discoveryHealthLabels(health *api.DaemonHealth) []string {
	var labels []string
	if health.DiscoveryPaused {
		labels = append(labels, m.Text("discoveryPaused"))
	}
	if summary := health.PollSummary; summary != nil {
		if summary.RateLimited {
			rateLimit := m.Text("pollRateLimited")
			if at := summary.RateLimitResetAt; at != nil {
				rateLimit = fmt.Sprintf(m.Text("pollRateLimitReset"), statusLocalTime(*at))
			}
			labels = append(labels, rateLimit)
		}
		switch summary.FailureKind {
		case "settings":
			labels = append(labels, m.Text("pollSettingsFailed"))
		case "identity":
			labels = append(labels, m.Text("pollIdentityFailed"))
		case "open_pulls":
			labels = append(labels, m.Text("pollOpenPullsFailed"))
		}
		if summary.FailedOwners != 0 || summary.FailedRepos != 0 || summary.SkippedRepos != 0 {
			labels = append(labels, fmt.Sprintf(m.Text("pollAffected"), summary.FailedOwners, summary.FailedRepos, summary.SkippedRepos))
		}
	}
	lastSuccess := m.Text("pollNoSuccess")
	if at := health.LastSuccessfulPollAt; at != nil {
		lastSuccess = fmt.Sprintf(m.Text("pollLastSuccess"), statusLocalTime(*at))
	}
	return append(labels, lastSuccess)
}

func hideStartupProbeErrors(offlineLabel string) bool {
	return offlineLabel == "serviceStarting" || offlineLabel == "serviceStartFailed"
}

func (m *Model) invalidModelSelectionNotice() string {
	if !m.cfgFormInit {
		return ""
	}
	selection := strings.TrimSpace(m.cfgForm.Model)
	statuses, _ := m.providerStateSnapshot()
	if selection == "" || validModelOrPoolSelectionLocal(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, selection) {
		return ""
	}
	if store.IsPoolSyntax(selection) {
		return fmt.Sprintf(m.Text("invalidModelSelection"), selection, "(pool)")
	}
	provider, _, err := llm.ParseModelSelection(selection)
	if err != nil || provider == "" {
		provider = "(invalid)"
	}
	return fmt.Sprintf(m.Text("invalidModelSelection"), selection, provider)
}

func (m *Model) statusBarError(offlineLabel string, lastErr error) string {
	if !(m.ActivePage() == PageConfig && m.ConfigSubPage() == ConfigSubModel) {
		if notice := m.invalidModelSelectionNotice(); notice != "" {
			return notice
		}
	}
	if offlineLabel == "serviceStartFailed" {
		return m.Text("serviceStartHelp")
	}
	if err := m.ActionError(); err != nil {
		return firstLine(err.Error())
	}
	if lastErr != nil && !hideStartupProbeErrors(offlineLabel) {
		return firstLine(lastErr.Error())
	}
	return ""
}

func (m *Model) panelWarning(label string, p panelFreshness) string {
	if p.err == nil {
		return ""
	}
	reason := firstLine(p.err.Error())
	if p.lastSuccess.IsZero() {
		return fmt.Sprintf(m.Text("refreshUnavailable"), m.Text(label), reason)
	}
	return fmt.Sprintf(m.Text("refreshStale"), m.Text(label), p.lastSuccess.Local().Format("2006-01-02 15:04:05"), reason)
}

func (m *Model) refreshWarningMessages(online bool, refresh refreshState) []string {
	if !online {
		return nil
	}
	var messages []string
	for _, panel := range []struct {
		label string
		state panelFreshness
	}{
		{"attempts", refresh.attempts},
		{"prs", refresh.prs},
		{"refreshDrafts", refresh.drafts},
		{"navTelemetry", refresh.metrics},
	} {
		if message := m.panelWarning(panel.label, panel.state); message != "" {
			messages = append(messages, message)
		}
	}
	return messages
}

func (m *Model) warningsBanner(c *ui.Context, messages []string) {
	if len(messages) == 0 {
		return
	}
	colors := pal(c)
	ui.Column(c).
		FillWidth().
		Background(tinted(colors.Warning, colors.Dark)).
		BorderWidth(0, 0, 1, 0).
		BorderColor(colors.Warning.Alpha(0.35)).
		PaddingX(20).
		PaddingY(3).
		Gap(1).
		Shrink(0).
		Children(func() {
			for _, message := range messages {
				ui.Text(c, message).FontSize(12).TextColor(colors.Text).MaxLines(1).Ellipsis("...")
			}
		})
}

func (m *Model) sidebar(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, allGroups []RepoGroup, attention []Attention) []RepoGroup {
	pal := pal(c)
	var filtered []RepoGroup

	ui.Column(c).
		Fill().
		BorderWidth(0, 1, 0, 0).
		BorderColor(pal.Border).
		Padding(20, 24).
		Gap(10).
		Children(func() {
			m.workbenchTabs(c, len(attention))
			if m.WBMode() == wbModeInbox {
				filtered = m.sidebarInbox(c, attention, attempts, prs)
				return
			}
			query, filter := m.searchQuery, m.filterTab
			m.searchBox(c, &m.searchQuery, "searchPR")
			m.filterTabs(c)
			if query != m.searchQuery || filter != m.filterTab {
				m.mu.Lock()
				m.notification = m.notification.prOnly()
				m.mu.Unlock()
			}

			filtered = m.filteredGroups(allGroups)
			selRepo, selNum := m.listSelection(filtered)

			if len(allGroups) == 0 {
				m.sidebarEmpty(c, m.Text("empty"))
				return
			}
			if len(filtered) == 0 {
				m.sidebarEmpty(c, m.Text("noMatches"))
				if width, _ := c.Size(); width < compactWidth && uiButtonSmall(c, m.Text("clearFilters"), btnSecondary).Clicked() {
					m.searchQuery, m.filterTab = "", 0
				}
				return
			}

			ui.Scroll(c).Grow(1).Children(func() {
				ui.Column(c).Gap(8).Padding(0, 4, 8, 0).Children(func() {
					for _, group := range filtered {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Padding(4, 0, 0, 0).Children(func() {
							ui.Text(c, group.Repo).FontSize(12).Bold().TextColor(pal.TextMuted)
						})
						for _, item := range group.Items {
							item := item
							selected := item.Repo == selRepo && item.Number == selNum
							m.sidebarItemCard(c, item, selected)
						}
					}
				})
			})
		})
	return filtered
}

func (m *Model) enqueueModeParams() (effort string, full bool) {
	switch m.enqueueModeIdx {
	case 1:
		return "high", true
	case 2:
		return "low", false
	default:
		return "", false
	}
}

func attentionKindKey(kind AttentionKind) string {
	switch kind {
	case AttentionFailed:
		return "attnFailed"
	case AttentionPublish:
		return "attnPublish"
	case AttentionDraft:
		return "attnDraft"
	case AttentionAccess:
		return "attnAccess"
	}
	return ""
}

func (m *Model) inboxActiveStrip(c *ui.Context, running, queued int) {
	pal := pal(c)
	btn := ui.ButtonBase(c).
		FillWidth().
		Padding(8, 10, 8, 10).
		Cursor(ui.CursorPointer).
		Shrink(0)
	bg, border := pal.Surface, pal.Border
	if btn.Hovered() {
		bg = pal.SurfaceHover
	}
	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		drawRoundedSurface(p, r, bg, border, 6)
	}).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("inboxActive"), running, queued)).
			FontSize(12).
			Bold().
			TextColor(pal.Text).
			MaxLines(1).
			Ellipsis("...")
	})
	if btn.Clicked() {
		m.queueFilter = 1
		if running == 0 {
			m.queueFilter = 2
		}
		m.SetWBMode(wbModeJobs)
	}
}

func (m *Model) attentionGroupHeader(c *ui.Context, kind AttentionKind, canRetryAll bool) {
	pal := pal(c)
	ui.Row(c).
		Key("attention-kind:"+string(kind)).
		FillWidth().
		Gap(6).
		AlignItems(ui.Center).
		Padding(4, 0, 0, 0).
		Children(func() {
			ui.Text(c, m.Text(attentionKindKey(kind))).
				FontSize(12).
				Bold().
				TextColor(pal.TextMuted)
			if kind == AttentionFailed && canRetryAll {
				ui.Spacer(c)
				if uiButtonSmall(c, m.Text("retryAll"), btnDanger).Clicked() {
					m.Run(m.RetryAll)
				}
			}
		})
}

func (m *Model) attentionLine(attention Attention) string {
	item := attention.Item
	switch attention.Kind {
	case AttentionFailed:
		if item.View.Last != nil {
			return m.Text(explainAttemptError(*item.View.Last).key)
		}
	case AttentionPublish:
		return m.Text("attnPublishLine")
	case AttentionDraft:
		kept, total := m.postableCountsSummary(item.Summary)
		if total == 0 {
			return m.Text("attnDraftNone")
		}
		return fmt.Sprintf(m.Text("attnDraftLine"), kept)
	case AttentionAccess:
		return m.repoAccessText(attention.Access)
	}
	return ""
}

func (m *Model) attentionActionLabel(kind AttentionKind, item PRItem) string {
	switch kind {
	case AttentionPublish:
		return m.Text("attnDoPublish")
	case AttentionDraft:
		return m.Text("attnDoDraft")
	case AttentionFailed:
		if item.View.Last != nil && explainAttemptError(*item.View.Last).primary == suggestModel {
			return m.Text("suggestModel")
		}
		return m.Text("attnDoFailure")
	case AttentionAccess:
		return m.Text("attnDoAccess")
	}
	return ""
}

func (m *Model) openAttentionCard(attention Attention) {
	if attention.Kind == AttentionAccess {
		m.openRepoList(attention.Repo)
	} else {
		m.openReview(attention.Repo, attention.Number)
	}
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) runAttentionAction(attention Attention) {
	m.openAttentionCard(attention)
	switch attention.Kind {
	case AttentionDraft:
		// The draft action opens Results even if History was last selected.
		m.historyDraft = ""
	case AttentionPublish:
		// More than one uncertain publication: show the individual choices in
		// the PR details instead of silently choosing one to reconcile.
		if len(attention.Item.PendingDrafts) == 1 {
			pending := attention.Item.PendingDrafts[0]
			if pending.PublishIntentID != "" && !m.isPostingDraft(pending.ID) {
				m.Run(m.publishPreviewAction(pending.ID, pending.PublishIntentID))
			}
		}
	case AttentionFailed:
		if attention.Item.View.Last != nil && explainAttemptError(*attention.Item.View.Last).primary == suggestModel {
			m.JumpToModelSettings()
		}
	}
}

func (m *Model) attentionActionRow(c *ui.Context, attention Attention, kind AttentionKind, primary bool) {
	pal := pal(c)
	attention.Kind = kind
	ui.Row(c).Key("next:" + string(kind)).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
		style := btnSecondary
		if primary {
			style = btnPrimary
		}
		if uiButtonSmall(c, m.attentionActionLabel(kind, attention.Item), style).Clicked() {
			m.runAttentionAction(attention)
		}
		if line := m.attentionLine(attention); line != "" {
			color := pal.TextMuted
			if kind == AttentionFailed {
				color = pal.Danger
			}
			ui.Text(c, line).Grow(1).MinWidth(0).FontSize(12).TextColor(color).MaxLines(2).Ellipsis("...")
		}
	})
}

func (m *Model) attentionCard(c *ui.Context, attention Attention, selected bool) {
	pal := pal(c)
	key := fmt.Sprintf("attention:%s#%d", attention.Repo, attention.Number)
	if attention.Kind == AttentionAccess {
		key = "attention:access:" + attention.Repo
	}
	row := ui.Column(c).
		Key(key).
		FillWidth().
		Padding(10, 12, 10, 12).
		Gap(6).
		Transition(uiCardTransition)
	row.Draw(func(p *ui.Painter, r ui.Rect) {
		drawListRow(p, r, pal, row.Hovered(), selected)
	}).
		Children(func() {
			btn := ui.ButtonBase(c).FillWidth().Cursor(ui.CursorPointer)
			btn.Children(func() {
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						if attention.Kind == AttentionAccess {
							ui.Text(c, repoAccessHeading(attention.Access)).
								FontSize(13).
								Bold().
								TextColor(pal.Text).
								Grow(1).
								Shrink(1).
								MinWidth(0).
								MaxLines(1).
								Ellipsis("...")
						} else {
							ui.Text(c, prRef(attention.Repo, attention.Number)).FontSize(12).Bold().TextColor(pal.Accent).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("...")
							if author := attention.Item.Author; author != "" {
								ui.Text(c, "@"+author).FontSize(12).TextColor(pal.TextMuted).MaxWidthPercent(40).MaxLines(1).Ellipsis("...")
							}
						}
					})
					if attention.Item.Title != "" {
						ui.Text(c, attention.Item.Title).FontSize(14).Bold().TextColor(pal.Text).MaxLines(2).Ellipsis("...")
					}
				})
			})
			if btn.Clicked() {
				m.openAttentionCard(attention)
			}
			m.attentionActionRow(c, attention, attention.Kind, true)
			for _, kind := range attention.Secondary {
				m.attentionActionRow(c, attention, kind, false)
			}
		})
}

func (m *Model) setupRowsForPulls(cfgSnap api.ConfigSnapshot, prs []engine.PRView) []repoRow {
	form := m.cfgForm
	if !m.cfgFormInit {
		form = newConfigForm(cfgSnap.Config)
	}
	return effectiveRepoRows(form, prs)
}

func (m *Model) sidebarInbox(c *ui.Context, attention []Attention, attempts []engine.AttemptView, prs []engine.PRView) []RepoGroup {
	var steps []setupStep
	if m.configReadySnapshot() {
		status, _, _, _, _, online, _ := m.refreshSnapshot()
		cfgSnap, _ := m.ConfigAndMetrics()
		steps = m.setupSteps(online, cfgSnap, status, m.setupRowsForPulls(cfgSnap, prs))
	}
	running, queued := 0, 0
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
	if running != 0 || queued != 0 {
		m.inboxActiveStrip(c, running, queued)
	}
	filtered := inboxGroups(attention)
	selRepo, selNum := m.listSelection(filtered)
	canRetryAll := slices.ContainsFunc(prs, canRetryPR)
	ui.Scroll(c).Grow(1).Children(func() {
		ui.Column(c).Gap(10).Padding(0, 4, 8, 0).Children(func() {
			if len(attention) == 0 {
				m.setupChecklist(c, steps)
				m.sidebarEmpty(c, m.Text("inboxEmpty"))
				return
			}
			lastKind := AttentionKind("")
			failedGroup := false
			retryHeader := func() {
				// If every retryable error is on a card in an earlier group,
				// offer the action under a failure header, not under repo access.
				if !failedGroup && canRetryAll {
					m.attentionGroupHeader(c, AttentionFailed, true)
					failedGroup = true
				}
			}
			for _, attention := range attention {
				if attention.Kind != lastKind {
					if attention.Kind == AttentionAccess {
						retryHeader()
					}
					m.attentionGroupHeader(c, attention.Kind, canRetryAll)
					lastKind = attention.Kind
					failedGroup = failedGroup || lastKind == AttentionFailed
				}
				selected := attention.Kind != AttentionAccess && attention.Repo == selRepo && attention.Number == selNum
				m.attentionCard(c, attention, selected)
			}
			retryHeader()
			m.setupChecklist(c, steps)
		})
	})
	return filtered
}

func (m *Model) jobsQueue(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, allGroups []RepoGroup, resolved map[string]bool) {
	reviewable := map[string]bool{}
	for _, g := range allGroups {
		for _, it := range g.Items {
			reviewable[prKeyForParts(it.Repo, it.Number)] = true
		}
	}
	prByKey := make(map[string]engine.PRView, len(prs))
	for _, view := range prs {
		prByKey[prKeyForParts(view.Key.FullName(), view.Key.Number)] = view
	}

	uiSegmented(c, &m.queueFilter, []string{
		m.Text("qAllJobs"),
		m.Text("running"),
		m.Text("queued"),
		m.Text("error"),
		m.Text("qDone"),
	}, "wb-queue-filter")

	ui.Scroll(c).Key(fmt.Sprintf("runs:%d", m.queueFilter)).Grow(1).Children(func() {
		ui.Column(c).Gap(8).Padding(0, 4, 8, 0).Children(func() {
			shown := 0
			for _, entry := range queueEntries(attempts, prs) {
				if !matchesQueueFilter(entry, m.queueFilter, resolved) {
					continue
				}
				shown++
				if entry.pr != nil {
					view := *entry.pr
					canInspect := reviewable[prKeyForParts(view.Key.FullName(), view.Key.Number)]
					m.queuePRCard(c, view, canInspect)
					continue
				}
				attempt := *entry.attempt
				repo, number := attemptPRParts(attempt)
				prKey := prKeyForParts(repo, number)
				canInspect := reviewable[prKey]
				canRetry := canRetryAttempt(attempt, prByKey[prKey])
				m.queueAttempt(c, attempt, prByKey[prKey].Title, canInspect, canRetry)
			}
			if shown == 0 {
				m.sidebarEmpty(c, m.Text("qNoJobs"))
				if m.queueFilter != 0 && uiButtonSmall(c, m.Text("clearFilters"), btnSecondary).Clicked() {
					m.queueFilter = 0
				}
			}
		})
	})
}

func (m *Model) searchBox(c *ui.Context, query *string, hint string) {
	pal := pal(c)
	ui.Row(c).
		FillWidth().
		PaddingX(10).
		PaddingY(6).
		AlignItems(ui.Center).
		Gap(6).
		Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawRoundedSurface(p, r, pal.SurfaceMuted, pal.BorderStrong, 6)
		}).
		Children(func() {
			ui.Text(c, "/").FontSize(13).Bold().TextColor(pal.Accent).Shrink(0)
			ui.TextInputBase(c, query).
				Grow(1).
				Placeholder(m.Text(hint)).
				FontSize(13).
				TextColor(pal.Text)
			if *query != "" {
				if uiButtonStyled(c, "X", btnSecondary, 9, 3.5, 12.5).Label(m.Text("clearFilters")).Clicked() {
					*query = ""
				}
			}
		})
}

func (m *Model) filterTabs(c *ui.Context) {
	uiSegmented(c, &m.filterTab, []string{
		m.Text("filterAll"),
		m.Text("filterPending"),
		m.Text("filterActive"),
		m.Text("filterError"),
	}, "sidebar-filter-active")
}

func (m *Model) sidebarEmpty(c *ui.Context, msg string) {
	pal := pal(c)
	ui.Column(c).
		FillWidth().
		Padding(18).
		Center().
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Text(c, msg).FontSize(13).Bold().TextColor(pal.TextMuted)
		})
}

func (m *Model) sidebarItemCard(c *ui.Context, item PRItem, selected bool) {
	pal := pal(c)
	key := fmt.Sprintf("pr:%s#%d", item.Repo, item.Number)
	hasError := item.Badge == BadgeError

	var selectClicked bool
	row := ui.Column(c).
		Key(key).
		FillWidth().
		Padding(10, 12, 10, 12).
		Gap(6).
		Transition(uiCardTransition)
	row.Draw(func(p *ui.Painter, r ui.Rect) {
		drawListRow(p, r, pal, row.Hovered(), selected)
	}).
		Children(func() {
			selBtn := ui.ButtonBase(c).
				FillWidth().
				Cursor(ui.CursorPointer)
			selBtn.Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("#%d", item.Number)).
							FontSize(12).
							Bold().
							TextColor(pal.Accent).
							Grow(1).
							Shrink(1).
							MinWidth(0).
							MaxLines(1).
							Ellipsis("...")
						if text := badgeText(m, item.Badge); text != "" {
							uiBadge(c, text, badgeTone(item.Badge))
						}
					})
					if item.Title != "" {
						ui.Text(c, item.Title).
							FontSize(14).
							Bold().
							TextColor(pal.Text).
							MaxLines(2).
							Ellipsis("...")
					}
					if !hasError && item.HasDraft {
						if kept, postable := m.postableCountsSummary(item.Summary); postable > 0 {
							ui.Text(c, fmt.Sprintf(m.Text("keptCount"), kept, postable)).FontSize(12).Bold().TextColor(pal.TextDim)
						}
					}
				})
			})
			if selBtn.Clicked() {
				selectClicked = true
			}

			if hasError && item.View.Last != nil {
				ex := explainAttemptError(*item.View.Last)
				primary, _ := m.visibleSuggestions(ex, item.View)
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, m.Text(ex.key)).
						FontSize(12).
						Bold().
						TextColor(pal.Danger).
						Grow(1).
						Shrink(1).
						MinWidth(0).
						MaxLines(2).
						Ellipsis("...")
					if primary != suggestNone && uiButtonSmall(c, m.explanationSuggestionLabel(ex, primary), btnPrimary).Clicked() {
						m.runSuggestion(primary, item.Repo, item.Number)
					}
				})
			} else if item.Badge != BadgeRunning && item.Badge != BadgeQueued && item.Badge != BadgePending {
				if ex, ok := explainPR(item.View); ok {
					ui.Text(c, m.Text(ex.key)).
						FontSize(12).
						TextColor(pal.TextMuted).
						MaxLines(2).
						Ellipsis("...")
				}
			}
		})

	if selectClicked {
		m.openReview(item.Repo, item.Number)
		if m.Redraw != nil {
			m.Redraw()
		}
	}
}
