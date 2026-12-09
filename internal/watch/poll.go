package watch

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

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

func WatchedRepos(repos []store.RepoConfig) map[string]bool {
	watched := map[string]bool{}
	for _, repoCfg := range repos {
		watched[strings.ToLower(repoCfg.Name)] = true
	}
	return watched
}
