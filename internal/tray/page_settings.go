package tray

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/feedback"
	"github.com/ELY-Open-Source/CrychicUI/input"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type settingsPage struct {
	intent, example            string
	section                    int // Assistant context, independent of which rows are open.
	jump, search               string
	expanded                   map[string]bool
	statusOpen, alertsExpanded bool
	github                     accountForm
}

// Each field has one renderer. Search filters the same rows that are used
// without a query. Keys include the visible caption and related search terms.
type settingsSection struct {
	id, title string
	fields    []settingsField
}
type settingsField struct {
	keys string
	view func() // nil marks a plain subheading for the fields that follow
}

func (a *App) settingsView() {
	ui.Show(func() bool {
		a.watch()
		return !a.cfg.loaded
	}, func() {
		ui.Dynamic(func() {
			a.watch()
			message := a.T("common.loading")
			if a.snap.ConfigErr != nil {
				message = firstLine(errText(a.snap.ConfigErr))
			}
			emptyState(a.T("nav.settings"), message)
		})
	}, func() {
		a.settingsLoadedView()
	})
}

func (a *App) settingsLoadedView() {
	state := &a.settings
	groups := a.sections()
	if state.expanded == nil {
		state.expanded = make(map[string]bool)
	}

	// Consume deep links on initial mount and when the page is already open.
	// A background refresh or a field edit must never rebuild the form.
	var target string
	var jumps int
	applyJump := func(id string) {
		state.jump = ""
		if id == "" {
			return
		}
		for i, g := range groups {
			if g.id == id {
				state.section, state.search = i, ""
				if id != "overview" {
					state.expanded[id] = true
				}
				target = id
				jumps++
				return
			}
		}
	}
	applyJump(state.jump)
	ui.Watch(func() string {
		a.watch()
		return state.jump
	}, func(jump, _ string) {
		if jump != "" {
			applyJump(jump)
			a.bump()
		}
	})

	searchSig := bindSignal(a, &state.search)
	size := ui.Current().Size()
	pageHeader(a.T("nav.settings"), func() {
		input.SearchInput(searchSig, input.SearchInputOptions{
			Placeholder: a.T("set.search"),
		}).Style(s.Width(func() s.Length { return s.Px(min(260, size.Get().Width*.26)) })).OnChange(func() {
			state.search = searchSig.Peek()
			a.bump()
		})
		ui.Show(func() bool {
			a.watch()
			return a.snap.Status.Assistant && a.snap.Status.AssistantDrafts &&
				(state.section != 0 || state.search != "" || !a.modelReady())
		}, func() {
			actionButton(a.T("set.openAssistant"), func() {
				prefill := ""
				if state.section >= 0 && state.section < len(groups) && groups[state.section].id == "limits" {
					prefill = a.T("asst.prefillLimits")
				}
				a.openAssistant(prefill)
			}).Disabled(func() bool { a.watch(); return !a.snap.Online })
		})
	})

	var previousQuery string
	type listKey struct {
		query string
		jumps int
	}
	ui.DynamicOn(func() listKey {
		a.watch()
		return listKey{strings.ToLower(strings.TrimSpace(state.search)), jumps}
	}, func(k listKey) {
		if target == "" && previousQuery != "" && k.query == "" && state.section > 0 && state.section < len(groups) {
			target = groups[state.section].id
		}
		previousQuery = k.query
		layout.ScrollArea(func() {
			ui.Column().Style(fillW, s.MaxWidth(1024), s.Padding(0, sp5, sp5, sp5)).Children(func() {
				a.settingsOverview(groups, k.query, target)
			})
		}).Style(growV, fillW)
		target = ""
	})
	a.accountDialogs()
	a.modelDialogs()
	a.ruleDialogs()
}

