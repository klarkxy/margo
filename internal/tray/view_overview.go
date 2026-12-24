package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

// overviewPage is the default landing dashboard: strictly observational runtime
// status and system-level configuration health, never an approval inbox.
func (m *Model) overviewPage(c *ui.Context, status api.Status, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary, online bool, offlineLabel string) {
	pal := pal(c)
	cfgSnap, _ := m.ConfigAndMetrics()
	width, _ := c.Size()
	padX := float32(24)
	if width < compactWidth {
		padX = 16
	}

	running := 0
	for _, attempt := range attempts {
		if attemptRunning(attempt) {
			running++
		}
	}
	if status.Health != nil && status.Running > running {
		running = status.Running
	}
	queued := 0
	for _, view := range prs {
		if matchesQueueFilter(view, queueFilterWaiting) {
			queued++
		}
	}
	prLimit := effectivePRConcurrency(status)
	workerActive, workerLimit := 0, 0
	if status.Workers != nil {
		workerActive, workerLimit = status.Workers.Active, status.Workers.Limit
	}
	prTitles := make(map[string]string, len(prs))
	for _, view := range prs {
		if view.Title != "" {
			prTitles[strings.ToLower(view.Key.String())] = view.Title
		}
	}
	for _, draft := range drafts {
		key := strings.ToLower(fmt.Sprintf("%s/%s#%d", draft.Owner, draft.Repo, draft.Number))
		if prTitles[key] == "" && draft.Title != "" {
			prTitles[key] = draft.Title
		}
	}

	ui.Scroll(c).Key("overview:main").Fill().Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:overview").FillWidth().MaxWidth(1080).Padding(20, padX, 24, padX).Gap(16).Transition(uiPanelTransition).Children(func() {
			// Header
			uiPageHeader(c, m.Text("navWorkbench"), m.Text("ovSubtitle"), nil)

			// System health summary card
			m.overviewHealthCard(c, status, cfgSnap, online, offlineLabel, running)

			// System-level configuration blockers only (never per-PR drafts/errors)
			m.overviewSystemAlerts(c, status, cfgSnap, online, offlineLabel)

			// Runtime KPI row
			m.overviewKPIRow(c, status, running, prLimit, queued, workerActive, workerLimit, online)

			// Active runs (only shown when work is running or queued)
			if running > 0 || queued > 0 {
				m.overviewActiveSection(c, prs)
			}

			// Recent runs activity feed (strictly read-only)
			m.overviewRecentSection(c, attempts, prTitles)
		})
	})
}

func (m *Model) overviewHealthCard(c *ui.Context, status api.Status, cfgSnap api.ConfigSnapshot, online bool, offlineLabel string, running int) {
	pal := pal(c)
	statusKey, _ := statusServiceState(status, online, offlineLabel, running > 0, m.WindowVisible())
	statusTone := toneSuccess
	switch {
	case !online || statusKey == "serviceRecoveryFailed":
		statusTone = toneDanger
	case statusKey == "paused" || statusKey == "daemonStarting":
		statusTone = toneWarning
	case running > 0:
		statusTone = toneInfo
	}

	ui.Column(c).FillWidth().Padding(16, 18, 16, 18).Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, pal.Surface, pal.Border) }).
		Children(func() {
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				uiBadge(c, m.Text(statusKey), statusTone)
				if online {
					if cfgSnap.Config.AnyAutoPostEnabled() {
						uiBadge(c, m.Text("ovAutoPostOn"), toneSuccess)
					} else {
						uiBadge(c, m.Text("ovAutoPostOff"), toneNeutral)
					}
					if user := strings.TrimSpace(cfgSnap.ActiveGitHubUser); user != "" {
						uiBadge(c, "@"+user, toneNeutral)
					}
					if model := strings.TrimSpace(cfgSnap.Config.Model); model != "" {
						uiBadge(c, shortModelName(model), toneInfo)
					}
				}
				ui.Spacer(c)
				if online && status.Version != "" {
					ui.Text(c, m.serviceBuildLabel(status)).FontSize(12).TextColor(pal.TextDim).NoWrap()
				}
			})

			var healthNotes []string
			if online && status.Health != nil {
				healthNotes = append(healthNotes, m.discoveryHealthLabels(status.Health)...)
			}
			if len(status.WatchedRepos) > 0 {
				healthNotes = append(healthNotes, fmt.Sprintf(m.Text("ovWatchedReposCount"), len(status.WatchedRepos)))
			}
			if len(healthNotes) > 0 {
				ui.Text(c, strings.Join(healthNotes, " · ")).FontSize(12.5).TextColor(pal.TextMuted)
			}
		})
}

