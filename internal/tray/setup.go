package tray

import (
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type setupPage struct {
	hidden, force, started bool
	skip                   [3]bool
	repo                   string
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

func (a *App) setupSteps() [3]bool {
	cfg := a.cfg.base
	auth := a.snap.Auth
	connected := a.snap.AuthLoaded && auth.IdentityError == "" && (auth.VerifiedLogin != "" || auth.ActiveUser != "")
	hasScope := len(cfg.Watch.Owners) > 0 || slices.ContainsFunc(cfg.Repos, func(r store.RepoConfig) bool { return r.EffectiveWatchMode() == store.RepoWatchInclude })
	return [3]bool{connected, a.modelReady(), hasScope}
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
	if steps[0] && steps[1] && steps[2] {
		if s.started {
			s.started = false
			a.navigate(PagePRs)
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
	a.setup.skip = [3]bool{}
	a.setSetupHidden(true)
	a.navigate(PagePRs)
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
		for j, k := range []string{"github", "models", "scope"} {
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
					a.modelField(c, "setup-model", a.T("set.defaultModel"), &cfg.Model, "provider/model")
				case 2:
					a.tokensField(c, "repo.owners", &cfg.Watch.Owners, nil)
					ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
						ui.TextInput(c, &s.repo).Label(a.T("nav.repos")).Placeholder("owner/repo").Grow(1)
						if ui.Button(c, a.T("repo.add")).Disabled(!store.ValidRepoName(s.repo)).Clicked() {
							name := strings.TrimSpace(s.repo)
							indexes := store.RepoIndices(*cfg, name)
							if len(indexes) == 0 {
								cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: name})
								indexes = []int{len(cfg.Repos) - 1}
							}
							if len(indexes) == 1 {
								cfg.Repos[indexes[0]].SetWatchMode(store.RepoWatchInclude)
								s.repo = ""
							} else {
								a.toast(a.T("repo.duplicate"))
							}
						}
					})
					for _, r := range cfg.Repos {
						if r.EffectiveWatchMode() == store.RepoWatchInclude {
							muted(c, r.Name)
						}
					}
				}
			})
		}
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
	for j, k := range []string{"github", "models", "scope"} {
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
		"setup.models":   {"配置供应商和默认模型", "Set up a provider and default model", "プロバイダーと既定モデルを設定"},
		"setup.scope":    {"选择监控范围", "Choose repositories to monitor", "監視対象を選択"},
		"setup.later":    {"稍后设置", "Set up later", "後で設定"},
		"setup.skip":     {"跳过", "Skip", "スキップ"},
		"setup.continue": {"继续设置", "Continue setup", "設定を続ける"},
		"setup.enter":    {"进入 PR 列表", "Open pull requests", "PR 一覧へ"},
	})
}
