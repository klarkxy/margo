package watch

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

// Poll runs one full cycle for the engine: discovery when due, access
// probing, pull listing, and open-repo classification against openRepos
// (lowercase repos the caller currently holds open pulls for). The caller
// applies the repo results, records apply failures into Outcome, executes
// the vanished/unwatched handling, and then calls RecordPoll and
// ReconcileDone.
func (w *Watcher) Poll(ctx context.Context, cfg store.Config, openRepos map[string]bool) (Result, error) {
	outcome := &PollOutcome{}
	byOwner := func() (map[string][]string, error) {
		grouped := map[string][]string{}
		for name := range openRepos {
			if owner, _, ok := splitRepo(name); ok {
				grouped[owner] = append(grouped[owner], name)
			}
		}
		return grouped, nil
	}
	w.refreshDiscoveredRepos(ctx, cfg, outcome, byOwner)
	if w.ProbeAccess(ctx, cfg) {
		w.refreshDiscoveredRepos(ctx, cfg, outcome, byOwner)
	}
	if ctx.Err() == nil {
		w.mu.Lock()
		w.initialAccessProbed = true
		w.mu.Unlock()
	}
	repos := w.EffectiveWatchRepos(cfg)
	watched := WatchedRepos(repos)
	if pruner, ok := w.pulls.(interface{ Prune(map[string]bool) }); ok {
		pruner.Prune(watched)
	}
	result := Result{Watched: watched, Outcome: outcome}
	me, err := w.CurrentUser(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			outcome.Cancelled = true
		} else {
			if outcome.Summary.FailureKind == "" {
				outcome.Summary.FailureKind = "identity"
			}
			outcome.RecordRateError(err, w.now())
		}
		return result, err
	}
	result.Me = me
	fetched, valid := w.FetchAllPulls(ctx, repos, outcome)
	result.Repos = make([]RepoPulls, 0, len(repos))
	for i := range fetched {
		if valid[i] {
			result.Repos = append(result.Repos, fetched[i])
		}
	}
	if outcome.OpenPullsErr == nil {
		result.Vanished, result.Unwatched = w.ClassifyOpenRepos(cfg, repos, openRepos)
	}
	return result, nil
}

// PausedPoll runs while paused: execute an initial bounded access probe once
// so repoAccess and discovered are populated for manual commands, and
// thereafter re-probe blocked repos only.
func (w *Watcher) PausedPoll(ctx context.Context, cfg store.Config) {
	w.mu.Lock()
	needInitial := !w.initialAccessProbed
	w.mu.Unlock()
	if needInitial {
		accessCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		w.CheckWatchedRepoAccess(accessCtx, cfg, nil)
		cancel()
		if ctx.Err() == nil {
			w.mu.Lock()
			w.initialAccessProbed = true
			w.mu.Unlock()
		}
		return
	}
	w.RecheckBlockedAccess(ctx, cfg)
}

// WatchedRepos is a helper building the lowercase watched set of a cycle.
func WatchedRepos(repos []store.RepoConfig) map[string]bool {
	watched := map[string]bool{}
	for _, repoCfg := range repos {
		watched[strings.ToLower(repoCfg.Name)] = true
	}
	return watched
}