func (m *Model) overviewSystemAlerts(c *ui.Context, status api.Status, cfgSnap api.ConfigSnapshot, online bool, offlineLabel string) {
	type sysAlert struct {
		text      string
		tone      tone
		actionKey string
		onClick   func()
	}
	var alerts []sysAlert
	if !online {
		var startFn func()
		action := ""
		if offlineLabel != "serviceStarting" && m.StartService != nil {
			action = "startService"
			startFn = func() { go m.StartService() }
		}
		alerts = append(alerts, sysAlert{text: m.Text(offlineLabel), tone: toneDanger, actionKey: action, onClick: startFn})
	} else {
		if status.Health != nil && status.Health.Readiness == api.DaemonRecoveryFailed {
			alerts = append(alerts, sysAlert{text: m.Text("serviceRecoveryFailed"), tone: toneDanger})
		}
		if len(cfgSnap.Issues) > 0 {
			alerts = append(alerts, sysAlert{
				text:      fmt.Sprintf(m.Text("ovConfigIssues"), len(cfgSnap.Issues)),
				tone:      toneDanger,
				actionKey: "ovOpenSettings",
				onClick:   func() { m.navigate(navSettings) },
			})
		}
		freshness, _ := m.configLoadState()
		cfgLoaded := !freshness.lastSuccess.IsZero() && freshness.err == nil
		if cfgLoaded && strings.TrimSpace(cfgSnap.Config.Model) == "" {
			alerts = append(alerts, sysAlert{
				text:      m.Text("ovMissingModel"),
				tone:      toneWarning,
				actionKey: "ovOpenModels",
				onClick:   func() { m.navigate(navModels) },
			})
		}
		githubConnected := strings.TrimSpace(cfgSnap.ActiveGitHubUser) != "" ||
			(status.Health != nil && status.Health.LastSuccessfulPollAt != nil)
		if cfgLoaded && !githubConnected {
			alerts = append(alerts, sysAlert{
				text:      m.Text("ovMissingGitHub"),
				tone:      toneWarning,
				actionKey: "ovOpenPublish",
				onClick:   func() { m.selectSettingsSub(ConfigSubPublish) },
			})
		}
	}
	if len(alerts) == 0 {
		return
	}
	pal := pal(c)
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		for i, a := range alerts {
			a := a
			fg := pal.Warning
			if a.tone == toneDanger {
				fg = pal.Danger
			}
			ui.Row(c).Key(fmt.Sprintf("ov-alert:%d", i)).FillWidth().Wrap().Padding(10, 14, 10, 14).Gap(10).AlignItems(ui.Center).
				Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, pal.Surface, fg) }).
				Children(func() {
					ui.Text(c, a.text).FontSize(12.5).Bold().TextColor(fg).Grow(1).MinWidth(0)
					if a.actionKey != "" && a.onClick != nil {
						if uiButtonSmall(c, m.Text(a.actionKey), btnSecondary).Clicked() {
							a.onClick()
						}
					}
				})
		}
	})
}

