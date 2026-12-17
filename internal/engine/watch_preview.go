package engine

import (
	"maps"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func ownerKeys(cfg store.Config) map[string]string {
	owners := map[string]string{}
	for _, name := range watch.WatchedOwners(cfg) {
		owners[strings.ToLower(name)] = name
	}
	return owners
}

func scopeRules(cfg store.Config) map[string]string {
	rules := map[string]string{}
	for _, r := range cfg.Repos {
		k := store.RepoKey(r.Name)
		if k == "" {
			continue
		}
		if _, ok := rules[k]; ok {
			rules[k] = "config_conflict"
		} else {
			rules[k] = r.EffectiveWatchMode()
		}
	}
	return rules
}

func repoAutoPostMap(cfg store.Config) map[string]string {
	rules := map[string]string{}
	seen := map[string]int{}
	for _, r := range cfg.Repos {
		k := store.RepoKey(r.Name)
		if k == "" {
			continue
		}
		seen[k]++
		if seen[k] > 1 {
			if rules[k] != "" || r.AutoPost != nil {
				rules[k] = "config_conflict"
			}
			continue
		}
		if r.AutoPost != nil {
			if *r.AutoPost {
				rules[k] = "true"
			} else {
				rules[k] = "false"
			}
		}
	}
	return rules
}

func watchScopeChanged(a, b store.Config) bool {
	return !maps.EqualFunc(ownerKeys(a), ownerKeys(b), strings.EqualFold) || !maps.Equal(scopeRules(a), scopeRules(b)) || !strings.EqualFold(a.GitHub.User, b.GitHub.User)
}

// PreviewWatch deliberately uses only one immutable snapshot. Loading the
// config file here could trigger a migration or mix two discovery generations.
func (s *Snapshot) PreviewWatch(next store.Config, revision string) (WatchPreview, error) {
	inv := s.Watch
	if revision == "" || revision != inv.ConfigRevision {
		return WatchPreview{}, store.ErrConfigConflict
	}
	if err := store.ValidateModelTransition(s.config, next); err != nil {
		return WatchPreview{}, err
	}
	p := WatchPreview{Revision: revision, InventoryVersion: inv.InventoryVersion, Login: inv.Login, Added: []string{}, Removed: []string{}, UnknownOwners: []string{}, PolicyChanges: []string{}}
	old := s.config
	known := map[string]bool{}
	for _, owner := range inv.Owners {
		known[strings.ToLower(owner.Name)] = owner.State == "complete" && owner.Persistence == "ok"
	}
	oldOwners, newOwners := ownerKeys(old), ownerKeys(next)
	userChanged := !strings.EqualFold(old.GitHub.User, next.GitHub.User)
	expand := !old.Watch.AutoPost || userChanged
	for key, name := range newOwners {
		if !known[key] {
			p.UnknownOwners = append(p.UnknownOwners, name)
		}
		if _, ok := oldOwners[key]; !ok {
			expand = true
		}
	}
	if !maps.EqualFunc(oldOwners, newOwners, strings.EqualFold) {
		p.PolicyChanges = append(p.PolicyChanges, "watch.owners")
	}
	a, b := scopeRules(old), scopeRules(next)
	if !maps.Equal(a, b) {
		p.PolicyChanges = append(p.PolicyChanges, "repos")
	}
	for key, mode := range a {
		if mode == store.RepoWatchExclude && b[key] != mode {
			expand = true
		}
	}
	for key, mode := range b {
		if mode == store.RepoWatchInclude && a[key] != mode {
			expand = true
		}
	}
	if old.Watch.AutoPost != next.Watch.AutoPost {
		p.PolicyChanges = append(p.PolicyChanges, "watch.auto_post")
	}
	if !maps.Equal(repoAutoPostMap(old), repoAutoPostMap(next)) {
		p.PolicyChanges = append(p.PolicyChanges, "repos.auto_post")
	}
	before, err := store.ResolveWatch(old)
	if err != nil {
		return WatchPreview{}, err
	}
	after, err := store.ResolveWatch(next)
	if err != nil {
		return WatchPreview{}, err
	}
	whoExpanded := before.Who != after.Who && before.Who != "all"
	if before.Who != after.Who {
		p.PolicyChanges = append(p.PolicyChanges, "watch.who")
		// mine and requested are not subsets of one another.
		expand = expand || whoExpanded
	}
	addsRole := func(from, to []string) bool {
		for _, role := range to {
			if !slices.Contains(from, role) {
				return true
			}
		}
		return false
	}
	addedRole := addsRole(before.Authors, after.Authors)
	if addedRole || addsRole(after.Authors, before.Authors) {
		p.PolicyChanges = append(p.PolicyChanges, "watch.authors")
		expand = expand || addedRole
	}
	if userChanged {
		p.PolicyChanges = append(p.PolicyChanges, "github.user")
	}
	resolver := watch.NewScopeResolver(next)
	seen := map[string]bool{}
	for _, row := range inv.Repos {
		key := store.RepoKey(row.Name)
		seen[key] = true
		scope := resolver.Resolve(row.Name, row.facts)
		if row.InScope && !scope.InScope {
			p.Removed = append(p.Removed, row.Name)
		}
		if !row.InScope && scope.InScope {
			p.Added = append(p.Added, row.Name)
		}
	}
	for _, r := range next.Repos {
		if !seen[store.RepoKey(r.Name)] && resolver.Resolve(r.Name, watch.RepoFacts{}).InScope {
			p.Added = append(p.Added, r.Name)
		}
	}
	for _, list := range [][]string{p.Added, p.Removed, p.UnknownOwners} {
		slices.SortFunc(list, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	}
	repoAutoPostExpanded := false
	for _, r := range next.Repos {
		if r.AutoPost != nil && *r.AutoPost && !old.EffectiveAutoPost(r.Name) {
			repoAutoPostExpanded = true
			break
		}
	}
	if !repoAutoPostExpanded && next.Watch.AutoPost {
		for _, r := range old.Repos {
			if r.AutoPost != nil && !*r.AutoPost && next.EffectiveAutoPost(r.Name) {
				repoAutoPostExpanded = true
				break
			}
		}
	}
	if !repoAutoPostExpanded && !next.Watch.AutoPost && next.AnyAutoPostEnabled() {
		if whoExpanded || addedRole || userChanged {
			repoAutoPostExpanded = true
		} else {
			for _, r := range next.Repos {
				if r.AutoPost == nil || !*r.AutoPost {
					continue
				}
				key := store.RepoKey(r.Name)
				if key == "" {
					continue
				}
				// A new owner can bring an inherit auto_post repo into scope before
				// discovery lists it, so the repo never appears in p.Added.
				owner, _, ownerOK := strings.Cut(strings.TrimSpace(r.Name), "/")
				if slices.ContainsFunc(p.Added, func(name string) bool { return store.RepoKey(name) == key }) ||
					(b[key] == store.RepoWatchInclude && a[key] != store.RepoWatchInclude) ||
					(a[key] == store.RepoWatchExclude && b[key] != store.RepoWatchExclude) ||
					(ownerOK && next.Watch.HasOwner(owner) && !old.Watch.HasOwner(owner)) {
					repoAutoPostExpanded = true
					break
				}
			}
		}
	}
	p.RequiresConfirmation = next.AnyAutoPostEnabled() && (repoAutoPostExpanded || (next.Watch.AutoPost && (expand || len(p.Added) > 0)))
	return p, nil
}
