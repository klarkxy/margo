package tray

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/overlay"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
)

func navWidth(w float32) float32 {
	if w < 960 {
		return 148
	}
	if w < 1120 {
		return 168
	}
	return 184
}

// shell lays out the sidebar, the global notices and the current page once on
// mount; reactive bindings drive all subsequent updates.
func (a *App) shell() {
	c := ui.Current()
	size := c.Size()

	ui.Effect(func() {
		a.watch()
		a.ensureAssistantStream()
		a.publishHints()
	})

	ui.Row().Style(fillStyle, s.Align(s.Stretch)).Disabled(func() bool {
		a.watch()
		return a.exiting
	}).Children(func() {
		ui.Column().Style(
			s.Width(func() s.Length { return s.Px(navWidth(size.Get().Width)) }),
			s.NoShrink(true), fillH, s.Background(colSidebar),
			s.BorderWidth(0, 1, 0, 0), s.BorderColor(colDivider),
		).Children(func() {
			a.brand()
			ui.Themed(func() *ui.Theme {
				t := *c.Theme()
				p := &lightPalette
				if t.Dark {
					p = &darkPalette
				}
				if size.Get().Height < 640 {
					t.Spacing = 3
				}
				t.Accent, t.InactiveAccent, t.AccentText = p.AccentInk, p.AccentInk, p.Bg
				return &t
			}).Style(s.Background(s.Transparent), fillW, growV).Children(func() { a.navigation() })
			a.serviceBlock()
		})
		ui.Column().Style(grow1, fillH).Children(func() {
			a.alerts()
			ui.Column().Style(growV, fillW).Children(func() {
				ui.DynamicOn(func() string {
					a.watch()
					if !a.snap.Online && a.snap.Err != nil && (Page(a.page) == PagePRs || Page(a.page) == PageHistory) {
						if Page(a.page) == PageHistory {
							return "history.unavailable"
						}
						return "pr.unavailable"
					}
					if a.setupNeeded() {
						return "setup"
					}
					return a.page
				}, func(dest string) {
					if dest == "pr.unavailable" || dest == "history.unavailable" {
						ui.DynamicOn(func() time.Time {
							a.watch()
							return a.snap.lastStatusAt
						}, func(at time.Time) {
							body := ""
							if !at.IsZero() {
								body = a.Tf("service.lastStatus", a.fmtClock(at))
							}
							emptyStateWith("cloud-off", a.T(dest), body, "", nil)
						})
						return
					}
					if dest == "setup" {
						a.setupView()
						return
					}
					switch Page(dest) {
					case PageAssistant:
						a.assistantView()
					case PageHistory:
						a.historyView()
					case PageRepos:
						a.reposView()
					case PageRules:
						a.rulesPage()
					case PageUsage:
						a.usageView()
					case PageSettings:
						a.settingsView()
					default:
						a.prsView()
					}
				})
			})
			a.saveBar()
		})
	})
	a.workerStreamDialog()
	a.trialDialog()
	a.breakerDialog()
}

func (a *App) brand() {
	ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp4, sp4, sp3, sp4), s.Align(s.Center)).Children(func() {
		ui.Box().Style(s.Width(22), s.Height(22), s.Radius(radius), s.Background(s.Palette.Accent),
			s.Align(s.Center), s.Justify(s.Center)).Children(func() {
			ui.Text("M").Style(s.FontSize(fsBody), s.FontWeight(s.Bold), s.TextColor(s.Palette.AccentText))
		})
		ui.Text("Margo").Style(s.FontSize(fsSection), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
	})
}

func (a *App) currentNavID() string {
	if a.setupNeeded() {
		return ""
	}
	return a.page
}