func (a *App) sections() []settingsSection {
	cfg := &a.cfg.work
	turns := (store.TurnLimits{}).Resolved()
	reviewer := (store.ReviewerTurns{}).Resolved()
	w := &cfg.Watch
	defaults := store.DefaultConfig()
	watch, _ := store.ResolveWatch(defaults)
	const layerSearch = layerFSFieldKeys + " set.layerfs.title set.layerfs.edit fs.layerfs.root fs.layerfs.wsl_distro fs.layerfs.sync_timeout fs.layerfs.call_timeout fs.layerfs.command fs.layerfs.args"
	// The first key is the translated caption. Additional static keys make
	// the same control searchable by its configuration path.
	label := func(keys string, value *string) settingsField {
		key, _, _ := strings.Cut(keys, " ")
		return settingsField{keys, func() { optText(a, key, a.T(key), "", value, "") }}
	}
	duration := func(keys string, v *string, def string) settingsField {
		key, _, _ := strings.Cut(keys, " ")
		return settingsField{keys, func() { optText(a, key, a.T(key), a.T("field.duration"), v, def) }}
	}
	number := func(keys string, v *int, def string) settingsField {
		key, _, _ := strings.Cut(keys, " ")
		return settingsField{keys, func() { optInt(a, key, a.T(key), "", "", v, def) }}
	}
	surveyDefault := func(n int) string {
		if n == 0 {
			return a.T("set.surveyAuto")
		}
		return strconv.Itoa(n)
	}
	surveyFirst := settingsField{"set.surveyFirst survey_turns.first_reminder", func() {
		ui.DynamicOn(func() int {
			a.watch()
			if cfg.SurveyTurns == (store.TurnLimits{}) {
				return 0
			}
			return (store.TurnLimits{Max: cfg.SurveyTurns.Max, SecondReminder: cfg.SurveyTurns.SecondReminder}).Resolved().FirstReminder
		}, func(n int) { number("set.surveyFirst", &cfg.SurveyTurns.FirstReminder, surveyDefault(n)).view() })
	}}
	surveySecond := settingsField{"set.surveySecond survey_turns.second_reminder", func() {
		ui.DynamicOn(func() int {
			a.watch()
			if cfg.SurveyTurns == (store.TurnLimits{}) {
				return 0
			}
			return (store.TurnLimits{Max: cfg.SurveyTurns.Max}).Resolved().SecondReminder
		}, func(n int) { number("set.surveySecond", &cfg.SurveyTurns.SecondReminder, surveyDefault(n)).view() })
	}}
	return []settingsSection{
		{id: "overview"}, // Root for setup and assistant deep links.
		{id: "watch", title: "overview.watch", fields: []settingsField{
			{"repo.scope repo.owners repo.forks repo.auto watch.owners watch.include_forks", func() { a.discoveryFields(&w.Owners, &w.IncludeForks) }},
			{"repo.add repo.mode repo.follow repo.always repo.excluded overview.repoName repos[].name repos[].watch_mode", a.settingsWatchRepos},
		}},
		{id: "rules", title: "overview.which", fields: []settingsField{
			{"repo.rules rule.ordered rule.add rule.preview rule.name rule.repos rule.authors rule.who rule.action routes", a.settingsRules},
			{"repo.rules rule.people rule.addPerson rule.author people", a.peopleEditor},
		}},
		{id: "models", title: "overview.model", fields: []settingsField{
			{"set.defaultModel field.model overview.modelOrPool", func() { a.modelField("settings.model", a.T("overview.modelOrPool"), &cfg.Model, "") }},
			{"model.providers model.new model.name model.key model.url model.env model.protocol model.test model.fetch providers base_url api_key_env", func() { a.providersView() }},
			{"model.pools model.newPool model.strategy model.overflow model.members pools", func() { a.poolsView() }},
			{"model.individual model.concurrency models model.contextWindow model.maxOutput context_window max_output max_concurrency", func() { a.individualView() }},
		}},
		{id: "review", title: "overview.review", fields: []settingsField{
			{"field.effort", func() { effortField(a, &cfg.Effort, "") }},
			{"field.intensity", func() { intensityField(a, &cfg.Intensity, store.IntensityLight) }},
			{"field.plan", func() { planField(a, &cfg.Plan, defaults.Plan) }},
			{"field.lang language", func() { languageField(a, &cfg.Language, defaults.Language) }},
			number("field.lines max_lines", &cfg.MaxLines, a.T("service.unlimited")),
			{"field.timeout", func() {
				optText(a, "field.timeout", a.T("field.timeout"), a.T("field.timeoutHelp"), &cfg.Timeout, a.T("field.autoTime"))
			}},
		}},
		{id: "schedule", title: "overview.when", fields: []settingsField{
			duration("set.interval watch.interval", &w.Interval, compactDuration(watch.Interval)),
			duration("set.debounce watch.debounce", &w.Debounce, compactDuration(watch.Debounce)),
			number("set.concurrent concurrency", &cfg.Concurrency, strconv.Itoa(defaults.Concurrency)),
			{"set.ci watch.wait_for_checks", func() { optBool(a, a.T("set.ci"), "", &w.WaitForChecks, watch.WaitForChecks) }},
			{"set.follow watch.followup", func() {
				ui.Column().Style(fillW).Disabled(func() bool { a.watch(); return !a.snap.Status.Workbench }).Children(func() {
					optBool(a, a.T("set.follow"), "", &w.FollowUp, watch.FollowUp)
				})
			}},
		}},
		{id: "post", title: "overview.post", fields: []settingsField{
			{"field.auto set.stopAuto watch.auto_post", a.autoPostField},
			{"field.threshold inline_min_severity", func() { severityField(a, &cfg.InlineMinSeverity, store.DefaultInlineMinSeverity) }},
			{keys: "set.labels"},
			label("set.approved labels.approved", &cfg.Labels.Approved),
			label("set.changes labels.changes_requested", &cfg.Labels.ChangesRequested),
			label("set.decision labels.needs_decision", &cfg.Labels.NeedsDecision),
			label("set.reReview labels.re_review", &cfg.Labels.ReReview),
			label("set.reviewer labels.reviewer", &cfg.Labels.Reviewer),
		}},
		{id: "limits", title: "overview.limits", fields: []settingsField{
			{"service.hourStarts watch.limits.per_hour", func() {
				number("service.hourStarts", &w.Limits.PerHour, strconv.Itoa(watch.PerHour)).view()
				a.limitBar(func() (int64, int64) {
					a.watch()
					u := a.snap.Status.Watch
					return int64(u.Hour), int64(u.HourLimit)
				}, false)
			}},
			{"service.dayStarts watch.limits.per_day", func() {
				number("service.dayStarts", &w.Limits.PerDay, strconv.Itoa(watch.PerDay)).view()
				a.limitBar(func() (int64, int64) {
					a.watch()
					u := a.snap.Status.Watch
					return int64(u.Day), int64(u.DayLimit)
				}, false)
			}},
			{"field.tokens watch.limits.tokens_per_day", func() {
				a.budgetField("settings.budget", &w.Limits.TokensPerDay, 0)
				a.limitBar(func() (int64, int64) {
					a.watch()
					u := a.snap.Status.Watch
					return u.DayTokens, u.DayTokenLimit
				}, true)
			}},
		}},
		{id: "github", fields: []settingsField{
			{"gh.accounts gh.currentIdentity gh.verify gh.switch gh.default github.user github.accounts", a.githubAccounts},
			{"gh.accounts gh.browser gh.import gh.token github.accounts", a.githubConnect},
		}},
		{id: "general", fields: []settingsField{
			{"set.uiLang", func() { a.uiLanguage() }},
			{"set.theme set.system set.light set.dark", func() {
				themeLabels := []string{a.T("set.system"), a.T("set.light"), a.T("set.dark")}
				themeSig := bindValue(a, func() string {
					if a.theme >= 0 && a.theme < len(themeLabels) {
						return themeLabels[a.theme]
					}
					return themeLabels[0]
				})
				fieldRow(a.T("set.theme"), "", func() {
					cuiChoice.Segments(a.T("set.theme"), themeLabels, themeSig).OnChange(func() {
						if mode := slices.Index(themeLabels, themeSig.Peek()); mode >= 0 {
							a.setThemeMode(mode)
							a.bump()
						}
					})
				})
			}},
			{"set.notify", func() {
				notifySig := bindValue(a, a.NotificationsEnabled)
				ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, 0), s.Align(s.Center)).Children(func() {
					cuiChoice.Toggle(a.T("set.notify"), notifySig).OnChange(func() {
						a.SetNotificationsEnabled(notifySig.Peek())
						a.bump()
					})
				})
			}},
		}},
		{id: "fs", title: "set.backend", fields: []settingsField{
			{fsBackendSearchKeys + " " + layerSearch, a.fsBackendField},
			{layerSearch, a.layerFSFields},
		}},
		{id: "advanced", fields: []settingsField{
			{keys: "set.review"},
			{"set.surveyMax set.surveyFirst set.surveySecond set.reviewerFirst set.reviewerInterval", func() { muted(a.T("set.turnsHint")).Style(fillW, s.Padding(0, 0, sp1, 0)) }},
			number("set.surveyMax survey_turns.max", &cfg.SurveyTurns.Max, strconv.Itoa(turns.Max)),
			surveyFirst,
			surveySecond,
			number("set.reviewerFirst reviewer_turns.first_reminder", &cfg.ReviewerTurns.FirstReminder, strconv.Itoa(reviewer.FirstReminder)),
			number("set.reviewerInterval reviewer_turns.interval", &cfg.ReviewerTurns.Interval, strconv.Itoa(reviewer.Interval)),
			duration("field.idle idle_timeout", &cfg.IdleTimeout, "2m"),
			{"field.globs generated_globs", func() { a.tokensField("field.globs", &cfg.GeneratedGlobs, nil) }},
			{"set.filter conservative_filter", func() { optBool(a, a.T("set.filter"), "", &cfg.ConservativeFilter, true) }},
			{keys: "set.schedule"},
			number("set.workers worker_concurrency", &cfg.WorkerConcurrency, strconv.Itoa(store.DefaultWorkerConcurrency)),
			{"set.retries watch.max_retries", func() { a.retryField() }},
			duration("set.jobTimeout watch.job_timeout", &w.JobTimeout, compactDuration(watch.JobTimeout)),
			{"set.priority process_priority", func() { optChoice(a, a.T("set.priority"), "", &cfg.ProcessPriority, a.choices("low", "normal"), "low") }},
			{keys: "set.general"},
			number("set.keep logs.keep_days", &cfg.Logs.KeepDays, strconv.Itoa(store.DefaultLogKeepDays)),
			{"set.debug logs.debug", func() {
				debugSig := bindSignal(a, &cfg.Logs.Debug)
				ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, 0), s.Align(s.Center)).Children(func() {
					cuiChoice.Toggle(a.T("set.debug"), debugSig).OnChange(func() {
						a.changeSetting(func() { cfg.Logs.Debug = debugSig.Peek() })
					})
				})
			}},
			number("set.debugRuns logs.max_debug_runs", &cfg.Logs.MaxDebugRuns, strconv.Itoa(store.DefaultMaxDebugLogRuns)),
		}},
		{id: "about", fields: []settingsField{
			{"service.version set.configPath set.logs set.copy set.setup", func() { a.about() }},
		}},
	}
}

