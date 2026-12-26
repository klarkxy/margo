package tray

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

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
}
type draggedRule int

func (a *App) editRule(i int) {
	e := &a.repos.rule
	e.index, e.rev, e.edit = i, a.cfg.revision, true
	e.draft = store.RouteConfig{Action: store.RouteActionReview}
	if i >= 0 {
		e.draft = store.CloneRouteConfig(a.cfg.work.Routes[i])
	}
}

func (a *App) editPerson(i int) {
	e := &a.repos.rule
	e.index, e.rev, e.person = i, a.cfg.revision, true
	e.user = store.PersonConfig{}
	if i >= 0 {
		e.user = a.cfg.work.People[i]
	}
}

func moveItem[T any](rows []T, from, to int) {
	if from < 0 || to < 0 || from >= len(rows) || to >= len(rows) || from == to {
		return
	}
	item := rows[from]
	if from < to {
		copy(rows[from:to], rows[from+1:to+1])
	} else {
		copy(rows[to+1:from+1], rows[to:from])
	}
	rows[to] = item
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

func (a *App) rulesView(c *ui.Context) {
	cfg := &a.cfg.work
	e := &a.repos.rule
	scrollPage(c, func() {
		sectionTitle(c, a.T("rule.ordered"), func() { infoTip(c, a.T("rule.orderHint")) })
		from, to, remove := -1, -1, -1
		for j, rule := range cfg.Routes {
			row := ui.Row(c.Key(j)).FillWidth().Gap(sp2).Padding(sp2, 0).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(pal(c).Divider)
			row.Children(func() {
				ui.Text(c, fmt.Sprintf("%02d", j+1)).TextColor(pal(c).Muted).Drag(draggedRule(j)).Padding(sp2).Tooltip(a.T("rule.move"))
				ui.Column(c).Grow(1).Gap(sp1).Children(func() {
					ui.Text(c, fallback(rule.Name, a.T("rule.unnamed"))).FontWeight(600).SingleLine()
					summary := a.ruleSummary(rule)
					muted(c, summary).MaxLines(2).Tooltip(summary)
				})
				if ui.Button(c, "↑").Label(a.T("rule.up")).Disabled(j == 0).Clicked() {
					from, to = j, j-1
				}
				if ui.Button(c, "↓").Label(a.T("rule.down")).Disabled(j == len(cfg.Routes)-1).Clicked() {
					from, to = j, j+1
				}
				if ui.Button(c, a.T("common.edit")).Clicked() {
					a.editRule(j)
				}
				if dangerButton(c, a.T("common.remove")).Clicked() {
					remove = j
				}
			})
			if _, yes := ui.DragOver[draggedRule](row); yes {
				row.Background(pal(c).AccentSoft)
			}
			if source, ok := ui.Drop[draggedRule](row); ok {
				from, to = int(source), j
			}
		}
		if remove >= 0 {
			cfg.Routes = slices.Delete(cfg.Routes, remove, remove+1)
		} else {
			moveItem(cfg.Routes, from, to)
		}
		if len(cfg.Routes) == 0 {
			muted(c, a.T("rule.noRules"))
		}
		sectionTitle(c, a.T("rule.people"), func() {
			ui.Spacer(c)
			if ui.Button(c, a.T("rule.addPerson")).Clicked() {
				a.editPerson(-1)
			}
		})
		remove = -1
		for j, p := range cfg.People {
			ui.Row(c.Key("person" + p.Login)).FillWidth().Gap(sp3).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "@"+p.Login).Grow(1)
				muted(c, p.Model+"  "+p.Effort)
				if ui.Button(c, a.T("common.edit")).Clicked() {
					a.editPerson(j)
				}
				if dangerButton(c, a.T("common.remove")).Clicked() {
					remove = j
				}
			})
		}
		if remove >= 0 {
			cfg.People = slices.Delete(cfg.People, remove, remove+1)
		}
		if len(cfg.People) == 0 {
			muted(c, a.T("rule.noPeople"))
		}
		sectionTitle(c, a.T("rule.test"), func() { infoTip(c, a.T("rule.testHint")) })
		ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
			if ui.TextInput(c, &e.ref).Placeholder(a.T("rule.ref")).Grow(1).Label(a.T("rule.ref")).Changed() {
				e.result = nil
				e.errorText = ""
			}
			if ui.TextInput(c, &e.author).Placeholder(a.T("rule.author")).Width(142).Label(a.T("rule.author")).Changed() {
				e.result = nil
				e.errorText = ""
			}
			if ui.PrimaryButton(c, a.T("rule.run")).Disabled(!a.snap.Online || !a.snap.Status.Workbench || a.isBusy("rule.test") || strings.TrimSpace(e.ref) == "").Clicked() {
				a.testRule()
			}
		})
		if e.errorText != "" {
			ui.Text(c, e.errorText).TextColor(pal(c).Danger).FillWidth().Selectable()
		}
		if len(e.result) > 0 && e.resultConfig != nil {
			if !reflect.DeepEqual(*e.resultConfig, cloneConfig(*cfg)) {
				muted(c, a.T("rule.changed"))
			} else {
				a.ruleResults(c, e.result)
			}
		}
	})
	if e.rev != a.cfg.revision {
		e.edit = false
		e.person = false
		e.showPreview = false
	}
	a.ruleDialogs(c)
}

