package tray

import (
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func (p *reposPage) selectTarget(name string) {
	p.selected = name
	p.table.selected = store.RepoKey(name)
	if owner, _, ok := strings.Cut(name, "/"); ok {
		delete(p.collapsed, store.RepoKey(owner))
	}
}

func (p *reposPage) toggleGroup(name string) {
	if p.collapsed == nil {
		p.collapsed = map[string]bool{}
	}
	key := store.RepoKey(name)
	p.collapsed[key] = !p.collapsed[key]
}

// Keep owner nodes even before discovery has returned any repositories.
// Filters count repositories only. Sorting applies within each owner.
func (a *App) groupRepos(rows []repositoryRow) []repositoryRow {
	p, cfg := &a.repos, a.cfg.work
	names := map[string]string{}
	children := map[string][]repositoryRow{}
	query := strings.ToLower(strings.TrimSpace(p.query))
	add := func(name string) {
		key := store.RepoKey(name)
		if _, ok := names[key]; !ok && store.ValidOwner(name) {
			names[key] = name
		}
	}
	if p.filter == repoFilterAll || p.filter == repoFilterWatched {
		for _, name := range cfg.Watch.Owners {
			if strings.Contains(store.RepoKey(name), query) {
				add(name)
			}
		}
		for _, owner := range cfg.Owners {
			if strings.Contains(store.RepoKey(owner.Name), query) {
				add(owner.Name)
			}
		}
	}
	var result []repositoryRow
	for _, r := range rows {
		name, _, ok := strings.Cut(r.Name, "/")
		if !ok || !store.ValidOwner(name) {
			result = append(result, r)
			continue
		}
		add(name)
		key := store.RepoKey(name)
		children[key] = append(children[key], r)
	}
	keys := make([]string, 0, len(names))
	for key := range names {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if p.table.order.Column == "name" && p.table.order.Descending {
		slices.Reverse(keys)
	}
	for _, key := range keys {
		name := names[key]
		row := repositoryRow{WatchRepo: engine.WatchRepo{Name: name}, group: true, children: len(children[key]), status: a.T("repo.manual")}
		if cfg.Watch.HasOwner(name) {
			row.status = a.T("repo.auto")
		}
		if owner := store.FindOwner(cfg, name); owner != nil {
			row.overrides = a.overrideLabels(ownerReview(*owner))
		}
		result = append(result, row)
		if !p.collapsed[key] || query != "" {
			result = append(result, children[key]...)
		}
	}
	return result
}
