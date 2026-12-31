package tray

import (
	"fmt"
	"slices"
	"strings"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) jumpWatchSettings(repo string) {
	a.jumpRepos(repoFilterAll)
	a.repos.name = repo
	a.repos.selectTarget(repo)
	a.bump()
}

func (a *App) watchModeLabel(mode string) string {
	switch mode {
	case store.RepoWatchInclude:
		return a.T("repo.always")
	case store.RepoWatchExclude:
		return a.T("repo.excluded")
	}
	return a.T("repo.follow")
}

func watchTarget(raw string) string {
	name := strings.TrimSpace(raw)
	const prefix = "https://github.com/"
	if len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix) {
		name = strings.TrimSuffix(name[len(prefix):], "/")
	}
	if strings.TrimSpace(name) == name && (store.ValidOwner(name) || store.ValidRepoName(name)) {
		return name
	}
	return ""
}

func (a *App) setOwnerDiscovery(name string, on bool) {
	w := &a.cfg.work.Watch
	if on {
		if !w.HasOwner(name) && store.ValidOwner(name) {
			w.Owners = append(w.Owners, name)
		}
	} else {
		w.Owners = slices.DeleteFunc(w.Owners, func(v string) bool { return strings.EqualFold(strings.TrimSpace(v), name) })
		if len(w.Owners) == 0 && a.cfg.base.Watch.Owners == nil {
			w.Owners = nil
		}
	}
}

func (a *App) addWatchDialog() {
	p := &a.repos
	valid := func() bool {
		name := watchTarget(p.name)
		return a.configReady() && name != "" && len(store.RepoIndices(a.cfg.work, name)) <= 1
	}
	a.formDialog(a.T("repo.add"), &p.adding, func() {
		textField(a, "repo.target", a.T("repo.target"), &p.name, a.T("repo.placeholder"))
		muted(func() string {
			a.watch()
			name := watchTarget(p.name)
			if strings.TrimSpace(p.name) == "" {
				return a.T("repo.addHint")
			}
			if name == "" {
				return a.T("repo.invalid")
			}
			if store.ValidOwner(name) {
				return a.Tf("repo.discoverHint", name)
			}
			if len(store.RepoIndices(a.cfg.work, name)) > 1 {
				return a.T("repo.duplicate")
			}
			return a.Tf("repo.watchHint", name)
		}).Style(fillW)
	}, a.T("common.confirm"), valid, func() {
		if !valid() {
			return
		}
		name := watchTarget(p.name)
		if store.ValidOwner(name) {
			a.setOwnerDiscovery(name, true)
		} else {
			r := a.currentRepoConfig(name)
			r.SetWatchMode(store.RepoWatchInclude)
			a.storeRepo(r)
			name = r.Name
		}
		p.filter, p.query = repoFilterAll, ""
		p.selectTarget(name)
	})
}

func (a *App) repoMode(name string) {
	modes := []string{"", store.RepoWatchInclude, store.RepoWatchExclude}
	labels := []string{a.watchModeLabel(""), a.watchModeLabel(store.RepoWatchInclude), a.watchModeLabel(store.RepoWatchExclude)}
	mode := bindValue(a, func() string { return a.watchModeLabel(a.currentRepoConfig(name).EffectiveWatchMode()) })
	fieldRow(a.T("repo.mode"), "", func() {
		cuiChoice.Dropdown(a.T("repo.mode"), labels, mode).Style(grow1, s.MaxWidth(320)).OnChange(func() {
			if i := slices.Index(labels, mode.Peek()); i >= 0 {
				r := a.currentRepoConfig(name)
				r.SetWatchMode(modes[i])
				a.changeSetting(func() { a.storeRepo(r) })
			}
		})
	})
}

func (a *App) repoConflicts(name string) {
	cfg := &a.cfg.work
	ui.Text(a.T("repo.duplicate")).Style(s.TextColor(s.Palette.Warning), fillW)
	ui.Dynamic(func() {
		a.watch()
		for _, i := range store.RepoIndices(*cfg, name) {
			r := cfg.Repos[i]
			ui.Row().Key(i).Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				ui.Text(fmt.Sprintf("#%d   %s   %s   %s   %s", i+1, r.Name, a.watchModeLabel(r.EffectiveWatchMode()), r.Model, a.overrideLabels(r))).Style(grow1)
				dangerButton(a.T("common.remove"), func() {
					if i < len(cfg.Repos) && store.EqualRepoConfig(cfg.Repos[i], r) {
						a.changeSetting(func() {
							cfg.Repos = slices.Delete(cfg.Repos, i, i+1)
							if rem := store.RepoIndices(*cfg, name); len(rem) == 1 && store.ValidRepoName(cfg.Repos[rem[0]].Name) {
								a.repos.name = cfg.Repos[rem[0]].Name
								a.repos.selectTarget(a.repos.name)
							} else if len(rem) == 0 {
								a.repos.selectTarget("")
							} else {
								a.repos.selectTarget(cfg.Repos[rem[0]].Name)
							}
						})
					}
				})
			})
		}
	})
}

func (a *App) settingsRules() {
	ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
		ui.Text(a.T("rule.ordered")).Style(s.FontWeight(s.Semibold))
		infoTip(a.T("rule.orderHint"))
		ui.Spacer()
		actionButton(a.T("rule.preview"), a.previewRules).Disabled(func() bool {
			a.watch()
			return a.isBusy("rule.preview") || !a.configReady()
		})
		actionButton(a.T("rule.add"), func() { a.editRule(-1) })
	})
	a.orderedRules()
}
