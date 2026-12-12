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

func matchesTab(item PRItem, tab int) bool {
	switch tab {
	case 1:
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
	pal := paletteFor(dark)

	ui.Themed(c, dohnaTheme(dark)).Fill().Background(pal.Canvas).Draw(func(p *ui.Painter, r ui.Rect) {
		const step float32 = 14
		maxW := min(float32(360), r.W*0.4)
		maxH := min(float32(280), r.H*0.45)
		startX := r.X + r.W - maxW
		for dy := float32(12); dy < maxH; dy += step {
			for dx := float32(12); dx < maxW; dx += step {
				fade := (1 - dy/maxH) * (dx / maxW)
				if fade <= 0.08 {
					continue
				}
				x := startX + dx
				y := r.Y + dy
				p.Fill(ui.Rect{X: x, Y: y, W: 2.5, H: 2.5}, pal.HalftoneDot.Alpha(fade), 1.25)
			}
		}
	}).Children(func() {
		ui.Column(c).Fill().Children(func() {
			m.topBar(c, status, online, offlineLabel)
			m.tickerBar(c, status, attempts, prs, drafts, online, offlineLabel, lastErr)
			if online {
				if warning := m.serviceVersionWarning(status); warning != "" {
					ui.Text(c, warning).PaddingX(18).PaddingY(2).FontSize(11).Bold().TextColor(pal.Text)
				}
			}
			m.refreshWarnings(c, online, refresh)
			m.navBar(c, allGroups, status.RepoAccess)
			m.beginCfgFieldsFrame()
			switch m.ActivePage() {
			case PageRepos:
				m.reposPage(c)
			case PageTelemetry:
				m.telemetryPage(c)
			case PageConfig:
				m.settingsPage(c)
			default:
				var filtered []RepoGroup
				ui.Split(c, &m.sidebarWidth, func() {
					filtered = m.sidebar(c, attempts, prs, allGroups, drafts, status.RepoAccess)
				}, func() {
					m.detail(c, allGroups, filtered)
				}).Grow(1)
			}
			m.flushUnmountedCfgFields()
			m.publishDialog(c)
			m.discardDialog(c)
			m.configConfirmDialog(c)
		})
	})
}

func (m *Model) topBar(c *ui.Context, status api.Status, online bool, offlineLabel string) {
	pal := dohnaPal(c)
	ui.Row(c).Background(pal.HeaderBg).
		BorderWidth(0, 0, 2, 0).BorderColor(pal.HeaderBorder).
		DragWindow().
		PaddingX(18).
		PaddingY(9).
		Gap(12).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			ui.Row(c).Grow(1).Basis(0).MinWidth(0).Wrap().Gap(12).AlignItems(ui.Center).Children(func() {
				ui.Box(c).
					Size(34, 32).
					Center().
					Shrink(0).
					Draw(func(p *ui.Painter, r ui.Rect) {
						drawSlantBox(p, r, 5, dohnaMagenta, ui.Transparent, 0, dohnaYellow, 3, 3)
					}).
					Children(func() {
						ui.Text(c, "M").FontSize(17).Bold().TextColor(dohnaPureWhite)
					})

				ui.Row(c).Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
					ui.Text(c, "MARGO").FontSize(18).Bold().LetterSpacing(1.4).TextColor(dohnaPureWhite).NoWrap()
				})

				if !online {
					dohnaSticker(c, m.Text(offlineLabel), dohnaCoral, dohnaPureWhite, -1.5)
					if offlineLabel != "serviceStarting" && m.StartService != nil && dohnaButtonSmall(c, m.Text("startService"), variantMagenta).Clicked() {
						go m.StartService()
					}
				} else {
					m.quotaBadge(c, status)
					if m.configReadySnapshot() {
						cfgSnap, _ := m.ConfigAndMetrics()
						autoPostLabel := m.Text("topAutoPostOff")
						autoPostVariant := variantSecondary
						if cfgSnap.Config.Watch.AutoPost {
							autoPostLabel = m.Text("topAutoPostOn")
							autoPostVariant = variantCyan
						}
						if dohnaButtonSmall(c, autoPostLabel, autoPostVariant).Clicked() {
							m.JumpToPublishSettings()
						}
					}
				}
				ui.Row(c).Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
					pauseLabel := m.Text("pause")
					pauseVariant := variantConsole
					if status.Paused {
						pauseLabel = m.Text("resume")
						pauseVariant = variantPrimary
					}
					if dohnaButtonSmall(c, pauseLabel, pauseVariant).Clicked() {
						m.Run(func(ctx context.Context) error {
							if status.Paused {
								return m.Resume(ctx)
							}
							return m.Pause(ctx)
						})
					}

				})
			})
			m.windowButtons(c)
		})
}