func (a *App) navigation() {
	stats := ui.NewMemoFunc(func() queueStats {
		a.watch()
		return a.snap.queueStats()
	}, nil)
	navSel := bindValue(a, a.currentNavID)
	ui.Sidebar(navSel, func() {
		ui.SidebarItem(string(PagePRs), pullIcon, a.T("nav.prs")).Children(func() {
			ui.Show(func() bool { return stats.Get().counts == nil }, func() {
				muted("—")
			}, func() {
				ui.Show(func() bool { return stats.Get().attention > 0 }, func() {
					chip(func() string { return fmt.Sprint(stats.Get().attention) }, toneAccent).
						Tooltip(a.T("pr.attention"))
				})
			})
		})
		ui.SidebarItem(string(PageAssistant), assistantIcon, a.T("nav.assistant")).Children(func() {
			ui.Show(func() bool {
				a.watch()
				return a.assistantHasPendingConfirm() || a.assistant.snap.Proposal != nil || a.snap.Status.AssistantPending
			}, func() {
				chip("!", toneWarning).Tooltip(a.T("asst.pendingConfirm"))
			})
		})
		ui.SidebarItem(string(PageHistory), historyIcon, a.T("nav.history"))
		ui.SidebarItem(string(PageRepos), repoIcon, a.T("nav.repos"))
		ui.SidebarItem(string(PageRules), rulesIcon, a.T("nav.rules"))
		ui.SidebarItem(string(PageUsage), usageIcon, a.T("nav.usage"))
		ui.SidebarItem(string(PageSettings), settingsIcon, a.T("nav.settings"))
	}).Style(fillW, growV, s.Background(s.Transparent)).Label("Margo").OnChange(func() {
		chosen := navSel.Peek()
		setup := a.setupNeeded()
		if Page(chosen) == PageAssistant {
			a.captureAssistantFocus(setup)
		}
		if setup {
			a.setup.force = false
			a.setSetupHidden(true)
		}
		a.navigate(Page(chosen))
	})
}

func (a *App) serviceStatusInfo() (tone, string) {
	snap := a.snap
	starting, _ := a.serviceStartState()
	switch {
	case !snap.Online && starting:
		return toneInfo, a.T("service.starting")
	case snap.reconnecting():
		return toneWarning, a.T("service.reconnecting")
	case !snap.Online:
		return toneDanger, a.T("service.offline")
	case snap.Status.Readiness == api.DaemonStopping:
		return toneInfo, a.T("tray.exiting")
	case snap.Status.Readiness == api.DaemonRecoveryFailed:
		return toneDanger, a.T("queue.unhealthy")
	case snap.Status.Readiness == api.DaemonStarting:
		return toneInfo, a.T("service.recovering")
	case snap.Status.Paused:
		return toneWarning, a.T("service.paused")
	case pollFailed(snap.Status):
		return toneWarning, a.T("queue.pollFailed")
	default:
		return toneSuccess, a.T("service.online")
	}
}

