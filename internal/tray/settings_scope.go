package tray

import (
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func settingsGroup(id string) string {
	switch id {
	case "defaultModel", "review", "schedule", "post":
		return "scope.review"
	case "models", "limits":
		return "scope.resources"
	default:
		return "scope.system"
	}
}

type scopeOverride struct {
	label, target string
	index         int
}

// Count explicit overrides, including ones equal to today's global default.
// A rule can match many repositories, so these are not counts of affected PRs.
func (a *App) overridesFor(post bool) []scopeOverride {
	cfg := a.cfg.work
	var rows []scopeOverride
	add := func(name, model string, auto *bool) {
		if post && auto != nil || !post && model != "" {
			rows = append(rows, scopeOverride{label: name, target: name})
		}
	}
	for _, o := range cfg.Owners {
		add(o.Name, o.Model, o.AutoPost)
	}
	for _, r := range cfg.Repos {
		add(r.Name, r.Model, r.AutoPost)
	}
	if !post {
		for i, p := range cfg.People {
			if p.Model != "" {
				rows = append(rows, scopeOverride{"@" + p.Login, "@authors", i})
			}
		}
	}
	for i, r := range cfg.Routes {
		if post && r.AutoPost != nil || !post && r.Model != "" {
			rows = append(rows, scopeOverride{a.Tf("scope.rule", i+1, r.Name), "@rules", i})
		}
	}
	return rows
}

func (a *App) scopeOverrides(post bool) {
	rows := ui.NewMemoFunc(func() []scopeOverride {
		a.watch()
		return a.overridesFor(post)
	}, slices.Equal)
	ui.Dynamic(func() {
		items := rows.Get()
		if len(items) == 0 {
			return
		}
		open := ui.NewSignal(false)
		ui.Column().Style(fillW, s.Align(s.Start)).Children(func() {
			ghostButton(a.Tf("scope.exceptions", len(items)), func() { open.Set(!open.Peek()) })
			ui.Show(open.Get, func() {
				ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp1)).Children(func() {
					for _, item := range items {
						ghostButton(item.label, func() {
							switch item.target {
							case "@authors":
								a.jumpRules(rulesAuthors)
								a.editPerson(item.index)
							case "@rules":
								a.jumpRules(rulesList)
								a.editRule(item.index)
							default:
								key := "model"
								if post {
									key = "review.auto_post"
								}
								a.openScopeSource(item.target, key)
							}
						})
					}
				})
			})
		})
	})
}

func init() {
	register(map[string]msg{
		"scope.global":        {"全局设置", "Global settings", "全体設定"},
		"scope.hint":          {"审查默认值适用于所有仓库。用户或组织、仓库、PR 作者和规则的单独设置优先。", "Defaults apply to all repositories. Owner, repository, author and rule overrides take precedence.", "全リポジトリに適用されます。所有者、リポジトリ、作成者、ルールの個別設定が優先されます。"},
		"scope.manage":        {"管理用户、组织和仓库", "Manage repositories", "所有者とリポジトリを管理"},
		"scope.review":        {"审查默认值", "Review defaults", "レビューの既定値"},
		"scope.resources":     {"共享资源", "Shared resources", "共有リソース"},
		"scope.system":        {"系统", "System", "システム"},
		"scope.providers":     {"模型与服务商", "Models and providers", "モデルとプロバイダー"},
		"scope.providerCount": {"%d 个服务商  ·  %d 个模型池", "Providers %d  ·  Pools %d", "プロバイダー %d 件  ·  プール %d 件"},
		"scope.exceptions":    {"查看 %d 项单独设置", "View overrides (%d)", "個別設定を表示（%d 件）"},
		"scope.rule":          {"规则 %d  %s", "Rule %d  %s", "ルール %d  %s"},
	})
}
