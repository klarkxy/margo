package tray

import (
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type setupPage struct {
	hidden, force, started bool
	skip                   [2]bool
}

func (a *App) modelReady() bool {
	cfg := a.cfg.base
	if cfg.Model == "" || !a.snap.ProvidersLoaded {
		return false
	}
	selections := []string{cfg.Model}
	if name, ok := store.ParsePoolRef(cfg.Model); ok {
		pool, _, found := store.LookupPool(cfg.Pools, name)
		if !found {
			return false
		}
		selections = pool.Models
	}
	for _, sel := range selections {
		name, _, err := store.ParseModelSelection(sel)
		if err != nil {
			continue
		}
		for j, p := range a.snap.Providers {
			if name != "" && name != p.Name && !(len(a.snap.Providers) == 1 && p.Name == "") {
				continue
			}
			if name == "" && j > 0 {
				continue
			}
			if p.KeySource != "" && p.KeySource != "none" {
				return true
			}
		}
	}
	return false
}

func (a *App) setupSteps() [2]bool {
	auth := a.snap.Auth
	connected := a.snap.AuthLoaded && auth.IdentityError == "" && (auth.VerifiedLogin != "" || auth.ActiveUser != "")
	return [2]bool{connected, a.modelReady()}
}

func (a *App) setupNeeded() bool {
	if !a.snap.Online || !a.cfg.loaded {
		return false
	}
	s := &a.setup
	if s.force {
		return true
	}
	if s.hidden || !a.snap.AuthLoaded || !a.snap.ProvidersLoaded {
		return false
	}
	steps := a.setupSteps()
	if steps[0] && steps[1] {
		if s.started {
			s.started = false
			a.openSetupDestination()
		}
		return false
	}
	if s.started || !steps[0] || !steps[1] {
		s.started = true
		return true
	}
	return false
}

func (a *App) finishSetup() {
	a.setup.force, a.setup.started = false, false
	a.setup.skip = [2]bool{}
	a.setSetupHidden(true)
	a.openSetupDestination()
}

func (a *App) openSetupDestination() {
	if a.snap.Status.Assistant {
		a.navigate(PageAssistant)
	} else {
		a.jumpRepos(repoFilterAll)
	}
}

func (a *App) setupView(c *ui.Context) {
	cfg := &a.cfg.work
	s := &a.setup
	steps := a.setupSteps()
	pageHeader(c, a.T("setup.welcome"), func() {
		if ui.Button(c, a.T("setup.later")).Clicked() {
			a.finishSetup()
		}
	})
	scrollPage(c, func() {
		done := true
		for j, k := range []string{"github", "models"} {
			ui.Column(c.Key("setup-"+k)).FillWidth().Gap(sp2).Padding(sp3, 0).BorderWidth(0, 0, 1, 0).BorderColor(pal(c).Divider).Children(func() {
				ui.Row(c).FillWidth().Gap(sp3).AlignItems(ui.Center).Children(func() {
					t := toneNeutral
					if steps[j] {
						t = toneSuccess
					} else if !s.skip[j] {
						t = toneAccent
					}
					chip(c, string(rune('1'+j)), t)
					ui.Text(c, a.T("setup."+k)).FontSize(fsSection).FontWeight(600).Grow(1)
					if steps[j] {
						chip(c, a.T("common.done"), toneSuccess)
					} else {
						label := a.T("setup.skip")
						if s.skip[j] {
							label = a.T("setup.continue")
						}
						if ui.Button(c, label).Clicked() {
							s.skip[j] = !s.skip[j]
						}
					}
				})
				if steps[j] || s.skip[j] {
					return
				}
				done = false
				switch j {
				case 0:
					a.githubConnect(c)
				case 1:
					a.providersView(c)
					a.modelField(c, "setup-model", a.T("set.defaultModel"), &cfg.Model, "")
					a.poolsView(c)
				}
			})
		}
		muted(c, a.T("setup.nextHint")).FillWidth().Margin(sp2, 0, 0, 0)
		if done && ui.PrimaryButton(c, a.T("setup.enter")).Clicked() {
			a.finishSetup()
		}
	})
	a.accountDialogs(c)
	a.modelDialogs(c)
}

func (a *App) setupReminder() alert {
	if !a.setup.hidden || a.setup.force || !a.cfg.loaded || !a.snap.AuthLoaded || !a.snap.ProvidersLoaded {
		return alert{}
	}
	steps := a.setupSteps()
	for j, k := range []string{"github", "models"} {
		if !steps[j] {
			return alert{tone: toneWarning, text: a.T("setup." + k), action: a.T("set.setup"), run: func() { a.setup.force = true }}
		}
	}
	return alert{}
}

func init() {
	register(map[string]msg{
		"setup.welcome":  {"开始使用 Margo", "Set up Margo", "Margo の初期設定"},
		"setup.github":   {"连接 GitHub 账号", "Connect GitHub", "GitHub に接続"},
		"setup.models":   {"配置网关与默认模型", "Set up provider & default model", "プロバイダーと既定モデルを設定"},
		"setup.nextHint": {"在「仓库」选择监控范围、测试规则，在「设置」调整审查强度和额度。也可以请助手帮你配置。", "Choose repositories and test rules in Repositories. Adjust intensity and limits in Settings or ask the assistant for help.", "「リポジトリ」で監視範囲とルールを確認し、「設定」で強度や上限を調整できます。アシスタントにも依頼できます。"},
		"setup.later":    {"稍后设置", "Set up later", "後で設定"},
		"setup.skip":     {"跳过", "Skip", "スキップ"},
		"setup.continue": {"继续设置", "Continue setup", "設定を続ける"},
		"setup.enter":    {"进入 Margo", "Open Margo", "Margo を開く"},
	})
}
