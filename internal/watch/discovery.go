package watch

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func (w *Watcher) RefreshDiscoveredRepos(ctx context.Context, cfg store.Config, outcome *PollOutcome) {
	w.refreshDiscoveredRepos(ctx, cfg, outcome, w.openRepos)
}

func (w *Watcher) refreshDiscoveredRepos(ctx context.Context, cfg store.Config, outcome *PollOutcome, openReposFn func() (map[string][]string, error)) {
	owners := WatchedOwners(cfg)
	activeOwners := make(map[string]bool, len(owners))
	for _, owner := range owners {
		activeOwners[strings.ToLower(owner)] = true
	}
	w.mu.Lock()
	for owner := range w.discovered {
		if !activeOwners[owner] {
			delete(w.discovered, owner)
		}
	}
	for owner := range w.discoveryAt {
		if !activeOwners[owner] {
			delete(w.discoveryAt, owner)
		}
	}
	for owner := range w.discoveryAuthoritative {
		if !activeOwners[owner] {
			delete(w.discoveryAuthoritative, owner)
		}
	}
	w.mu.Unlock()

	ghClient := w.GitHub()
	if ghClient == nil {
		return
	}
	openRepoNames := sync.OnceValues(func() (map[string][]string, error) {
		if outcome != nil && outcome.OpenPullsErr != nil {
			return nil, outcome.OpenPullsErr
		}
		if openReposFn == nil {
			return map[string][]string{}, nil
		}
		return openReposFn()
	})
	for _, owner := range owners {
		key := strings.ToLower(owner)
		w.mu.Lock()
		last := w.discoveryAt[key]
		due := last.IsZero() || w.now().Sub(last) >= time.Hour
		wasAuthoritative := w.discoveryAuthoritative[key]
		w.mu.Unlock()
		if !due {
			continue
		}
		repos, authoritative, err := ghClient.ListOwnerRepos(ctx, owner)
		if err != nil {
			w.logOnce("discover "+owner, err)
			if outcome != nil {
				outcome.OwnerFailure(err, w.now())
			}
			continue
		}
		w.logOnce("discover "+owner, nil)
		if authoritative && w.owners != nil {
			byOwner, err := openRepoNames()
			if err != nil {
				w.logOnce("read open pulls for "+owner, err)
				if outcome != nil {
					outcome.OpenPullsErr = err
					outcome.Summary.FailureKind = "open_pulls"
				}
				continue
			}
			w.logOnce("read open pulls for "+owner, nil)
			if err := w.recordOwnerVisibility(owner, repos, byOwner[key], wasAuthoritative); err != nil {
				w.logOnce("save owner visibility for "+owner, err)
				if outcome != nil {
					outcome.OwnerFailure(err, w.now())
				}
				continue
			}
			w.logOnce("save owner visibility for "+owner, nil)
		}
		w.mu.Lock()
		w.discoveryAt[key] = w.now()
		w.discovered[key] = repos
		w.discoveryAuthoritative[key] = authoritative
		w.mu.Unlock()
	}
}

const unknownVisibilityGrace = 10 * time.Minute

const UnknownVisibilityGrace = unknownVisibilityGrace

func (w *Watcher) recordOwnerVisibility(owner string, repos []gh.Repo, openRepos []string, wasAuthoritative bool) error {
	w.ownersMu.Lock()
	defer w.ownersMu.Unlock()
	prior, err := w.owners.LoadOwnerWatchSnapshot(owner)
	if err != nil {
		return err
	}
	now := w.now()
	seen := make(map[string]bool, len(repos))
	private := map[string]bool{}
	for _, repo := range repos {
		name := strings.ToLower(DiscoveredRepoName(owner, repo))
		seen[name] = true
		if name != "" && repo.Private && !repo.Fork && !repo.Archived && !repo.Disabled {
			private[name] = true
		}
	}
	known := map[string]bool{}
	missingPrivate := map[string]bool{}
	next := store.OwnerWatchSnapshot{UnknownUntil: map[string]time.Time{}}
	w.mu.Lock()
	for _, repo := range w.discovered[strings.ToLower(owner)] {
		name := strings.ToLower(DiscoveredRepoName(owner, repo))
		if name != "" {
			known[name] = repo.Private && !repo.Fork && !repo.Archived && !repo.Disabled
		}
	}
	if prior != nil {
		for _, name := range prior.Private {
			known[name] = true
		}
	}
	for _, name := range openRepos {
		if seen[name] || w.pendingReconcile[name] {
			continue
		}
		if known[name] || w.vanishedPrivate[name] {
			private[name], missingPrivate[name] = true, true
			continue
		}
		if _, knownVisibility := known[name]; knownVisibility {
			continue
		}
		deadline := w.vanishedUnknown[name]
		if deadline.IsZero() {
			if prior != nil {
				deadline = prior.UnknownUntil[name]
			} else if !wasAuthoritative {
				deadline = now.Add(unknownVisibilityGrace)
			}
		}
		if deadline.After(now) {
			next.UnknownUntil[name] = deadline
		}
	}
	w.mu.Unlock()
	for name := range private {
		next.Private = append(next.Private, name)
	}
	slices.Sort(next.Private)
	if err := w.owners.SaveOwnerWatchSnapshot(owner, next); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.vanishedPrivate == nil {
		w.vanishedPrivate = map[string]bool{}
	}
	if w.vanishedUnknown == nil {
		w.vanishedUnknown = map[string]time.Time{}
	}
	for name := range seen {
		delete(w.vanishedPrivate, name)
		delete(w.vanishedUnknown, name)
	}
	for _, repo := range repos {
		if !repo.Fork && !repo.Archived && !repo.Disabled {
			delete(w.pendingReconcile, strings.ToLower(DiscoveredRepoName(owner, repo)))
		}
	}
	for name := range missingPrivate {
		if !w.vanishedPrivate[name] && !w.repoAccess[name].Blocked {
			delete(w.repoAccess, name)
		}
		w.vanishedPrivate[name] = true
		delete(w.vanishedUnknown, name)
	}
	for name, deadline := range next.UnknownUntil {
		w.vanishedUnknown[name] = deadline
	}
	return nil
}

