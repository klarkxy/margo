package tray

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type settingsPage struct {
	section                                      int
	jump, search                                 string
	statusOpen, alertsExpanded, advanced, labels bool
	github                                       accountForm
}

type settingsSection struct {
	id     string
	fields []settingsField
}
type settingsField struct {
	keys string
	view func()
}

func (a *App) settingsView(c *ui.Context) {
	state := &a.settings
	if !a.cfg.loaded {
		message := a.T("common.loading")
		if a.snap.ConfigErr != nil {
			message = firstLine(errText(a.snap.ConfigErr))
		}
		emptyState(c, a.T("nav.settings"), message)
		return
	}
	groups := a.sections(c)
	labels := make([]string, len(groups))
	for index, group := range groups {
		labels[index] = a.T("set." + group.id)
		if group.id == state.jump {
			state.section, state.search = index, ""
		}
	}
	state.jump = ""
	pageHeader(c, a.T("nav.settings"), func() {
		ui.SearchField(c, &state.search).Width(228).Placeholder(a.T("set.search")).Label(a.T("set.search"))
		if a.snap.Status.Assistant && ui.Button(c, a.T("set.openAssistant")).Disabled(!a.snap.Online).Clicked() {
			prefill := ""
			if groups[state.section].id == "limits" {
				prefill = a.T("asst.prefillLimits")
			}
			a.openAssistant(prefill)
		}
	})
	query := strings.ToLower(strings.TrimSpace(state.search))
	if query == "" {
		ui.Row(c).FillWidth().Padding(0, sp5, sp3, sp5).Children(func() {
			ui.Tabs(c, &state.section, labels...).Label(a.T("nav.settings"))
		})
	}
	selected := groups[state.section].id
	if query != "" {
		selected = "search"
	}
	matches := func(keys string) bool {
		for _, key := range strings.Fields(keys) {
			if strings.Contains(strings.ToLower(a.T(key)), query) || strings.Contains(strings.ToLower(key), query) {
				return true
			}
		}
		return false
	}
	ui.Scroll(c.Key("settings-" + selected)).Grow(1).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Gap(sp4).Padding(0, sp5, sp5, sp5).Children(func() {
			found := false
			for index, group := range groups {
				if query == "" && index != state.section {
					continue
				}
				all := matches("set." + group.id)
				var fields []settingsField
				for _, field := range group.fields {
					if all || matches(field.keys) {
						fields = append(fields, field)
					}
				}
				if len(fields) == 0 {
					continue
				}
				found = true
				a.settingsCard(c, group.id, labels[index], a.T("set."+group.id+"Desc"), func() {
					for _, field := range fields {
						ui.Column(c.Key(group.id + field.keys)).FillWidth().Children(field.view)
					}
				})
			}
			if !found {
				emptyState(c, a.T("set.noResults"), a.T("set.searchHint"))
			}
		})
	})
	a.accountDialogs(c)
	a.modelDialogs(c)
}

func (a *App) settingsCard(c *ui.Context, id, title, desc string, body func()) {
	p := pal(c)
	box := ui.Column(c.Key("section-"+id)).FillWidth().Gap(sp1).Padding(sp4, sp4).Radius(8).
		Background(p.Bg).BorderWidth(1).BorderColor(p.Divider)
	box.Children(func() {
		ui.Column(c).FillWidth().Gap(sp1).Padding(0, 0, sp2, 0).BorderWidth(0, 0, 1, 0).BorderColor(p.Divider).Children(func() {
			ui.Text(c, title).FontSize(fsSection).Bold().TextColor(p.Text)
			if desc != "" {
				muted(c, desc).FillWidth()
			}
		})
		body()
	})
}

