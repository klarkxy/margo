package tray

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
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
		for _, j := range item.Jobs {
			if j.Status == store.JobStatusRunning || j.Status == store.JobStatusQueued {
				return true
			}
		}
		return false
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
	status, jobs, _, drafts, lastErr, online, refresh := m.refreshSnapshot()
	offlineLabel := ""
	if !online {
		offlineLabel = refresh.offlineLabel(lastErr)
	}
	allGroups := m.Groups()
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
		// Subtle Cyber-Pop halftone dot matrix in top-right corner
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
			m.tickerBar(c, status, jobs, drafts, online, offlineLabel, lastErr)
			if online {
				if warning := m.serviceVersionWarning(status); warning != "" {
					ui.Text(c, warning).PaddingX(18).PaddingY(2).FontSize(11).Bold().TextColor(pal.Text)
				}
			}
			m.refreshWarnings(c, online, refresh)
			m.navBar(c, jobs, drafts)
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
					filtered = m.sidebar(c, jobs, allGroups, drafts)
				}, func() {
					m.detail(c, jobs, allGroups, filtered)
				}).Grow(1)
			}
			m.publishDialog(c)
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
			// Identity, quota details, and app actions share the flexible area;
			// only the native window controls must never wrap or shrink.
			ui.Row(c).Grow(1).Basis(0).MinWidth(0).Wrap().Gap(12).AlignItems(ui.Center).Children(func() {
				// Slanted Magenta 'M' emblem with Acid Yellow hard shadow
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
					if online {
						ui.Box(c).
							PaddingX(7).
							PaddingY(2).
							Shrink(0).
							Draw(func(p *ui.Painter, r ui.Rect) {
								drawSlantBox(p, r, 4, pal.TagBg, dohnaCyan.Alpha(0.45), 1, ui.Transparent, 0, 0)
							}).
							Children(func() {
								ui.Text(c, m.serviceBuildLabel(status)).FontSize(10.5).Bold().TextColor(dohnaCyan).NoWrap()
							})
					}
				})

				if !online {
					dohnaSticker(c, m.Text(offlineLabel), dohnaCoral, dohnaPureWhite, -1.5)
					if offlineLabel != "serviceStarting" && m.StartService != nil && dohnaButtonSmall(c, m.Text("startService"), variantMagenta).Clicked() {
						go m.StartService()
					}
				} else {
					m.quotaBadge(c, status)
				}
				ui.Row(c).Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
					if status.Jobs[store.JobStatusError] > 0 {
						if dohnaButtonSmall(c, m.Text("retryAll"), variantDanger).Clicked() {
							m.Run(m.RetryAll)
						}
					}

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

					if m.Quit != nil && dohnaButtonSmall(c, m.Text("quitTray"), variantConsole).Clicked() {
						m.Quit()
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
	schema := m.Text("serviceUnknownVersion")
	if status.SchemaVersion > 0 {
		schema = fmt.Sprint(status.SchemaVersion)
	}
	return fmt.Sprintf(m.Text("serviceBuild"), build, schema)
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

// quotaBadge renders clickable slanted hourly & daily quota meters that jump directly
// to Stage 04 (System Config -> Polling & Limits), eliminating a dedicated limits page.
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

func (m *Model) tickerBar(c *ui.Context, status api.Status, jobs []store.Job, drafts []store.DraftSummary, online bool, offlineLabel string, lastErr error) {
	pal := dohnaPal(c)
	var running, queued, pending, errCount int
	resolved := resolvedDrafts(drafts)
	for _, job := range jobs {
		switch {
		case job.Status == store.JobStatusRunning:
			running++
		case job.Status == store.JobStatusQueued:
			queued++
		case relevantError(job, resolved):
			errCount++
		}
	}
	publishing := m.publishingDraftIDs(jobs, drafts)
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
	ticker := ui.Row(c).
		Background(pal.TickerBg).
		PaddingX(18).
		PaddingY(5).
		Gap(11).
		AlignItems(ui.Center).
		Shrink(0)
	if !showHealth {
		ticker.BorderWidth(0, 0, 1, 0).BorderColor(ui.Hex("#FFFFFF").Alpha(0.08))
	}
	ticker.Children(func() {
		dohnaStatusDot(c, dotColor, pulse)
		ui.Text(c, m.Text(statusKey)).FontSize(11.5).Bold().TextColor(dotColor).NoWrap()

		dohnaStarIcon(c, 9, dohnaMagenta.Alpha(0.8))
		m.tickerMetric(c, m.Text("running"), running, dohnaCyan)

		dohnaStarIcon(c, 9, dohnaMagenta.Alpha(0.8))
		m.tickerMetric(c, m.Text("queued"), queued, dohnaMagenta)

		dohnaStarIcon(c, 9, dohnaMagenta.Alpha(0.8))
		m.tickerMetric(c, m.Text("pending"), pending, dohnaYellow)

		dohnaStarIcon(c, 9, dohnaMagenta.Alpha(0.8))
		m.tickerMetric(c, m.Text("error"), errCount, dohnaCoral)

		ui.Spacer(c)

		errMsg := m.tickerError(offlineLabel, lastErr)
		if errMsg != "" {
			ui.Row(c).
				Shrink(1).
				MinWidth(0).
				PaddingX(8).
				PaddingY(2).
				Background(dohnaCoral).
				Children(func() {
					ui.Text(c, errMsg).
						FontSize(11).
						Bold().
						TextColor(dohnaPureWhite).
						Shrink(1).
						MaxLines(1).
						Ellipsis("...")
				})
		}
	})
	if showHealth {
		ui.Row(c).
			Background(pal.TickerBg).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ui.Hex("#FFFFFF").Alpha(0.08)).
			PaddingX(18).PaddingY(5).Gap(14).Wrap().Shrink(0).Children(func() {
			for _, text := range m.discoveryHealthLabels(status.Health) {
				ui.Text(c, text).FontSize(11.5).TextColor(pal.TickerText)
			}
		})
	}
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
				rateLimit = fmt.Sprintf(m.Text("pollRateLimitReset"), at.UTC().Format(time.RFC3339))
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
		lastSuccess = fmt.Sprintf(m.Text("pollLastSuccess"), at.UTC().Format(time.RFC3339))
	}
	return append(labels, lastSuccess)
}