func (m *Model) windowButtons(c *ui.Context) {
	controls := m.WindowControls
	if controls == nil {
		return
	}
	maximized := controls.IsMaximized != nil && controls.IsMaximized()
	maximizeLabel := "maximizeWindow"
	if maximized {
		maximizeLabel = "restoreWindow"
	}
	ui.Row(c).Gap(2).AlignItems(ui.Center).AlignSelf(ui.Start).Shrink(0).Children(func() {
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
				if hovered {
					bg := dohnaPureWhite.Alpha(0.12)
					if i == 2 {
						bg = dohnaCoral
					}
					p.Fill(r, bg, 2)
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
				p.StrokePath(&path, 1.3, dohnaPureWhite)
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

func (m *Model) quotaBadge(c *ui.Context, status api.Status) {
	ui.Row(c).Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		m.quotaMeterButton(c, m.Text("quotaHour"), status.Watch.Hour, status.Watch.HourLimit, dohnaMagenta, dohnaYellow)
		m.quotaMeterButton(c, m.Text("quotaDay"), status.Watch.Day, status.Watch.DayLimit, dohnaCyan, dohnaLime)
	})
}

func (m *Model) quotaMeterButton(c *ui.Context, label string, used, limit int, colA, colB ui.Color) {
	ratio := float32(0)
	if limit > 0 {
		ratio = float32(used) / float32(limit)
	}
	btn := ui.ButtonBase(c).
		PaddingX(10).
		PaddingY(4).
		Gap(7).
		AlignItems(ui.Center).
		Cursor(ui.CursorPointer).
		Shrink(0)
	hovered := btn.Hovered()
	bCol := ui.Hex("#FFFFFF").Alpha(0.14)
	bg := ui.Hex("#FFFFFF").Alpha(0.04)
	if hovered {
		bCol = dohnaYellow
		bg = dohnaYellow.Alpha(0.1)
	}
	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		drawSlantBox(p, r, 4, bg, bCol, 1, ui.Transparent, 0, 0)
	}).Children(func() {
		ui.Text(c, label).FontSize(11).Bold().TextColor(ui.Hex("#C2BDDB")).NoWrap()
		dohnaSlantMeter(c, ratio, 58, 7, colA, colB)
		ui.Text(c, fmt.Sprintf("%d/%d", used, limit)).
			FontSize(11.5).
			Bold().
			TextColor(dohnaPureWhite).
			NoWrap().
			ContentTransition(ui.ContentTransition{Numeric: true})
	})
	if btn.Clicked() {
		m.JumpToLimits()
	}
}