func (a *App) retryField() {
	m := &a.cfg.work.Watch.MaxRetries
	format := func() string {
		if *m != nil {
			return strconv.Itoa(**m)
		}
		return ""
	}
	sig := bindValue(a, format)
	fieldRow(a.T("set.retries"), a.T("set.zeroRetries"), func() {
		input := ui.TextInput(sig).Placeholder(a.Tf("common.defaultV", strconv.Itoa(store.DefaultWatchMaxRetries)))
		input.Key("set.retries").Label(a.T("set.retries")).Style(s.Width(144))
		a.settingInput(input, sig, format, func() {
			v := strings.TrimSpace(sig.Peek())
			if v == "" {
				*m = nil
				a.bump()
			} else if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				*m = &n
				a.bump()
			} else {
				sig.Set(format())
			}
		})
		resetMark(a, func() bool { a.watch(); return *m != nil }, func() {
			*m = nil
		})
	})
}

func (a *App) limitBar(read func() (used, limit int64), tokens bool) {
	valFn := func() string {
		used, limit := read()
		return limitText(a, used, limit, tokens)
	}
	ui.Row().Style(fillW, s.Gap(sp3), s.Align(s.Center), s.Padding(0, 0, sp2, 0)).Children(func() {
		ui.Show(func() bool {
			_, limit := read()
			return limit > 0
		}, func() {
			feedback.ProgressBar(valFn, func() float64 {
				used, limit := read()
				if limit <= 0 {
					return 0
				}
				return max(0, min(1, float64(used)/float64(limit)))
			}).Style(grow1)
		})
		muted(valFn)
	})
}