func (m *Model) overviewKPIRow(c *ui.Context, status api.Status, running, prLimit, queued, workerActive, workerLimit int, online bool) {
	pal := pal(c)
	card := func(key, title, value, sub string, meterRatio float32, showMeter bool, onClick func()) {
		var box ui.Element
		if onClick != nil {
			box = ui.ButtonBase(c).Key("ov-kpi:"+key).Grow(1).Basis(0).MinWidth(200).Padding(14, 16, 14, 16).Cursor(ui.CursorPointer)
		} else {
			box = ui.Column(c).Key("ov-kpi:"+key).Grow(1).Basis(0).MinWidth(200).Padding(14, 16, 14, 16)
		}
		box.Draw(func(p *ui.Painter, r ui.Rect) {
			bg := pal.Surface
			if onClick != nil && box.Hovered() {
				bg = pal.SurfaceHover
			}
			drawPanel(p, r, bg, pal.Border)
		}).Children(func() {
			ui.Column(c).FillWidth().Gap(6).Children(func() {
				ui.Text(c, title).FontSize(12).Bold().TextColor(pal.TextMuted).NoWrap()
				ui.Text(c, value).FontSize(22).Bold().TextColor(pal.Text).NoWrap()
				if showMeter {
					uiMeter(c, meterRatio, 180, 4).FillWidth()
				}
				if sub != "" {
					ui.Text(c, sub).FontSize(12).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
				}
			})
		})
		if onClick != nil && box.Clicked() {
			onClick()
		}
	}

	runningVal := "--"
	runningSub := m.Text("ovOfflineSub")
	if online {
		runningVal = fmt.Sprintf("%d / %d", running, prLimit)
		if workerLimit > 0 {
			runningSub = fmt.Sprintf(m.Text("ovWorkersSub"), workerActive, workerLimit)
		} else {
			runningSub = m.Text("ovPRSlotsSub")
		}
	}

	queuedVal := "--"
	if online {
		queuedVal = fmt.Sprint(queued)
	}

	dayVal := fmt.Sprintf("%d / %d", status.Watch.Day, status.Watch.DayLimit)
	dayRatio := float32(0)
	if status.Watch.DayLimit > 0 {
		dayRatio = float32(status.Watch.Day) / float32(status.Watch.DayLimit)
	}
	daySub := fmt.Sprintf(m.Text("ovHourQuotaSub"), status.Watch.Hour, status.Watch.HourLimit)

	tokVal := formatTokens(int(status.Watch.DayTokens))
	tokSub := m.Text("ovTokensUnlimited")
	if status.Watch.DayTokenLimit > 0 {
		tokSub = fmt.Sprintf("%s / %s", formatTokens(int(status.Watch.DayTokens)), formatTokens(int(status.Watch.DayTokenLimit)))
	}

	ui.Row(c).FillWidth().Wrap().Gap(12).AlignItems(ui.Stretch).Children(func() {
		card("running", m.Text("ovRunningTitle"), runningVal, runningSub, 0, false, func() { m.JumpToLiveRuns() })
		card("queued", m.Text("ovQueuedTitle"), queuedVal, m.Text("ovQueuedSub"), 0, false, func() {
			m.navigate(navRuns)
			m.runsTab = runsQueue
			m.queueFilter = queueFilterWaiting
		})
		card("quota", m.Text("ovQuotaTodayTitle"), dayVal, daySub, dayRatio, status.Watch.DayLimit > 0, func() {
			m.selectSettingsSub(ConfigSubPolling)
		})
		card("usage", m.Text("ovTokensTodayTitle"), tokVal, tokSub, 0, false, func() {
			m.navigate(navTelemetry)
		})
	})
}

func (m *Model) overviewActiveSection(c *ui.Context, prs []engine.PRView) {
	pal := pal(c)
	var active []engine.PRView
	for _, view := range prs {
		if matchesQueueFilter(view, queueFilterRunning) || matchesQueueFilter(view, queueFilterWaiting) {
			active = append(active, view)
		}
	}
	if len(active) == 0 {
		return
	}
	totalActive := len(active)
	if len(active) > 6 {
		active = active[:6]
	}
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			uiSectionHeader(c, m.Text("ovActiveRuns"), fmt.Sprint(totalActive))
			ui.Spacer(c)
			if uiButtonSmall(c, m.Text("ovViewAllRuns"), btnQuiet).Clicked() {
				m.navigate(navRuns)
				m.runsTab = runsQueue
				m.queueFilter = queueFilterAll
			}
		})
		ui.Column(c).FillWidth().Padding(8, 10, 8, 10).Gap(4).
			Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, pal.Surface, pal.Border) }).
			Children(func() {
				for _, view := range active {
					view := view
					state := queueState(view)
					key := view.Key.String()
					meta := m.runNext(view)
					open := func() {
						m.navigate(navRuns)
						m.runsTab = runsQueue
						m.queueFilter = queueFilterAll
						if latest := queueLatest(view); latest != nil {
							m.openJob(*latest)
						} else {
							m.openRunsPRDetails(view.Key.FullName(), view.Key.Number)
						}
					}
					var rest func()
					if view.Title != "" || meta != "" {
						rest = func() {
							if view.Title != "" {
								ui.Text(c, view.Title).FontSize(layoutBodySize).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
							}
							if meta != "" {
								ui.Text(c, meta).FontSize(layoutMetaSize).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
							}
						}
					}
					uiListRow(c, "ov-active:"+key, rowState{Busy: state == "running"}, open, func() {
						ui.Row(c).FillWidth().Gap(layoutRowGap).AlignItems(ui.Center).Children(func() {
							uiBadge(c, m.runStateLabel(state), queueTone(state))
							ui.Text(c, key).FontSize(layoutMetaSize).Bold().TextColor(pal.Accent).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
						})
					}, rest, nil)
				}
			})
	})
}