func (m *Model) tickerBar(c *ui.Context, status api.Status, attempts []engine.AttemptView, prs []engine.PRView, drafts []store.DraftSummary, online bool, offlineLabel string, lastErr error) {
	pal := dohnaPal(c)
	var running, queued, pending, errCount int
	resolved := resolvedDrafts(drafts)
	for _, attempt := range attempts {
		if attemptRunning(attempt) {
			running++
		}
	}
	for _, view := range prs {
		if prQueuedOrRetrying(view) {
			queued++
		}
		if relevantError(view, resolved) {
			errCount++
		}
	}
	publishing := m.publishingDraftIDs(prs, drafts)
	for _, d := range drafts {
		if actionableDraft(d, publishing) {
			pending++
		}
	}

	statusKey, pulse := tickerServiceState(status, online, offlineLabel, running > 0, m.WindowVisible())
	dotColor := dohnaLime
	switch {
	case !online || statusKey == "serviceRecoveryFailed":
		dotColor = dohnaCoral
	case statusKey == "paused" || statusKey == "daemonStarting":
		dotColor = dohnaYellow
	case running > 0:
		dotColor = dohnaCyan
	}

	showHealth := online && status.Health != nil
	ui.Row(c).
		FillWidth().
		Background(pal.TickerBg).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ui.Hex("#FFFFFF").Alpha(0.08)).
		PaddingX(18).
		PaddingY(5).
		Gap(11).
		AlignItems(ui.Center).
		Wrap().
		Shrink(0).
		Children(func() {
			dohnaStatusDot(c, dotColor, pulse)
			ui.Text(c, m.Text(statusKey)).FontSize(11.5).Bold().TextColor(dotColor).NoWrap()

			for _, metric := range []struct {
				label string
				count int
				color ui.Color
			}{
				{m.Text("running"), running, dohnaCyan},
				{m.Text("queued"), queued, dohnaMagenta},
				{m.Text("pending"), pending, dohnaYellow},
				{m.Text("error"), errCount, dohnaCoral},
			} {
				if metric.count == 0 {
					continue
				}
				dohnaStarIcon(c, 9, dohnaMagenta.Alpha(0.8))
				m.tickerMetric(c, metric.label, metric.count, metric.color)
			}

			ui.Spacer(c)

			if showHealth {
				for _, text := range m.discoveryHealthLabels(status.Health) {
					ui.Text(c, text).FontSize(11).TextColor(pal.TickerText).NoWrap()
				}
			}

			errMsg := m.tickerError(offlineLabel, lastErr)
			if errMsg != "" {
				invalidModel := m.invalidModelSelectionNotice() != ""
				btn := ui.ButtonBase(c).
					Shrink(1).
					MinWidth(0).
					PaddingX(8).
					PaddingY(2).
					Background(dohnaCoral)
				if invalidModel {
					btn.Cursor(ui.CursorPointer)
				}
				btn.Children(func() {
					ui.Text(c, errMsg).
						FontSize(11).
						Bold().
						TextColor(dohnaPureWhite).
						Shrink(1).
						MaxLines(1).
						Ellipsis("...")
				})
				if invalidModel && btn.Clicked() {
					m.JumpToModelSettings()
				}
			}
		})
}

func tickerLocalTime(at time.Time) string {
	local := at.Local()
	now := time.Now()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return local.Format("15:04")
	}
	return local.Format("01-02 15:04")
}