// serviceBlock shows the service state at the bottom of the sidebar.
func (a *App) serviceBlock() {
	statusOpen := bindSignal(a, &a.settings.statusOpen)
	ui.Watch(statusOpen.Get, func(v, prev bool) {
		if v != prev && a.settings.statusOpen != v {
			a.settings.statusOpen = v
			a.bump()
		}
	})
	ui.Column().Style(fillW, s.Gap(sp1), s.Padding(sp3, sp3),
		s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
		row := ui.ButtonBase().Label(a.T("service.details")).Style(fillW, s.Direction(s.Horizontal), s.Gap(sp2), s.Align(s.Center), s.Cursor(s.CursorPointer)).
			OnClick(func() {
				if a.snap.Online {
					a.settings.statusOpen = !a.settings.statusOpen
					a.bump()
				}
			}).Children(func() {
			dotDyn(func() tone {
				a.watch()
				t, _ := a.serviceStatusInfo()
				return t
			})
			ui.Text(func() string {
				a.watch()
				_, label := a.serviceStatusInfo()
				return label
			}).Style(s.FontSize(fsBody), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text), grow1)
			ui.Show(func() bool { a.watch(); return a.snap.Online }, func() {
				infoTip(a.T("service.details"))
			})
		})
		overlay.PopoverCard(row, statusOpen, func() { a.serviceDetails() })

		ui.Show(func() bool { a.watch(); return a.snap.Online }, func() {
			muted(func() string {
				a.watch()
				st := a.snap.Status
				running := st.Running
				if st.Concurrency > 0 && running > st.Concurrency {
					return a.Tf("queue.extra", st.Concurrency, running-st.Concurrency)
				}
				if st.Concurrency > 0 {
					return a.Tf("service.reviewing", running, st.Concurrency)
				}
				return a.Tf("queue.reviews", running)
			}).Tooltip(func() string {
				a.watch()
				st := a.snap.Status
				if st.Concurrency > 0 && st.Running > st.Concurrency {
					return a.Tf("queue.capacity", st.Running, st.Concurrency)
				}
				return ""
			})
			ui.Show(func() bool { a.watch(); return a.snap.Status.Workers != nil }, func() {
				muted(func() string {
					a.watch()
					if w := a.snap.Status.Workers; w != nil {
						return a.Tf("queue.workers", w.Active, w.Limit)
					}
					return ""
				})
			})
			ui.Show(func() bool {
				a.watch()
				stats := a.snap.queueStats()
				return stats.counts != nil && stats.counts[queueWaiting] > 0
			}, func() {
				muted(func() string {
					a.watch()
					return a.sidebarWaitingSummary(a.snap.queueStats())
				}).Style(s.SingleLine(true)).Tooltip(func() string {
					a.watch()
					return a.waitingBreakdownText(a.snap.queueStats().waitingCounts)
				})
			})
			actionButton(func() string {
				a.watch()
				if a.snap.Status.Paused {
					return a.T("service.resume")
				}
				return a.T("service.pause")
			}, func() {
				paused := a.snap.Status.Paused
				a.do("service.pause", func(ctx context.Context) error {
					if paused {
						return a.client.Resume(ctx)
					}
					return a.client.Pause(ctx)
				}, func(err error) { a.toastErr(err) })
			}).Tooltip(a.T("service.pauseHint")).Disabled(func() bool {
				a.watch()
				return a.isBusy("service.pause") || a.snap.Status.Draining()
			}).Style(fillW, s.Margin(sp1, 0, 0, 0))
		}, func() {
			ui.Show(func() bool {
				a.watch()
				starting, _ := a.serviceStartState()
				return !starting && !a.snap.reconnecting() && a.StartService != nil
			}, func() {
				primaryButton(a.T("service.start"), func() {
					a.startService()
				}).Style(fillW)
			})
		})
	})
}

// serviceDetails lists the low-frequency service facts.
func (a *App) serviceDetails() {
	ui.Dynamic(func() {
		a.watch()
		st := a.snap.Status
		ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
			if h := st.Health; h != nil && h.LastSuccessfulPollAt != nil {
				kv(a.T("service.lastPoll"), fmtClock(*h.LastSuccessfulPollAt))
			}
			if w := st.Workers; w != nil {
				kv(a.T("service.workers"), fmt.Sprintf("%d/%d", w.Active, w.Limit))
			}
			if stats := a.snap.queueStats(); stats.counts != nil && stats.counts[queueWaiting] > 0 {
				kv(a.T("queue.waiting"), a.Tf("queue.wait.detail", stats.counts[queueWaiting], a.waitingBreakdownText(stats.waitingCounts)))
			}
			kv(a.T("service.hourStarts"), limitText(a, int64(st.Watch.Hour), int64(st.Watch.HourLimit), false))
			kv(a.T("service.dayStarts"), limitText(a, int64(st.Watch.Day), int64(st.Watch.DayLimit), false))
			kv(a.T("service.dayTokens"), limitText(a, st.Watch.DayTokens, st.Watch.DayTokenLimit, true))
			kv(a.T("service.version"), st.Version)
			muted(a.T("service.pauseHint")).Style(fillW)
			actionButton(a.T("dispatch.models"), func() {
				a.settings.statusOpen = false
				a.breakerView = breakerView{open: true, models: true}
				a.bump()
			}).Style(fillW)
			actionButton(a.T("service.limits"), func() {
				a.settings.statusOpen = false
				a.jumpLimits()
			}).Style(fillW)
		})
	})
}

