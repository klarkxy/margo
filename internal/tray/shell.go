package tray

import (
	"context"
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
)

func navWidth(c *ui.Context) float32 {
	w, _ := c.Size()
	if w < 960 {
		return 148
	}
	if w < 1120 {
		return 168
	}
	return 184
}

// shell lays out the sidebar, the global notices and the current page.
func (a *App) shell(c *ui.Context) {
	p := pal(c)
	a.setHints(func(h *fetchHints) { h.live = false; h.perf = false; h.githubGH = false })
	ui.Row(c).Fill().AlignItems(ui.Stretch).Children(func() {
		ui.Column(c).Width(navWidth(c)).Shrink(0).FillHeight().Background(p.Sidebar).
			BorderWidth(0, 1, 0, 0).BorderColor(p.Divider).Children(func() {
			a.brand(c)
			a.navigation(c)
			a.serviceBlock(c)
		})
		ui.Column(c).Grow(1).FillHeight().Children(func() {
			a.alerts(c)
			ui.Column(c).Grow(1).FillWidth().Disabled(a.isBusy("config.save")).Children(func() {
				if a.setupNeeded() {
					a.setupView(c)
					return
				}
				switch Page(a.page) {
				case PageHistory:
					a.historyView(c)
				case PageRepos:
					a.reposView(c)
				case PageUsage:
					a.usageView(c)
				case PageSettings:
					a.settingsView(c)
				default:
					a.prsView(c)
				}
			})
			a.saveBar(c)
		})
	})
	a.setHints(func(h *fetchHints) { h.page = Page(a.page) })
}

func (a *App) brand(c *ui.Context) {
	p := pal(c)
	ui.Row(c).FillWidth().Gap(sp2).Padding(sp4, sp4, sp3, sp4).AlignItems(ui.Center).Children(func() {
		ui.Box(c).Size(22, 22).Radius(6).Background(p.Accent).Center().Children(func() {
			ui.Text(c, "M").FontSize(fsBody).Bold().TextColor(p.AccentText)
		})
		ui.Text(c, "Margo").FontSize(fsSection).Bold().TextColor(p.Text)
	})
}

func (a *App) navigation(c *ui.Context) {
	attention := 0
	for _, it := range a.snap.Items {
		if it.Attention != attnNone {
			attention++
		}
	}
	page := a.page
	nav := ui.Sidebar(c, &page, func() {
		ui.SidebarItem(c, string(PagePRs), pullIcon, a.T("nav.prs")).Children(func() {
			if attention > 0 {
				ui.Badge(c, fmt.Sprint(attention))
			}
		})
		ui.SidebarItem(c, string(PageHistory), historyIcon, a.T("nav.history"))
		ui.SidebarItem(c, string(PageRepos), repoIcon, a.T("nav.repos"))
		ui.SidebarItem(c, string(PageUsage), usageIcon, a.T("nav.usage"))
		ui.SidebarItem(c, string(PageSettings), settingsIcon, a.T("nav.settings"))
	}).FillWidth().Grow(1).Background(ui.Transparent).Label("Margo")
	if nav.Changed() {
		if a.setupNeeded() {
			a.setup.force = false
			a.setSetupHidden(true)
		}
		a.navigate(Page(page))
	}
}

// serviceBlock shows the service state at the bottom of the sidebar.
func (a *App) serviceBlock(c *ui.Context) {
	p := pal(c)
	s := a.snap
	starting, _ := a.serviceStartState()
	t, label := toneDanger, a.T("service.offline")
	switch {
	case !s.Online && starting:
		t, label = toneInfo, a.T("service.starting")
	case !s.Online:
	case s.Status.Paused:
		t, label = toneWarning, a.T("service.paused")
	default:
		t, label = toneSuccess, a.T("service.online")
	}
	block := ui.Column(c).FillWidth().Gap(sp2).Padding(sp3, sp4, sp4, sp4).BorderWidth(1, 0, 0, 0).BorderColor(p.Divider)
	block.Children(func() {
		row := ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Cursor(ui.CursorPointer).Children(func() {
			dot(c, t)
			ui.Text(c, label).FontSize(fsBody).FontWeight(600).TextColor(p.Text).Grow(1)
		})
		if row.Clicked() && s.Online {
			a.settings.statusOpen = !a.settings.statusOpen
		}
		ui.Popover(c, row, &a.settings.statusOpen, func() { a.serviceDetails(c) })
		if s.Online {
			running := s.Status.Running
			muted(c, a.Tf("service.reviewing", running, max(s.Status.Concurrency, running)))
			key := "service.pause"
			if s.Status.Paused {
				key = "service.resume"
			}
			if ui.Button(c, a.T(key)).Disabled(a.isBusy("service.pause")).FillWidth().Clicked() {
				paused := s.Status.Paused
				a.do("service.pause", func(ctx context.Context) error {
					if paused {
						return a.client.Resume(ctx)
					}
					return a.client.Pause(ctx)
				}, func(err error) { a.toastErr(err) })
			}
		} else if !starting && a.StartService != nil {
			if ui.Button(c, a.T("service.start")).FillWidth().Clicked() {
				go a.StartService()
			}
		}
	})
}