func tickerServiceState(status api.Status, online bool, offlineLabel string, running, visible bool) (string, bool) {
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
				rateLimit = fmt.Sprintf(m.Text("pollRateLimitReset"), tickerLocalTime(*at))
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
		lastSuccess = fmt.Sprintf(m.Text("pollLastSuccess"), tickerLocalTime(*at))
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

func (m *Model) tickerError(offlineLabel string, lastErr error) string {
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

func (m *Model) refreshWarnings(c *ui.Context, online bool, refresh refreshState) {
	for _, message := range m.refreshWarningMessages(online, refresh) {
		ui.Text(c, message).PaddingX(18).PaddingY(2).FontSize(11).TextColor(dohnaPal(c).Text).MaxLines(1).Ellipsis("...")
	}
}

func (m *Model) tickerMetric(c *ui.Context, label string, count int, highlight ui.Color) {
	numColor := dohnaPureWhite
	if count > 0 {
		numColor = highlight
	}
	ui.Row(c).Gap(4).AlignItems(ui.Center).Shrink(0).Children(func() {
		ui.Text(c, label).FontSize(11).Bold().TextColor(ui.Hex("#B8B3D6")).NoWrap()
		ui.Text(c, fmt.Sprint(count)).
			FontSize(11.5).
			Bold().
			TextColor(numColor).
			NoWrap().
			ContentTransition(ui.ContentTransition{Numeric: true})
	})
}

func (m *Model) sidebar(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, allGroups []RepoGroup, drafts []store.DraftSummary, access []gh.RepoAccess) []RepoGroup {
	pal := dohnaPal(c)
	cfgSnap, _ := m.ConfigAndMetrics()
	var filtered []RepoGroup

	ui.Column(c).
		Fill().
		BorderWidth(0, 1, 0, 0).
		BorderColor(pal.Border).
		Padding(14).
		Gap(10).
		Children(func() {
			m.sidebarEnqueueBox(c, cfgSnap.Config)

			attention := attentionItems(allGroups, access)

			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
				wbMode := m.WBMode()
				prevMode := wbMode
				dohnaSegmented(c, &wbMode, []string{
					fmt.Sprintf(m.Text("wbModeInbox"), len(attention)),
					m.Text("wbModePRs"),
					m.Text("wbModeJobs"),
				}, "wb-mode-switch")
				if wbMode != prevMode {
					m.SetWBMode(wbMode)
				}
			})

			switch m.WBMode() {
			case wbModeJobs:
				m.sidebarJobsQueue(c, attempts, prs, allGroups, resolvedDrafts(drafts))
				filtered = allGroups
				return
			case wbModeInbox:
				m.sidebarInbox(c, attention, attempts, prs)
				filtered = allGroups
				return
			}

			query, filter := m.searchQuery, m.filterTab
			m.searchBox(c)
			m.filterTabs(c)
			if query != m.searchQuery || filter != m.filterTab {
				m.mu.Lock()
				m.notification = m.notification.prOnly()
				m.mu.Unlock()
			}

			filtered = m.filteredGroups(allGroups)
			selRepo, selNum := m.Selection()

			if len(allGroups) == 0 {
				m.sidebarEmpty(c, m.Text("empty"))
				return
			}
			if len(filtered) == 0 {
				m.sidebarEmpty(c, m.Text("noMatches"))
				return
			}

			ui.Scroll(c).Grow(1).Children(func() {
				ui.Column(c).Gap(8).Padding(0, 4, 8, 0).Children(func() {
					for _, group := range filtered {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Padding(4, 0, 0, 0).Children(func() {
							ui.Box(c).Size(10, 3).Background(dohnaCyan).Shrink(0)
							ui.Text(c, group.Repo).FontSize(11.5).Bold().LetterSpacing(0.4).TextColor(pal.Muted)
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

func (m *Model) sidebarEnqueueBox(c *ui.Context, cfg store.Config) {
	pal := dohnaPal(c)
	if m.selectedEnqRepo == "" && len(cfg.Repos) > 0 {
		m.selectedEnqRepo = cfg.Repos[0].Name
	}

	ui.Column(c).
		FillWidth().
		Padding(12).
		Gap(8).
		Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaYellow, accentTop, 3, false, true, pal.StripeB)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				toggleVariant := variantSecondary
				if m.enqueueAdvOpen {
					toggleVariant = variantCyan
				}
				if dohnaButtonStyled(c, m.Text("customLinkToggle"), toggleVariant, 8, 2.5, 10.5).Clicked() {
					m.enqueueAdvOpen = !m.enqueueAdvOpen
				}
			})

			if m.enqueueAdvOpen {
				ui.Column(c).FillWidth().Gap(6).Padding(4, 0, 0, 0).Children(func() {
					before := m.manualEnqueueForm()
					var enqueueErr error
					dohnaSegmented(c, &m.enqueueModeIdx, []string{
						m.Text("modeSmart"),
						m.Text("modeDeep"),
						m.Text("modeFast"),
					}, "wb-enq-mode")
					ui.Text(c, m.Text("cfgIntensity")).FontSize(10.5).Bold().TextColor(pal.Muted).NoWrap()
					dohnaSegmented(c, &m.enqueueIntensityIdx, m.intensityChoiceLabels(), "wb-enq-intensity")

					if len(cfg.Repos) > 0 {
						ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
							for _, r := range cfg.Repos {
								rName := r.Name
								if rName == "" {
									continue
								}
								lbl := rName
								if _, short, ok := strings.Cut(rName, "/"); ok && short != "" {
									lbl = short
								}
								v := variantSecondary
								if strings.EqualFold(m.selectedEnqRepo, rName) {
									v = variantCyan
								}
								if dohnaButtonStyled(c, lbl, v, 8, 2.5, 10.5).Clicked() {
									m.selectedEnqRepo = rName
								}
							}
						})
					}
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Row(c).
							Grow(1).
							PaddingX(10).
							PaddingY(6).
							Background(pal.InputBg).
							Border(1, pal.BorderStrong).
							Children(func() {
								field := ui.TextInputBase(c, &m.enqueuePR).
									Grow(1).
									Placeholder("URL / #123").
									FontSize(12.5).
									TextColor(pal.Text)
								// Consume the edit before applying a completed submit.
								_ = field.Changed()
							})
						if m.manualEnqueueForm() != before {
							m.manualEnqueueEdited()
						}
						inFlight, err := m.applyManualEnqueueResult()
						enqueueErr = err
						label := m.Text("qEnqueueBtn")
						if inFlight {
							label = m.Text("qEnqueueSubmitting")
						}
						if dohnaButtonSmall(c, label, variantPrimary).
							Disabled(inFlight || strings.TrimSpace(m.enqueuePR) == "").Clicked() {
							if action := m.prepareManualEnqueue(); action != nil {
								m.Run(action)
							}
							enqueueErr = m.enqueueFormError
						}
					})
					if enqueueErr != nil {
						ui.Text(c, fmt.Sprintf(m.Text("qEnqueueFailed"), firstLine(enqueueErr.Error()))).
							FontSize(11.5).TextColor(dohnaCoral).MaxLines(2).Ellipsis("...")
					}
				})
			}
		})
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

func attentionAccent(kind AttentionKind) ui.Color {
	switch kind {
	case AttentionFailed:
		return dohnaCoral
	case AttentionPublish:
		return dohnaCyan
	case AttentionDraft:
		return dohnaYellow
	case AttentionAccess:
		return dohnaMagenta
	}
	return dohnaCyan
}

func (m *Model) inboxActiveStrip(c *ui.Context, running, queued int) {
	pal := dohnaPal(c)
	btn := ui.ButtonBase(c).
		FillWidth().
		Padding(8, 10, 8, 10).
		Cursor(ui.CursorPointer).
		Shrink(0)
	bg, border := pal.Surface, pal.Border
	if btn.Hovered() {
		bg, border = pal.SurfaceHover, dohnaCyan
	}
	btn.Draw(func(p *ui.Painter, r ui.Rect) {
		drawChamferSurface(p, r, 8, bg, border, dohnaCyan, accentLeft, 3, false, false, ui.Transparent)
	}).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("inboxActive"), running, queued)).
			FontSize(11.5).
			Bold().
			TextColor(pal.Text).
			MaxLines(1).
			Ellipsis("...")
	})
	if btn.Clicked() {
		m.queueFilter = 1
		m.SetWBMode(wbModeJobs)
	}
}

