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

const sourceRetryInterval = time.Minute

func (w *Watcher) RefreshDiscoveredRepos(ctx context.Context, cfg store.Config, outcome *PollOutcome) {
	if len(WatchedOwners(cfg)) != 0 || len(cfg.Repos) != 0 {
		var err error
		ctx, err = w.startRound(ctx, cfg)
		if err != nil {
			if outcome != nil {
				outcome.OwnerFailure(err, w.now())
			}
			return
		}
	}
	ctx = gh.WithRepoProgress(ctx, make(gh.RepoProgress))
	w.refreshDiscoveredRepos(ctx, cfg, outcome, w.openRepos)
}

func (w *Watcher) refreshDiscoveredRepos(ctx context.Context, cfg store.Config, outcome *PollOutcome, openReposFn func() (map[string][]string, error)) {
	owners := WatchedOwners(cfg)
	active := map[string]bool{}
	for _, owner := range owners {
		active[strings.ToLower(owner)] = true
	}
	configured := store.RepoIndex(cfg)
	relevant := func(name string) bool {
		owner, _, ok := splitRepo(name)
		return ok && (active[owner] || len(configured[name]) > 0)
	}
	check := checkFor(ctx)
	w.mu.Lock()
	if !w.currentLocked(check) {
		w.mu.Unlock()
		return
	}
	for owner := range w.discovered {
		if !active[owner] {
			delete(w.discovered, owner)
			delete(w.discoveryAt, owner)
			delete(w.discoveryAuthoritative, owner)
		}
	}
	for owner := range w.discovery.owners {
		if !active[owner] {
			delete(w.discovery.owners, owner)
		}
	}
	for key := range w.discovery.confirmed {
		owner, _, _ := splitRepo(key)
		if !active[owner] {
			delete(w.discovery.confirmed, key)
		}
	}
	for key := range w.discovery.invited {
		if !relevant(key) {
			delete(w.discovery.invited, key)
		}
	}
	slices.SortFunc(owners, func(a, b string) int {
		a, b = strings.ToLower(a), strings.ToLower(b)
		if c := w.discovery.owners[a].LastAttemptAt.Compare(w.discovery.owners[b].LastAttemptAt); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	refreshInvites := w.discovery.invitationAt.IsZero() || w.now().Sub(w.discovery.invitationAt) >= time.Hour || w.discovery.invitationError != ""
	w.mu.Unlock()
	if check == nil {
		return
	}
	openRepoNames := sync.OnceValues(func() (map[string][]string, error) {
		if outcome != nil && outcome.OpenPullsErr != nil {
			return nil, outcome.OpenPullsErr
		}
		if openReposFn == nil {
			return map[string][]string{}, nil
		}
		names, err := openReposFn()
		w.logOnce("read open pulls", err)
		return names, err
	})
	for _, owner := range owners {
		if ctx.Err() != nil {
			break
		}
		key := strings.ToLower(owner)
		now := w.now()
		w.mu.Lock()
		row := w.discovery.owners[key]
		old := w.discovered[key]
		wasAuthoritative := w.discoveryAuthoritative[key]
		invalidated := w.discoveryAt[key].IsZero() && (row.State == "complete" || w.discovery.force)
		due := invalidated || !now.Before(row.NextDiscoveryAt)
		w.mu.Unlock()
		if !due && row.State != "complete" {
			if outcome != nil {
				outcome.Summary.FailedOwners++
			}
			continue
		}
		if !due && row.Persistence != "failed" {
			continue
		}
		repos := old
		if due {
			if remaining, reset, ok := w.GitHub().RateLimit(); ok && remaining <= 10 && reset.After(now) {
				if outcome != nil {
					outcome.RateLimited(reset, now)
				}
				break
			}
			row.Name = owner
			row.LastAttemptAt = now
			result := check.ListOwnerRepos(ctx, owner)
			if !check.Valid() || ctx.Err() == context.Canceled {
				return
			}
			repos = result.Repos
			row.Errors = nil
			row.Conflicts = result.Conflicts
			status := func(name string, s gh.RepoSource) SourceStatus {
				if s.ErrorCode != "" {
					row.Errors = append(row.Errors, name+":"+s.ErrorCode)
				}
				return SourceStatus{Pages: s.Pages, Complete: s.Complete, ErrorCode: s.ErrorCode, At: s.At}
			}
			row.Primary = status("primary", result.Primary)
			row.Affiliated = status("affiliated", result.Affiliated)
			if len(row.Conflicts) > 0 {
				row.Errors = append(row.Errors, "metadata_conflict")
			}
			if !result.Complete() {
				row.State = "partial"
				if result.Primary.Pages == 0 && result.Affiliated.Pages == 0 {
					row.State = "failed"
					if len(old) > 0 || !row.LastCompleteAt.IsZero() {
						row.State = "stale"
					}
				}
				repos, _ = gh.MergeRepos(old, repos)
				failedAt := w.now()
				row.NextDiscoveryAt = failedAt.Add(sourceRetryInterval)
				for _, source := range []gh.RepoSource{result.Primary, result.Affiliated} {
					if failure, ok := gh.ReadFailureOf(source.Err); ok && failure.RetryAt.After(row.NextDiscoveryAt) {
						row.NextDiscoveryAt = failure.RetryAt
					}
				}
				if remaining, reset, ok := w.GitHub().RateLimit(); ok && remaining <= 10 && reset.After(row.NextDiscoveryAt) {
					row.NextDiscoveryAt = reset
				}
				if outcome != nil {
					outcome.OwnerFailure(result.Err(), w.now())
				}
			} else {
				row.State = "complete"
				row.LastCompleteAt = w.now()
				row.NextDiscoveryAt = row.LastCompleteAt.Add(ownerRefreshTTL)
			}
		}
		// A failed private visibility write is not a failed listing. Retry only
		// the snapshot on the next pass, and do not reconcile absences until then.
		if row.State == "complete" {
			row.Persistence = "ok"
			row.NextDiscoveryAt = row.LastCompleteAt.Add(ownerRefreshTTL)
			row.Errors = slices.DeleteFunc(slices.Clone(row.Errors), func(code string) bool { return code == "persistence_failed" })
			if w.owners != nil {
				byOwner, err := openRepoNames()
				if err != nil {
					// Shared input failed before any write. Keep the inventory
					// non-authoritative and retry without blaming each owner.
					row.State, row.Persistence = "partial", ""
					row.Errors = append(row.Errors, "open_pulls")
					row.NextDiscoveryAt = w.now()
					if outcome != nil {
						outcome.OpenPullsErr = err
						outcome.Summary.FailureKind = "open_pulls"
					}
				} else {
					err = w.recordOwnerVisibility(check, owner, repos, byOwner[key], wasAuthoritative, IncludeForks(cfg, owner))
					if err != nil {
						row.Persistence = "failed"
						if outcome != nil {
							outcome.OwnerFailure(err, w.now())
						}
					}
					w.logOnce("save owner visibility for "+owner, err)
				}
			}
		}
		w.mu.Lock()
		if !w.currentLocked(check) {
			w.mu.Unlock()
			return
		}
		if row.State == "complete" {
			w.discoveryAt[key] = row.LastCompleteAt
			if row.Persistence == "ok" {
				for k := range w.discovery.confirmed {
					if strings.HasPrefix(k, key+"/") {
						delete(w.discovery.confirmed, k)
					}
				}
				for _, repo := range repos {
					if (IncludeForks(cfg, owner) || !repo.Fork) && !repo.Archived && !repo.Disabled {
						w.discovery.confirmed[store.RepoKey(repo.FullName)] = true
					}
				}
			}
		}
		w.discovered[key] = repos
		w.discovery.owners[key] = row
		w.discoveryAuthoritative[key] = row.State == "complete" && row.Persistence == "ok"
		w.mu.Unlock()
	}
	if refreshInvites && ctx.Err() == nil && (len(configured) > 0 || len(active) > 0) {
		names, ok := check.Invitations(ctx)
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.currentLocked(check) {
			return
		}
		if !ok {
			w.discovery.invitationError = "invitations_unknown"
			return
		}
		w.discovery.invitationAt = w.now()
		w.discovery.invitationError = ""
		w.discovery.invited = map[string]bool{}
		for _, name := range names {
			if relevant(name) {
				w.discovery.invited[name] = true
			}
		}
	}
}

const unknownVisibilityGrace = 10 * time.Minute

const UnknownVisibilityGrace = unknownVisibilityGrace

func (w *Watcher) recordOwnerVisibility(check *gh.AccessCheck, owner string, repos []gh.Repo, openRepos []string, wasAuthoritative, includeForks bool) error {
	w.ownersMu.Lock()
	defer w.ownersMu.Unlock()
	prior, err := w.owners.LoadOwnerWatchSnapshot(owner)
	if err != nil {
		return err
	}
	if prior != nil && prior.Reviewer != "" && !strings.EqualFold(prior.Reviewer, check.Reviewer()) {
		prior = nil
	}
	now := w.now()
	seen := make(map[string]bool, len(repos))
	private := map[string]bool{}
	for _, repo := range repos {
		name := strings.ToLower(DiscoveredRepoName(owner, repo))
		seen[name] = true
		if name != "" && repo.Private && (includeForks || !repo.Fork) && !repo.Archived && !repo.Disabled {
			private[name] = true
		}
	}
	known := map[string]bool{}
	missingPrivate := map[string]bool{}
	next := store.OwnerWatchSnapshot{Reviewer: check.Reviewer(), UnknownUntil: map[string]time.Time{}}
	w.mu.Lock()
	if !w.currentLocked(check) {
		w.mu.Unlock()
		return context.Canceled
	}
	for _, repo := range w.discovered[strings.ToLower(owner)] {
		name := strings.ToLower(DiscoveredRepoName(owner, repo))
		if name != "" {
			known[name] = repo.Private && (includeForks || !repo.Fork) && !repo.Archived && !repo.Disabled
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
	if !w.currentLocked(check) {
		return context.Canceled
	}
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
		if (includeForks || !repo.Fork) && !repo.Archived && !repo.Disabled {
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

func (w *Watcher) rememberPrivateInvitation(check *gh.AccessCheck, owner, name string) error {
	if w.owners == nil {
		return nil
	}
	w.ownersMu.Lock()
	defer w.ownersMu.Unlock()
	snapshot, err := w.owners.LoadOwnerWatchSnapshot(owner)
	if err != nil {
		return err
	}
	w.mu.Lock()
	current := w.currentLocked(check)
	reviewer := w.user
	w.mu.Unlock()
	if !current {
		return context.Canceled
	}
	if snapshot == nil || snapshot.Reviewer != "" && !strings.EqualFold(snapshot.Reviewer, reviewer) {
		snapshot = &store.OwnerWatchSnapshot{}
	}
	snapshot.Reviewer = reviewer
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
