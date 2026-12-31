package tray

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type ruleEditor struct {
	edit, person, showPreview bool
	index                     int
	draft                     store.RouteConfig
	user                      store.PersonConfig
	ref, author, rev          string
	result                    []store.EffectiveSetting
	resultConfig              *store.Config
	errorText                 string
	preview                   api.WatchPreview
	previewSeq                uint64
}
type draggedRule int

func (a *App) editRule(i int) {
	e := &a.repos.rule
	e.index, e.rev, e.edit = i, a.cfg.revision, true
	e.draft = store.RouteConfig{Action: store.RouteActionReview}
	if i >= 0 {
		e.draft = store.CloneRouteConfig(a.cfg.work.Routes[i])
	}
	a.bump()
}

func (a *App) editPerson(i int) {
	e := &a.repos.rule
	e.index, e.rev, e.person = i, a.cfg.revision, true
	e.user = store.PersonConfig{}
	if i >= 0 {
		e.user = a.cfg.work.People[i]
	}
	a.bump()
}

func (a *App) ruleAction(action string) string {
	if action == "" {
		return a.T("rule.pass")
	}
	return a.T("rule." + action)
}

func (a *App) ruleSummary(r store.RouteConfig) string {
	conditions := slices.Concat(r.Repos, r.Authors, r.Who)
	if len(conditions) == 0 {
		conditions = []string{a.T("rule.any")}
	}
	outcome := []string{a.ruleAction(r.Action)}
	if r.Model != "" {
		outcome = append(outcome, r.Model)
	}
	if r.AutoPost != nil {
		label := a.T("common.off")
		if *r.AutoPost {
			label = a.T("common.on")
		}
		outcome = append(outcome, a.T("field.auto")+" "+label)
	}
	return strings.Join(conditions, ", ") + "  →  " + strings.Join(outcome, " · ")
}

func (a *App) rulesView() {
	cfg := &a.cfg.work
	e := &a.repos.rule

	refSig := bindSignal(a, &e.ref)
	authorSig := bindSignal(a, &e.author)

	scrollPage(func() {
		a.examplePicker()
		sectionTitle(a.T("rule.manual"), nil)
		muted(a.T("rule.testHint")).Style(fillW)
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
			ui.TextInput(refSig).Placeholder(a.T("rule.ref")).Label(a.T("rule.ref")).Style(grow1).OnChange(func() {
				e.ref = refSig.Peek()
				e.result = nil
				e.errorText = ""
				a.bump()
			})
			ui.TextInput(authorSig).Placeholder(a.T("rule.author")).Label(a.T("rule.author")).Style(s.Width(142)).OnChange(func() {
				e.author = authorSig.Peek()
				e.result = nil
				e.errorText = ""
				a.bump()
			})
			primaryButton(a.T("rule.run"), func() {
				a.testRule()
			}).Disabled(func() bool {
				a.watch()
				return !a.snap.Online || !a.snap.Status.Workbench || a.isBusy("rule.test") || strings.TrimSpace(e.ref) == ""
			})
		})

		ui.Show(func() bool { a.watch(); return e.errorText != "" }, func() {
			ui.Text(func() string { a.watch(); return e.errorText }).
				Style(s.TextColor(colDangerInk), fillW).Selectable()
		})
		ui.Show(func() bool { a.watch(); return len(e.result) > 0 && e.resultConfig != nil }, func() {
			ui.Dynamic(func() {
				a.watch()
				if len(e.result) == 0 || e.resultConfig == nil {
					return
				}
				if !reflect.DeepEqual(*e.resultConfig, cloneConfig(*cfg)) {
					muted(a.T("rule.changed"))
				} else {
					a.ruleResults(e.result, e.ref, nil)
				}
			})
		})
	})
}

