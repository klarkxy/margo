package tray

import (
	"slices"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type rulesTab int

const (
	rulesList rulesTab = iota
	rulesAuthors
	rulesTrial
)

func (a *App) jumpRules(tab rulesTab) {
	a.leaveSetup()
	a.rulesTab = tab
	a.navigate(PageRules)
}

func (a *App) rulesPage() {
	pageHeader(a.T("nav.rules"), func() {})
	ui.Show(func() bool { a.watch(); return a.cfg.loaded }, func() {
		labels := []string{a.T("rule.list"), a.T("rule.people"), a.T("rule.test")}
		tab := bindValue(a, func() string { return labels[a.rulesTab] })
		ui.Row().Style(fillW, s.Padding(0, sp5, sp3, sp5-sp3)).Children(func() {
			navigation.UnderlineTabs(a.T("nav.rules"), labels, tab).OnChange(func() {
				if i := slices.Index(labels, tab.Peek()); i >= 0 {
					a.rulesTab = rulesTab(i)
					a.bump()
				}
			})
		})
		ui.DynamicOn(func() rulesTab { a.watch(); return a.rulesTab }, func(current rulesTab) {
			switch current {
			case rulesAuthors:
				scrollPage(func() {
					muted(a.T("rule.authorScope")).Style(fillW)
					a.peopleEditor()
				})
			case rulesTrial:
				a.rulesView()
			default:
				scrollPage(func() {
					a.reviewDefaultPicker()
					muted(a.T("rule.orderHint")).Style(fillW)
					a.settingsRules()
				})
			}
		})
		a.ruleDialogs()
	}, func() { emptyState(a.T("nav.rules"), a.T("common.loading")) })
}

// Keep a single persisted rule list. Selecting a preset only replaces a
// recognized fallback, never a custom rule or a migrated author restriction.
func (a *App) reviewDefaultPicker() {
	cfg := &a.cfg.work
	labels := []string{a.T("rule.noneDefault"), a.T("overview.mine"), a.T("rule.invitedDefault"), a.T("overview.all")}
	current := bindValue(a, func() string {
		n := len(cfg.Routes)
		if n == 0 || !store.IsReviewDefault(cfg.Routes[n-1]) {
			return labels[0]
		}
		who := cfg.Routes[n-1].Who
		if len(who) == 0 {
			return labels[3]
		}
		if who[0] == store.RouteWhoMe {
			return labels[1]
		}
		return labels[2]
	})
	fieldRow(a.T("rule.defaults"), a.T("rule.defaultHint"), func() {
		cuiChoice.Dropdown(a.T("rule.defaults"), labels, current).Style(grow1, s.MaxWidth(360)).
			Disabled(func() bool { a.watch(); return !a.configReady() || cfg.Watch.Who != "" || cfg.Watch.Authors != nil }).
			OnChange(func() {
				i := slices.Index(labels, current.Peek())
				if i < 0 {
					return
				}
				a.changeSetting(func() {
					if n := len(cfg.Routes); n > 0 && store.IsReviewDefault(cfg.Routes[n-1]) {
						cfg.Routes = cfg.Routes[:n-1]
					}
					if i == 0 {
						return
					}
					r := store.DefaultRoutes()[0]
					if i == 2 {
						r.Who = []string{store.RouteWhoRequested}
					}
					if i == 3 {
						r.Who = nil
					}
					cfg.Routes = append(cfg.Routes, r)
				})
			})
	})
}

func init() {
	register(map[string]msg{
		"rule.defaults":       {"默认审查范围", "Default review scope", "既定のレビュー対象"},
		"rule.defaultHint":    {"匹配的规则优先，其次是仓库、用户或组织的自动审查设置，最后使用此默认范围。", "Matching rules take priority, followed by repository and owner auto-review settings, then this default.", "一致するルール、リポジトリ、所有者の自動レビュー設定の順に優先し、最後にこの既定値を使います。"},
		"rule.noneDefault":    {"仅按单独设置和规则审查", "Only overrides and explicit rules", "個別設定と明示的なルールのみ"},
		"rule.invitedDefault": {"仅审查邀请我的 PR", "Only PRs requesting my review", "自分にレビュー依頼がある PR のみ"},
		"nav.rules":           {"审查规则", "Review rules", "レビュールール"},
		"rule.list":           {"规则列表", "Rules", "ルール一覧"},
		"rule.manual":         {"指定仓库或 PR 试算", "Test a repository or PR", "リポジトリまたは PR を指定"},
		"rule.authorScope":    {"以下设置适用于这些作者在所有受监控仓库中提交的 PR。规则、仓库及所属用户或组织的设置优先。", "These settings apply to PRs by each author across monitored repositories. Rules, repositories and repository owners take precedence.", "監視中の全リポジトリで各作成者の PR に適用されます。ルール、リポジトリ、所有者の設定が優先されます。"},
		"rule.ownerSource":    {"用户或组织 · %s", "Owner · %s", "所有者 · %s"},
		"rule.globalDefault":  {"全局默认值", "Global default", "全体の既定値"},
		"rule.ownerBudget":    {"用户或组织每日额度", "Owner daily budget", "所有者の日次上限"},
	})
}
