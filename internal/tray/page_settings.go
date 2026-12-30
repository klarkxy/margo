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
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type advancedState struct {
	open       bool
	customized bool
}

type settingsPage struct {
	intent, example                    string
	section                            int
	jump, search                       string
	statusOpen, alertsExpanded, labels bool
	// advanced holds the disclosure state of each section once it was shown.
	advanced map[string]*advancedState
	github   accountForm
}

// settingsSection is one tab. Tuning knobs that most setups leave alone go in
// advanced, which starts folded unless one of them is customized. Search looks
// through both lists.
type settingsSection struct {
	id         string
	fields     []settingsField
	advanced   []settingsField
	customized func() bool
}
type settingsField struct {
	keys string
	view func()
}

type settingsBodyKey struct {
	section int
	query   string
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
	labels := make([]string, len(groups))
	for i, group := range groups {
		labels[i] = a.T("set." + group.id)
	}

	applyJump := func(target string) bool {
		if target == "" {
			return false
		}
		for i, group := range groups {
			if group.id == target {
				state.section, state.search = i, ""
				break
			}
		}
		state.jump = ""
		return true
	}
	// Apply initial jump before mounting tabs (no signal writes during build).
	applyJump(state.jump)

	ui.Watch(func() string {
		a.watch()
		return state.jump
	}, func(jump, _ string) {
		if applyJump(jump) {
			a.bump()
		}
	})

	searchSig := bindSignal(a, &state.search)
	tabSig := bindValue(a, func() string {
		if state.section >= 0 && state.section < len(labels) {
			return labels[state.section]
		}
		return labels[0]
	})

	pageHeader(a.T("nav.settings"), func() {
		input.SearchInput(searchSig, input.SearchInputOptions{
			Placeholder: a.T("set.search"),
		}).Style(s.Width(228)).OnChange(func() {
			state.search = searchSig.Peek()
			a.bump()
		})
		ui.Show(func() bool {
			a.watch()
			return a.snap.Status.Assistant && a.snap.Status.AssistantDrafts && (state.section != 0 || state.search != "")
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

	ui.Show(func() bool {
		a.watch()
		return strings.TrimSpace(state.search) == ""
	}, func() {
		// Tabs pad their labels by sp3; the inset lines them up with the title.
		ui.Row().Style(fillW, s.Padding(0, sp5, sp3, sp5-sp3)).Children(func() {
			navigation.UnderlineTabs(a.T("nav.settings"), labels, tabSig).OnChange(func() {
				if idx := slices.Index(labels, tabSig.Peek()); idx >= 0 {
					state.section = idx
					a.bump()
				}
			})
		})
	})

	ui.DynamicOn(func() settingsBodyKey {
		a.watch()
		q := strings.ToLower(strings.TrimSpace(state.search))
		sec := state.section
		if q != "" {
			sec = -1
		}
		return settingsBodyKey{section: sec, query: q}
	}, func(key settingsBodyKey) {
		query := key.query
		matches := func(keys string) bool {
			for _, k := range strings.Fields(keys) {
				if strings.Contains(strings.ToLower(a.T(k)), query) || strings.Contains(strings.ToLower(k), query) {
					return true
				}
			}
			return false
		}
		layout.ScrollArea(func() {
			ui.Column().Style(fillW, s.Gap(sp4), s.Padding(0, sp5, sp5, sp5)).Children(func() {
				found := false
				for index, group := range groups {
					if query == "" && index != key.section {
						continue
					}
					all := query == "" || matches("set."+group.id)
					show := func(list []settingsField) {
						for _, field := range list {
							ui.Column().Key(group.id + field.keys).Style(fillW).Children(field.view)
						}
					}
					if query == "" {
						found = true
						g := group
						a.settingsBody(g.id, "", func() {
							show(g.fields)
							if len(g.advanced) > 0 {
								adv := a.advancedState(g)
								if g.customized != nil {
									ui.Watch(func() bool {
										a.watch()
										return g.customized()
									}, func(customized, _ bool) {
										if customized && !adv.customized && !adv.open {
											adv.open = true
											adv.customized = true
											a.bump()
											return
										}
										adv.customized = customized
									})
								}
								a.collapsible("advanced-"+g.id, a.T("set.advanced"), &adv.open, func() {
									show(g.advanced)
								}).Style(s.Margin(sp2, 0, 0, 0))
							}
						})
						continue
					}
					var fields []settingsField
					for _, field := range group.fields {
						if all || matches(field.keys) {
							fields = append(fields, field)
						}
					}
					advancedAll := all || matches("set.advanced")
					for _, field := range group.advanced {
						if advancedAll || matches(field.keys) {
							fields = append(fields, field)
						}
					}
					if len(fields) == 0 {
						continue
					}
					found = true
					a.settingsBody(group.id, labels[index], func() { show(fields) })
				}
				if !found {
					emptyState(a.T("set.noResults"), a.T("set.searchHint"))
				}
			})
		}).Style(growV, fillW)
	})

	a.accountDialogs()
	a.modelDialogs()
}

// advancedState returns the disclosure state of a section's advanced fields,
// reopening it when a previously uncustomized section gains a customized field.
func (a *App) advancedState(group settingsSection) *advancedState {
	st := &a.settings
	if st.advanced == nil {
		st.advanced = map[string]*advancedState{}
	}
	customized := group.customized != nil && group.customized()
	cur := st.advanced[group.id]
	if cur == nil {
		cur = &advancedState{open: customized, customized: customized}
		st.advanced[group.id] = cur
		return cur
	}
	if customized && !cur.customized {
		cur.open = true
	}
	cur.customized = customized
	return cur
}

// settingsBody lays out one section. The selected tab already names it, so a
// title only appears when search results mix several sections.
func (a *App) settingsBody(id, title string, body func()) {
	ui.Column().Key("section-"+id).Style(fillW, s.MaxWidth(960), s.Gap(sp1)).Children(func() {
		if title != "" {
			sectionTitle(title, nil)
		}
		if id != "overview" {
			muted(a.T("set."+id+"Desc")).Style(fillW, s.Padding(0, 0, sp2, 0))
		}
		body()
	})
}

func (a *App) sections() []settingsSection {
	cfg := &a.cfg.work
	turns := (store.TurnLimits{}).Resolved()
	reviewer := (store.ReviewerTurns{}).Resolved()
	w := &cfg.Watch
	st := &a.settings
	duration := func(key string, v *string, def string) settingsField {
		return settingsField{key, func() { optText(a, key, a.T(key), a.T("field.duration"), v, def) }}
	}
	number := func(key string, v *int, def string) settingsField {
		return settingsField{key, func() { optInt(a, key, a.T(key), "", "", v, def) }}
	}
	surveyFirst := settingsField{"set.surveyFirst", func() {
		ui.DynamicOn(func() int {
			a.watch()
			return (store.TurnLimits{Max: cfg.SurveyTurns.Max, SecondReminder: cfg.SurveyTurns.SecondReminder}).Resolved().FirstReminder
		}, func(n int) { number("set.surveyFirst", &cfg.SurveyTurns.FirstReminder, strconv.Itoa(n)).view() })
	}}
	surveySecond := settingsField{"set.surveySecond", func() {
		ui.DynamicOn(func() int {
			a.watch()
			return (store.TurnLimits{Max: cfg.SurveyTurns.Max}).Resolved().SecondReminder
		}, func(n int) { number("set.surveySecond", &cfg.SurveyTurns.SecondReminder, strconv.Itoa(n)).view() })
	}}
	return []settingsSection{
		{id: "overview", fields: []settingsField{{"overview.intent overview.which overview.watch overview.post", a.settingsOverview}}},
		{id: "models", fields: []settingsField{
			{"set.defaultModel", func() { a.modelField("settings.model", a.T("set.defaultModel"), &cfg.Model, "") }},
			{"model.providers model.key model.url model.protocol model.test", func() { a.providersView() }},
			{"model.pools model.strategy model.overflow", func() { a.poolsView() }},
			{"model.individual model.concurrency model.contextWindow model.maxOutput", func() { a.individualView() }},
		}},
		{id: "review", fields: []settingsField{
			{"field.effort", func() { effortField(a, &cfg.Effort, "") }},
			{"field.intensity", func() { intensityField(a, &cfg.Intensity, "light") }},
			{"field.plan", func() { planField(a, &cfg.Plan, "survey") }},
			{"field.lang", func() { languageField(a, &cfg.Language, "zh") }},
			number("field.lines", &cfg.MaxLines, a.T("service.unlimited")),
			duration("field.timeout", &cfg.Timeout, a.T("service.unlimited")),
		}, advanced: []settingsField{
			{"set.surveyMax set.surveyFirst set.surveySecond set.reviewerFirst set.reviewerInterval", func() { muted(a.T("set.turnsHint")).Style(fillW, s.Padding(0, 0, sp1, 0)) }},
			number("set.surveyMax", &cfg.SurveyTurns.Max, strconv.Itoa(turns.Max)),
			surveyFirst,
			surveySecond,
			number("set.reviewerFirst", &cfg.ReviewerTurns.FirstReminder, strconv.Itoa(reviewer.FirstReminder)),
			number("set.reviewerInterval", &cfg.ReviewerTurns.Interval, strconv.Itoa(reviewer.Interval)),
			duration("field.idle", &cfg.IdleTimeout, "2m"),
			{"field.globs", func() { a.tokensField("field.globs", &cfg.GeneratedGlobs, nil) }},
			{"set.filter", func() { optBool(a, a.T("set.filter"), "", &cfg.ConservativeFilter, true) }},
		}, customized: func() bool {
			return cfg.SurveyTurns != (store.TurnLimits{}) || cfg.ReviewerTurns != (store.ReviewerTurns{}) ||
				cfg.IdleTimeout != "" || len(cfg.GeneratedGlobs) > 0 || cfg.ConservativeFilter != nil
		}},
		{id: "schedule", fields: []settingsField{
			duration("set.interval", &w.Interval, "2m"),
			duration("set.debounce", &w.Debounce, "5m"),
			number("set.concurrent", &cfg.Concurrency, "2"),
			{"set.ci", func() { optBool(a, a.T("set.ci"), "", &w.WaitForChecks, true) }},
			{"set.follow", func() {
				ui.Column().Style(fillW).Disabled(func() bool { a.watch(); return !a.snap.Status.Workbench }).Children(func() {
					optBool(a, a.T("set.follow"), "", &w.FollowUp, true)
				})
			}},
		}, advanced: []settingsField{
			number("set.workers", &cfg.WorkerConcurrency, a.T("set.automatic")),
			{"set.retries", func() { a.retryField() }},
			duration("set.jobTimeout", &w.JobTimeout, "45m"),
			{"set.priority", func() { optChoice(a, a.T("set.priority"), "", &cfg.ProcessPriority, a.choices("low", "normal"), "") }},
		}, customized: func() bool {
			return cfg.WorkerConcurrency != 0 || w.MaxRetries != nil || w.JobTimeout != "" || cfg.ProcessPriority != ""
		}},
		{id: "limits", fields: []settingsField{
			{"service.hourStarts", func() {
				number("service.hourStarts", &w.Limits.PerHour, "3").view()
				a.limitBar(func() (int64, int64) {
					a.watch()
					u := a.snap.Status.Watch
					return int64(u.Hour), int64(u.HourLimit)
				}, false)
			}},
			{"service.dayStarts", func() {
				number("service.dayStarts", &w.Limits.PerDay, "20").view()
				a.limitBar(func() (int64, int64) {
					a.watch()
					u := a.snap.Status.Watch
					return int64(u.Day), int64(u.DayLimit)
				}, false)
			}},
			{"field.tokens", func() {
				a.budgetField("settings.budget", &w.Limits.TokensPerDay, 0)
				a.limitBar(func() (int64, int64) {
					a.watch()
					u := a.snap.Status.Watch
					return u.DayTokens, u.DayTokenLimit
				}, true)
			}},
		}},
		{id: "github", fields: []settingsField{
			{"gh.accounts gh.browser gh.import gh.token gh.verify", func() { a.githubAccounts(); a.githubConnect() }},
			{"field.auto", func() { a.autoPostField() }},
			{"field.threshold", func() { severityField(a, &cfg.InlineMinSeverity, store.DefaultInlineMinSeverity) }},
			{"set.labels set.approved set.changes set.decision set.reReview set.reviewer", func() {
				fields := func() {
					labels := &cfg.Labels
					for _, item := range []struct {
						k string
						v *string
					}{
						{"set.approved", &labels.Approved},
						{"set.changes", &labels.ChangesRequested},
						{"set.decision", &labels.NeedsDecision},
						{"set.reReview", &labels.ReReview},
						{"set.reviewer", &labels.Reviewer},
					} {
						optText(a, item.k, a.T(item.k), "", item.v, "")
					}
				}
				if strings.TrimSpace(st.search) != "" {
					fields()
				} else {
					labelsOpen := bindSignal(a, &st.labels)
					ui.Collapsible(a.T("set.labels"), labelsOpen, fields).Style(fillW).OnChange(func() {
						st.labels = labelsOpen.Peek()
						a.bump()
					})
				}
			}},
		}},
		{id: "general", fields: []settingsField{
			{"set.uiLang", func() { a.uiLanguage() }},
			{"set.theme", func() {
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
		}, advanced: []settingsField{
			number("set.keep", &cfg.Logs.KeepDays, strconv.Itoa(store.DefaultLogKeepDays)),
			{"set.debug", func() {
				debugSig := bindSignal(a, &cfg.Logs.Debug)
				ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, 0), s.Align(s.Center)).Children(func() {
					cuiChoice.Toggle(a.T("set.debug"), debugSig).OnChange(func() {
						a.changeSetting(func() { cfg.Logs.Debug = debugSig.Peek() })
					})
				})
			}},
			number("set.debugRuns", &cfg.Logs.MaxDebugRuns, strconv.Itoa(store.DefaultMaxDebugLogRuns)),
			{"set.backend", func() {
				optChoice(a, a.T("set.backend"), "", &cfg.FS.Backend, a.choices("local", "git-tree", "layerfs"), "")
			}},
		}, customized: func() bool {
			return cfg.Logs.KeepDays != 0 || cfg.Logs.Debug || cfg.Logs.MaxDebugRuns != 0 || cfg.FS.Backend != ""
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
		a.settingInput(input, func() {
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
		"set.surveyFirst":      {"调查首次提醒轮次", "First survey reminder (turn)", "調査の初回通知ターン"},
		"set.surveySecond":     {"调查二次提醒轮次", "Second survey reminder (turn)", "調査の再通知ターン"},
		"set.surveyMax":        {"调查轮数上限", "Maximum survey turns", "調査の最大ターン数"},
		"set.surveyInvalid":    {"首次提醒须早于二次提醒，二次提醒须比上限至少早 3 轮。", "Set the first reminder before the second and the second at least 3 turns before the limit.", "初回通知は再通知より前に、再通知は上限の3ターン以上前に設定してください。"},
		"set.reviewerFirst":    {"方向审查首次提醒轮次", "First reviewer reminder (turn)", "方向別の初回通知ターン"},
		"set.reviewerInterval": {"方向审查提醒间隔（轮）", "Reviewer interval (turns)", "方向別の通知間隔（ターン）"},
		"set.reviewerInvalid":  {"首次提醒轮次和提醒间隔不能为负数。", "The first turn and interval must be nonnegative.", "初回通知と間隔には0以上の値を指定してください。"},
		"set.reviewDesc":       {"设置审查的深度、强度、输出语言和时限。留空使用默认值。", "Set review depth, intensity, language and time limit. Leave fields blank for defaults.", "レビューの深さ、強度、言語、制限時間を設定します。空欄では既定値を使います。"},
		"set.turnsHint":        {"调查受轮数上限约束；各审查方向独立计数，提醒后仍可使用工具且轮数不限。留空使用默认值。", "Survey stops at its turn limit; each reviewer gets recurring reminders with no turn limit. Leave fields blank for defaults.", "調査は最大ターン数で終了します。方向別レビューは定期的に通知し、ターン数を制限しません。空欄では既定値を使います。"},
		"set.scheduleDesc":     {"控制何时开始审查、同时运行多少任务，以及失败后如何重试。", "Choose when reviews start, how many run at once and when to retry.", "レビューの開始条件、同時実行数、再試行を設定します。"},

		"set.limitsDesc":    {"进度条显示服务当前用量和生效中的上限。", "Bars show current usage and active limits.", "バーは現在の使用量と適用中の上限を示します。"},
		"set.generalDesc":   {"语言、主题和通知只影响本机，修改后立即生效；高级中的日志与文件系统设置保存后生效。", "Language, theme and notifications apply immediately on this device. Advanced log and file system settings apply after saving.", "言語、テーマ、通知はこの端末にすぐ反映されます。詳細設定のログとファイルシステムは保存後に反映されます。"},
		"set.aboutDesc":     {"检查服务版本、查看日志或重新打开初始设置。", "Check the service version, open logs or run setup again.", "サービスのバージョン確認、ログの表示、初期設定の再開ができます。"},
		"set.search":        {"搜索设置", "Search settings", "設定を検索"},
		"set.noResults":     {"没有匹配的设置", "No matching settings", "該当する設定なし"},
		"set.review":        {"审查", "Review", "レビュー"},
		"set.schedule":      {"调度", "Scheduling", "スケジュール"},
		"set.limits":        {"额度", "Limits", "上限"},
		"set.models":        {"模型", "Models", "モデル"},
		"set.github":        {"GitHub 与发布", "GitHub", "GitHub"},
		"set.general":       {"通用", "General", "一般"},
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
		"set.defaultScope":  {"仅更改默认值，保留仓库和规则的单独设置。", "Changes the default and keeps repository and rule overrides.", "既定値のみ変更し、リポジトリやルールの個別設定は維持します。"},
		"set.stopAutoHelp":  {"立即关闭默认、仓库和规则中的所有自动发布。", "Immediately stop auto-publishing everywhere, including repository and rule overrides.", "既定値、リポジトリ、ルールの自動公開をすべて直ちに停止します。"},
		"set.autoHelp":      {"开启默认自动发布需确认。关闭后，未单独设置的 PR 只生成草稿。", "Enabling auto-publish by default requires confirmation. When off, reviews without overrides stay in drafts.", "既定の自動公開を有効にするには確認が必要です。オフにすると個別設定のないレビューは下書きになります。"},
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
