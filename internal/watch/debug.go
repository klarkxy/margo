package watch

import (
	"maps"
	"slices"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

// BlockedAccessInterval is the re-probe interval for blocked repos.
const BlockedAccessInterval = blockedAccessInterval

// DebugState is a deep copy of the observer's internal state, for tests and
// diagnostics.
type DebugState struct {
	User                   string
	RepoAccess             map[string]gh.RepoAccess
	Discovered             map[string][]gh.Repo
	DiscoveryAt            map[string]time.Time
	DiscoveryAuthoritative map[string]bool
	VanishedPrivate        map[string]bool
	VanishedUnknown        map[string]time.Time
	PendingReconcile       map[string]bool
}

// DebugState returns a deep copy of the observer's internal state.
func (w *Watcher) DebugState() DebugState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.debugStateLocked()
}

func (w *Watcher) debugStateLocked() DebugState {
	discovered := make(map[string][]gh.Repo, len(w.discovered))
	for owner, repos := range w.discovered {
		discovered[owner] = slices.Clone(repos)
	}
	return DebugState{
		User:                   w.user,
		RepoAccess:             maps.Clone(w.repoAccess),
		Discovered:             discovered,
		DiscoveryAt:            maps.Clone(w.discoveryAt),
		DiscoveryAuthoritative: maps.Clone(w.discoveryAuthoritative),
		VanishedPrivate:        maps.Clone(w.vanishedPrivate),
		VanishedUnknown:        maps.Clone(w.vanishedUnknown),
		PendingReconcile:       maps.Clone(w.pendingReconcile),
	}
}

// UpdateDebugState copies the state out, applies fn, and writes the result
// back under the lock.
func (w *Watcher) UpdateDebugState(fn func(*DebugState)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	state := w.debugStateLocked()
	fn(&state)
	if state.RepoAccess == nil {
		state.RepoAccess = map[string]gh.RepoAccess{}
	}
	if state.Discovered == nil {
		state.Discovered = map[string][]gh.Repo{}
	}
	if state.DiscoveryAt == nil {
		state.DiscoveryAt = map[string]time.Time{}
	}
	if state.DiscoveryAuthoritative == nil {
		state.DiscoveryAuthoritative = map[string]bool{}
	}
	w.user = state.User
	w.repoAccess = state.RepoAccess
	w.discovered = state.Discovered
	w.discoveryAt = state.DiscoveryAt
	w.discoveryAuthoritative = state.DiscoveryAuthoritative
	w.vanishedPrivate = state.VanishedPrivate
	w.vanishedUnknown = state.VanishedUnknown
	w.pendingReconcile = state.PendingReconcile
}