func limitText(a *App, used, limit int64, tokens bool) string {
	f := func(n int64) string {
		if tokens {
			return fmtTokens(n)
		}
		return fmt.Sprint(n)
	}
	if limit <= 0 {
		return f(used) + " / " + a.T("service.unlimited")
	}
	return f(used) + " / " + f(limit)
}

// alert is one global notice.
type alert struct {
	tone   tone
	text   string
	action string
	run    func()
}

type alertSnap struct {
	expanded bool
	items    []alert
}

func sameAlerts(a, b alertSnap) bool {
	if a.expanded != b.expanded || len(a.items) != len(b.items) {
		return false
	}
	for i := range a.items {
		if a.items[i].tone != b.items[i].tone || a.items[i].text != b.items[i].text || a.items[i].action != b.items[i].action {
			return false
		}
	}
	return true
}

// Show one alert at a time. Other notices expand on demand.
func (a *App) alerts() {
	snapMemo := ui.NewMemoFunc(func() alertSnap {
		a.watch()
		return alertSnap{expanded: a.settings.alertsExpanded, items: a.collectAlerts()}
	}, sameAlerts)

	ui.Show(func() bool { return len(snapMemo.Get().items) > 0 }, func() {
		ui.Dynamic(func() {
			cur := snapMemo.Get()
			list := cur.items
			if len(list) == 0 {
				return
			}
			shown := list
			if !cur.expanded && len(shown) > 1 {
				shown = shown[:1]
			}
			ui.Column().Style(fillW).Children(func() {
				for _, al := range shown {
					item := al
					banner(item.tone, item.text, item.action, func() {
						if item.run != nil {
							item.run()
							a.bump()
						}
					})
				}
				if len(list) > 1 {
					label := a.Tf("alert.more", len(list)-1)
					if cur.expanded {
						label = a.T("alert.fewer")
					}
					ui.Row().Style(fillW, s.Padding(sp1, sp5)).Children(func() {
						ghostButton(label, func() {
							a.settings.alertsExpanded = !a.settings.alertsExpanded
							a.bump()
						})
					})
				}
			})
		})
	})
}

// Older services can report a failed poll in Health while only sending
// unrelated alerts. Keep their alerts and the service's scan precedence.
func workbenchAlerts(st api.Status) []api.Alert {
	if st.Alerts == nil {
		return api.ServiceAlerts(st, time.Now())
	}
	isScan := func(issue api.Alert) bool {
		return issue.Code == "rate_limited" || issue.Code == "scan_failed" || strings.HasPrefix(issue.Code, "poll_")
	}
	if !pollFailed(st) || slices.ContainsFunc(st.Alerts, isScan) {
		return st.Alerts
	}
	for _, issue := range api.ServiceAlerts(st, time.Now()) {
		if isScan(issue) {
			// Keep startup/recovery ahead of the scan, then breaker and quota.
			i := 0
			for i < len(st.Alerts) && (st.Alerts[i].Code == "recovery_failed" || st.Alerts[i].Code == "starting") {
				i++
			}
			return slices.Insert(slices.Clone(st.Alerts), i, issue)
		}
	}
	return st.Alerts
}