func (a *App) orderedRules() {
	cfg := &a.cfg.work
	ui.Dynamic(func() {
		a.watch()
		if len(cfg.Routes) == 0 {
			muted(a.T("rule.noRules"))
			return
		}
		ui.Column().Style(fillW).Children(func() {
			for j, rule := range cfg.Routes {
				idx := j
				cur := rule
				dragOver := ui.NewSignal(false)
				row := ui.Row().Key(idx).Style(
					fillW, s.Gap(sp2), s.Padding(sp2, 0), s.Align(s.Center),
					s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
					s.When(dragOver, s.Background(colAccentSoft)),
				)
				row.OnDragOver(func(_ draggedRule, over bool) {
					dragOver.Set(over)
				}).OnDrop(func(source draggedRule, _ ui.Point) {
					dragOver.Set(false)
					a.changeSetting(func() { moveItem(cfg.Routes, int(source), idx) })
				}).Children(func() {
					ui.Text(fmt.Sprintf("%02d", idx+1)).
						Style(s.TextColor(s.Palette.TextMuted), s.Padding(sp2), s.Cursor(s.CursorGrab)).
						Drag(draggedRule(idx)).Tooltip(a.T("rule.move"))
					ui.Column().Style(grow1, s.Gap(sp1)).Children(func() {
						ui.Text(fallback(cur.Name, a.T("rule.unnamed"))).Style(s.FontWeight(s.Semibold), s.SingleLine(true))
						summary := a.ruleSummary(cur)
						muted(summary).Style(s.MaxLines(2)).Tooltip(summary)
						if previous := shadowedAction(cfg.Routes, idx); previous >= 0 {
							ui.Text(a.Tf("insight.masked", previous+1)).Style(fillW, s.TextColor(s.Palette.Warning), s.FontSize(fsSmall))
						}
					})
					if len(cfg.Routes) > 1 {
						plainIcon(a.T("rule.up"), "chevron-up", func() {
							a.changeSetting(func() { moveItem(cfg.Routes, idx, idx-1) })
						}).Disabled(idx == 0)
						plainIcon(a.T("rule.down"), "chevron-down", func() {
							a.changeSetting(func() { moveItem(cfg.Routes, idx, idx+1) })
						}).Disabled(idx == len(cfg.Routes)-1)
					}
					actionButton(a.T("common.edit"), func() {
						a.editRule(idx)
					})
					dangerButton(a.T("common.remove"), func() {
						if idx < len(cfg.Routes) {
							a.changeSetting(func() {
								cfg.Routes = slices.Delete(cfg.Routes, idx, idx+1)
							})
						}
					})
				})
			}
		})
	})

}
func (a *App) peopleEditor() {
	cfg := &a.cfg.work
	sectionTitle(a.T("rule.people"), func() {
		ui.Spacer()
		actionButton(a.T("rule.addPerson"), func() {
			a.editPerson(-1)
		})
	})
	ui.Dynamic(func() {
		a.watch()
		if len(cfg.People) == 0 {
			muted(a.T("rule.noPeople"))
			return
		}
		ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
			for j, p := range cfg.People {
				idx := j
				person := p
				ui.Row().Key("person"+person.Login).Style(fillW, s.Gap(sp3), s.Align(s.Center)).Children(func() {
					ui.Text("@" + person.Login).Style(grow1)
					effort := a.settingValue(store.EffectiveSetting{Key: "effort", Value: person.Effort})
					if person.Effort == "" {
						effort = a.T("rule.inherit")
					}
					muted(a.T("field.model")+" · "+fallback(person.Model, a.T("rule.inherit"))).Style(s.MaxWidth(200), s.SingleLine(true)).Tooltip(person.Model)
					muted(a.T("field.effort") + " · " + effort)
					actionButton(a.T("common.edit"), func() {
						a.editPerson(idx)
					})
					dangerButton(a.T("common.remove"), func() {
						if idx < len(cfg.People) {
							a.changeSetting(func() {
								cfg.People = slices.Delete(cfg.People, idx, idx+1)
							})
						}
					})
				})
			}
		})
	})

}

func (a *App) ruleChoice(key string, value *string, values ...string) {
	fieldRow(a.T(key), "", func() {
		options := append([]choice{{"", a.T("rule.inherit")}}, a.choices(values...)...)
		selectChoice(a, a.T(key), value, options)
	})
}

