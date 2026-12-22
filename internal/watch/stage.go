package watch

import (
	"maps"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

// When the service changes config during a long poll, neither a late owner
// listing nor a cache prune may escape to the active watcher. Normal CLI
// callers still use Poll directly. Each staged watcher has one writer.
type stagedOwners struct {
	OwnerSnapshots
	pending map[string]store.OwnerWatchSnapshot
}

func (s *stagedOwners) LoadOwnerWatchSnapshot(owner string) (*store.OwnerWatchSnapshot, error) {
	if data, ok := s.pending[strings.ToLower(owner)]; ok {
		data.Private = slices.Clone(data.Private)
		data.UnknownUntil = maps.Clone(data.UnknownUntil)
		return &data, nil
	}
	return s.OwnerSnapshots.LoadOwnerWatchSnapshot(owner)
}
func (s *stagedOwners) SaveOwnerWatchSnapshot(owner string, data store.OwnerWatchSnapshot) error {
	s.pending[strings.ToLower(owner)] = data
	return nil
}

type stagedPulls struct {
	PullsCache
	keep map[string]bool
}

func (s *stagedPulls) Prune(keep map[string]bool) { s.keep = maps.Clone(keep) }

// restoreOwnerEntries rolls back only the failed owner's speculative changes.
func restoreOwnerEntries[V any](staged, current map[string]V, owner string) map[string]V {
	prefix := owner + "/"
	for key := range staged {
		if strings.HasPrefix(key, prefix) {
			delete(staged, key)
		}
	}
	for key, value := range current {
		if strings.HasPrefix(key, prefix) {
			if staged == nil {
				staged = make(map[string]V)
			}
			staged[key] = value
		}
	}
	return staged
}

// StageDiscovery is called on the engine loop, then the returned watcher is
// exclusively owned by the polling goroutine. Only the loop may commit and
// only after validating the generation. Drop the callback to abort the batch.
func (w *Watcher) StageDiscovery() (*Watcher, func(*PollOutcome) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	baseRound := w.discovery.round
	copy := &Watcher{
		staged: true, repoPageTimeout: w.repoPageTimeout,
		github: w.github, now: w.now, logf: w.logf, wake: func() {}, openRepos: w.openRepos,
		readTimeout: w.readTimeout, pullTimeout: w.pullTimeout, roundBudget: w.roundBudget, probeReserve: w.probeReserve,
		discovery: w.copyDiscoveryLocked(), user: w.user, initialAccessProbed: w.initialAccessProbed,
		repoAccess: maps.Clone(w.repoAccess), discovered: maps.Clone(w.discovered),
		discoveryAt: maps.Clone(w.discoveryAt), discoveryAuthoritative: maps.Clone(w.discoveryAuthoritative),
		vanishedPrivate: maps.Clone(w.vanishedPrivate), vanishedUnknown: maps.Clone(w.vanishedUnknown), pendingReconcile: maps.Clone(w.pendingReconcile),
		health: w.health, logged: maps.Clone(w.logged),
	}
	for k, v := range copy.discovered {
		copy.discovered[k] = slices.Clone(v)
	}
	owners := &stagedOwners{w.owners, map[string]store.OwnerWatchSnapshot{}}
	pulls := &stagedPulls{w.pulls, nil}
	if w.owners != nil {
		copy.owners = owners
	}
	if w.pulls != nil {
		copy.pulls = pulls
	}
	return copy, func(outcome *PollOutcome) bool {
		w.ownersMu.Lock()
		defer w.ownersMu.Unlock()
		w.mu.Lock()
		stale := w.discovery.round != baseRound || w.github != copy.github
		w.mu.Unlock()
		if stale || (copy.discovery.round != nil && !copy.discovery.round.Valid()) {
			return false
		}
		for owner, value := range owners.pending {
			err := w.owners.SaveOwnerWatchSnapshot(owner, value)
			copy.logOnce("commit owner visibility for "+owner, err)
			if err != nil {
				// Preserve the new listing for diagnostics, but never call failed
				// persistence authoritative or advance the coverage timestamp.
				row := copy.discovery.owners[owner]
				row.Persistence = "failed"
				copy.discovery.owners[owner] = row
				w.mu.Lock()
				prior := w
				if !strings.EqualFold(w.user, copy.user) {
					// Never transfer visibility facts across reviewer identities.
					prior = &Watcher{}
				}
				copy.discovery.confirmed = restoreOwnerEntries(copy.discovery.confirmed, prior.discovery.confirmed, owner)
				copy.vanishedPrivate = restoreOwnerEntries(copy.vanishedPrivate, prior.vanishedPrivate, owner)
				copy.vanishedUnknown = restoreOwnerEntries(copy.vanishedUnknown, prior.vanishedUnknown, owner)
				copy.pendingReconcile = restoreOwnerEntries(copy.pendingReconcile, prior.pendingReconcile, owner)
				copy.discoveryAuthoritative[owner] = false
				copy.discovery.lastFullCoverage = prior.discovery.lastFullCoverage
				w.mu.Unlock()
				if outcome != nil {
					outcome.OwnerFailure(err, w.now())
				}
			}
		}
		if p, ok := w.pulls.(interface{ Prune(map[string]bool) }); ok && pulls.keep != nil {
			p.Prune(pulls.keep)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.discovery.round != baseRound || w.github != copy.github || (copy.discovery.round != nil && !copy.discovery.round.Valid()) {
			return false
		}
		if w.user != copy.user {
			clear(w.checksCache)
		}
		w.user, w.initialAccessProbed = copy.user, copy.initialAccessProbed
		w.discovery.progress.CancelExcept(copy.discovery.progress)
		w.discovery, w.repoAccess, w.discovered = copy.discovery, copy.repoAccess, copy.discovered
		w.discoveryAt, w.discoveryAuthoritative = copy.discoveryAt, copy.discoveryAuthoritative
		w.vanishedPrivate, w.vanishedUnknown, w.pendingReconcile = copy.vanishedPrivate, copy.vanishedUnknown, copy.pendingReconcile
		w.health, w.logged = copy.health, copy.logged
		if copy.launchVerification != nil {
			copy.launchVerification()
		}
		return true
	}
}

func (w *Watcher) DiscoveryLogin() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.user
}

// RetainedFacts returns only the visibility facts needed by the resolver.
// Invitation URLs and reviewer credentials never enter the public snapshot.
func (w *Watcher) RetainedFacts() map[string]RepoFacts {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]RepoFacts{}
	for key, status := range w.repoAccess {
		if status.Blocked {
			out[key] = w.retainedFactsLocked(key)
		}
	}
	return out
}

// ForgetDiscoveryIdentity removes facts and conditional reads which belonged
// to the old reviewer before a replacement round can use them.
func (w *Watcher) ForgetDiscoveryIdentity() {
	w.mu.Lock()
	w.clearIdentityLocked()
	client := w.github
	pulls := w.pulls
	w.mu.Unlock()
	if client != nil {
		client.InvalidateAffiliatedRepos()
	}
	if p, ok := pulls.(interface{ Prune(map[string]bool) }); ok {
		p.Prune(nil)
	}
}

func (w *Watcher) DiscoveryIdentityExpired() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.discovery.round != nil && !w.discovery.round.Valid()
}