func (a *App) collectAlerts() []alert {
	s := a.snap
	if a.exiting || s.Online && s.Status.Readiness == api.DaemonStopping {
		return []alert{{tone: toneInfo, text: a.T("tray.exiting")}}
	}
	var out []alert
	if !s.Online {
		starting, failed := a.serviceStartState()
		switch {
		case starting:
			out = append(out, alert{tone: toneInfo, text: a.T("service.starting")})
		case s.reconnecting():
			out = append(out, alert{tone: toneWarning, text: a.T("alert.statusTimeout"), action: a.T("common.retry"), run: a.wake})
		case failed:
			out = append(out, alert{tone: toneDanger, text: a.T("alert.startFailed"), action: a.T("service.start"), run: a.startService})
		case s.Err != nil:
			out = append(out, alert{tone: toneDanger, text: a.T("alert.offline"), action: a.T("service.start"), run: a.startService})
		}
		return out
	}
	if al := a.setupReminder(); al.text != "" {
		out = append(out, al)
	}
	st := s.Status
	compatibility := st.Compatibility()
	warning := ""
	switch compatibility {
	case api.ServiceSchemaOlder, api.ServiceSchemaNewer:
		warning = a.Tf("alert.mismatch", st.APIVersion, api.APIVersion)
		if st.APIVersion == api.APIVersion {
			warning = a.T("alert.format")
		}
	case api.LegacyServiceBuild:
		warning = a.T("alert.legacy")
	case api.ServiceBuildUnreported:
		warning = a.T("alert.unreported")
	default:
		if !st.Workbench {
			warning = a.T("alert.oldDesktop")
		}
	}
	if warning != "" {
		out = append(out, alert{tone: toneWarning, text: warning, action: a.T("alert.view"), run: func() { a.jumpSettings("about") }})
	}
	for _, issue := range workbenchAlerts(st) {
		al := alert{tone: toneWarning, action: a.T("alert.view"), run: func() { a.jumpSettings("about") }}
		switch issue.Code {
		case "recovery_failed":
			al.tone, al.text = toneDanger, a.T("service.recoveryFailed")
		case "starting":
			al.tone, al.text = toneInfo, a.T("service.recovering")
		case "rate_limited":
			al.text = a.T("alert.rateLimited")
			if issue.Until != nil {
				al.text = a.Tf("alert.rateLimitedUntil", fmtClock(*issue.Until))
			}
		case "scan_failed":
			al.text = a.Tf("alert.scanFailed", issue.Count)
			al.run = func() { a.jumpRepos(repoFilterProblem) }
		case "poll_failed", "poll_timeout", "poll_identity":
			al.text = a.T("alert." + issue.Code)
			if h := st.Health; h != nil && h.LastSuccessfulPollAt != nil {
				al.text += "  " + a.Tf("queue.lastScan", fmtClock(*h.LastSuccessfulPollAt))
			}
			if issue.Code == "poll_identity" {
				al.run = func() { a.jumpSettings("github") }
			} else {
				al.run = func() { a.jumpRepos(repoFilterAll) }
			}
		case "breaker_open":
			if issue.Until == nil {
				continue
			}
			al.text = a.Tf("alert.breaker", fmtClock(*issue.Until))
			al.action = a.T("breaker.view")
			al.run = func() {
				a.breakerView = breakerView{open: true, details: a.snap.Status.BreakerDetails}
			}
		case "tokens", "dayQuota", "hourQuota":
			al.text, al.action, al.run = a.T("alert."+issue.Code), a.T("alert.adjust"), a.jumpLimits
		default:
			continue
		}
		out = append(out, al)
	}
	if s.AuthLoaded && s.Auth.IdentityError != "" && !s.Auth.WebLogin.InProgress() && (s.Auth.ConfiguredUser != "" || s.Auth.Source != "none") {
		out = append(out, alert{tone: toneDanger, text: a.Tf("alert.github", firstLine(s.Auth.IdentityError)), action: a.T("alert.fix"), run: func() { a.jumpSettings("github") }})
	}
	if s.ConfigErr != nil {
		out = append(out, alert{tone: toneDanger, text: a.Tf("alert.configRead", firstLine(errText(s.ConfigErr))), action: a.T("common.retry"), run: a.wake})
	}
	if s.ProvidersErr != nil {
		out = append(out, alert{tone: toneWarning, text: firstLine(errText(s.ProvidersErr)), action: a.T("alert.view"), run: func() { a.jumpSettings("models") }})
	}
	if s.AuthErr != nil {
		out = append(out, alert{tone: toneWarning, text: a.Tf("alert.github", firstLine(errText(s.AuthErr))), action: a.T("common.retry"), run: func() { a.requestReload(func(r *reloadFlags) { r.auth = true }) }})
	}
	for _, provider := range s.Providers {
		if provider.KeyStoreError != "" {
			out = append(out, alert{tone: toneWarning, text: provider.Name + " · " + firstLine(provider.KeyStoreError), action: a.T("alert.fix"), run: func() { a.jumpSettings("models") }})
			break
		}
	}
	if s.ConfigLoaded && len(s.Config.Issues) > 0 {
		out = append(out, alert{tone: toneWarning, text: a.Tf("alert.configIssues", len(s.Config.Issues), firstLine(s.Config.Issues[0].Message)), action: a.T("alert.view"), run: func() {
			a.navigate(PageSettings)
			a.settings.jump = "about"
			a.bump()
		}})
	}
	if s.ConfigLoaded && s.Config.RestartRequired {
		out = append(out, alert{tone: toneInfo, text: a.T("alert.restart")})
	}
	return out
}