func (a *App) sections(c *ui.Context) []settingsSection {
	cfg := &a.cfg.work
	w := &cfg.Watch
	s := &a.settings
	u := a.snap.Status.Watch
	duration := func(key string, v *string, def string) settingsField {
		return settingsField{key, func() { optText(c, a, key, a.T(key), a.T("field.duration"), v, def) }}
	}
	number := func(key string, v *int, def string) settingsField {
		return settingsField{key, func() { optInt(c, a, key, a.T(key), "", "", v, def) }}
	}
	return []settingsSection{
		{"models", []settingsField{
			{"set.defaultModel", func() { a.modelField(c, "settings.model", a.T("set.defaultModel"), &cfg.Model, "") }},
			{"model.providers model.key model.url model.protocol model.test model.magpie", func() { a.providersView(c) }},
			{"model.pools model.strategy model.overflow", func() { a.poolsView(c) }},
			{"model.individual model.concurrency", func() { a.individualView(c) }},
		}},
		{"review", []settingsField{
			{"field.effort", func() { effortField(c, a, &cfg.Effort, "") }},
			{"field.intensity", func() { intensityField(c, a, &cfg.Intensity, "light") }},
			{"field.plan", func() { planField(c, a, &cfg.Plan, "survey") }},
			{"field.lang", func() { languageField(c, a, &cfg.Language, "zh") }},
			number("field.lines", &cfg.MaxLines, a.T("service.unlimited")),
			{"field.globs", func() { a.tokensField(c, "field.globs", &cfg.GeneratedGlobs, nil) }},
			duration("field.timeout", &cfg.Timeout, a.T("service.unlimited")),
			duration("field.idle", &cfg.IdleTimeout, "2m"),
			{"set.filter", func() { optBool(c, a, a.T("set.filter"), "", &cfg.ConservativeFilter, true) }},
		}},
		{"schedule", []settingsField{
			duration("set.interval", &w.Interval, "2m"),
			duration("set.debounce", &w.Debounce, "5m"),
			number("set.concurrent", &cfg.Concurrency, "2"),
			number("set.workers", &cfg.WorkerConcurrency, a.T("set.automatic")),
			{"set.retries", func() { a.retryField(c) }},
			{"set.ci", func() { optBool(c, a, a.T("set.ci"), "", &w.WaitForChecks, true) }},
			duration("set.jobTimeout", &w.JobTimeout, "45m"),
			{"set.follow", func() {
				ui.Column(c).FillWidth().Disabled(!a.snap.Status.Workbench).Children(func() { optBool(c, a, a.T("set.follow"), "", &w.FollowUp, true) })
			}},
			{"set.priority", func() { optChoice(c, a, a.T("set.priority"), "", &cfg.ProcessPriority, a.choices("low", "normal"), "") }},
		}},
		{"limits", []settingsField{
			{"service.hourStarts", func() {
				number("service.hourStarts", &w.Limits.PerHour, "3").view()
				a.limitBar(c, int64(u.Hour), int64(u.HourLimit), false)
			}},
			{"service.dayStarts", func() {
				number("service.dayStarts", &w.Limits.PerDay, "20").view()
				a.limitBar(c, int64(u.Day), int64(u.DayLimit), false)
			}},
			{"field.tokens", func() {
				a.budgetField(c, "settings.budget", &w.Limits.TokensPerDay, 0)
				a.limitBar(c, u.DayTokens, u.DayTokenLimit, true)
			}},
		}},
		{"github", []settingsField{
			{"gh.accounts gh.browser gh.import gh.token gh.verify", func() { a.githubAccounts(c); a.githubConnect(c) }},
			{"field.auto", func() { a.autoPostField(c) }},
			{"field.threshold", func() { severityField(c, a, &cfg.InlineMinSeverity, store.DefaultInlineMinSeverity) }},
			{"set.labels set.approved set.changes set.decision set.reReview set.reviewer", func() {
				fields := func() {
					labels := &cfg.Labels
					for _, item := range []struct {
						k string
						v *string
					}{{"set.approved", &labels.Approved}, {"set.changes", &labels.ChangesRequested}, {"set.decision", &labels.NeedsDecision}, {"set.reReview", &labels.ReReview}, {"set.reviewer", &labels.Reviewer}} {
						optText(c, a, item.k, a.T(item.k), "", item.v, "")
					}
				}
				if s.search != "" {
					fields()
				} else {
					ui.Collapsible(c, a.T("set.labels"), &s.labels, fields).FillWidth()
				}
			}},
		}},
		{"general", []settingsField{
			{"set.uiLang", func() { a.uiLanguage(c) }},
			{"set.theme", func() {
				fieldRow(c, a.T("set.theme"), "", func() {
					mode := a.theme
					if ui.Segmented(c, &mode, a.T("set.system"), a.T("set.light"), a.T("set.dark")).Label(a.T("set.theme")).Changed() {
						a.setThemeMode(mode)
					}
				})
			}},
			{"set.notify", func() {
				fieldRow(c, a.T("set.notify"), "", func() {
					on := a.NotificationsEnabled()
					if ui.Switch(c, &on).Label(a.T("set.notify")).Changed() {
						a.SetNotificationsEnabled(on)
					}
				})
			}},
			{"set.advanced set.keep set.debug set.backend set.debugRuns", func() {
				advanced := func() {
					number("set.keep", &cfg.Logs.KeepDays, strconv.Itoa(store.DefaultLogKeepDays)).view()
					fieldRow(c, a.T("set.debug"), "", func() { ui.Switch(c, &cfg.Logs.Debug).Label(a.T("set.debug")) })
					number("set.debugRuns", &cfg.Logs.MaxDebugRuns, strconv.Itoa(store.DefaultMaxDebugLogRuns)).view()
					optChoice(c, a, a.T("set.backend"), "", &cfg.FS.Backend, a.choices("local", "git-tree", "layerfs"), "")
				}
				if s.search != "" {
					advanced()
				} else {
					ui.Collapsible(c, a.T("set.advanced"), &s.advanced, advanced).FillWidth()
				}
			}},
		}},
		{"about", []settingsField{
			{"service.version set.configPath set.logs set.copy set.setup", func() { a.about(c) }},
		}},
	}
}

