package engine

import (
	"maps"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// RuleContext returns observed facts for one pull without any GitHub I/O.
func (s *Snapshot) RuleContext(key state.PRKey) (store.RouteContext, bool) {
	for _, p := range s.openPRs {
		if p.Number == key.Number && strings.EqualFold(p.Repo, key.FullName()) {
			return store.RouteContext{RepoName: p.Repo, Author: p.Author, AuthorAssociation: p.AuthorAssociation, Me: s.Me,
				ReviewersKnown: p.ReviewersKnown, RequestedReviewers: slices.Clone(p.RequestedReviewers), HasPostedDraft: p.HasPostedDraft}, true
		}
	}
	return store.RouteContext{}, false
}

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

func forkScopeChanged(a, b store.Config) bool {
	for _, name := range watch.WatchedOwners(b) {
		if watch.IncludeForks(a, name) != watch.IncludeForks(b, name) {
			return true
		}
	}
	return false
}

func watchScopeChanged(a, b store.Config) bool {
	if forkScopeChanged(a, b) {
		return true
	}
	return a.Watch.IncludeForks != b.Watch.IncludeForks || !maps.EqualFunc(ownerKeys(a), ownerKeys(b), strings.EqualFold) || !maps.Equal(scopeRules(a), scopeRules(b)) || !strings.EqualFold(a.GitHub.User, b.GitHub.User)
}

func routeAutoPostChanged(a, b []store.RouteConfig) bool {
	extract := func(routes []store.RouteConfig) []*bool {
		var out []*bool
		for _, r := range routes {
			if r.AutoPost != nil {
				out = append(out, r.AutoPost)
			}
		}
		return out
	}
	pa, pb := extract(a), extract(b)
	if len(pa) != len(pb) {
		return true
	}
	for i := range pa {
		if *pa[i] != *pb[i] {
			return true
		}
	}
	return false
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
	nextRoutes := store.EffectiveRoutes(next)
	oldRoutes := store.EffectiveRoutes(s.config)
	ruleHits := make([]WatchRuleHit, len(nextRoutes))
	for i, r := range nextRoutes {
		ruleHits[i] = WatchRuleHit{Index: i, Name: r.Name, Action: r.Action}
	}
	p := WatchPreview{
		Revision:         revision,
		InventoryVersion: inv.InventoryVersion,
		SnapshotVersion:  s.Version,
		Login:            inv.Login,
		Added:            []string{},
		Removed:          []string{},
		UnknownOwners:    []string{},
		PolicyChanges:    []string{},
		RuleHits:         ruleHits,
	}
	old := s.config
	known := map[string]bool{}
	for _, owner := range inv.Owners {
		known[strings.ToLower(owner.Name)] = owner.State == "complete" && owner.Persistence == "ok"
	}
	oldOwners, newOwners := ownerKeys(old), ownerKeys(next)
	userChanged := !strings.EqualFold(old.GitHub.User, next.GitHub.User)
	for key, name := range newOwners {
		if !known[key] {
			p.UnknownOwners = append(p.UnknownOwners, name)
		}
	}
	if !maps.EqualFunc(oldOwners, newOwners, strings.EqualFold) {
		p.PolicyChanges = append(p.PolicyChanges, "watch.owners")
	}
	a, b := scopeRules(old), scopeRules(next)
	if !maps.Equal(a, b) {
		p.PolicyChanges = append(p.PolicyChanges, "repos")
	}
	if old.Watch.IncludeForks != next.Watch.IncludeForks || forkScopeChanged(old, next) {
		p.PolicyChanges = append(p.PolicyChanges, "watch.include_forks")
	}
	if old.Watch.AutoPost != next.Watch.AutoPost {
		p.PolicyChanges = append(p.PolicyChanges, "watch.auto_post")
	}
	if !maps.Equal(repoAutoPostMap(old), repoAutoPostMap(next)) {
		p.PolicyChanges = append(p.PolicyChanges, "repos.auto_post")
	}
	if !slices.EqualFunc(oldRoutes, nextRoutes, store.EqualRouteConfig) {
		p.PolicyChanges = append(p.PolicyChanges, "routes")
	}
	if routeAutoPostChanged(oldRoutes, nextRoutes) {
		p.PolicyChanges = append(p.PolicyChanges, "routes.auto_post")
	}
	if _, err := store.ResolveWatch(old); err != nil {
		return WatchPreview{}, err
	}
	if _, err := store.ResolveWatch(next); err != nil {
		return WatchPreview{}, err
	}
	if userChanged {
		p.PolicyChanges = append(p.PolicyChanges, "github.user")
	}
	resolver := watch.NewScopeResolver(next)
	factsByRepo := map[string]watch.RepoFacts{}
	invRepoByKey := map[string]WatchRepo{}
	inScopeNext := map[string]bool{}
	seen := map[string]bool{}
	for _, row := range inv.Repos {
		key := store.RepoKey(row.Name)
		seen[key] = true
		factsByRepo[key] = row.facts
		invRepoByKey[key] = row
		scope := resolver.Resolve(row.Name, row.facts)
		inScopeNext[key] = scope.InScope
		if row.InScope && !scope.InScope {
			p.Removed = append(p.Removed, row.Name)
		}
		if !row.InScope && scope.InScope {
			p.Added = append(p.Added, row.Name)
		}
	}
	for _, r := range next.Repos {
		key := store.RepoKey(r.Name)
		if !seen[key] {
			scope := resolver.Resolve(r.Name, watch.RepoFacts{})
			inScopeNext[key] = scope.InScope
			if scope.InScope {
				p.Added = append(p.Added, r.Name)
			}
		}
	}
	for _, list := range [][]string{p.Added, p.Removed, p.UnknownOwners} {
		slices.SortFunc(list, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	}

	// Compute per-rule and per-repo open PR hit counts against the candidate config.
	me := strings.TrimSpace(s.Me)
	if me == "" {
		me = strings.TrimSpace(inv.Login)
	}
	repoHitsByKey := map[string]*WatchRepoPreview{}
	for _, pr := range s.openPRs {
		repoKey := store.RepoKey(pr.Repo)
		inScope, knownScope := inScopeNext[repoKey]
		if !knownScope {
			inScope = resolver.Resolve(pr.Repo, factsByRepo[repoKey]).InScope
			inScopeNext[repoKey] = inScope
		}
		if !inScope {
			continue
		}
		ctx := store.RouteContext{
			RepoName:           pr.Repo,
			Author:             pr.Author,
			AuthorAssociation:  pr.AuthorAssociation,
			Me:                 me,
			ReviewersKnown:     pr.ReviewersKnown,
			RequestedReviewers: pr.RequestedReviewers,
			HasPostedDraft:     pr.HasPostedDraft,
		}
		rp := repoHitsByKey[repoKey]
		if rp == nil {
			rp = &WatchRepoPreview{Name: pr.Repo}
			repoHitsByKey[repoKey] = rp
		}
		rp.OpenPRs++
		// Model-only rules evaluate independently with tri-state condition matching
		// so unknown who inputs surface as per-rule pending counts rather than 0 hits.
		for i, r := range nextRoutes {
			if r.Action != "" {
				continue
			}
			switch store.MatchRouteConditionsState(r, ctx) {
			case store.RouteMatchYes:
				p.RuleHits[i].OpenPRs++
			case store.RouteMatchIdentityUnknown, store.RouteMatchReviewersUnknown:
				p.RuleHits[i].UnknownPRs++
			}
		}
		// Action rules evaluate top-to-bottom. Once an earlier action rule is
		// indeterminate, this PR could match that rule or fall through to any
		// subsequent action rule whose conditions are not definitively false.
		decided := false
		blockedUnknown := false
		for i, r := range store.EffectiveRoutesFor(next, pr.Repo) {
			if r.Action == "" {
				continue
			}
			// A scoped fallback contributes to repository totals only. It
			// can replace the last default or be appended after all rules.
			var local WatchRuleHit
			hit := &local
			if i < len(nextRoutes) && store.EqualRouteConfig(nextRoutes[i], r) {
				hit = &p.RuleHits[i]
			}
			st := store.MatchRouteConditionsState(r, ctx)
			if !blockedUnknown {
				switch st {
				case store.RouteMatchYes:
					hit.OpenPRs++
					if r.Action == store.RouteActionReview {
						hit.Review++
						rp.ReviewPRs++
					} else if r.Action == store.RouteActionSkip {
						hit.Skip++
						rp.SkipPRs++
					}
					decided = true
				case store.RouteMatchIdentityUnknown, store.RouteMatchReviewersUnknown:
					hit.UnknownPRs++
					blockedUnknown = true
				}
				if decided {
					break
				}
			} else if st != store.RouteMatchNo {
				hit.UnknownPRs++
			}
		}
		if !decided {
			if blockedUnknown {
				p.UnknownOpenPRs++
				rp.UnknownPRs++
			} else {
				p.UnmatchedOpenPRs++
				rp.UnmatchedPRs++
			}
		}
	}
	// Verify scan completeness per in-scope repo and across the whole candidate scope.
	// Only set UnknownCountsKnown=true when every in-scope repo has a fresh successful
	// scan with known OpenCount matching the open PRs present in s.openPRs, and no
	// watch.owners remain undiscovered.
	allComplete := len(p.UnknownOwners) == 0
	for repoKey, inScope := range inScopeNext {
		if !inScope {
			continue
		}
		row, hasInv := invRepoByKey[repoKey]
		freshScanned := hasInv && row.Scan == "success" && !row.Stale && row.OpenCount != nil
		rp := repoHitsByKey[repoKey]
		if !freshScanned {
			allComplete = false
			continue
		}
		if *row.OpenCount == 0 && rp == nil {
			rp = &WatchRepoPreview{Name: row.Name, Complete: true}
			repoHitsByKey[repoKey] = rp
			continue
		}
		if rp != nil && rp.OpenPRs == *row.OpenCount {
			rp.Complete = true
		} else {
			allComplete = false
		}
	}
	p.UnknownCountsKnown = allComplete

	if len(repoHitsByKey) > 0 {
		p.RepoHits = make([]WatchRepoPreview, 0, len(repoHitsByKey))
		for _, k := range slices.Sorted(maps.Keys(repoHitsByKey)) {
			p.RepoHits = append(p.RepoHits, *repoHitsByKey[k])
		}
	}

	addedAutoPost := false
	if next.AnyAutoPostEnabled() && len(p.Added) > 0 {
		for _, name := range p.Added {
			if next.EffectiveAutoPost(name) || next.HasAnyRouteAutoPostEnabled() {
				addedAutoPost = true
				break
			}
		}
	}
	p.RequiresConfirmation = next.AnyAutoPostEnabled() && (store.AutoPostMayExpand(old, next) || addedAutoPost)
	return p, nil
}