func (a *App) ruleDialogs() {
	cfg := &a.cfg.work
	e := &a.repos.rule
	r := &e.draft

	ui.Watch(func() bool {
		a.watch()
		return (e.edit || e.person) && e.rev != a.cfg.revision
	}, func(stale, _ bool) {
		if stale {
			e.edit = false
			e.person = false
			a.bump()
		}
	})

	a.formDialog(a.T("rule.edit"), &e.edit, func() {
		textField(a, "rule.name", a.T("rule.name"), &r.Name, "")
		a.tokensField("rule.repos", &r.Repos, nil)
		a.tokensField("rule.authors", &r.Authors, []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "NONE"})
		a.tokensField("rule.who", &r.Who, []string{"me", "requested", "!me", "!requested"})
		fieldRow(a.T("rule.action"), a.T("rule.orderHint"), func() {
			selectChoice(a, a.T("rule.action"), &r.Action, []choice{
				{store.RouteActionReview, a.ruleAction("review")},
				{store.RouteActionSkip, a.ruleAction("skip")},
				{"", a.ruleAction("")},
			})
			ui.Show(func() bool {
				a.watch()
				return len(r.Repos)+len(r.Authors)+len(r.Who) == 0
			}, func() { muted(a.T("rule.matchesRest")) })
		})
		optBoolLabel(a, a.T("field.auto"), a.T("rule.postHint"), &r.AutoPost, a.T("rule.inherit"))
		a.modelField("rule.model", a.T("field.model"), &r.Model, "")
		a.ruleChoice("field.effort", &r.Effort, "low", "medium", "high")
		a.ruleChoice("field.intensity", &r.Intensity, "light", "medium", "heavy")
		a.ruleChoice("field.plan", &r.Plan, "survey", "groups")
		optText(a, "rule.timeout", a.T("field.timeout"), a.T("field.timeoutHelp"), &r.Timeout, "")
		ruleErr := ui.NewMemo(func() string {
			a.watch()
			if err := store.ValidateRoutes([]store.RouteConfig{*r}, cfg.Pools); err != nil {
				return err.Error()
			}
			return ""
		})
		ui.Show(func() bool { return ruleErr.Get() != "" }, func() {
			ui.Text(ruleErr).Style(s.TextColor(colDangerInk), fillW)
		})
	}, a.T("common.done"), func() bool { return store.ValidateRoutes([]store.RouteConfig{*r}, cfg.Pools) == nil }, func() {
		rule := store.CloneRouteConfig(*r)
		if e.index < 0 {
			pos := len(cfg.Routes)
			if pos > 0 && (store.IsReviewDefault(cfg.Routes[pos-1]) || store.IsMigratedLegacyFallbackRule(cfg.Routes[pos-1])) {
				pos--
			}
			cfg.Routes = slices.Insert(cfg.Routes, pos, rule)
		} else if e.index < len(cfg.Routes) {
			cfg.Routes[e.index] = rule
		}
	})

	okPerson := func() bool {
		if !store.ValidOwner(e.user.Login) {
			return false
		}
		for i, v := range cfg.People {
			if i != e.index && strings.EqualFold(v.Login, e.user.Login) {
				return false
			}
		}
		return true
	}
	a.formDialog(a.T("rule.people"), &e.person, func() {
		textField(a, "person.login", a.T("rule.author"), &e.user.Login, "GitHub")
		a.modelField("person.model", a.T("field.model"), &e.user.Model, "")
		a.ruleChoice("field.effort", &e.user.Effort, "low", "medium", "high")
		ui.Show(func() bool {
			a.watch()
			return !okPerson() && e.user.Login != ""
		}, func() {
			ui.Text(a.T("rule.invalid")).Style(s.TextColor(colDangerInk))
		})
	}, a.T("common.done"), okPerson, func() {
		if e.index < 0 {
			cfg.People = append(cfg.People, e.user)
		} else if e.index < len(cfg.People) {
			cfg.People[e.index] = e.user
		}
	})

	a.rulePreviewDialog()
	ui.OnCleanup(func() {
		e.previewSeq++
		e.showPreview = false
	})
}