func hideStartupProbeErrors(offlineLabel string) bool {
	return offlineLabel == "serviceStarting" || offlineLabel == "serviceStartFailed"
}

func (m *Model) tickerError(offlineLabel string, lastErr error) string {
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
		{"jobs", refresh.jobs},
		{"pull requests", refresh.pulls},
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

// --- STAGE 01: UNIFIED REVIEW WORKBENCH (Enqueue + Queue + PR Inspector) ---

func (m *Model) sidebar(c *ui.Context, jobs []store.Job, allGroups []RepoGroup, drafts []store.DraftSummary) []RepoGroup {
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
			// Manual PR Enqueue Box merged directly at top of Workbench sidebar
			m.sidebarEnqueueBox(c, cfgSnap.Config, allGroups)

			// View switcher: PR Stream vs Raw Job Queue
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
				wbMode := m.WBMode()
				prevMode := wbMode
				dohnaSegmented(c, &wbMode, []string{
					m.Text("wbModePRs"),
					m.Text("wbModeJobs"),
				}, "wb-mode-switch")
				if wbMode != prevMode {
					m.SetWBMode(wbMode)
				}
			})

			if m.WBMode() == 1 {
				m.sidebarJobsQueue(c, jobs, allGroups, resolvedDrafts(drafts))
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

func (m *Model) sidebarEnqueueBox(c *ui.Context, cfg store.Config, allGroups []RepoGroup) {
	pal := dohnaPal(c)
	if m.selectedEnqRepo == "" && len(cfg.Repos) > 0 {
		m.selectedEnqRepo = cfg.Repos[0].Name
	}

	var candidates []PRItem
	for _, g := range allGroups {
		for _, it := range g.Items {
			if !it.hasCurrentHeadDraftWork() && it.Badge != BadgeError && !hasActiveOrRecentErrorJob(it.Jobs) && !it.ReviewedCurrentHead {
				candidates = append(candidates, it)
				if len(candidates) >= 3 {
					break
				}
			}
		}
		if len(candidates) >= 3 {
			break
		}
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
				ui.Text(c, m.Text("quickPickTitle")).FontSize(12).Bold().LetterSpacing(0.3).TextColor(pal.Muted)
				ui.Spacer(c)
				toggleVariant := variantSecondary
				if m.enqueueAdvOpen {
					toggleVariant = variantCyan
				}
				if dohnaButtonStyled(c, m.Text("customLinkToggle"), toggleVariant, 8, 2.5, 10.5).Clicked() {
					m.enqueueAdvOpen = !m.enqueueAdvOpen
				}
			})

			dohnaSegmented(c, &m.enqueueModeIdx, []string{
				m.Text("modeSmart"),
				m.Text("modeDeep"),
				m.Text("modeFast"),
			}, "wb-enq-mode")
			dohnaSegmented(c, &m.enqueueIntensityIdx, m.intensityChoiceLabels(), "wb-enq-intensity")

			for _, cand := range candidates {
				cand := cand
				ui.Row(c).
					FillWidth().
					Padding(8, 10, 8, 10).
					Background(pal.CanvasDim).
					Border(1, pal.Border).
					Gap(8).
					AlignItems(ui.Center).
					Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
							ui.Text(c, fmt.Sprintf("%s#%d", cand.Repo, cand.Number)).FontSize(11).Bold().TextColor(dohnaCyan).NoWrap()
							ui.Text(c, orDefault(cand.Title, fmt.Sprintf("#%d", cand.Number))).FontSize(12).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
						})
						if dohnaButtonSmall(c, m.Text("quickEnqueueBtn"), variantPrimary).Clicked() {
							ref := fmt.Sprintf("%s#%d", cand.Repo, cand.Number)
							eff, full := m.enqueueModeParams()
							intensity := intensityChoice(m.enqueueIntensityIdx)
							m.Select(cand.Repo, cand.Number)
							m.Run(func(ctx context.Context) error {
								return m.EnqueueCustom(ctx, ref, "", eff, intensity, full)
							})
						}
					})
			}

			if len(candidates) == 0 || m.enqueueAdvOpen {
				ui.Column(c).FillWidth().Gap(6).Padding(4, 0, 0, 0).Children(func() {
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
								ui.TextInputBase(c, &m.enqueuePR).
									Grow(1).
									Placeholder("URL / #123").
									FontSize(12.5).
									TextColor(pal.Text)
							})
						if dohnaButtonSmall(c, m.Text("qEnqueueBtn"), variantPrimary).Clicked() {
							raw := strings.TrimSpace(m.enqueuePR)
							if raw != "" {
								ref := normalizePRRef(raw, m.selectedEnqRepo)
								if _, _, _, err := gh.ParseRef(ref); err != nil {
									_ = m.record(err)
								} else {
									eff, full := m.enqueueModeParams()
									intensity := intensityChoice(m.enqueueIntensityIdx)
									m.enqueuePR = ""
									m.Run(func(ctx context.Context) error {
										return m.EnqueueCustom(ctx, ref, "", eff, intensity, full)
									})
								}
							}
						}
					})
				})
			}
		})
}