func (m *Model) attentionGroupHeader(c *ui.Context, kind AttentionKind, canRetryAll bool) {
	pal := dohnaPal(c)
	ui.Row(c).
		Key("attention-kind:"+string(kind)).
		FillWidth().
		Gap(6).
		AlignItems(ui.Center).
		Padding(4, 0, 0, 0).
		Children(func() {
			ui.Box(c).Size(10, 3).Background(attentionAccent(kind)).Shrink(0)
			ui.Text(c, m.Text(attentionKindKey(kind))).
				FontSize(11.5).
				Bold().
				LetterSpacing(0.4).
				TextColor(pal.Muted)
			if kind == AttentionFailed && canRetryAll {
				ui.Spacer(c)
				if dohnaButtonSmall(c, m.Text("retryAll"), variantDanger).Clicked() {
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
		m.SetActivePage(PageRepos)
	} else {
		m.Select(attention.Repo, attention.Number)
	}
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) runAttentionAction(attention Attention) {
	m.openAttentionCard(attention)
	switch attention.Kind {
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
	pal := dohnaPal(c)
	attention.Kind = kind
	ui.Row(c).Key("next:" + string(kind)).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
		style := variantSecondary
		if primary {
			style = variantPrimary
		}
		if dohnaButtonSmall(c, m.attentionActionLabel(kind, attention.Item), style).Clicked() {
			m.runAttentionAction(attention)
		}
		if line := m.attentionLine(attention); line != "" {
			color := pal.Muted
			if kind == AttentionFailed {
				color = dohnaCoral
			}
			ui.Text(c, line).Grow(1).MinWidth(0).FontSize(11).TextColor(color).MaxLines(2).Ellipsis("...")
		}
	})
}

func (m *Model) attentionCard(c *ui.Context, attention Attention, selected bool) {
	pal := dohnaPal(c)
	key := fmt.Sprintf("attention:%s#%d", attention.Repo, attention.Number)
	if attention.Kind == AttentionAccess {
		key = "attention:access:" + attention.Repo
	}
	ui.Column(c).
		Key(key).
		FillWidth().
		Padding(10, 12, 10, 12).
		Gap(6).
		Transition(dohnaCardTransition).
		Draw(func(p *ui.Painter, r ui.Rect) {
			border := pal.Border
			if selected {
				border = dohnaCyan
			}
			drawSelectableChamferSurface(p, r, 9, pal.Surface, border, attentionAccent(attention.Kind), selected)
		}).
		Children(func() {
			title := ui.ButtonBase(c).FillWidth().Cursor(ui.CursorPointer)
			title.Children(func() {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					if attention.Kind == AttentionAccess {
						ui.Text(c, repoAccessHeading(attention.Access)).
							FontSize(12.5).Bold().TextColor(pal.Text).
							Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
						return
					}
					ui.Text(c, fmt.Sprintf("%s#%d", attention.Repo, attention.Number)).
						FontSize(11.5).Bold().TextColor(dohnaCyan).Shrink(0).MaxLines(1)
					if attention.Item.Title != "" {
						ui.Text(c, attention.Item.Title).FontSize(12.5).Bold().TextColor(pal.Text).
							Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
					}
				})
			})
			if title.Clicked() {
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

func (m *Model) sidebarInbox(c *ui.Context, attention []Attention, attempts []engine.AttemptView, prs []engine.PRView) {
	if m.configReadySnapshot() {
		status, _, _, _, _, online, _ := m.refreshSnapshot()
		cfgSnap, _ := m.ConfigAndMetrics()
		steps := m.setupSteps(online, cfgSnap, status, m.setupRowsForPulls(cfgSnap, prs))
		m.setupChecklist(c, steps)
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
	if len(attention) == 0 {
		m.sidebarEmpty(c, m.Text("inboxEmpty"))
		return
	}
	selRepo, selNum := m.Selection()
	canRetryAll := slices.ContainsFunc(prs, canRetryPR)
	ui.Scroll(c).Grow(1).Children(func() {
		ui.Column(c).Gap(8).Padding(0, 4, 8, 0).Children(func() {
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
		})
	})
}

func (m *Model) sidebarJobsQueue(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, allGroups []RepoGroup, resolved map[string]bool) {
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

	dohnaSegmented(c, &m.queueFilter, []string{
		m.Text("qAllJobs"),
		m.Text("running"),
		m.Text("queued"),
		m.Text("error"),
		m.Text("qDone"),
	}, "wb-queue-filter")

	ui.Scroll(c).Grow(1).Children(func() {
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
				m.queueAttemptCard(c, attempt, canInspect, canRetry)
			}
			if shown == 0 {
				m.sidebarEmpty(c, m.Text("qNoJobs"))
			}
		})
	})
}

func (m *Model) searchBox(c *ui.Context) {
	pal := dohnaPal(c)
	ui.Row(c).
		FillWidth().
		PaddingX(10).
		PaddingY(6).
		AlignItems(ui.Center).
		Gap(6).
		Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 7, pal.InputBg, pal.BorderStrong, dohnaMagenta, accentLeft, 2.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Text(c, "/").FontSize(12.5).Bold().TextColor(dohnaCyan).Shrink(0)
			ui.TextInputBase(c, &m.searchQuery).
				Grow(1).
				Placeholder(m.Text("searchPR")).
				FontSize(12.5).
				TextColor(pal.Text)
			if m.searchQuery != "" {
				if dohnaButtonStyled(c, "X", variantSecondary, 6, 1, 10).Clicked() {
					m.searchQuery = ""
				}
			}
		})
}