func (a *App) retryField(c *ui.Context) {
	m := &a.cfg.work.Watch.MaxRetries
	fieldRow(c, a.T("set.retries"), a.T("set.zeroRetries"), func() {
		v := ""
		if *m != nil {
			v = strconv.Itoa(**m)
		}
		if ui.TextInput(c, &v).Width(144).Label(a.T("set.retries")).Placeholder(a.Tf("common.defaultV", strconv.Itoa(store.DefaultWatchMaxRetries))).Changed() {
			if v == "" {
				*m = nil
			} else if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				*m = &n
			}
		}
		resetMark(c, a, *m != nil, func() { *m = nil })
	})
}

func (a *App) limitBar(c *ui.Context, used, limit int64, tokens bool) {
	val := limitText(a, used, limit, tokens)
	ui.Row(c).FillWidth().Gap(sp3).AlignItems(ui.Center).Padding(0, 0, sp2, 0).Children(func() {
		if limit > 0 {
			ui.Progress(c, min(1, float64(used)/float64(limit))).Grow(1).Label(val)
		}
		muted(c, val)
	})
}

func (a *App) autoPostField(c *ui.Context) {
	cfg := &a.cfg.work
	fieldRow(c, a.T("field.auto"), a.T("set.autoHelp"), func() {
		on := cfg.Watch.AutoPost
		if ui.Switch(c, &on).Label(a.T("field.auto")).Disabled(!a.configReady()).Changed() {
			if on {
				cfg.Watch.AutoPost = true
			} else if a.cfg.base.Watch.AutoPost {
				a.disablePosting()
			} else {
				cfg.Watch.AutoPost = false
			}
		}
		if a.cfg.base.AnyAutoPostEnabled() && dangerButton(c, a.T("set.stopAuto")).Disabled(!a.configReady()).Clicked() {
			a.disablePosting()
		}
	})
}

func (a *App) about(c *ui.Context) {
	s := a.snap
	kv(c, a.T("service.version"), s.Status.Version)
	kv(c, "API", fmt.Sprint(s.Status.APIVersion))
	kv(c, a.T("set.configPath"), s.Config.Path)
	for _, issue := range s.Config.Issues {
		ui.Text(c, issue.Field+"  "+issue.Message).TextColor(pal(c).Warning).Selectable().FillWidth()
	}
	ui.Row(c).FillWidth().Gap(sp2).Margin(sp2, 0, 0, 0).Children(func() {
		if ui.Button(c, a.T("set.logs")).Disabled(s.Config.LogDir == "" || a.OpenPath == nil).Clicked() {
			a.toastErr(a.OpenPath(s.Config.LogDir))
		}
		if ui.Button(c, a.T("set.copy")).Clicked() {
			body := fmt.Sprintf("Margo %s\nAPI %d\nformat %d\nstate %s\npaused %t\nactive %d\nqueued %d\nrepositories %d\nconfig issues %d", s.Status.Version, s.Status.APIVersion, s.Status.FormatVersion, s.Status.Readiness, s.Status.Paused, s.Status.Running, s.Status.Ready, s.Inventory.Summary.InScope, len(s.Config.Issues))
			c.WriteClipboard(body)
			a.toast(a.T("common.copied"))
		}
		if ui.Button(c, a.T("set.setup")).Clicked() {
			a.setSetupHidden(false)
			a.setup.force = true
		}
	})
}