func (a *App) rulePreviewDialog() {
	e := &a.repos.rule
	ui.Watch(func() bool { a.watch(); return e.showPreview && e.rev != a.cfg.revision }, func(stale, _ bool) {
		if stale {
			e.showPreview = false
			a.bump()
		}
	})
	previewOpen := bindSignal(a, &e.showPreview)
	ui.Watch(previewOpen.Get, func(v, prev bool) {
		if !v && prev && e.showPreview {
			e.showPreview = false
			a.bump()
		}
	})
	size := ui.Current().Size()
	ui.Dialog(previewOpen, func(panel ui.Element) {
		panel.Style(
			s.MaxWidth(600),
			s.Width(func() s.Length { return s.Px(min(590, max(320, size.Get().Width-50))) }),
		)
		ui.Dynamic(func() {
			a.watch()
			p := e.preview
			ui.Column().Style(fillW, s.Gap(sp3)).Children(func() {
				ui.Text(a.T("rule.preview")).Style(s.FontSize(fsSection), s.FontWeight(s.Bold))
				layout.ScrollArea(func() {
					ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
						for _, hit := range p.RuleHits {
							ui.Text(a.Tf("rule.hits", hit.Index+1, hit.Name, hit.OpenPRs, hit.UnknownPRs)).Style(fillW)
						}
						muted(a.Tf("rule.unmatched", p.UnmatchedOpenPRs, p.UnknownOpenPRs))
						if !p.UnknownCountsKnown {
							ui.Text(a.T("cfg.incomplete")).Style(s.TextColor(s.Palette.Warning))
						}
						for _, rh := range p.RepoHits {
							muted(a.Tf("rule.repoHit", rh.Name, rh.ReviewPRs, rh.SkipPRs, rh.UnknownPRs)).Style(fillW)
						}
					})
				}).Style(fillW, s.MaxHeight(func() s.Length { return s.Px(max(180, size.Get().Height-220)) }))
				ui.Row().Style(fillW, s.Justify(s.End)).Children(func() {
					actionButton(a.T("common.close"), func() {
						e.showPreview = false
						a.bump()
					})
				})
			})
		})
	})
}

func (a *App) previewRules() {
	e := &a.repos.rule
	cfg, rev := cloneConfig(a.cfg.work), a.cfg.revision
	e.previewSeq++
	seq := e.previewSeq
	originPage, originTab := Page(a.page), a.rulesTab
	var p api.WatchPreview
	a.query("rule.preview", func(ctx context.Context) error {
		var err error
		p, err = a.client.PreviewWatch(ctx, cfg, rev)
		return err
	}, func(err error) {
		if e.previewSeq != seq || Page(a.page) != originPage || a.rulesTab != originTab {
			return
		}
		if err != nil {
			a.toast(a.configErrorText(err))
			return
		}
		if rev != a.cfg.revision || !reflect.DeepEqual(cfg, cloneConfig(a.cfg.work)) {
			a.toast(a.T("rule.changed"))
			return
		}
		e.showPreview, e.preview, e.rev = true, p, rev
	})
}

func (a *App) testRule() {
	e := &a.repos.rule
	in := api.RuleTest{Ref: e.ref, Author: e.author, Config: cloneConfig(a.cfg.work)}
	var results []store.EffectiveSetting
	e.result, e.errorText = nil, ""
	a.bump()
	a.query("rule.test", func(ctx context.Context) error {
		var err error
		results, err = a.client.TestRules(ctx, in)
		return err
	}, func(err error) {
		if e.ref != in.Ref || e.author != in.Author {
			return
		}
		if err != nil {
			e.errorText = a.configErrorText(err)
			return
		}
		e.result, e.resultConfig = results, &in.Config
	})
}

func (a *App) ruleResults(settings []store.EffectiveSetting, ref string, t *reviewTrial) {
	ui.Column().Style(fillW).Children(func() {
		for _, key := range []string{"review.rule", "review.decision", "review.auto_post", "model", "timeout", "watch.job_timeout", "effort", "intensity", "plan", "idle_timeout", "max_lines", "language", "inline_min_severity", "repo.auto_review", "repo.watch_mode", "owner.include_forks", "repo.tokens_per_day", "owner.tokens_per_day"} {
			for _, st := range settings {
				if key != st.Key {
					continue
				}
				cur := st
				ui.Row().Key(cur.Key).Style(fillW, s.Gap(sp2), s.Padding(sp1, 0), s.Align(s.Center)).Children(func() {
					ui.Text(a.settingName(cur.Key)).Style(s.Width(150), s.NoShrink(true)).Tooltip(cur.Key)
					ui.Text(a.settingValue(cur)).Style(grow1).Selectable()
					a.sourceLink(cur, ref, t)
					if cur.Note != "" {
						infoTip(cur.Note)
					}
				})
			}
		}
	})
}