func (a *App) autoPostField() {
	cfg := &a.cfg.work
	autoSig := bindSignal(a, &cfg.Watch.AutoPost)
	ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, 0), s.Align(s.Center)).Children(func() {
		cuiChoice.Toggle(a.T("field.auto"), autoSig).Disabled(func() bool {
			a.watch()
			return !a.configReady()
		}).OnChange(func() {
			a.changeSetting(func() { cfg.Watch.AutoPost = autoSig.Peek() })
		})
		infoTip(a.T("set.autoHelp"))
		muted(a.T("set.defaultScope")).Style(grow1)
		ui.Show(func() bool { a.watch(); return a.cfg.base.AnyAutoPostEnabled() }, func() {
			dangerButton(a.T("set.stopAuto"), func() {
				a.disablePosting()
			}).Disabled(func() bool { a.watch(); return !a.configReady() }).Tooltip(a.T("set.stopAutoHelp"))
		})
	})
}

func (a *App) about() {
	c := ui.Current()
	kv(a.T("service.version"), func() string { a.watch(); return a.snap.Status.Version })
	kv("API", func() string { a.watch(); return fmt.Sprint(a.snap.Status.APIVersion) })
	kv(a.T("set.configPath"), func() string { a.watch(); return a.snap.Config.Path })
	ui.Show(func() bool { a.watch(); return len(a.snap.Config.Issues) > 0 }, func() {
		ui.Dynamic(func() {
			a.watch()
			ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
				for _, issue := range a.snap.Config.Issues {
					ui.Text(issue.Field+"  "+issue.Message).
						Style(s.TextColor(s.Palette.Warning), fillW).Selectable()
				}
			})
		})
	})
	ui.Row().Style(fillW, s.Gap(sp2), s.Margin(sp2, 0, 0, 0)).Children(func() {
		actionButton(a.T("set.logs"), func() {
			if a.OpenPath != nil {
				a.toastErr(a.OpenPath(a.snap.Config.LogDir))
			}
		}).Disabled(func() bool {
			a.watch()
			return a.snap.Config.LogDir == "" || a.OpenPath == nil
		})
		actionButton(a.T("set.copy"), func() {
			snap := a.snap
			body := fmt.Sprintf("Margo %s\nAPI %d\nformat %d\nstate %s\npaused %t\nactive %d\nqueued %d\nrepositories %d\nconfig issues %d",
				snap.Status.Version, snap.Status.APIVersion, snap.Status.FormatVersion, snap.Status.Readiness,
				snap.Status.Paused, snap.Status.Running, snap.Status.Ready, snap.Inventory.Summary.InScope, len(snap.Config.Issues))
			c.WriteClipboard(body)
			a.toast(a.T("common.copied"))
		})
		actionButton(a.T("set.setup"), func() {
			a.setSetupHidden(false)
			a.setup.force = true
			a.bump()
		})
	})
}