func (m *Model) filterTabs(c *ui.Context) {
	dohnaSegmented(c, &m.filterTab, []string{
		m.Text("filterAll"),
		m.Text("filterPending"),
		m.Text("filterActive"),
		m.Text("filterError"),
	}, "sidebar-filter-active")
}

func (m *Model) sidebarEmpty(c *ui.Context, msg string) {
	pal := dohnaPal(c)
	ui.Column(c).
		FillWidth().
		Padding(18).
		Center().
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaCyan, accentLeft, 3, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Text(c, msg).FontSize(12.5).Bold().TextColor(pal.Muted)
		})
}

func (m *Model) sidebarItemCard(c *ui.Context, item PRItem, selected bool) {
	pal := dohnaPal(c)
	key := fmt.Sprintf("pr:%s#%d", item.Repo, item.Number)
	hasError := item.Badge == BadgeError

	leftCol := pal.BorderStrong
	if item.Badge == BadgePending {
		leftCol = dohnaYellow
	} else if item.Badge == BadgeRunning || item.Badge == BadgeQueued {
		leftCol = dohnaCyan
	} else if item.Badge == BadgeError {
		leftCol = dohnaCoral
	}

	var selectClicked bool
	ui.Column(c).
		Key(key).
		FillWidth().
		Padding(10, 12, 10, 12).
		Gap(6).
		Transition(dohnaCardTransition).
		Draw(func(p *ui.Painter, r ui.Rect) {
			borderCol := pal.Border
			if selected {
				borderCol = dohnaCyan
			}
			drawSelectableChamferSurface(p, r, 9, pal.Surface, borderCol, leftCol, selected)
		}).
		Children(func() {
			selBtn := ui.ButtonBase(c).
				FillWidth().
				Cursor(ui.CursorPointer)
			selBtn.Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("#%d", item.Number)).
							FontSize(11.5).
							Bold().
							TextColor(dohnaCyan).
							Grow(1).
							Shrink(1).
							MinWidth(0).
							MaxLines(1).
							Ellipsis("...")
						if text := badgeText(m, item.Badge); text != "" {
							bBg, bFg := dohnaBadgeColors(pal, item.Badge)
							dohnaSticker(c, text, bBg, bFg, 0)
						}
					})
					if item.Title != "" {
						ui.Text(c, item.Title).
							FontSize(13).
							Bold().
							TextColor(pal.Text).
							MaxLines(2).
							Ellipsis("...")
					}
					if !hasError && item.HasDraft {
						if kept, postable := m.postableCountsSummary(item.Summary); postable > 0 {
							ui.Text(c, fmt.Sprintf(m.Text("keptCount"), kept, postable)).FontSize(10.5).Bold().TextColor(pal.Dim)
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
						FontSize(11).
						Bold().
						TextColor(dohnaCoral).
						Grow(1).
						Shrink(1).
						MinWidth(0).
						MaxLines(2).
						Ellipsis("...")
					if primary != suggestNone && dohnaButtonSmall(c, m.explanationSuggestionLabel(ex, primary), variantPrimary).Clicked() {
						m.runSuggestion(primary, item.Repo, item.Number)
					}
				})
			} else if item.Badge != BadgeRunning && item.Badge != BadgeQueued && item.Badge != BadgePending {
				if ex, ok := explainPR(item.View); ok {
					ui.Text(c, m.Text(ex.key)).
						FontSize(11).
						TextColor(pal.Muted).
						MaxLines(2).
						Ellipsis("...")
				}
			}
		})

	if selectClicked {
		m.Select(item.Repo, item.Number)
		if m.Redraw != nil {
			m.Redraw()
		}
	}
}