func (a *App) ruleDialogs(c *ui.Context) {
	cfg := &a.cfg.work
	e := &a.repos.rule
	r := &e.draft
	a.formDialog(c.Key("edit-rule"), a.T("rule.edit"), &e.edit, func() {
		textField(c, "rule.name", a.T("rule.name"), &r.Name, "")
		a.tokensField(c, "rule.repos", &r.Repos, nil)
		a.tokensField(c, "rule.authors", &r.Authors, []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "NONE"})
		a.tokensField(c, "rule.who", &r.Who, []string{"me", "requested", "!me", "!requested"})
		fieldRow(c, a.T("rule.action"), a.T("rule.orderHint"), func() {
			selectChoice(c, a.T("rule.action"), &r.Action, []choice{{store.RouteActionReview, a.ruleAction("review")}, {store.RouteActionSkip, a.ruleAction("skip")}, {"", a.ruleAction("")}})
		})
		a.modelField(c, "rule.model", a.T("field.model"), &r.Model, cfg.Model)
		effortField(c, a, &r.Effort, cfg.Effort)
		intensityField(c, a, &r.Intensity, cfg.Intensity)
		planField(c, a, &r.Plan, cfg.Plan)
		optText(c, a, "rule.timeout", a.T("field.timeout"), a.T("field.duration"), &r.Timeout, cfg.Timeout)
		optBool(c, a, a.T("field.auto"), "", &r.AutoPost, cfg.Watch.AutoPost)
		if err := store.ValidateRoutes([]store.RouteConfig{*r}, cfg.Pools); err != nil {
			ui.Text(c, err.Error()).TextColor(pal(c).Danger).FillWidth()
		}
	}, a.T("common.done"), func() bool { return store.ValidateRoutes([]store.RouteConfig{*r}, cfg.Pools) == nil }, func() {
		rule := store.CloneRouteConfig(*r)
		if e.index < 0 {
			cfg.Routes = append(cfg.Routes, rule)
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
	a.formDialog(c.Key("edit-person"), a.T("rule.people"), &e.person, func() {
		textField(c, "person.login", a.T("rule.author"), &e.user.Login, "GitHub")
		a.modelField(c, "person.model", a.T("field.model"), &e.user.Model, cfg.Model)
		effortField(c, a, &e.user.Effort, cfg.Effort)
		if !okPerson() && e.user.Login != "" {
			ui.Text(c, a.T("rule.invalid")).TextColor(pal(c).Danger)
		}
	}, a.T("common.done"), okPerson, func() {
		if e.index < 0 {
			cfg.People = append(cfg.People, e.user)
		} else if e.index < len(cfg.People) {
			cfg.People[e.index] = e.user
		}
	})
	ui.Modal(c.Key("rule-preview"), &e.showPreview, func() {
		_, h := c.Size()
		ui.Column(c).Width(550).Gap(sp3).Children(func() {
			ui.Text(c, a.T("rule.preview")).FontSize(fsSection).Bold()
			ui.Scroll(c).FillWidth().MaxHeight(h - 220).Children(func() {
				ui.Column(c).FillWidth().Gap(sp2).Children(func() {
					p := e.preview
					for _, hit := range p.RuleHits {
						ui.Text(c, a.Tf("rule.hits", hit.Index+1, hit.Name, hit.OpenPRs, hit.UnknownPRs)).FillWidth()
					}
					muted(c, a.Tf("rule.unmatched", p.UnmatchedOpenPRs, p.UnknownOpenPRs))
					if !p.UnknownCountsKnown {
						ui.Text(c, a.T("cfg.incomplete")).TextColor(pal(c).Warning)
					}
					for _, r := range p.RepoHits {
						muted(c, a.Tf("rule.repoHit", r.Name, r.ReviewPRs, r.SkipPRs, r.UnknownPRs)).FillWidth()
					}
				})
			})
			if ui.Button(c, a.T("common.close")).Clicked() {
				e.showPreview = false
			}
		})
	})
}

func (a *App) previewRules() {
	cfg, rev := cloneConfig(a.cfg.work), a.cfg.revision
	var p api.WatchPreview
	a.query("rule.preview", func(ctx context.Context) error {
		var err error
		p, err = a.client.PreviewWatch(ctx, cfg, rev)
		return err
	}, func(err error) {
		if err != nil {
			a.toast(a.configErrorText(err))
			return
		}
		if rev != a.cfg.revision || !reflect.DeepEqual(cfg, cloneConfig(a.cfg.work)) {
			a.toast(a.T("rule.changed"))
			return
		}
		e := &a.repos.rule
		e.showPreview, e.preview, e.rev = true, p, rev
	})
}

func (a *App) testRule() {
	e := &a.repos.rule
	in := api.RuleTest{Ref: e.ref, Author: e.author, Config: cloneConfig(a.cfg.work)}
	var results []store.EffectiveSetting
	e.result, e.errorText = nil, ""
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

func (a *App) ruleResults(c *ui.Context, settings []store.EffectiveSetting) {
	for _, key := range []string{"review.rule", "review.decision", "review.auto_post", "model", "effort", "intensity", "plan", "timeout", "idle_timeout", "max_lines", "language", "inline_min_severity"} {
		for _, s := range settings {
			if key != s.Key {
				continue
			}
			ui.Row(c.Key(s.Key)).FillWidth().Gap(sp2).Padding(sp1, 0).AlignItems(ui.Center).Children(func() {
				ui.Text(c, s.Key).Width(158)
				ui.Text(c, fallback(s.Value, "—")).Selectable().Grow(1)
				muted(c, s.Source).Selectable().MaxWidth(230)
				if s.Note != "" {
					infoTip(c, s.Note)
				}
			})
		}
	}
}

func init() {
	register(map[string]msg{
		"rule.ordered":   {"审查规则", "Review rules", "レビュールール"},
		"rule.orderHint": {"从上到下匹配。仅覆盖配置的规则继续匹配，首个审查或跳过动作决定结果。", "Rules run in order. Overrides continue matching until the first review or skip decision.", "上から順に適用し、設定の上書き後も最初のレビューまたはスキップまで照合します。"},
		"rule.any":       {"任意 PR", "Any PR", "すべての PR"},
		"rule.move":      {"拖动调整顺序", "Drag to reorder", "ドラッグして並べ替え"},
		"rule.up":        {"上移", "Move up", "上へ"},
		"rule.down":      {"下移", "Move down", "下へ"},
		"rule.unnamed":   {"未命名规则", "Unnamed rule", "無名のルール"},
		"rule.noRules":   {"没有审查规则", "No review rules", "ルールなし"},
		"rule.people":    {"人员", "People", "ユーザー"},
		"rule.addPerson": {"添加人员", "Add person", "ユーザー追加"},
		"rule.noPeople":  {"暂无个人覆盖配置", "No individual overrides", "ユーザー設定なし"},
		"rule.author":    {"作者账号", "Author login", "作成者"},
		"rule.test":      {"测试规则", "Test rules", "ルールのテスト"},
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
