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
	a.repos.name = repo
	a.jumpSettings("watch")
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

func (a *App) discoveryFields(owners *[]string, forks *bool) {
	label := a.T("repo.owners")
	ownersSig := bindStrings(a, owners)
	var batchBefore *configEdit
	fieldRow(label, a.T("field.enter"), func() {
		ui.TokenField(ownersSig, []string(nil)).Label(label).Key("repo.owners").Style(grow1).OnChange(func() {
			if batchBefore == nil {
				batchBefore = a.currentEdit()
				a.post(func() {
					before := batchBefore
					batchBefore = nil
					if before != nil && !a.matchesEdit(before) {
						a.recordScopeRollback(before)
						a.applyConfigEdits()
					} else {
						a.bump()
					}
				})
			}
			*owners = slices.Clone(ownersSig.Peek())
			a.bump()
		})
	})
	forksSig := bindSignal(a, forks)
	cuiChoice.Check(a.T("repo.forks"), forksSig).
		Disabled(func() bool { a.watch(); return !a.snap.Status.Workbench }).
		OnChange(func() {
			a.changeSetting(func() { *forks = forksSig.Peek() })
		})
	badOwners := ui.NewMemoFunc(func() []string {
		a.watch()
		var bad []string
		for _, o := range *owners {
			if !store.ValidOwner(o) {
				bad = append(bad, o)
			}
		}
		return bad
	}, slices.Equal)
	ui.Show(func() bool { return len(badOwners.Get()) > 0 }, func() {
		ui.For(badOwners, func(o string) string { return o }, func(o string) {
			ui.Text(a.Tf("repo.badOwner", o)).Style(s.TextColor(colDangerInk))
		})
	})
}

// Choosing a name only selects a target. Changing its mode uses the same
// draft as the review overrides, including for a repository not yet scanned.
func (a *App) settingsWatchRepos() {
	cfg := &a.cfg.work
	selection := bindSignal(a, &a.repos.name)
	name := func() string { return strings.TrimSpace(selection.Peek()) }
	options := ui.NewMemoFunc(func() []string {
		a.watch()
		names := make([]string, 0, len(a.snap.Inventory.Repos)+len(cfg.Repos))
		seen := map[string]bool{}
		add := func(name string) {
			key := store.RepoKey(name)
			if key != "" && !seen[key] {
				seen[key] = true
				names = append(names, name)
			}
		}
		for _, r := range a.snap.Inventory.Repos {
			add(r.Name)
		}
		for _, r := range cfg.Repos {
			add(r.Name)
		}
		slices.Sort(names)
		return names
	}, slices.Equal)
	valid := func() bool { return store.ValidRepoName(name()) && len(store.RepoIndices(*cfg, name())) <= 1 }
	modes := []string{"", store.RepoWatchInclude, store.RepoWatchExclude}
	labels := []string{a.watchModeLabel(""), a.watchModeLabel(store.RepoWatchInclude), a.watchModeLabel(store.RepoWatchExclude)}
	mode := bindValue(a, func() string { return a.watchModeLabel(a.currentRepoConfig(name()).EffectiveWatchMode()) })

	fieldRow(a.T("repo.mode"), "", func() {
		input := ui.Autocomplete(selection, options, ui.AutocompleteOptions{OpenOnClick: true})
		input.Key("settings-repo").Label(a.T("overview.repoName")).Placeholder(a.T("overview.repoName")).Style(grow1).OnChange(func() {
			a.repos.name = selection.Peek()
			a.bump()
		})
		cuiChoice.Dropdown(a.T("repo.mode"), labels, mode).Style(grow1, s.MaxWidth(192)).Disabled(func() bool {
			a.watch()
			return !valid()
		}).OnChange(func() {
			if idx := slices.Index(labels, mode.Peek()); idx >= 0 && valid() {
				r := a.currentRepoConfig(name())
				r.SetWatchMode(modes[idx])
				a.changeSetting(func() { a.storeRepo(r) })
			}
		})
	})
	ui.DynamicOn(func() string { a.watch(); return name() }, func(repo string) {
		if repo == "" {
			return
		}
		ui.Show(func() bool {
			a.watch()
			ids := store.RepoIndices(*cfg, repo)
			return len(ids) > 1 || len(ids) == 1 && !store.ValidRepoName(cfg.Repos[ids[0]].Name)
		}, func() { a.repoConflicts(repo) }, func() {
			ui.Show(func() bool {
				a.watch()
				ids := store.RepoIndices(*cfg, repo)
				return len(ids) == 0 && !store.ValidRepoName(repo)
			}, func() {
				ui.Text(a.T("repo.invalid")).Style(fillW, s.TextColor(colDangerInk))
			})
		})
	})
	for _, m := range modes[1:] {
		names := ui.NewMemo(func() string {
			a.watch()
			var names []string
			for _, r := range cfg.Repos {
				if r.EffectiveWatchMode() == m {
					names = append(names, r.Name)
				}
			}
			return strings.Join(names, ", ")
		})
		ui.Show(func() bool { return names.Get() != "" }, func() {
			fieldRow(a.watchModeLabel(m), "", func() { muted(names).Style(grow1, s.MaxLines(2)).Tooltip(names) })
		})
	}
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