func (m *Model) sidebarJobsQueue(c *ui.Context, jobs []store.Job, allGroups []RepoGroup, resolved map[string]bool) {
	pal := dohnaPal(c)
	reviewable := map[string]bool{}
	for _, g := range allGroups {
		for _, it := range g.Items {
			reviewable[strings.ToLower(it.Repo)+"#"+fmt.Sprint(it.Number)] = true
		}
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
			for _, job := range jobs {
				if !matchesQueueFilter(job, m.queueFilter, resolved) {
					continue
				}
				shown++
				canInspect := reviewable[strings.ToLower(job.Repo)+"#"+fmt.Sprint(job.Number)]
				m.queueJobCard(c, job, canInspect)
			}
			if shown == 0 {
				m.sidebarEmpty(c, m.Text("qNoJobs"))
			}
			_ = pal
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
			dohnaSticker(c, "IDLE", pal.InputBg, pal.Muted, -1.5)
			ui.Text(c, msg).FontSize(12.5).Bold().TextColor(pal.Muted)
		})
}

func (m *Model) sidebarItemCard(c *ui.Context, item PRItem, selected bool) {
	pal := dohnaPal(c)
	key := fmt.Sprintf("pr:%s#%d", item.Repo, item.Number)
	label := item.Title
	if label == "" {
		label = fmt.Sprintf("%s#%d", item.Repo, item.Number)
	}

	var errJobID int64
	for _, j := range item.Jobs {
		if j.Status == store.JobStatusError && relevantError(j, nil) {
			errJobID = j.ID
			break
		}
	}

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
			bg := pal.Surface
			borderCol := pal.Border
			lc := leftCol
			if selected {
				bg = pal.SurfaceHover
				borderCol = dohnaMagenta
				lc = dohnaYellow
			}
			drawChamferSurface(p, r, 9, bg, borderCol, lc, accentLeft, 4, false, false, ui.Transparent)
		}).
		Children(func() {
			selBtn := ui.ButtonBase(c).
				FillWidth().
				Cursor(ui.CursorPointer)
			selBtn.Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("%s#%d", item.Repo, item.Number)).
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
					ui.Text(c, label).
						FontSize(13).
						Bold().
						TextColor(pal.Text).
						MaxLines(2).
						Ellipsis("...")
					if errJobID == 0 && item.HasDraft {
						if kept, postable := m.postableCountsSummary(item.Summary); postable > 0 {
							ui.Text(c, fmt.Sprintf(m.Text("keptCount"), kept, postable)).FontSize(10.5).Bold().TextColor(pal.Dim)
						}
					}
				})
			})
			if selBtn.Clicked() {
				selectClicked = true
			}

			if errJobID > 0 {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "ERROR").FontSize(10.5).Bold().TextColor(dohnaCoral)
					ui.Spacer(c)
					if dohnaButtonSmall(c, m.Text("retry"), variantPrimary).Clicked() {
						id := errJobID
						m.Run(func(ctx context.Context) error { return m.RetryJob(ctx, id) })
					}
					if dohnaButtonSmall(c, m.Text("discard"), variantDanger).Clicked() {
						id := errJobID
						m.Run(func(ctx context.Context) error { return m.DiscardJob(ctx, id) })
					}
				})
			}
		})

	if selectClicked {
		m.Select(item.Repo, item.Number)
		if m.Redraw != nil {
			m.Redraw()
		}
	}
}