func (m *Model) overviewRecentSection(c *ui.Context, attempts []engine.AttemptView, prTitles map[string]string) {
	pal := pal(c)
	const maxRecent = 10
	recent := attempts
	if len(recent) > maxRecent {
		recent = recent[:maxRecent]
	}
	now := time.Now()
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			uiSectionHeader(c, m.Text("ovRecentRuns"), fmt.Sprint(len(recent)))
			ui.Spacer(c)
			if uiButtonSmall(c, m.Text("ovViewAllRuns"), btnQuiet).Clicked() {
				m.mu.Lock()
				m.runPage = runHistoryPage{}
				m.mu.Unlock()
				m.navigate(navRuns)
				m.runsTab = runsQueue
				m.queueFilter = queueFilterHistory
			}
		})
		ui.Column(c).FillWidth().Padding(8, 10, 8, 10).Gap(4).
			Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, pal.Surface, pal.Border) }).
			Children(func() {
				if len(recent) == 0 {
					ui.Text(c, m.Text("ovRecentEmpty")).FontSize(13).TextColor(pal.TextMuted).Padding(12, 8, 12, 8)
					return
				}
				for _, attempt := range recent {
					attempt := attempt
					repo, number := attemptPRParts(attempt)
					ref := fmt.Sprintf("%s#%d", repo, number)
					title := prTitles[strings.ToLower(ref)]
					metaParts := make([]string, 0, 4)
					if !attempt.StartedAt.IsZero() {
						metaParts = append(metaParts, attempt.StartedAt.Local().Format("01-02 15:04"))
					}
					if dur := attemptDurationText(attempt, now); dur != "" {
						metaParts = append(metaParts, dur)
					}
					if attempt.Model != "" {
						metaParts = append(metaParts, shortModelName(attempt.Model))
					}
					if publishPosted(attempt) {
						metaParts = append(metaParts, m.Text("autoPostPosted"))
					}
					meta := strings.Join(metaParts, " · ")
					open := func() {
						m.mu.Lock()
						m.runPage = runHistoryPage{}
						m.mu.Unlock()
						m.navigate(navRuns)
						m.runsTab = runsQueue
						m.queueFilter = queueFilterHistory
						m.openJob(attempt)
					}
					var rest func()
					if title != "" || meta != "" {
						rest = func() {
							if title != "" {
								ui.Text(c, title).FontSize(layoutBodySize).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
							}
							if meta != "" {
								ui.Text(c, meta).FontSize(layoutMetaSize).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
							}
						}
					}
					uiListRow(c, "ov-recent:"+attempt.ID, rowState{
						Busy:   attemptRunning(attempt),
						Failed: attemptError(attempt),
					}, open, func() {
						ui.Row(c).FillWidth().Gap(layoutRowGap).AlignItems(ui.Center).Children(func() {
							uiBadge(c, attemptStatusText(m, attempt), attemptTone(attempt))
							if repo != "" {
								ui.Text(c, ref).FontSize(layoutMetaSize).Bold().TextColor(pal.Accent).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
							}
						})
					}, rest, nil)
				}
			})
	})
}