func (w *Watcher) rememberPrivateInvitation(owner, name string) error {
	if w.owners == nil {
		return nil
	}
	w.ownersMu.Lock()
	defer w.ownersMu.Unlock()
	snapshot, err := w.owners.LoadOwnerWatchSnapshot(owner)
	if err != nil {
		return err
	}
	if snapshot == nil {
		snapshot = &store.OwnerWatchSnapshot{}
	}
	if !slices.Contains(snapshot.Private, name) {
		snapshot.Private = append(snapshot.Private, name)
		slices.Sort(snapshot.Private)
	}
	delete(snapshot.UnknownUntil, name)
	return w.owners.SaveOwnerWatchSnapshot(owner, *snapshot)
}

func (w *Watcher) EffectiveWatchRepos(cfg store.Config) []store.RepoConfig {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.effectiveWatchReposLocked(cfg)
}

func (w *Watcher) WatchedRepoNames(cfg store.Config) []string {
	repos := w.EffectiveWatchRepos(cfg)
	names := make([]string, 0, len(repos))
	for _, repo := range repos {
		names = append(names, repo.Name)
	}
	slices.Sort(names)
	return names
}

func (w *Watcher) effectiveWatchReposLocked(cfg store.Config) []store.RepoConfig {
	resolver := NewScopeResolver(cfg)
	seen := map[string]bool{}
	var out []store.RepoConfig
	add := func(name string, facts RepoFacts) {
		key := store.RepoKey(name)
		if key == "" || seen[key] {
			return
		}
		d := resolver.Resolve(name, facts)
		if !d.InScope {
			return
		}
		seen[key] = true
		entry := store.RepoConfig{Name: name}
		if len(d.ConfigIndices) == 1 {
			entry = cfg.Repos[d.ConfigIndices[0]]
		}
		entry.Name = strings.TrimSpace(entry.Name)
		entry.Watch = true
		out = append(out, entry)
	}
	for _, repo := range cfg.Repos {
		if repo.EffectiveWatchMode() == store.RepoWatchInclude {
			add(repo.Name, RepoFacts{})
		}
	}
	listed := map[string]bool{}
	for _, owner := range WatchedOwners(cfg) {
		for _, repo := range w.discovered[strings.ToLower(owner)] {
			name := DiscoveredRepoName(owner, repo)
			listed[store.RepoKey(name)] = true
			add(name, listingFacts(repo))
		}
	}
	for key, status := range w.repoAccess {
		if !listed[key] && status.Blocked {
			add(status.Repo, w.retainedFactsLocked(key))
		}
	}
	return out
}

func listingFacts(repo gh.Repo) RepoFacts {
	return RepoFacts{Listed: true, Disabled: repo.Disabled, Archived: repo.Archived, Fork: repo.Fork}
}

func (w *Watcher) retainedFactsLocked(key string) RepoFacts {
	s := w.repoAccess[key]
	// Access probes are scheduled only for prior targets or missing PRs.
	// Unknown-visibility probes are not evidence of prior inclusion.
	return RepoFacts{Blocked: s.Blocked, PreviouslyInScope: w.vanishedUnknown[key].IsZero() && !w.pendingReconcile[key],
		Invitation: s.InviteURL != "", ExcludedFromOwnerWatch: s.ExcludedFromOwnerWatch, RenamedTo: s.RenamedTo}
}

func (w *Watcher) configuredWatchRepoLocked(cfg store.Config, name string) bool {
	key := store.RepoKey(name)
	owner, _, _ := splitRepo(key)
	facts := w.retainedFactsLocked(key)
	for _, repo := range w.discovered[owner] {
		if store.RepoKey(DiscoveredRepoName(owner, repo)) == key {
			facts = listingFacts(repo)
			break
		}
	}
	return ResolveRepoScope(cfg, name, facts).InScope
}