func (m *Model) detail(c *ui.Context, jobs []store.Job, allGroups, filtered []RepoGroup) {
	pal := dohnaPal(c)
	target := m.notificationView()
	var item PRItem
	if target != nil {
		item, _ = findPRItem(allGroups, target.repo, target.number)
		if item.HTMLURL == "" {
			item.HTMLURL = target.pullURL()
		}
	} else {
		lookup := filtered
		if m.WBMode() == 1 {
			lookup = allGroups
		}
		var exact bool
		item, exact = selectedItem(m, lookup)
		if !exact && item.Repo != "" {
			m.Select(item.Repo, item.Number)
		}
	}
	showObject := target != nil && (target.loading || target.draft != nil || target.job != nil)

	ui.Scroll(c).Fill().Background(pal.Canvas).Children(func() {
		ui.Column(c).Padding(20, 24, 28, 24).Gap(18).Children(func() {
			dohnaPageHero(c, "01 // "+m.Text("navWorkbench"), m.Text("cfgWorkTitle"), "REVIEW", func() {
				if !showObject && item.HasDraft {
					m.publishButton(c, item.Summary.ID)
				}
			})

			if showObject {
				m.notificationObject(c, target)
				return
			}
			if target != nil {
				if target.notice != "" {
					ui.Text(c, m.Text(target.notice)).Bold().TextColor(pal.Text)
				}
				if item.Repo == "" {
					ui.Text(c, prRef(target.repo, target.number)).FontSize(16).Bold().TextColor(pal.Text)
					ui.Link(c, m.Text("openGitHub"), item.HTMLURL).TextColor(dohnaCyan)
					return
				}
			}

			if item.Repo == "" {
				emptyMsg := m.Text("empty")
				if len(allGroups) > 0 {
					emptyMsg = m.Text("noMatches")
				}
				m.detailEmptyHeroWithMsg(c, emptyMsg, jobs)
				return
			}

			key := fmt.Sprintf("detail:%s#%d", item.Repo, item.Number)
			ui.Column(c).Key(key).Gap(16).Transition(dohnaPanelTransition).Children(func() {
				m.heroPRCard(c, item)
				m.jobList(c, item)
				recentID, recent := m.recentPublishFeedback(item.Repo, item.Number)
				if len(item.PendingDrafts) != 0 {
					ui.Text(c, m.Text("reconciliationPending")).FontSize(13).TextColor(pal.Text)
					for _, pending := range item.PendingDrafts {
						feedback := m.publishFeedbackForDraft(pending)
						ui.Row(c).Key("reconcile:" + pending.ID).Gap(8).AlignItems(ui.Center).Children(func() {
							if dohnaButton(c, m.Text("reconcileDraft"), variantSecondary).Clicked() {
								m.Run(m.publishPreviewAction(pending.ID, pending.PublishIntentID))
							}
							ui.Text(c, pending.ID).FontSize(12).TextColor(pal.Dim)
							m.reviewReceiptLink(c, feedback.ReviewID, feedback.HTMLURL)
						})
						feedback.ReviewID = 0
						m.warningsView(c, pending.ID, feedback)
						if recentID == pending.ID {
							recentID = ""
						}
					}
				}
				if item.HasDraft {
					full, loaded, ferr := m.fullDraftFor(item.Summary)
					switch {
					case ferr != nil:
						ui.Text(c, ferr.Error()).FontSize(12).TextColor(dohnaCoral)
					case loaded:
						item.Draft = full
						item.HasFullDraft = true
						m.draftView(c, item)
					default:
						ui.Text(c, m.Text("notificationLoading")).FontSize(12).TextColor(pal.Dim)
					}
				}
				if recentID != "" {
					m.warningsView(c, recentID, recent)
				}
			})
		})
	})
}

func (m *Model) detailEmptyHeroWithMsg(c *ui.Context, msg string, jobs []store.Job) {
	pal := dohnaPal(c)
	ui.Column(c).
		FillWidth().
		Padding(26).
		Gap(12).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 16, pal.Surface, pal.Border, dohnaMagenta, accentTop, 3, false, true, pal.StripeA)
		}).
		Children(func() {
			ui.Row(c).Gap(8).Children(func() {
				dohnaSticker(c, "READY", dohnaYellow, dohnaInk, -2)
				dohnaSticker(c, "SURVEY", dohnaCyan, dohnaInk, 1)
			})
			ui.Text(c, msg).FontSize(22).Bold().TextColor(pal.Text)
			if len(jobs) > 0 {
				ui.Text(c, fmt.Sprintf("%s: %d", m.Text("jobs"), len(jobs))).FontSize(12.5).Bold().TextColor(pal.Muted)
			}
		})
}

func (m *Model) heroPRCard(c *ui.Context, item PRItem) {
	pal := dohnaPal(c)
	ui.Column(c).
		FillWidth().
		Padding(18, 20, 18, 20).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 14, pal.Surface, pal.Border, dohnaMagenta, accentTop, 3, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf("%s#%d", item.Repo, item.Number)).FontSize(13).Bold().TextColor(dohnaCyan)
				if text := badgeText(m, item.Badge); text != "" {
					bBg, bFg := dohnaBadgeColors(pal, item.Badge)
					dohnaSticker(c, text, bBg, bFg, -1.5)
				}
				if item.Author != "" {
					dohnaSticker(c, "@"+item.Author, pal.InputBg, pal.Muted, 0)
				}
				if item.HasDraft && item.Draft.FullReason != "" {
					dohnaSticker(c, m.Text("fullReview"), dohnaMagenta, dohnaPureWhite, -1)
					ui.Text(c, item.Draft.FullReason).FontSize(12).Bold().TextColor(pal.Muted)
				}
				ui.Spacer(c)
				if strings.HasPrefix(item.HTMLURL, "https://") || strings.HasPrefix(item.HTMLURL, "http://") {
					ui.Link(c, m.Text("openGitHub")+" ->", item.HTMLURL).
						PaddingX(9).
						PaddingY(3).
						Background(pal.InputBg).
						Border(1, pal.BorderStrong).
						FontSize(11.5).
						Bold().
						TextColor(dohnaCyan)
				}
			})

			title := orDefault(item.Title, fmt.Sprintf("%s#%d", item.Repo, item.Number))
			ui.Text(c, title).
				FontSize(21).
				Bold().
				TextColor(pal.Text).
				ContentTransition(ui.ContentTransition{Morph: true})

			if !item.hasCurrentHeadDraftWork() {
				ui.Row(c).Gap(10).Padding(4, 0, 0, 0).AlignItems(ui.Center).Children(func() {
					intensity := intensityChoice(m.rerunIntensityIdx)
					if item.Badge == BadgeManual {
						if dohnaButton(c, m.Text("manualTrigger")+" ->", variantPrimary).Clicked() {
							m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number, intensity) })
						}
					} else if dohnaButton(c, m.Text("rerun"), variantMagenta).Clicked() {
						m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number, intensity) })
					}
					dohnaSegmented(c, &m.rerunIntensityIdx, m.intensityChoiceLabels(), "pr-rerun-intensity")
				})
			}
		})
}