func init() {
	register(map[string]msg{
		"set.searchHint":       {"试试模型、并发或语言，也可以清空搜索。", "Try model, concurrency or language, or clear the search.", "モデル、同時実行、言語を検索するか、検索を解除してください。"},
		"set.surveyAuto":       {"按规模", "By size", "規模別"},
		"set.surveyFirst":      {"调查首次提醒轮次", "First survey reminder (turn)", "調査の初回通知ターン"},
		"set.surveySecond":     {"调查二次提醒轮次", "Second survey reminder (turn)", "調査の再通知ターン"},
		"set.surveyMax":        {"调查轮数上限", "Maximum survey turns", "調査の最大ターン数"},
		"set.surveyInvalid":    {"首次提醒须早于二次提醒，二次提醒须比上限至少早 3 轮。", "Set the first reminder before the second and the second at least 3 turns before the limit.", "初回通知は再通知より前に、再通知は上限の3ターン以上前に設定してください。"},
		"set.reviewerFirst":    {"方向审查首次提醒轮次", "First reviewer reminder (turn)", "方向別の初回通知ターン"},
		"set.reviewerInterval": {"方向审查提醒间隔（轮）", "Reviewer interval (turns)", "方向別の通知間隔（ターン）"},
		"set.reviewerInvalid":  {"首次提醒轮次和提醒间隔不能为负数。", "The first turn and interval must be nonnegative.", "初回通知と間隔には0以上の値を指定してください。"},

		"set.turnsHint": {"调查三项留空时按变更规模提醒，默认上限 20 轮。填写任一项即固定节奏。各审查方向独立提醒，不限轮次。", "Leave all three survey fields blank for reminders by change size and a 20-turn limit. Any positive value sets a fixed schedule. Reviewers have recurring reminders and no turn limit.", "調査の3項目を空欄にすると変更規模別に通知し、上限は20ターンです。正の値を指定すると通知のタイミングが固定されます。方向別レビューは定期通知のみで上限はありません。"},

		"set.limitsDesc": {"进度条显示服务当前用量和生效中的上限。", "Bars show current usage and active limits.", "バーは現在の使用量と適用中の上限を示します。"},

		"set.search":       {"搜索设置", "Search settings", "設定を検索"},
		"set.noResults":    {"没有匹配的设置", "No matching settings", "該当する設定なし"},
		"set.review":       {"审查", "Review", "レビュー"},
		"set.schedule":     {"调度", "Scheduling", "スケジュール"},
		"set.limits":       {"额度", "Limits", "上限"},
		"set.models":       {"模型", "Models", "モデル"},
		"set.github":       {"GitHub 连接", "GitHub connection", "GitHub 接続"},
		"set.general":      {"通用", "General", "一般"},
		"set.about":        {"关于", "About", "情報"},
		"set.defaultModel": {"默认模型", "Default model", "既定のモデル"},
		"set.filter":       {"保守过滤", "Conservative filtering", "保守的なフィルター"},
		"set.interval":     {"轮询间隔", "Poll interval", "ポーリング間隔"},
		"set.debounce":     {"推送后等待", "Delay after push", "プッシュ後の待機"},
		"set.concurrent":   {"并行审查上限", "Concurrent reviews", "同時レビュー上限"},
		"set.workers":      {"Worker 并发", "Worker concurrency", "ワーカー数"},
		"set.automatic":    {"自动", "Automatic", "自動"},
		"set.retries":      {"自动重试次数", "Automatic retries", "自動再試行回数"},
		"set.zeroRetries":  {"填 0 关闭重试，留空恢复默认值", "Enter 0 to disable retries or clear for the default", "0 で無効、空欄で既定値"},
		"set.ci":           {"启动前等待 CI", "Wait for CI", "CI を待機"},
		"set.jobTimeout":   {"后台任务总时限", "Background time limit", "ジョブ制限時間"},
		"set.follow":       {"跟进审查", "Follow-up reviews", "フォローアップ"},
		"set.priority":     {"进程优先级", "Process priority", "プロセス優先度"},
		"set.labels":       {"标签同步", "Label sync", "ラベル同期"},
		"set.approved":     {"已通过", "Approved", "承認済み"},
		"set.changes":      {"需要修改", "Changes requested", "変更要求"},
		"set.decision":     {"待决策", "Decision needed", "要判断"},
		"set.reReview":     {"重新审查", "Re-review", "再レビュー"},
		"set.reviewer":     {"审查人", "Reviewer", "レビュアー"},
		"set.uiLang":       {"界面语言", "Display language", "表示言語"},
		"set.theme":        {"主题", "Theme", "テーマ"},
		"set.system":       {"跟随系统", "System", "システム"},
		"set.light":        {"浅色", "Light", "ライト"},
		"set.dark":         {"深色", "Dark", "ダーク"},
		"set.notify":       {"桌面通知", "Notifications", "デスクトップ通知"},
		"set.advanced":     {"高级", "Advanced", "詳細設定"},
		"set.keep":         {"日志保留天数", "Log retention (days)", "ログ保持日数"},
		"set.debug":        {"调试日志", "Debug logs", "デバッグログ"},
		"set.debugRuns":    {"调试记录上限", "Debug run limit", "デバッグ記録の上限"},
		"set.backend":      {"文件系统后端", "File system", "ファイルシステム"},
		"set.autoHelp":     {"开启默认自动发布需确认。关闭后，未单独设置的 PR 只生成草稿。", "Enabling auto-publish by default requires confirmation. When off, reviews without overrides stay in drafts.", "既定の自動公開を有効にするには確認が必要です。オフにすると個別設定のないレビューは下書きになります。"},
		"set.defaultScope": {"仅更改默认值，保留仓库和规则的单独设置。", "Changes the default and keeps repository and rule overrides.", "既定値のみ変更し、リポジトリやルールの個別設定は維持します。"},
		"set.stopAutoHelp": {"立即关闭默认、仓库和规则中的所有自动发布。", "Immediately stop auto-publishing everywhere, including repository and rule overrides.", "既定値、リポジトリ、ルールの自動公開をすべて直ちに停止します。"},
		"set.stopAuto":     {"立即全部停用", "Stop all now", "今すぐ全停止"},
		"set.configPath":   {"配置文件", "Configuration file", "設定ファイル"},
		"set.logs":         {"打开日志目录", "Open logs", "ログを開く"},
		"set.copy":         {"复制诊断信息", "Copy diagnostics", "診断情報をコピー"},
		"set.setup":        {"启动引导", "Setup", "初期設定"},

		"set.openAssistant": {"打开 Margo 助手", "Open Margo Assistant", "Margo アシスタントを開く"},
	})
}