func (a *App) startService() {
	if a.StartService != nil {
		go a.StartService()
	}
}

func (a *App) leaveSetup() {
	if a.setup.force || a.setup.started {
		a.setup.force = false
		a.setup.hidden = true
		a.bump()
	}
}

func (a *App) jumpRepos(filter int) {
	a.leaveSetup()
	a.navigate(PageRepos)
	a.repos.tab = 0
	a.repos.filter = filter
	a.repos.selected, a.repos.query = "", ""
	a.bump()
}

func (a *App) jumpSettings(id string) {
	// Older links to the settings accordion still point to these sections.
	switch id {
	case "watch":
		a.jumpRepos(repoFilterAll)
		return
	case "rules":
		a.jumpRules(rulesList)
		return
	}
	a.leaveSetup()
	a.navigate(PageSettings)
	a.settings.jump = id
	a.bump()
}
func (a *App) jumpLimits() {
	a.jumpSettings("limits")
}

func (a *App) assistantHasPendingConfirm() bool {
	for _, msg := range a.assistant.snap.Messages {
		for _, blk := range msg.Blocks {
			if blk.Tool != nil && blk.Tool.Status == assistant.ToolStatusPendingConfirm {
				return true
			}
		}
	}
	return false
}

func init() {
	register(map[string]msg{
		"alert.mismatch":         {"服务 API 版本为 %d，窗口需要 %d。请更新配套程序。", "Service API %d, expected %d. Update Margo.", "サービス API は %d です。%d に更新してください。"},
		"alert.configRead":       {"读取配置失败 %s", "Could not load configuration. %s", "設定を取得できません。%s"},
		"alert.more":             {"还有 %d 条提醒", "%d more notices", "ほか %d 件の通知"},
		"alert.fewer":            {"收起", "Show fewer", "折りたたむ"},
		"alert.view":             {"查看", "View", "表示"},
		"alert.fix":              {"去处理", "Fix", "対応する"},
		"alert.adjust":           {"调整", "Adjust", "調整"},
		"service.reconnecting":   {"正在重连", "Reconnecting", "再接続中"},
		"service.lastStatus":     {"上次成功获取服务状态 %s", "Last service update at %s", "前回のサービス状態の取得 %s"},
		"history.unavailable":    {"暂时无法获取执行历史", "Execution history temporarily unavailable", "現在実行履歴を取得できません"},
		"pr.unavailable":         {"暂时无法获取 PR 列表", "PR list temporarily unavailable", "現在 PR 一覧を取得できません"},
		"alert.statusTimeout":    {"获取服务状态超时，正在重连。评审可能仍在运行。", "Status request timed out. Reconnecting. Reviews may still be running.", "状態の取得がタイムアウトしたため再接続しています。レビューは続いている可能性があります。"},
		"alert.offline":          {"无法连接后台服务，任务可能仍在运行。", "Can't reach the service. Reviews may still be running.", "サービスと通信できません。レビューが続いている可能性があります。"},
		"queue.workers":          {"工作线程 %d/%d", "Workers %d/%d", "ワーカー %d/%d"},
		"queue.extra":            {"审查 %d + %d", "Reviewing %d + %d", "レビュー中 %d + %d"},
		"queue.capacity":         {"正在审查 %d 个 PR，常规并发上限为 %d。", "%d PRs are running. The regular concurrency limit is %d.", "%d 件をレビュー中。通常の同時実行上限は %d 件です。"},
		"queue.reviews":          {"审查中 %d", "Reviewing %d", "レビュー中 %d"},
		"queue.unhealthy":        {"恢复失败", "Recovery failed", "復旧失敗"},
		"queue.pollFailed":       {"扫描异常", "Scan issue", "スキャン異常"},
		"queue.lastScan":         {"上次成功扫描 %s", "Last successful scan %s", "前回のスキャン成功 %s"},
		"alert.poll_identity":    {"无法核实 GitHub 账号，本次扫描未完成。", "GitHub account verification failed. The scan could not finish.", "GitHub アカウントを確認できず、スキャンが完了しませんでした。"},
		"alert.poll_timeout":     {"扫描超时，PR 列表可能不完整。", "Scan timed out. Some PRs may be missing.", "スキャンがタイムアウトしました。一部の PR が表示されていない可能性があります。"},
		"alert.poll_failed":      {"扫描未完成，PR 列表可能不完整。", "Scan failed. Some PRs may be missing.", "スキャンが完了せず、一部の PR が表示されていない可能性があります。"},
		"alert.startFailed":      {"后台服务启动失败，请查看日志后重试。", "The background service failed to start. Check the log and try again.", "バックグラウンドサービスの起動に失敗しました。ログを確認して再試行してください。"},
		"alert.rateLimited":      {"GitHub API 已限流，轮询暂缓。", "GitHub API is rate limited; polling is delayed.", "GitHub API のレート制限中のため、ポーリングを遅らせています。"},
		"alert.rateLimitedUntil": {"GitHub API 已限流，%s 恢复。", "GitHub API is rate limited until %s.", "GitHub API のレート制限中です（%s に解除）。"},
		"alert.scanFailed":       {"%d 个账号或仓库读取失败。", "%d owners or repositories failed to load.", "%d 件のアカウントまたはリポジトリを読み込めませんでした。"},
		"alert.github":           {"GitHub 凭据不可用：%s", "GitHub credentials unavailable: %s", "GitHub の認証情報を使えません: %s"},
		"alert.breaker":          {"默认模型暂不可用，相关自动审查暂停到 %s。", "Default model unavailable. Affected reviews paused until %s.", "既定モデルを利用できないため、関連する自動レビューを %s まで停止します。"},
		"alert.tokens":           {"今日 Token 预算已用完，新的自动审查已暂停。", "Today's token budget is used up; new automatic reviews are paused.", "本日のトークン予算を使い切ったため、新しい自動レビューを停止しています。"},
		"alert.dayQuota":         {"近 24 小时自动审查次数已达上限。", "The 24-hour automatic review limit is reached.", "24 時間の自動レビュー上限に達しました。"},
		"alert.hourQuota":        {"近 1 小时自动审查次数已达上限。", "The hourly automatic review limit is reached.", "1 時間の自動レビュー上限に達しました。"},
		"alert.configIssues":     {"配置有 %d 个问题：%s", "The configuration has %d issues: %s", "設定に %d 件の問題があります: %s"},
		"alert.restart":          {"部分更改需要重启后台服务后生效。", "Some changes take effect after the service restarts.", "一部の変更はサービスの再起動後に反映されます。"},
	})
}