func (m *Model) jobList(c *ui.Context, item PRItem) {
	if len(item.Jobs) == 0 {
		return
	}
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		for _, job := range item.Jobs {
			job := job
			m.jobRow(c, job, true)
		}
	})
}

func (m *Model) jobRow(c *ui.Context, job store.Job, canManage bool) {
	pal := dohnaPal(c)
	detail, executionUnknown := m.queueJobDetail(job, time.Now())
	accent := pal.BorderStrong
	statusBg, statusFg := pal.InputBg, pal.Text
	switch job.Status {
	case store.JobStatusRunning:
		accent, statusBg, statusFg = dohnaCyan, dohnaCyan, dohnaInk
	case store.JobStatusQueued:
		accent, statusBg, statusFg = dohnaMagenta, dohnaMagenta, dohnaPureWhite
	case store.JobStatusDone:
		accent, statusBg, statusFg = dohnaLime, dohnaLime, dohnaInk
	case store.JobStatusError:
		accent, statusBg, statusFg = dohnaCoral, dohnaCoral, dohnaPureWhite
	}

	ui.Column(c).
		Key(fmt.Sprintf("job:%d", job.ID)).
		FillWidth().
		Padding(10, 14, 10, 14).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 8, pal.Surface, pal.Border, accent, accentLeft, 3.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf("#%d", job.ID)).FontSize(11.5).Bold().TextColor(pal.Muted).NoWrap()
				ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
					if job.Status == store.JobStatusRunning && !executionUnknown && m.WindowVisible() {
						ui.Spinner(c).Size(11, 11).TextColor(dohnaCyan)
					}
					dohnaSticker(c, strings.ToUpper(job.Status), statusBg, statusFg, 0)
				})
				if job.Stage != "" {
					dohnaCodePill(c, job.Stage)
				}
				if job.StartedAt != nil {
					ui.Text(c, job.StartedAt.Format("15:04:05")).FontSize(11).TextColor(pal.Dim).NoWrap()
				}
				ui.Spacer(c)
				if canManage && job.Status == store.JobStatusError && relevantError(job, nil) {
					if dohnaButtonSmall(c, m.Text("retry"), variantPrimary).Clicked() {
						m.Run(func(ctx context.Context) error { return m.RetryJob(ctx, job.ID) })
					}
					if dohnaButtonSmall(c, m.Text("discard"), variantDanger).Clicked() {
						m.Run(func(ctx context.Context) error { return m.DiscardJob(ctx, job.ID) })
					}
				}
			})

			if job.StageChangedAt != nil {
				changed := job.StageChangedAt.Local().Format("2006-01-02 15:04:05")
				ui.Text(c, fmt.Sprintf(m.Text("stageChangedAt"), changed)).FontSize(11).TextColor(pal.Dim)
			}
			if detail != "" {
				ui.Text(c, detail).FontSize(11.5).TextColor(pal.Muted)
			}
			if job.Status == store.JobStatusError && job.Error != "" {
				ui.Text(c, firstLine(job.Error)).FontSize(12).Bold().TextColor(dohnaCoral)
			}
			m.jobPublication(c, job)
		})
}

func (m *Model) jobPublication(c *ui.Context, job store.Job) {
	pal := dohnaPal(c)
	switch job.PublishStatus {
	case store.JobPublishPosted:
		ui.Text(c, m.Text("autoPostPosted")).FontSize(12).Bold().TextColor(pal.Text)
	case store.JobPublishFailed:
		ui.Text(c, m.Text("autoPostFailed")).FontSize(12).Bold().TextColor(dohnaCoral)
		if job.PublishError != "" {
			ui.Text(c, firstLine(job.PublishError)).FontSize(12).TextColor(dohnaCoral)
		}
	case store.JobPublishNone:
		if showNoAutoPost(job) {
			ui.Text(c, m.Text("autoPostNone")).FontSize(12).TextColor(pal.Muted)
		}
	}
	for _, warning := range job.PublishWarnings {
		ui.Text(c, warning).FontSize(12).TextColor(pal.Text)
	}
}

func showNoAutoPost(job store.Job) bool {
	return job.Kind == store.JobKindWatch && job.Status == store.JobStatusDone
}

