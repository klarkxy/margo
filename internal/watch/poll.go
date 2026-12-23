package watch

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func (w *Watcher) Poll(ctx context.Context, cfg store.Config, openRepos map[string]bool) (Result, error) {
	parent := ctx
	started := w.now()
	outcome := &PollOutcome{RoundBudget: w.roundBudget}
	defer func() { outcome.Elapsed = w.now().Sub(started) }()
	byOwner := func() (map[string][]string, error) {
		grouped := map[string][]string{}
		for name := range openRepos {
			if owner, _, ok := splitRepo(name); ok {
				grouped[owner] = append(grouped[owner], name)
			}
		}
		return grouped, nil
	}
	ctx, cancel := context.WithTimeout(ctx, w.roundBudget-w.probeReserve)
	defer cancel()
	ctx, err := w.startRound(ctx, cfg)
	if err != nil {
		outcome.Cancelled = errors.Is(err, context.Canceled)
		outcome.Summary.FailureKind = "identity"
		outcome.RecordRateError(err, w.now())
		return Result{Outcome: outcome}, err
	}
	// Bound preparatory work as well, so repeatedly slow enumeration or
	// permission checks cannot consume every chance to read known PR lists.
	budget := w.roundBudget - w.probeReserve
	sourceBudget := budget / 4
	w.mu.Lock()
	if !w.currentLocked(checkFor(ctx)) {
		w.mu.Unlock()
		outcome.Cancelled = true
		return Result{Outcome: outcome}, context.Canceled
	}
	progress := maps.Clone(w.discovery.progress)
	if progress == nil {
		progress = make(gh.RepoProgress)
	}
	previousProgress := w.discovery.progress
	w.discovery.progress = nil // Only a current, uncanceled poll can return these cursors.

	now := w.now()
	for _, owner := range WatchedOwners(cfg) {
		row := w.discovery.owners[strings.ToLower(owner)]
		if row.State != "complete" && (w.discovery.force || !now.Before(row.NextDiscoveryAt)) &&
			(row.Primary.ErrorCode == "timeout" || row.Affiliated.ErrorCode == "timeout") {
			sourceBudget = progress.VerificationBudget(budget)
			break
		}
	}
	w.mu.Unlock()
	// Even extended verification leaves 5% for access and 15% for lists.
	prepare, done := context.WithTimeout(ctx, max(budget/2, sourceBudget+budget/20))
	prepare = gh.WithRepoProgress(prepare, progress)
	sources, finishSources := context.WithTimeout(prepare, sourceBudget)
	w.refreshDiscoveredRepos(sources, cfg, outcome, byOwner)
	outcome.recordDeadline(sources)
	finishSources()
	if w.ProbeAccess(prepare, cfg) {
		w.refreshDiscoveredRepos(prepare, cfg, outcome, byOwner)
	}
	w.mu.Lock()
	if !w.currentLocked(checkFor(ctx)) {
		w.mu.Unlock()
		done()
		outcome.Cancelled = true
		return Result{Outcome: outcome}, context.Canceled
	}
	outcome.recordDeadline(prepare)
	if prepare.Err() == nil {
		w.initialAccessProbed = true
		w.discovery.force = false
	}
	w.mu.Unlock()
	done()
	repos := w.EffectiveWatchRepos(cfg)
	watched := WatchedRepos(repos)
	if pruner, ok := w.pulls.(interface{ Prune(map[string]bool) }); ok {
		pruner.Prune(watched)
	}
	result := Result{Watched: watched, Outcome: outcome}
	check := checkFor(ctx)
	result.Me = check.Reviewer()
	fetched, valid := w.FetchAllPulls(ctx, repos, outcome)
	w.mu.Lock()
	current := w.currentLocked(check)
	if current && !errors.Is(ctx.Err(), context.Canceled) && len(progress) > 0 {
		w.discovery.progress = progress
		w.discovery.progressIdentity = check
		if progress.PendingVerification() {
			start := func() { progress.StartVerification(w.readContext(parent), check) }
			if w.staged {
				w.launchVerification = start
			} else {
				start()
			}
		}
	}
	w.mu.Unlock()
	if !w.staged {
		if !current || errors.Is(ctx.Err(), context.Canceled) {
			previousProgress.CancelExcept(nil)
		} else {
			previousProgress.CancelExcept(progress)
		}
	}
	if !current || errors.Is(ctx.Err(), context.Canceled) {
		outcome.Cancelled = true
		return Result{Outcome: outcome}, context.Canceled
	}
	w.recordScans(ctx, cfg, repos, fetched, valid, outcome)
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

// PollDiscoveryOnly refreshes metadata and permissions without opening a
// PR list, dispatching work or advancing coverage while paused.
func (w *Watcher) PollDiscoveryOnly(ctx context.Context, cfg store.Config) error {
	ctx, cancel := context.WithTimeout(ctx, min(w.roundBudget, 90*time.Second))
	defer cancel()
	ctx, err := w.startRound(ctx, cfg)
	if err != nil {
		return err
	}
	// A paused refresh always enumerates from scratch, with the same
	// duplicate checks as a normal poll and no resumable output.
	ctx = gh.WithRepoProgress(ctx, make(gh.RepoProgress))
	w.refreshDiscoveredRepos(ctx, cfg, nil, w.openRepos)
	if w.ProbeAccess(ctx, cfg) {
		w.refreshDiscoveredRepos(ctx, cfg, nil, w.openRepos)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.currentLocked(checkFor(ctx)) {
		return context.Canceled
	}
	// This generation enumerated from scratch. Its predecessor cannot resume.
	if !w.staged {
		w.discovery.progress.CancelExcept(nil)
	}
	w.discovery.progress = nil
	w.discovery.progressIdentity = nil
	w.discovery.force = false
	w.initialAccessProbed = true
	return ctx.Err()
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
