package tray

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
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
		m.sidebarWidth = 380
	} else if m.sidebarWidth < 240 {
		m.sidebarWidth = 240
	}

	dark := c.Theme() != nil && c.Theme().Dark
	switch m.ThemeMode() {
	case 1:
		dark = false
	case 2:
		dark = true
	}
	colors := paletteFor(dark)

	activeRuns := activeRunCount(attempts, prs)
	ui.Themed(c, uiTheme(dark)).Fill().Background(colors.Canvas).Children(func() {
		ui.Column(c).Fill().Children(func() {
			m.topBar(c, status, online, offlineLabel, allGroups, activeRuns)
			m.compactNavRow(c, allGroups, status.RepoAccess, activeRuns)
			m.warningsBanner(c, m.shellWarnings(status, online, refresh))
			m.sectionTabs(c)
			m.beginCfgFieldsFrame()
			page := m.ActivePage()
			if page != PageRuns {
				m.setManualReviewOpen(false)
				m.closeWorkerStream()
			}
			switch page {
			case PageRuns:
				m.runsPage(c, status, attempts, prs, allGroups, drafts)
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

const topBarHeight = 52

func (m *Model) topBar(c *ui.Context, status api.Status, online bool, offlineLabel string, groups []RepoGroup, activeRuns int) {
	colors := pal(c)
	width, _ := c.Size()
	compact := width < compactWidth
	ui.Row(c).FillWidth().Height(topBarHeight).Background(colors.Surface).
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
				m.primaryNav(c, groups, status.RepoAccess, activeRuns, topBarHeight)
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

func (m *Model) compactNavRow(c *ui.Context, groups []RepoGroup, access []gh.RepoAccess, activeRuns int) {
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
			m.primaryNav(c, groups, access, activeRuns, 38)
		})
}

func (m *Model) primaryNav(c *ui.Context, groups []RepoGroup, access []gh.RepoAccess, activeRuns int, barHeight float32) {
	colors := pal(c)
	wbBadge := len(attentionItems(groups, access))
	items := []struct {
		label string
		badge int
	}{
		{m.Text("navWorkbench"), wbBadge},
		{m.Text("navRuns"), activeRuns},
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

	if status.Health != nil {
		running = status.Running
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
	narrow := width < 560
	var healthLabels []string
	if showHealth {
		healthLabels = m.discoveryHealthLabels(status.Health)
	}
	actions := func() {
		if online {
			prLimit := effectivePRConcurrency(status)
			prLabel := fmt.Sprintf("%s %d/%d", m.Text("statusPRSlots"), running, prLimit)
			prTip := fmt.Sprintf(m.Text("statusPRSlotsTip"), running, prLimit, status.Ready)
			if statusTextButton(c, prLabel).Tooltip(prTip).Clicked() {
				m.JumpToLiveRuns()
			}
			if status.Workers != nil {
				w := status.Workers
				workerLabel := fmt.Sprintf("%s %d/%d", m.Text("statusWorkerSlots"), w.Active, w.Limit)
				if w.Waiting > 0 {
					workerLabel += fmt.Sprintf(" (+%d)", w.Waiting)
				}
				workerTip := fmt.Sprintf(m.Text("statusWorkerSlotsTip"), w.Active, w.Limit, w.Waiting)
				if btip := poolBucketsTooltip(w.Buckets); btip != "" {
					workerTip += "\n" + btip
				}
				if statusTextButton(c, workerLabel).Tooltip(workerTip).Clicked() {
					m.JumpToLiveRuns()
				}
			}
		}
		if statusTextButton(c, fmt.Sprintf("%s %d/%d", m.Text("statusQuotaHour"), status.Watch.Hour, status.Watch.HourLimit)).Clicked() {
			m.JumpToLimits()
		}
		if statusTextButton(c, fmt.Sprintf("%s %d/%d", m.Text("statusQuotaDay"), status.Watch.Day, status.Watch.DayLimit)).Clicked() {
			m.JumpToLimits()
		}
		if m.configReadySnapshot() {
			cfgSnap, _ := m.ConfigAndMetrics()
			autoPostLabel := m.Text("topAutoPostOff")
			if cfgSnap.Config.AnyAutoPostEnabled() {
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
	ui.Column(c).
		FillWidth().
		Background(colors.SurfaceMuted).
		BorderWidth(1, 0, 0, 0).
		BorderColor(colors.Border).
		PaddingX(14).
		PaddingY(4).
		Gap(4).
		Shrink(0).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				uiStatusDot(c, dotColor, pulse)
				ui.Text(c, m.Text(statusKey)).FontSize(12).TextColor(colors.Text).NoWrap()
				if narrow {
					if len(healthLabels) > 0 {
						label := fmt.Sprintf(m.Text("statusHealthDetails"), len(healthLabels))
						btn := uiButtonSmall(c, label, btnQuiet).
							Role(ui.RoleDisclosure).
							Label(label).
							Expanded(m.statusHealthOpen).
							Tooltip(strings.Join(healthLabels, "\n")).
							FocusRing(true)
						if btn.Clicked() {
							m.statusHealthOpen = !m.statusHealthOpen
						}
					}
					actions()
				} else {
					for _, text := range healthLabels {
						ui.Text(c, text).FontSize(12).TextColor(colors.TextMuted).NoWrap()
					}
					ui.Spacer(c)
					ui.Row(c).Gap(3).AlignItems(ui.Center).Wrap().Shrink(0).Children(actions)
				}
			})
			if narrow && m.statusHealthOpen && len(healthLabels) > 0 {
				ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
					for _, text := range healthLabels {
						ui.Text(c, text).FontSize(12).TextColor(colors.TextMuted).MaxLines(1).Ellipsis("...")
					}
				})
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
		case "timeout":
			labels = append(labels, m.Text("pollTimeout"))
		case "open_pulls":
			labels = append(labels, m.Text("pollOpenPullsFailed"))
		}
		if affected := m.pollAffectedLabel(summary); affected != "" {
			labels = append(labels, affected)
		}
	}
	lastSuccess := m.Text("pollNoSuccess")
	if at := health.LastSuccessfulPollAt; at != nil {
		lastSuccess = fmt.Sprintf(m.Text("pollLastSuccess"), statusLocalTime(*at))
	}
	return append(labels, lastSuccess)
}

func (m *Model) pollAffectedLabel(summary *api.PollSummary) string {
	if summary == nil {
		return ""
	}
	var parts []string
	add := func(n int, oneKey, manyKey string) {
		if n <= 0 {
			return
		}
		if n == 1 {
			parts = append(parts, fmt.Sprintf(m.Text(oneKey), n))
			return
		}
		parts = append(parts, fmt.Sprintf(m.Text(manyKey), n))
	}
	add(summary.FailedOwners, "pollFailedOwnerOne", "pollFailedOwners")
	add(summary.FailedRepos, "pollFailedRepoOne", "pollFailedRepos")
	add(summary.SkippedRepos, "pollSkippedRepoOne", "pollSkippedRepos")
	return strings.Join(parts, m.Text("pollAffectedSep"))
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

func isHexToken(s string) bool {
	if len(s) < 7 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func parseDraftIDRef(draftID string) (string, int, bool) {
	id := strings.TrimSpace(draftID)
	if id == "" || isReplyDraftID(id) {
		return "", 0, false
	}
	parts := strings.Split(id, "-")
	if len(parts) >= 4 && isPositiveDigits(parts[len(parts)-1]) && isHexToken(parts[len(parts)-2]) && isPositiveDigits(parts[len(parts)-3]) {
		repo := strings.Join(parts[:len(parts)-3], "-")
		num, err := strconv.Atoi(parts[len(parts)-3])
		if err == nil && repo != "" && num > 0 {
			return repo, num, true
		}
	}
	if len(parts) >= 3 && isHexToken(parts[len(parts)-1]) && isPositiveDigits(parts[len(parts)-2]) {
		repo := strings.Join(parts[:len(parts)-2], "-")
		num, err := strconv.Atoi(parts[len(parts)-2])
		if err == nil && repo != "" && num > 0 {
			return repo, num, true
		}
	}
	return "", 0, false
}

func trimDraftIDToken(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "draft ")
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"'`)
	if end := strings.IndexAny(s, `;:, "'`+"\t\r\n()[]"); end >= 0 {
		s = s[:end]
	}
	return strings.TrimSpace(s)
}

func extractQuotedDraftID(msg string) string {
	lower := strings.ToLower(msg)
	const prefix = `draft "`
	idx := strings.Index(lower, prefix)
	if idx < 0 {
		return ""
	}
	rest := msg[idx+len(prefix):]
	end := strings.IndexByte(rest, '"')
	if end <= 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

func extractTrailingDraftID(msg, marker string) string {
	lower := strings.ToLower(msg)
	idx := strings.Index(lower, marker)
	if idx < 0 {
		return ""
	}
	after := strings.TrimSpace(msg[idx+len(marker):])
	if !strings.HasPrefix(after, ":") {
		return ""
	}
	return trimDraftIDToken(strings.TrimPrefix(after, ":"))
}

func extractReconcileDraftID(msg string) string {
	lower := strings.ToLower(msg)
	const marker = "draft publication needs reconciliation"
	idx := strings.Index(lower, marker)
	if idx < 0 {
		idx = strings.Index(lower, "needs reconciliation")
		if idx < 0 {
			return ""
		}
	}
	if id := extractTrailingDraftID(msg, marker); id != "" {
		return id
	}
	if idx > 0 {
		prefix := strings.TrimSpace(msg[:idx])
		if strings.HasSuffix(prefix, ":") {
			prefix = strings.TrimSpace(strings.TrimSuffix(prefix, ":"))
			if lastColon := strings.LastIndex(prefix, ":"); lastColon >= 0 {
				prefix = strings.TrimSpace(prefix[lastColon+1:])
			}
			if id := trimDraftIDToken(prefix); id != "" && !strings.ContainsAny(id, " \t") {
				return id
			}
		}
	}
	return ""
}

func (m *Model) resolveDraftPRRef(draftID string) string {
	draftID = strings.TrimSpace(draftID)
	if draftID == "" {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.drafts {
		if strings.EqualFold(d.ID, draftID) && d.Owner != "" && d.Repo != "" && d.Number > 0 {
			return prRef(d.Owner+"/"+d.Repo, d.Number)
		}
	}
	if d, ok := m.fullDrafts[draftID]; ok && d.Owner != "" && d.Repo != "" && d.Number > 0 {
		return prRef(d.Owner+"/"+d.Repo, d.Number)
	}
	for _, a := range m.attempts {
		if strings.EqualFold(a.DraftID, draftID) {
			if repo, num := attemptPRParts(a); repo != "" && num > 0 {
				return prRef(repo, num)
			}
		}
	}
	for _, c := range []*publishConfirmation{m.confirmation, m.posting} {
		if c != nil && strings.EqualFold(c.draftID, draftID) && c.repo != "" && c.number > 0 {
			return prRef(c.repo, c.number)
		}
	}
	if m.discardPrompt != nil && strings.EqualFold(m.discardPrompt.draftID, draftID) && m.discardPrompt.target != "" {
		return m.discardPrompt.target
	}
	if repoPart, num, ok := parseDraftIDRef(draftID); ok {
		var matched string
		for _, pr := range m.prs {
			if strings.EqualFold(pr.Key.Repo, repoPart) && pr.Key.Number == num {
				if matched != "" && !strings.EqualFold(matched, pr.Key.String()) {
					matched = ""
					break
				}
				matched = pr.Key.String()
			}
		}
		if matched != "" {
			return matched
		}
		return prRef(repoPart, num)
	}
	return ""
}

func (m *Model) formatActionError(err error) string {
	if err == nil {
		return ""
	}
	msg := firstLine(err.Error())
	lower := strings.ToLower(msg)
	var pending *store.PublishPendingError
	if errors.As(err, &pending) || errors.Is(err, store.ErrPublishPending) ||
		strings.Contains(lower, "draft publication needs reconciliation") ||
		strings.Contains(lower, "needs reconciliation") {
		draftID := ""
		if pending != nil {
			draftID = pending.DraftID
		}
		if draftID == "" {
			draftID = extractReconcileDraftID(msg)
		}
		if ref := m.resolveDraftPRRef(draftID); ref != "" {
			return fmt.Sprintf(m.Text("errReconcileTarget"), ref)
		}
		return m.Text("errReconcileGeneric")
	}
	if errors.Is(err, store.ErrRecheckPending) || strings.Contains(lower, "draft is waiting for rechecks") {
		draftID := extractTrailingDraftID(msg, "draft is waiting for rechecks")
		if ref := m.resolveDraftPRRef(draftID); ref != "" {
			return fmt.Sprintf(m.Text("errRecheckPendingTarget"), ref)
		}
		return m.Text("errRecheckPending")
	}
	if errors.Is(err, store.ErrDraftBusy) || strings.Contains(lower, "draft is being posted") {
		return m.Text("errDraftBusy")
	}
	if errors.Is(err, store.ErrDraftPosted) || strings.Contains(lower, "draft already posted") || strings.Contains(lower, "has already been posted") {
		draftID := extractQuotedDraftID(msg)
		if ref := m.resolveDraftPRRef(draftID); ref != "" {
			return fmt.Sprintf(m.Text("errDraftAlreadyPostedTarget"), ref)
		}
		return m.Text("errDraftAlreadyPosted")
	}
	if errors.Is(err, store.ErrDraftNotOpen) || strings.Contains(lower, "draft is not open") {
		return m.Text("publishClosed")
	}
	if strings.Contains(lower, "draft is stale") {
		return m.Text("errDraftStale")
	}
	if errors.Is(err, store.ErrDraftNotFound) || strings.Contains(lower, "draft not found") {
		return m.Text("errDraftNotFound")
	}
	if strings.Contains(lower, "publish intent changed") {
		return m.Text("errPublishIntentStale")
	}
	return msg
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
		return m.formatActionError(err)
	}
	if lastErr != nil && !hideStartupProbeErrors(offlineLabel) {
		return m.formatActionError(lastErr)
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

type shellWarning struct {
	Message  string
	Blocking bool
	Action   func()
}

func (m *Model) shellWarnings(status api.Status, online bool, refresh refreshState) []shellWarning {
	if !online {
		return nil
	}
	var warnings []shellWarning
	if warning := m.serviceVersionWarning(status); warning != "" {
		warnings = append(warnings, shellWarning{Message: warning, Blocking: true})
	}
	for _, message := range m.refreshWarningMessages(online, refresh) {
		warnings = append(warnings, shellWarning{Message: message})
	}
	if m.ActivePage() != PageRepos {
		for _, notice := range m.ConfigNotices() {
			message, ok := m.configNoticeMessage(notice)
			if !ok {
				continue
			}
			notice := notice
			warnings = append(warnings, shellWarning{Message: message, Action: func() { m.jumpToConfigNotice(notice) }})
		}
	}
	if len(warnings) > 1 {
		// The warning that blocks the current action stays visible; the rest
		// fold behind the count toggle in their original order.
		ordered := make([]shellWarning, 0, len(warnings))
		for _, warning := range warnings {
			if warning.Blocking {
				ordered = append(ordered, warning)
			}
		}
		for _, warning := range warnings {
			if !warning.Blocking {
				ordered = append(ordered, warning)
			}
		}
		warnings = ordered
	}
	return warnings
}

func (m *Model) configNoticeMessage(notice store.ConfigNotice) (string, bool) {
	switch notice.Code {
	case store.NoticeLegacyPathOnlyRepo:
		return fmt.Sprintf(m.Text("noticeLegacyPathOnlyRepo"), notice.Field, notice.Value), true
	case store.NoticeRoutePathPattern:
		return fmt.Sprintf(m.Text("noticeRoutePathPattern"), notice.Field, notice.Value), true
	case store.NoticeInvalidRepoPattern:
		return fmt.Sprintf(m.Text("noticeInvalidRepoPattern"), notice.Field, notice.Value), true
	}
	return "", false
}

func (m *Model) warningRow(c *ui.Context, warning shellWarning, blocking bool) {
	colors := pal(c)
	dotColor := colors.Warning
	if blocking {
		dotColor = colors.Danger
	}
	renderText := func() {
		ui.Text(c, warning.Message).FontSize(12).TextColor(colors.Text).MaxLines(2).Ellipsis("...")
	}
	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
		uiStatusDot(c, dotColor, false)
		if warning.Action == nil {
			renderText()
			return
		}
		btn := ui.ButtonBase(c).
			Role(ui.RoleButton).
			Label(warning.Message).
			PaddingX(6).
			PaddingY(2).
			Cursor(ui.CursorPointer).
			Radius(5).
			FocusRing(true).
			Shrink(1).
			MinWidth(0)
		if btn.Hovered() {
			btn.Background(colors.SurfaceHover)
		}
		btn.Children(renderText)
		if btn.Clicked() {
			warning.Action()
		}
	})
}

func (m *Model) warningsBanner(c *ui.Context, warnings []shellWarning) {
	if len(warnings) == 0 {
		return
	}
	colors := pal(c)
	first := warnings[0]
	bg := tinted(colors.Warning, colors.Dark)
	border := colors.Warning.Alpha(0.35)
	if first.Blocking {
		bg = tinted(colors.Danger, colors.Dark)
		border = colors.Danger.Alpha(0.35)
	}
	ui.Column(c).
		FillWidth().
		Background(bg).
		BorderWidth(0, 0, 1, 0).
		BorderColor(border).
		PaddingX(20).
		PaddingY(4).
		Gap(3).
		Shrink(0).
		Children(func() {
			m.warningRow(c, first, first.Blocking)
			if len(warnings) > 1 {
				label := fmt.Sprintf(m.Text("warningsMore"), len(warnings)-1)
				if uiDisclosure(c, label, m.warningsOpen).Clicked() {
					m.warningsOpen = !m.warningsOpen
				}
				if m.warningsOpen {
					for _, warning := range warnings[1:] {
						m.warningRow(c, warning, false)
					}
				}
			}
		})
}

func (m *Model) sidebar(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, allGroups []RepoGroup, attention []Attention, drafts []store.DraftSummary, guide *firstRunGuide) []RepoGroup {
	pal := pal(c)
	var filtered []RepoGroup
	pad := float32(20)
	if width, _ := c.Size(); width < compactWidth {
		pad = 14
	}

	ui.Column(c).
		Fill().
		BorderWidth(0, 1, 0, 0).
		BorderColor(pal.Border).
		Padding(12, pad).
		Gap(12).
		Children(func() {
			m.workbenchTabs(c, len(attention))
			if m.WBMode() == wbModeInbox {
				filtered = m.sidebarInbox(c, attention, prs, guide)
				return
			}
			if b := m.batchSnapshot(); b.reopenable() {
				if uiButtonSmall(c, m.Text(b.reopenLabelKey()), btnSecondary).AlignSelf(ui.Start).Clicked() {
					m.showBatch(true)
					c.Invalidate()
				}
			}
			query, filter := m.searchQuery, m.filterTab
			m.searchBox(c, &m.searchQuery, "searchPR", "clearSearch")
			m.filterTabs(c)
			if query != m.searchQuery || filter != m.filterTab {
				m.mu.Lock()
				m.notification = m.notification.prOnly()
				m.mu.Unlock()
			}
			filtered = m.filteredGroups(allGroups)
			cleared := false
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf(m.Text("prFilterCount"), countGroupItems(filtered), countGroupItems(allGroups))).
					FontSize(12).
					TextColor(pal.TextMuted).
					NoWrap()
				if m.searchQuery != "" || m.filterTab != 0 {
					if uiButtonStyled(c, m.Text("clearFilters"), btnSecondary, 8, 2.5, 12).Clicked() {
						cleared = true
					}
				}
			})
			if cleared {
				m.searchQuery, m.filterTab = "", 0
				if query != m.searchQuery || filter != m.filterTab {
					m.mu.Lock()
					m.notification = m.notification.prOnly()
					m.mu.Unlock()
				}
				filtered = m.filteredGroups(allGroups)
				c.Invalidate()
			}
			selRepo, selNum := m.listSelection(filtered)

			if len(filtered) == 0 {
				if width, _ := c.Size(); width < compactWidth {
					msg, state := m.emptyReviewMessage(allGroups)
					ui.Scroll(c).Grow(1).MinHeight(0).Key("empty-pr-list").Children(func() {
						m.emptyReview(c, msg, state)
					})
				} else if len(allGroups) == 0 {
					m.sidebarEmpty(c, m.Text("empty"))
				} else {
					m.sidebarEmpty(c, m.Text("noMatches"))
				}
				return
			}

			ui.Scroll(c).Grow(1).Children(func() {
				ui.Column(c).Gap(8).Padding(0, 4, 8, 0).Children(func() {
					for _, group := range filtered {
						ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Padding(4, 0, 0, 0).Children(func() {
							ui.Text(c, group.Repo).FontSize(12).Bold().TextColor(pal.TextMuted).Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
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

func countGroupItems(groups []RepoGroup) int {
	total := 0
	for _, group := range groups {
		total += len(group.Items)
	}
	return total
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

func (m *Model) attentionGroupHeader(c *ui.Context, kind AttentionKind, canRetryAll bool, count int) {
	pal := pal(c)
	ui.Row(c).
		Key("attention-kind:"+string(kind)).
		FillWidth().
		Gap(6).
		AlignItems(ui.Center).
		Padding(4, 0, 0, 0).
		Children(func() {
			ui.Text(c, fmt.Sprintf("%s %d", m.Text(attentionKindKey(kind)), count)).
				FontSize(12).
				Bold().
				TextColor(pal.TextMuted)
			if kind == AttentionPublish && count > 0 {
				ui.Spacer(c)
				if uiButtonSmall(c, m.Text("reconcileAll"), btnSecondary).Disabled(m.isReconcilingAll()).Clicked() {
					m.Run(m.ReconcileAll)
				}
			}
			if kind == AttentionFailed && canRetryAll {
				ui.Spacer(c)
				if uiButtonSmall(c, m.Text("batchRetry"), btnSecondary).Clicked() {
					m.openBatch(true)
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
		line := m.Text("attnDraftNone")
		if total != 0 {
			line = fmt.Sprintf(m.Text("attnDraftLine"), kept)
		}
		if label := m.draftOriginLabel(item.DraftOrigin); label != "" {
			return label + " · " + line
		}
		return line
	case AttentionAccess:
		return m.repoAccessText(attention.Access)
	}
	return ""
}

func (m *Model) openAttentionCard(attention Attention) {
	if attention.Kind == AttentionAccess {
		m.openRepoList(attention.Repo)
	} else {
		m.openReview(attention.Repo, attention.Number)
		if attention.Kind == AttentionDraft || slices.Contains(attention.Secondary, AttentionDraft) {
			m.historyDraft = ""
		}
	}
	if m.Redraw != nil {
		m.Redraw()
	}
}

// Secondary attention kinds belong to the one-line summary; the primary reason stays first.
func (m *Model) attentionSummary(attention Attention) string {
	line := m.attentionLine(attention)
	if len(attention.Secondary) == 0 {
		return line
	}
	labels := make([]string, 0, len(attention.Secondary))
	for _, kind := range attention.Secondary {
		if label := m.Text(attentionKindKey(kind)); label != "" {
			labels = append(labels, label)
		}
	}
	extra := strings.Join(labels, " · ")
	if line == "" {
		return extra
	}
	return line + " · " + extra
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
							ui.Text(c, prRef(attention.Repo, attention.Number)).
								FontSize(12).
								Bold().
								TextColor(pal.Accent).
								Grow(1).
								Shrink(1).
								MinWidth(0).
								MaxLines(1).
								Ellipsis("...")
							if author := attention.Item.Author; author != "" {
								ui.Text(c, "@"+author).FontSize(12).TextColor(pal.TextMuted).MaxWidthPercent(40).MaxLines(1).Ellipsis("...")
							}
						}
					})
					if attention.Item.Title != "" {
						ui.Text(c, attention.Item.Title).FontSize(14).Bold().TextColor(pal.Text).MaxLines(2).Ellipsis("...")
					}
					if line := m.attentionSummary(attention); line != "" {
						color := pal.TextMuted
						if attention.Kind == AttentionFailed {
							color = pal.Danger
						}
						ui.Text(c, line).FontSize(12).TextColor(color).MaxLines(2).Ellipsis("...")
					}
				})
			})
			if btn.Clicked() {
				m.openAttentionCard(attention)
			}
		})
}

func inboxFilterLabelKey(kind AttentionKind) string {
	switch kind {
	case AttentionPublish:
		return "inboxFilterPublish"
	case AttentionDraft:
		return "inboxFilterDraft"
	case AttentionFailed:
		return "inboxFilterFailed"
	case AttentionAccess:
		return "inboxFilterAccess"
	}
	return ""
}

func (m *Model) sidebarInbox(c *ui.Context, attention []Attention, prs []engine.PRView, guide *firstRunGuide) []RepoGroup {
	canRetryAll := slices.ContainsFunc(prs, batchRetryCandidate)
	retryableCount := 0
	for _, view := range prs {
		if batchRetryCandidate(view) {
			retryableCount++
		}
	}
	batch := m.batchSnapshot()
	kindCounts := map[AttentionKind]int{}
	for _, item := range attention {
		kindCounts[item.Kind]++
	}
	if m.inboxKindFilter != "" && kindCounts[m.inboxKindFilter] == 0 && !(m.inboxKindFilter == AttentionFailed && canRetryAll) {
		m.inboxKindFilter = ""
	}
	willRenderFailedRetry := canRetryAll && len(attention) > 0 && (m.inboxKindFilter == "" || m.inboxKindFilter == AttentionFailed)
	var presentKinds []AttentionKind
	for _, kind := range attentionOrder {
		if kindCounts[kind] > 0 || (kind == AttentionFailed && canRetryAll) {
			presentKinds = append(presentKinds, kind)
		}
	}
	if len(presentKinds) > 1 {
		ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
			if uiButtonChoice(c, m.Text("inboxFilterAll"), m.inboxKindFilter == "").Clicked() {
				m.inboxKindFilter = ""
			}
			for _, kind := range presentKinds {
				count := kindCounts[kind]
				if kind == AttentionFailed && retryableCount > count {
					count = retryableCount
				}
				label := fmt.Sprintf(m.Text(inboxFilterLabelKey(kind)), count)
				if uiButtonChoice(c, label, m.inboxKindFilter == kind).Clicked() {
					m.inboxKindFilter = kind
				}
			}
		})
	}
	visible := attention
	if m.inboxKindFilter != "" {
		visible = make([]Attention, 0, len(attention))
		for _, item := range attention {
			if item.Kind == m.inboxKindFilter {
				visible = append(visible, item)
			}
		}
	}
	filtered := inboxGroups(visible)
	selRepo, selNum := m.listSelection(filtered)
	ui.Scroll(c).Key("inbox:" + string(m.inboxKindFilter)).Grow(1).Children(func() {
		ui.Column(c).Gap(10).Padding(0, 4, 8, 0).Children(func() {
			if guide != nil {
				m.setupGuidePrompt(c, guide)
			}
			if batch.reopenable() && !willRenderFailedRetry {
				if uiButtonSmall(c, m.Text(batch.reopenLabelKey()), btnSecondary).AlignSelf(ui.Start).Clicked() {
					m.showBatch(true)
					c.Invalidate()
				}
			}
			if len(attention) == 0 {
				m.sidebarEmpty(c, m.Text("inboxEmpty"))
				return
			}
			if guide == nil && (m.setup.progress.Hidden || m.setup.escaped) {
				if uiButtonSmall(c, m.Text("setupReopen"), btnQuiet).AlignSelf(ui.Start).Clicked() {
					m.openSetupGuide()
				}
			}
			lastKind := AttentionKind("")
			failedGroup := false
			showRetryHeader := m.inboxKindFilter == "" || m.inboxKindFilter == AttentionFailed
			retryHeader := func() {
				// If every retryable error is on a card in an earlier group,
				// offer the action under a failure header, not under repo access.
				if showRetryHeader && !failedGroup && canRetryAll {
					m.attentionGroupHeader(c, AttentionFailed, true, retryableCount)
					failedGroup = true
				}
			}
			for _, attention := range visible {
				if attention.Kind != lastKind {
					if attention.Kind == AttentionAccess {
						retryHeader()
					}
					m.attentionGroupHeader(c, attention.Kind, canRetryAll, kindCounts[attention.Kind])
					lastKind = attention.Kind
					failedGroup = failedGroup || lastKind == AttentionFailed
				}
				selected := attention.Kind != AttentionAccess && attention.Repo == selRepo && attention.Number == selNum
				m.attentionCard(c, attention, selected)
			}
			retryHeader()
		})
	})
	return filtered
}

func (m *Model) jobsQueue(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, allGroups []RepoGroup, drafts []store.DraftSummary) {
	m.runHealth(c, prs)
	page := m.historySnapshot()
	if len(page.rows) > 0 {
		attempts = page.rows
	}
	draftByID, draftByPR := indexDraftSummaries(drafts)
	current := make([]engine.PRView, 0, len(prs))
	titles := make(map[string]string, len(prs))
	for _, pr := range prs {
		titles[prKeyForParts(pr.Key.FullName(), pr.Key.Number)] = pr.Title
		if !prIsClosed(pr) {
			current = append(current, pr)
		}
	}
	previousFilter := m.queueFilter
	section := 0
	if m.queueFilter == queueFilterHistory || len(current) == 0 && len(attempts) > 0 && m.queueFilter == queueFilterAll && m.runsOverviewTarget() == nil {
		section = 1
	}
	uiSegmentedCompact(c, &section, []string{
		m.runText("queueCurrent", len(current)),
		m.runText("queueHistory", len(attempts)),
	}, "runs-section")
	if section == 1 {
		m.queueFilter = queueFilterHistory
	} else {
		if m.queueFilter == queueFilterHistory {
			m.queueFilter = queueFilterAll
		}
		uiSegmentedCompact(c, &m.queueFilter, []string{
			m.Text("qAllJobs"), m.Text("qRunning"), m.Text("qWaiting"), m.Text("filterError"), m.Text("qDone"),
		}, "wb-queue-filter")
		sortQueuePRs(current, m.queueFilter, draftByID, draftByPR)
	}

	reviewable := map[string]bool{}
	for _, g := range allGroups {
		for _, it := range g.Items {
			reviewable[prKeyForParts(it.Repo, it.Number)] = true
		}
	}
	target := m.notificationView()
	selectedKey := ""
	if target != nil {
		selectedKey = prKeyForParts(target.repo, target.number)
	} else if repo, number := m.Selection(); repo != "" {
		selectedKey = prKeyForParts(repo, number)
	}
	if section == 1 {
		m.historyNavigation(c, page, attempts)
	}
	ui.Scroll(c).Key(fmt.Sprintf("runs:%d:%s", m.queueFilter, page.cursor)).Grow(1).Children(func() {
		ui.Column(c).Gap(8).Padding(0, 4, 8, 0).Children(func() {
			shown := 0
			if section == 1 {
				for _, attempt := range attempts {
					repo, number := attemptPRParts(attempt)
					selected := target == nil && attempt.ID == m.selectedAttempt.ID
					m.queueAttempt(c, attempt, titles[prKeyForParts(repo, number)], selected)
					shown++
				}
			} else {
				for _, pr := range current {
					if !matchesQueueFilter(pr, m.queueFilter) {
						continue
					}
					key := prKeyForParts(pr.Key.FullName(), pr.Key.Number)
					selected := key == selectedKey
					if target == nil && m.selectedAttempt.ID != "" {
						latest := queueLatest(pr)
						selected = latest != nil && latest.ID == m.selectedAttempt.ID
					}
					m.queuePRCardWithDrafts(c, pr, reviewable[key], selected, draftByID, draftByPR)
					shown++
				}
			}
			if shown == 0 {
				m.sidebarEmpty(c, m.Text("qNoJobs"))
				if m.queueFilter != queueFilterAll && uiButtonSmall(c, m.Text("clearFilters"), btnSecondary).Clicked() {
					m.queueFilter = queueFilterAll
				}
			}
		})
	})
	if previousFilter != m.queueFilter {
		m.mu.Lock()
		m.runsPRTarget = nil
		m.mu.Unlock()
	}
}

func (m *Model) searchBox(c *ui.Context, query *string, hint string, clearLabel ...string) {
	pal := pal(c)
	clearKey := "clearFilters"
	if len(clearLabel) > 0 && clearLabel[0] != "" {
		clearKey = clearLabel[0]
	}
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
			ui.TextInputBase(c, query).
				Grow(1).
				Placeholder(m.Text(hint)).
				FontSize(13).
				TextColor(pal.Text)
			if *query != "" {
				if uiButtonStyled(c, "X", btnSecondary, 9, 3.5, 12.5).Label(m.Text(clearKey)).Tooltip(m.Text(clearKey)).Clicked() {
					*query = ""
					c.Invalidate()
				}
			}
		})
}

func (m *Model) filterTabs(c *ui.Context) {
	uiSegmentedStyled(c, &m.filterTab, []string{
		m.Text("filterAll"),
		m.Text("filterPending"),
		m.Text("filterActive"),
		m.Text("filterError"),
	}, "sidebar-filter-active", 7, 3.5, 12)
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

// The repository heading above the row already names the owner, so the row
// keeps the compact "#number" form and adds the author on its identity line.
func (m *Model) sidebarItemReason(item PRItem) string {
	if len(item.PendingDrafts) > 0 {
		return m.Text("attnPublishLine")
	}
	if len(item.publishingDrafts) > 0 {
		return m.Text("running")
	}
	if item.HasDraft {
		if kept, postable := m.postableCountsSummary(item.Summary); postable > 0 {
			return fmt.Sprintf(m.Text("keptCount"), kept, postable)
		}
		return m.Text("attnDraft")
	}
	if item.View.Reason == policy.ReasonRuleSkip || item.View.Reason == policy.ReasonNoRuleMatched {
		if matched := m.matchedRuleText(item.View); matched != "" {
			return matched
		}
	}
	if ex, ok := explainPR(item.View); ok {
		if matched := m.matchedRuleText(item.View); matched != "" {
			return matched + " · " + m.Text(ex.key)
		}
		return m.Text(ex.key)
	}
	if matched := m.matchedRuleText(item.View); matched != "" && item.Badge == BadgeNone {
		return matched
	}
	switch item.Badge {
	case BadgeRunning:
		return m.Text("running")
	case BadgeQueued:
		return m.Text("queued")
	case BadgeManual:
		return m.Text("manual")
	}
	return ""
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
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("#%d", item.Number)).
							FontSize(12).
							Bold().
							TextColor(pal.Accent).
							Shrink(0).
							MaxLines(1)
						if author := item.Author; author != "" {
							ui.Text(c, "@"+author).
								FontSize(12).
								TextColor(pal.TextMuted).
								Grow(1).
								Shrink(1).
								MinWidth(0).
								MaxLines(1).
								Ellipsis("...")
						} else {
							ui.Spacer(c)
						}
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
					if !hasError {
						if reason := m.sidebarItemReason(item); reason != "" {
							ui.Text(c, reason).
								FontSize(12).
								TextColor(pal.TextMuted).
								MaxLines(2).
								Ellipsis("...")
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
			}
		})

	if selectClicked {
		m.openReview(item.Repo, item.Number)
		if m.Redraw != nil {
			m.Redraw()
		}
	}
}