func (m *Model) draftView(c *ui.Context, item PRItem) {
	draft := item.Draft
	droppedSet := dropSet(m.draftDropList(draft))
	keptCount, postableTotal := postableCounts(draft.Findings, droppedSet)

	ui.Column(c).FillWidth().Gap(12).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
			dohnaSectionHeader(c, fmt.Sprintf("#%d", item.Number), m.Text("findings"), false)
			if postableTotal > 0 {
				dohnaStickerShadow(c, fmt.Sprintf(m.Text("keptCount"), keptCount, postableTotal), dohnaYellow, dohnaInk, dohnaMagenta, 0)
				if dohnaButtonSmall(c, m.Text("keepAll"), variantSecondary).Clicked() {
					m.SetAllDroppedExceptBugs(draft.ID, draft.Findings, false)
				}
			}
		})

		for _, f := range draft.Findings {
			f := f
			kept := isPostableKind(f.Kind) && !droppedSet[f.ID]
			m.findingCard(c, draft.ID, f, kept, true)
		}

		m.rechecksAndButtons(c, item)
	})
}

func findingKindColors(kind finding.Kind) (bg, fg, bar ui.Color) {
	switch kind {
	case finding.KindBug, finding.KindSecurity:
		return dohnaMagenta, dohnaPureWhite, dohnaMagenta
	case finding.KindInvestigate:
		return dohnaCyan, dohnaInk, dohnaCyan
	default:
		return dohnaCyan, dohnaInk, dohnaCyan
	}
}

func (m *Model) findingCard(c *ui.Context, draftID string, f finding.Finding, kept, canManage bool) {
	pal := dohnaPal(c)
	kBg, kFg, barCol := findingKindColors(f.Kind)
	cardBg := pal.Surface
	if !kept {
		cardBg = pal.CanvasDim
		barCol = pal.Dim
	}

	ui.Column(c).
		Key("finding:"+f.ID).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(8).
		Transition(dohnaShadowTransition).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, cardBg, pal.Border, barCol, accentLeft, 4, false, false, ui.Transparent)
		}).
		Children(func() {
			kindLabel := m.Text("kindTip")
			if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
				kindLabel = m.Text("kindDefect")
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				dohnaSticker(c, kindLabel, kBg, kFg, 0)
				if f.Path != "" {
					dohnaCodePill(c, fmt.Sprintf("%s:%d-%d", f.Path, f.StartLine, f.EndLine))
				}
				ui.Spacer(c)
				if canManage && isPostableKind(f.Kind) {
					keepLbl := m.Text("keepBtn")
					keepVar := variantPrimary
					if !kept {
						keepLbl = m.Text("skippedBtn")
						keepVar = variantSecondary
					}
					if dohnaButtonSmall(c, keepLbl, keepVar).Clicked() {
						m.SetDropped(draftID, f.ID, kept)
					}
				} else if !kept {
					dohnaSticker(c, m.Text("skippedBtn"), pal.CanvasDim, pal.Muted, 0)
				}
			})

			titleCol := pal.Text
			if !kept {
				titleCol = pal.Muted
			}
			ui.Text(c, f.Title).FontSize(14).Bold().TextColor(titleCol)

			open := m.IsExpanded(f.ID)
			cp := ui.CollapsibleBase(c, &open)
			cp.Trigger.
				AlignSelf(ui.Start).
				AlignItems(ui.Center).
				Gap(5).
				PaddingX(8).
				PaddingY(3).
				Background(pal.InputBg).
				Border(1, pal.Border).
				Cursor(ui.CursorPointer).
				Children(func() {
					dohnaChevron(c, 90*cp.Progress())
					ui.Text(c, m.Text("details")).FontSize(11.5).Bold().TextColor(pal.Muted)
				})

			cp.Panel(func() {
				ui.Column(c).
					FillWidth().
					Padding(12).
					Margin(6, 0, 0, 0).
					Background(pal.CanvasDim).
					Border(1, pal.Border).
					Gap(8).
					Children(func() {
						if f.Scenario != "" {
							m.findingDetailBlock(c, m.Text("scenario"), f.Scenario, dohnaYellow)
						}
						if len(f.Evidence) > 0 {
							ui.Column(c).FillWidth().Gap(4).Children(func() {
								ui.Text(c, m.Text("evidence")).FontSize(11).Bold().TextColor(dohnaCyan)
								for _, ev := range f.Evidence {
									ui.Row(c).Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
										dohnaCodePill(c, fmt.Sprintf("%s:%d-%d", ev.Path, ev.StartLine, ev.EndLine))
										if ev.Note != "" {
											ui.Text(c, ev.Note).FontSize(12.5).TextColor(pal.Text)
										}
									})
								}
							})
						}
						if f.Example != "" {
							m.findingDetailBlock(c, m.Text("example"), f.Example, dohnaMagenta)
						}
						if f.Fix != "" {
							m.findingDetailBlock(c, m.Text("fixDirection"), f.Fix, dohnaLime)
						}
					})
			}).FillWidth()

			if open != m.IsExpanded(f.ID) {
				m.SetExpanded(f.ID, open)
			}
		})
}

func (m *Model) findingDetailBlock(c *ui.Context, heading, body string, accent ui.Color) {
	pal := dohnaPal(c)
	ui.Column(c).FillWidth().Gap(3).Children(func() {
		ui.Text(c, heading).FontSize(11).Bold().TextColor(accent)
		ui.Text(c, body).FontSize(12.5).LineHeight(1.45).TextColor(pal.Text)
	})
}