func init() {
	register(map[string]msg{
		"rule.ordered":   {"审查规则", "Review rules", "レビュールール"},
		"rule.orderHint": {"从上到下匹配。仅覆盖配置的规则继续匹配，首个审查或跳过动作决定结果。", "Rules run in order. Overrides continue matching until the first review or skip decision.", "上から順に適用し、設定の上書き後も最初のレビューまたはスキップまで照合します。"},
		"rule.any":       {"任意 PR", "Any PR", "すべての PR"},

		"rule.matchesRest": {"未设置匹配条件（匹配任意 PR）", "No match conditions (matches any PR)", "一致条件なし（すべての PR に一致）"},
		"rule.inherit":     {"不覆盖", "No override", "上書きしない"},
		"rule.postHint":    {"优先使用匹配规则中最先指定的值，再看仓库、所属用户或组织及全局设置。可用 PR 试算查看结果。", "The first matching rule that sets this value takes precedence, followed by repository, owner and global settings. Check a PR to see the result.", "一致したルールで最初に指定された値、リポジトリ設定、所有者設定、全体設定の順で決まります。PR で結果を確認できます。"},

		"rule.move":      {"拖动调整顺序", "Drag to reorder", "ドラッグして並べ替え"},
		"rule.up":        {"上移", "Move up", "上へ"},
		"rule.down":      {"下移", "Move down", "下へ"},
		"rule.unnamed":   {"未命名规则", "Unnamed rule", "無名のルール"},
		"rule.noRules":   {"没有审查规则", "No review rules", "ルールなし"},
		"rule.people":    {"PR 作者", "PR authors", "PR 作成者"},
		"rule.addPerson": {"添加作者", "Add author", "作成者を追加"},
		"rule.noPeople":  {"尚未为 PR 作者单独设置模型或推理强度", "No author-specific model or reasoning effort yet", "PR 作成者別のモデルや推論強度は未設定です"},
		"rule.author":    {"作者账号", "Author login", "作成者"},
		"rule.test":      {"规则试算", "Test rules", "ルールの試算"},
		"rule.testHint":  {"使用当前草稿试算，不会触发审查。仅能从已发现的 PR 读取作者。", "Tests this draft without starting a review. Only known PRs supply an author.", "下書きのルールを確認します。既知の PR では作成者を自動取得します。"},
		"rule.ref":       {"PR 链接或 owner/repo", "PR URL or owner/repo", "PR URL または owner/repo"},
		"rule.run":       {"测试", "Test", "テスト"},
		"rule.changed":   {"配置已变化，请重新测试", "Settings changed. Run the test again.", "設定が変わりました。もう一度テストしてください。"},
		"rule.add":       {"添加规则", "Add rule", "ルール追加"},
		"rule.edit":      {"编辑规则", "Edit rule", "ルール編集"},
		"rule.name":      {"规则名", "Rule name", "ルール名"},
		"rule.repos":     {"仓库匹配模式", "Repository patterns", "リポジトリパターン"},
		"rule.authors":   {"作者或关联角色", "Authors or roles", "作成者または役割"},
		"rule.who":       {"审查关系", "Review relationship", "レビュー関係"},
		"rule.action":    {"动作", "Action", "動作"},
		"rule.pass":      {"仅覆盖配置", "Override only", "設定のみ上書き"},
		"rule.review":    {"审查", "Review", "レビュー"},
		"rule.skip":      {"跳过", "Skip", "スキップ"},
		"rule.invalid":   {"账号无效或已存在", "Invalid or duplicate account", "無効または重複したアカウント"},
		"rule.preview":   {"预览影响", "Preview impact", "影響を確認"},
		"rule.hits":      {"#%d %s   匹配 %d，未知 %d", "#%d %s   %d matches, %d unknown", "#%d %s   一致 %d、不明 %d"},
		"rule.unmatched": {"未匹配 %d，结果未知 %d", "Unmatched %d, unknown %d", "未一致 %d、不明 %d"},
		"rule.repoHit":   {"%s   审查 %d，跳过 %d，未知 %d", "%s   Review %d, skip %d, unknown %d", "%s   レビュー %d、スキップ %d、不明 %d"},
	})
}
