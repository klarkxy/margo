package tray

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/assistant"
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
	st := &a.setup
	if st.force {
		return true
	}
	if st.hidden || !a.snap.AuthLoaded || !a.snap.ProvidersLoaded {
		return false
	}
	steps := a.setupSteps()
	if steps[0] && steps[1] {
		if st.started {
			st.started = false
			a.openSetupDestination()
		}
		return false
	}
	if st.started || !steps[0] || !steps[1] {
		st.started = true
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
	if a.snap.Status.AssistantDrafts && a.modelReady() && a.setupSteps()[0] {
		a.jumpSettings("overview")
		if a.assistant.input == "" && a.snap.Status.Assistant {
			a.askAt(assistant.Focus{Area: "setup"}, "")
		}
	} else {
		a.jumpRepos(repoFilterAll)
	}
}

func (a *App) setupView() {
	groups := a.sections()
	st := &a.setup

	stepsMemo := ui.NewMemo(func() [2]bool {
		a.watch()
		return a.setupSteps()
	})

	pageHeader(a.T("setup.welcome"), func() {
		actionButton(a.T("setup.later"), func() {
			a.setup.force, a.setup.started = false, false
			a.setup.skip = [2]bool{}
			a.setSetupHidden(true)
			a.navigate(PagePRs)
		})
	})

	scrollPage(func() {
		for j, k := range []string{"github", "models"} {
			idx := j
			key := k
			ui.Column().Key("setup-"+key).Style(
				fillW, s.Gap(sp2), s.Padding(sp3, 0),
				s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
			).Children(func() {
				ui.Row().Style(fillW, s.Gap(sp3), s.Align(s.Center)).Children(func() {
					chipDyn(func() string {
						return string(rune('1' + idx))
					}, func() tone {
						a.watch()
						if stepsMemo.Get()[idx] {
							return toneSuccess
						}
						if !st.skip[idx] {
							return toneAccent
						}
						return toneNeutral
					})
					ui.Text(a.T("setup."+key)).Style(s.FontSize(fsSection), s.FontWeight(s.Semibold), grow1)
					ui.Show(func() bool { return stepsMemo.Get()[idx] }, func() {
						chip(a.T("common.done"), toneSuccess)
					}, func() {
						actionButton(func() string {
							a.watch()
							if st.skip[idx] {
								return a.T("setup.continue")
							}
							return a.T("setup.skip")
						}, func() {
							st.skip[idx] = !st.skip[idx]
							a.bump()
						})
					})
				})
				ui.Show(func() bool {
					a.watch()
					return !stepsMemo.Get()[idx] && !st.skip[idx]
				}, func() {
					// Mount the same editors as Settings. Setup is an alternative
					// host, never a second copy of the form or its bindings.
					for _, group := range groups {
						if group.id == key {
							for _, field := range group.fields {
								ui.Column().Key(key + "-" + field.keys).Style(fillW).Children(field.view)
							}
							break
						}
					}
				})
			})
		}
		muted(a.T("setup.nextHint")).Style(fillW, s.Margin(sp2, 0, 0, 0))
		ui.Show(func() bool {
			a.watch()
			steps := stepsMemo.Get()
			return (steps[0] || st.skip[0]) && (steps[1] || st.skip[1])
		}, func() {
			primaryButton(a.T("setup.enter"), func() {
				a.finishSetup()
			})
		})
	})

	a.accountDialogs()
	a.modelDialogs()
}

func (a *App) setupReminder() alert {
	if !a.setup.hidden || a.setup.force || !a.cfg.loaded || !a.snap.AuthLoaded || !a.snap.ProvidersLoaded {
		return alert{}
	}
	steps := a.setupSteps()
	for j, k := range []string{"github", "models"} {
		if !steps[j] {
			return alert{tone: toneWarning, text: a.T("setup." + k), action: a.T("set.setup"), run: func() {
				a.setup.force = true
				a.bump()
			}}
		}
	}
	return alert{}
}

func init() {
	register(map[string]msg{
		"setup.welcome":  {"开始使用 Margo", "Set up Margo", "Margo の初期設定"},
		"setup.github":   {"连接 GitHub 账号", "Connect GitHub", "GitHub に接続"},
		"setup.models":   {"配置网关与默认模型", "Set up provider & default model", "プロバイダーと既定モデルを設定"},
		"setup.nextHint": {"在「设置」选择监控范围、试算规则，也可以请助手帮你配置。", "Choose repositories and preview rules in Settings, or ask the assistant for help.", "「設定」で監視範囲やルールを確認できます。アシスタントにも相談できます。"},
		"setup.later":    {"稍后设置", "Set up later", "後で設定"},
		"setup.skip":     {"跳过", "Skip", "スキップ"},
		"setup.continue": {"继续设置", "Continue setup", "設定を続ける"},
		"setup.enter":    {"进入 Margo", "Open Margo", "Margo を開く"},
	})
}