// serviceDetails lists the low-frequency service facts.
func (a *App) serviceDetails(c *ui.Context) {
	s := a.snap
	st := s.Status
	ui.Column(c).Width(300).Gap(sp2).Padding(sp1).Children(func() {
		if h := st.Health; h != nil && h.LastSuccessfulPollAt != nil {
			kv(c, a.T("service.lastPoll"), fmtClock(*h.LastSuccessfulPollAt))
		}
		if w := st.Workers; w != nil {
			kv(c, a.T("service.workers"), fmt.Sprintf("%d/%d", w.Active, w.Limit))
		}
		kv(c, a.T("service.hourStarts"), limitText(a, int64(st.Watch.Hour), int64(st.Watch.HourLimit), false))
		kv(c, a.T("service.dayStarts"), limitText(a, int64(st.Watch.Day), int64(st.Watch.DayLimit), false))
		kv(c, a.T("service.dayTokens"), limitText(a, st.Watch.DayTokens, st.Watch.DayTokenLimit, true))
		kv(c, a.T("service.version"), st.Version)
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

// Show one alert at a time. Other notices expand on demand.
func (a *App) alerts(c *ui.Context) {
	list := a.collectAlerts()
	if len(list) == 0 {
		return
	}
	shown := list
	if !a.settings.alertsExpanded && len(shown) > 1 {
		shown = shown[:1]
	}
	ui.Column(c).FillWidth().Children(func() {
		for i, al := range shown {
			ui.Column(c.Key(i)).FillWidth().Children(func() {
				if banner(c, al.tone, al.text, al.action) && al.run != nil {
					al.run()
				}
			})
		}
		if len(list) > 1 {
			label := a.Tf("alert.more", len(list)-1)
			if a.settings.alertsExpanded {
				label = a.T("alert.fewer")
			}
			ui.Row(c).FillWidth().Padding(sp1, sp5).Children(func() {
				if ui.Button(c, label).Clicked() {
					a.settings.alertsExpanded = !a.settings.alertsExpanded
				}
			})
		}
	})
}

func (a *App) collectAlerts() []alert {
	s := a.snap
	var out []alert
	if !s.Online {
		starting, failed := a.serviceStartState()
		switch {
		case starting:
			out = append(out, alert{tone: toneInfo, text: a.T("service.starting")})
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
	list := st.Alerts
	if list == nil {
		list = api.ServiceAlerts(st, time.Now())
	}
	for _, issue := range list {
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
			al.run = func() { a.navigate(PageRepos); a.repos.tab = 0; a.repos.filter = repoFilterProblem }
		case "breaker_open":
			if issue.Until == nil {
				continue
			}
			al.text = a.Tf("alert.breaker", fmtClock(*issue.Until))
			al.run = func() { a.jumpSettings("models") }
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

func (a *App) jumpSettings(id string) {
	if a.setup.force || a.setup.started {
		a.setup.force = false
		a.setup.hidden = true
	}
	a.navigate(PageSettings)
	a.settings.jump = id
}
func (a *App) jumpLimits() {
	a.jumpSettings("limits")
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
		"alert.offline":          {"后台服务未运行，自动审查已停止。", "The background service is not running; automatic reviews are stopped.", "バックグラウンドサービスが停止しているため、自動レビューは止まっています。"},
		"alert.startFailed":      {"后台服务启动失败，请查看日志后重试。", "The background service failed to start. Check the log and try again.", "バックグラウンドサービスの起動に失敗しました。ログを確認して再試行してください。"},
		"alert.rateLimited":      {"GitHub API 已限流，轮询暂缓。", "GitHub API is rate limited; polling is delayed.", "GitHub API のレート制限中のため、ポーリングを遅らせています。"},
		"alert.rateLimitedUntil": {"GitHub API 已限流，%s 恢复。", "GitHub API is rate limited until %s.", "GitHub API のレート制限中です（%s に解除）。"},
		"alert.scanFailed":       {"%d 个账号或仓库读取失败。", "%d owners or repositories failed to load.", "%d 件のアカウントまたはリポジトリを読み込めませんでした。"},
		"alert.github":           {"GitHub 凭据不可用：%s", "GitHub credentials unavailable: %s", "GitHub の認証情報を使えません: %s"},
		"alert.breaker":          {"模型连续失败，自动审查暂停到 %s。", "Repeated model failures; automatic reviews pause until %s.", "モデルの失敗が続いたため、%s まで自動レビューを停止します。"},
		"alert.tokens":           {"今日 Token 预算已用完，新的自动审查已暂停。", "Today's token budget is used up; new automatic reviews are paused.", "本日のトークン予算を使い切ったため、新しい自動レビューを停止しています。"},
		"alert.dayQuota":         {"近 24 小时自动审查次数已达上限。", "The 24-hour automatic review limit is reached.", "24 時間の自動レビュー上限に達しました。"},
		"alert.hourQuota":        {"近 1 小时自动审查次数已达上限。", "The hourly automatic review limit is reached.", "1 時間の自動レビュー上限に達しました。"},
		"alert.configIssues":     {"配置有 %d 个问题：%s", "The configuration has %d issues: %s", "設定に %d 件の問題があります: %s"},
		"alert.restart":          {"部分更改需要重启后台服务后生效。", "Some changes take effect after the service restarts.", "一部の変更はサービスの再起動後に反映されます。"},
	})
}