func (m *Model) rechecksAndButtons(c *ui.Context, item PRItem) {
	pal := dohnaPal(c)
	draft := item.Draft
	if len(draft.Rechecks) > 0 {
		ui.Column(c).
			FillWidth().
			Padding(14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaLime, accentLeft, 3.5, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Text(c, m.Text("rechecks")).FontSize(12).Bold().TextColor(dohnaLime)
				for _, recheck := range draft.Rechecks {
					rcBg := dohnaLime
					if recheck.Status != finding.RecheckResolved && recheck.Status != finding.RecheckRebutted {
						rcBg = dohnaYellow
					}
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						dohnaSticker(c, strings.ToUpper(string(recheck.Status)), rcBg, dohnaInk, 0)
						ui.Text(c, strings.TrimSpace(recheck.Title+" "+recheck.Note)).FontSize(12.5).TextColor(pal.Text)
					})
				}
			})
	}

	ui.Row(c).FillWidth().Gap(12).Padding(4, 0, 0, 0).AlignItems(ui.Center).Children(func() {
		m.publishButton(c, draft.ID)
		if item.canRerunDraft() && dohnaButtonStyled(c, m.Text("rerun"), variantMagenta, 16, 9, 13).Clicked() {
			intensity := intensityChoice(m.rerunIntensityIdx)
			m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number, intensity) })
		}
		dohnaSegmented(c, &m.rerunIntensityIdx, m.intensityChoiceLabels(), "draft-rerun-intensity")
		ui.Spacer(c)
		if dohnaButton(c, m.Text("discardDraft"), variantDanger).Disabled(m.isPostingDraft(draft.ID)).Clicked() {
			m.Run(func(ctx context.Context) error { return m.DiscardDraft(ctx, draft.ID) })
		}
	})
}

func (m *Model) publishButton(c *ui.Context, draftID string) {
	if dohnaButtonStyled(c, m.Text("publish")+" ->", variantPrimary, 18, 9, 13).Disabled(m.isPostingDraft(draftID)).Clicked() {
		m.Run(m.publishPreviewAction(draftID, ""))
	}
}

func (m *Model) warningsView(c *ui.Context, draftID string, result runner.PostResult) {
	if len(result.Warnings) == 0 && result.ReviewID == 0 {
		return
	}
	pal := dohnaPal(c)
	ui.Column(c).
		Key("publish-feedback:" + draftID).
		FillWidth().
		Padding(14).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, dohnaCoral, dohnaCoral, accentLeft, 4, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Text(c, draftID).FontSize(12).TextColor(pal.Dim)
			m.reviewReceiptLink(c, result.ReviewID, result.HTMLURL)
			if len(result.Warnings) != 0 {
				ui.Text(c, m.Text("warnings")).FontSize(12.5).Bold().TextColor(dohnaCoral)
			}
			for _, warning := range result.Warnings {
				ui.Text(c, warning).FontSize(12.5).TextColor(pal.Text)
			}
		})
}

func (m *Model) reviewReceiptLink(c *ui.Context, id int64, url string) {
	if id == 0 {
		return
	}
	label := fmt.Sprintf("%s: #%d", m.Text("openGitHub"), id)
	if url != "" {
		ui.Link(c, label, url).FontSize(12.5)
	} else {
		ui.Text(c, label).FontSize(12.5)
	}
}

func (m *Model) publishDialog(c *ui.Context) {
	confirm, posting := m.publishDialogState()
	if confirm == nil {
		return
	}
	open := true
	head := confirm.headSHA[:min(len(confirm.headSHA), 7)]
	if head == "" {
		head = "—"
	}
	pal := dohnaPal(c)
	label := "confirmPublish"
	if confirm.intentID != "" {
		label = "reconcileDraft"
	}
	title := m.Text(label)
	if posting {
		title = m.Text("publishingDraft")
	}
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		backdrop.Background(dohnaInk.Alpha(0.76))
		panel.
			Width(820).
			Height(600).
			Background(pal.Surface).
			Border(2, dohnaMagenta).
			Shadow(6, 6, 0, 0, dohnaYellow).
			Radius(2).
			Transition(dohnaDialogTransition)

		ui.Column(c).Fill().Children(func() {
			ui.Row(c).
				FillWidth().
				PaddingX(18).
				PaddingY(12).
				Background(pal.HeaderBg).
				BorderWidth(0, 0, 2, 0).
				BorderColor(dohnaMagenta).
				AlignItems(ui.Center).
				Gap(10).
				Shrink(0).
				Children(func() {
					dohnaSticker(c, m.Text("previewHint"), dohnaYellow, dohnaInk, -1.5)
					ui.Text(c, title).FontSize(16).Bold().TextColor(dohnaPureWhite)
				})

			ui.Column(c).Grow(1).Padding(16).Gap(12).Children(func() {
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Shrink(0).Children(func() {
					dohnaCodePill(c, fmt.Sprintf("%s#%d", confirm.repo, confirm.number))
					dohnaCodePill(c, fmt.Sprintf(m.Text("publishHead"), head))
					ui.Text(c, fmt.Sprintf(m.Text("keptCount"), confirm.kept, confirm.total)).FontSize(12.5).Bold().TextColor(pal.Text)
				})
				ui.Scroll(c).
					Grow(1).
					Background(pal.Canvas).
					Border(1, pal.BorderStrong).
					Children(func() {
						ui.Box(c).Padding(16).Children(func() {
							ui.Text(c, confirm.preview).FontSize(12.5).LineHeight(1.45).TextColor(pal.Text)
						})
					})

				if err := m.ActionError(); err != nil {
					ui.Text(c, firstLine(err.Error())).FontSize(12.5).Bold().TextColor(dohnaCoral)
				}
				id, url := m.publishDialogReceipt(confirm)
				m.reviewReceiptLink(c, id, url)

				ui.Row(c).Gap(10).AlignItems(ui.Center).Shrink(0).Children(func() {
					ui.Spacer(c)
					if dohnaButton(c, m.Text("cancel"), variantSecondary).Disabled(posting && confirm.intentID == "").Clicked() {
						m.cancelPublish(confirm)
					}
					if dohnaButtonStyled(c, m.Text(label)+" ->", variantPrimary, 18, 8, 13.5).Disabled(posting).Clicked() {
						m.Run(func(ctx context.Context) error { return m.ConfirmPublish(ctx, confirm) })
					}
				})
			})
		})
	})
	if !open {
		m.cancelPublish(confirm)
	}
}