func init() {
	register(map[string]msg{
		"set.searchHint":    {"试试模型、并发或语言，也可以清空搜索。", "Try model, concurrency or language, or clear the search.", "モデル、同時実行、言語を検索するか、検索を解除してください。"},
		"set.reviewDesc":    {"这些是默认审查参数。仓库、人员或规则可以覆盖它们。", "These defaults can be overridden by repository, author and rule settings.", "既定値はリポジトリ、作成者、ルールの設定で上書きできます。"},
		"set.scheduleDesc":  {"控制何时开始审查、同时运行多少任务，以及失败后如何重试。", "Choose when reviews start, how many run at once and when to retry.", "レビューの開始条件、同時実行数、再試行を設定します。"},
		"set.limitsDesc":    {"进度条显示服务当前用量。修改上限后，保存才会生效。", "Bars show current usage against saved limits. Save to apply new limits.", "バーには保存済み上限に対する使用量を表示します。新しい上限は保存後に反映されます。"},
		"set.generalDesc":   {"语言、主题和通知只影响本机，修改后立即生效。", "Language, theme and notifications apply immediately on this device.", "言語、テーマ、通知はこの端末にすぐ反映されます。"},
		"set.aboutDesc":     {"检查服务版本、查看日志或重新打开初始设置。", "Check the service version, open logs or run setup again.", "サービスのバージョン確認、ログの表示、初期設定の再開ができます。"},
		"set.search":        {"搜索设置", "Search settings", "設定を検索"},
		"set.noResults":     {"没有匹配的设置", "No matching settings", "該当する設定なし"},
		"set.review":        {"审查", "Review", "レビュー"},
		"set.schedule":      {"调度", "Scheduling", "スケジュール"},
		"set.limits":        {"额度", "Limits", "上限"},
		"set.models":        {"模型", "Models", "モデル"},
		"set.github":        {"GitHub 与发布", "GitHub", "GitHub"},
		"set.general":       {"外观", "General", "一般"},
		"set.about":         {"关于", "About", "情報"},
		"set.defaultModel":  {"默认模型", "Default model", "既定のモデル"},
		"set.filter":        {"保守过滤", "Conservative filtering", "保守的なフィルター"},
		"set.interval":      {"轮询间隔", "Poll interval", "ポーリング間隔"},
		"set.debounce":      {"推送后等待", "Delay after push", "プッシュ後の待機"},
		"set.concurrent":    {"并行审查上限", "Concurrent reviews", "同時レビュー上限"},
		"set.workers":       {"Worker 并发", "Worker concurrency", "ワーカー数"},
		"set.automatic":     {"自动", "Automatic", "自動"},
		"set.retries":       {"自动重试次数", "Automatic retries", "自動再試行回数"},
		"set.zeroRetries":   {"填 0 关闭重试，留空恢复默认值", "Enter 0 to disable retries or clear for the default", "0 で無効、空欄で既定値"},
		"set.ci":            {"启动前等待 CI", "Wait for CI", "CI を待機"},
		"set.jobTimeout":    {"后台任务总时限", "Background time limit", "ジョブ制限時間"},
		"set.follow":        {"跟进审查", "Follow-up reviews", "フォローアップ"},
		"set.priority":      {"进程优先级", "Process priority", "プロセス優先度"},
		"set.labels":        {"标签同步", "Label sync", "ラベル同期"},
		"set.approved":      {"已通过", "Approved", "承認済み"},
		"set.changes":       {"需要修改", "Changes requested", "変更要求"},
		"set.decision":      {"待决策", "Decision needed", "要判断"},
		"set.reReview":      {"重新审查", "Re-review", "再レビュー"},
		"set.reviewer":      {"审查人", "Reviewer", "レビュアー"},
		"set.uiLang":        {"界面语言", "Display language", "表示言語"},
		"set.theme":         {"主题", "Theme", "テーマ"},
		"set.system":        {"跟随系统", "System", "システム"},
		"set.light":         {"浅色", "Light", "ライト"},
		"set.dark":          {"深色", "Dark", "ダーク"},
		"set.notify":        {"桌面通知", "Notifications", "デスクトップ通知"},
		"set.advanced":      {"高级", "Advanced", "詳細設定"},
		"set.keep":          {"日志保留天数", "Log retention (days)", "ログ保持日数"},
		"set.debug":         {"调试日志", "Debug logs", "デバッグログ"},
		"set.debugRuns":     {"调试记录上限", "Debug run limit", "デバッグ記録の上限"},
		"set.backend":       {"文件系统后端", "File system", "ファイルシステム"},
		"set.autoHelp":      {"开启需确认后保存。关闭会立即停止所有仓库及规则的自动发布。", "Enabling needs confirmation on save. Turning off stops all repository and rule auto-posting immediately.", "有効化は保存時に確認します。無効化は全ルールとリポジトリに即時適用します。"},
		"set.stopAuto":      {"立即全部停用", "Stop all now", "今すぐ全停止"},
		"set.configPath":    {"配置文件", "Configuration file", "設定ファイル"},
		"set.logs":          {"打开日志目录", "Open logs", "ログを開く"},
		"set.copy":          {"复制诊断信息", "Copy diagnostics", "診断情報をコピー"},
		"set.setup":         {"启动引导", "Setup", "初期設定"},
		"set.modelsDesc":    {"接入模型供应商并选择默认模型或模型池。API 密钥直接保存在系统凭据库中。", "Connect model providers and choose a default model or pool. API keys are stored in the OS credential store.", "モデルプロバイダーを接続し、既定のモデルまたはプールを選択します。API キーはシステムの資格情報に保存されます。"},
		"set.githubDesc":    {"用于读取 PR 和发布审查意见的 GitHub 身份。", "GitHub identity used to read PRs and publish reviews.", "PR の読み取りやレビュー公開に使用する GitHub アカウントです。"},
		"set.openAssistant": {"打开 Margo 助手", "Open Margo Assistant", "Margo アシスタントを開く"},
	})
}