func (m *Model) configConfirmDialog(c *ui.Context) {
	reload := m.confirmReload
	if !reload && m.confirmAutoPost == nil {
		return
	}
	identity := m.autoPostState()
	if !reload && identity.enableDone && m.cfgForm.WatchAutoPost {
		m.confirmAutoPost = nil
		return
	}
	pal := dohnaPal(c)
	title, confirm := m.Text("cfgAutoPostConfirm"), m.Text("cfgAutoPostEnable")
	if reload {
		title, confirm = m.Text("cfgReloadConfirm"), m.Text("cfgReloadDiscard")
	}
	open := true
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		backdrop.Background(dohnaInk.Alpha(0.76))
		panel.Width(550).Background(pal.Surface).Border(2, dohnaMagenta).
			Shadow(6, 6, 0, 0, dohnaYellow).Radius(2).Transition(dohnaDialogTransition)
		ui.Column(c).FillWidth().Padding(18).Gap(12).Children(func() {
			ui.Text(c, title).FontSize(16).Bold().TextColor(pal.Text)
			switch {
			case reload:
				ui.Text(c, m.Text("cfgReloadWarning")).TextColor(pal.Text)
			case !identity.done:
				ui.Text(c, m.Text("cfgCheckingIdentity")).TextColor(pal.Text)
			case identity.login == "":
				ui.Text(c, m.Text("cfgIdentityUnavailable")).TextColor(dohnaCoral)
			default:
				ui.Text(c, m.Text("cfgAutoPostWarning")).TextColor(pal.Text)
				ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), "@"+identity.login)).Bold().TextColor(pal.Text)
				owners := splitCSV(m.cfgForm.WatchOwners)
				ui.Scroll(c).FillWidth().Height(136).Children(func() {
					f := m.cfgForm
					who := []string{m.Text("whoMine"), m.Text("whoReq"), m.Text("whoAll")}
					empty := m.Text("cfgScopeNone")
					ui.Column(c).FillWidth().Gap(5).Children(func() {
						ui.Text(c, m.Text("cfgWho")+": "+who[max(0, min(f.WatchWhoIdx, len(who)-1))]).TextColor(pal.Text)
						ui.Text(c, m.Text("cfgAuthors")+": "+orDefault(strings.Join(splitCSV(f.WatchAuthors), ", "), empty)).TextColor(pal.Text)
						ui.Text(c, m.Text("cfgReposSec")+": "+orDefault(strings.Join(f.watchedRepoNames(), ", "), empty)).TextColor(pal.Text)
						ui.Text(c, m.Text("cfgOwners")+": "+orDefault(strings.Join(owners, ", "), empty)).TextColor(pal.Text)
					})
				})
				if len(owners) > 0 {
					ui.Text(c, m.Text("cfgAutoPostDiscovered")).TextColor(pal.Text)
				}
				ui.Text(c, m.Text("cfgAutoPostExisting")).TextColor(pal.Text)
				switch {
				case identity.enabling:
					ui.Text(c, m.Text("cfgAutoPostSaving")).TextColor(pal.Text)
				case identity.enableErr != nil:
					ui.Text(c, firstLine(identity.enableErr.Error())).TextColor(dohnaCoral)
				case identity.enableDone:
					ui.Text(c, m.Text("cfgAutoPostNotSaved")).TextColor(dohnaCoral)
				}
			}
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Spacer(c)
				if !identity.enabling && dohnaButton(c, m.Text("cancel"), variantSecondary).Clicked() {
					open = false
				}
				if (reload || identity.login != "" && !identity.enabling) && dohnaButton(c, confirm, variantPrimary).Clicked() && open {
					if reload {
						m.Run(m.prepareConfigReload())
						open = false
					} else {
						m.enableAutoPost()
					}
				}
			})
		})
	})
	if !open && !identity.enabling {
		if reload {
			m.confirmReload = false
		} else {
			m.confirmAutoPost = nil
		}
	}
}
