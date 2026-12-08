package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

// kickPoll schedules the first poll immediately.
func (e *Engine) kickPoll(ctx context.Context) {
	e.pollTimer = e.clock.AfterFunc(0, func() {
		e.send(func() { e.startPoll(ctx) })
	})
}

// schedulePoll arms the next poll timer; interval is the watch interval, or
// min(interval, blocked) while paused.
func (e *Engine) schedulePoll(ctx context.Context) {
	if e.shutdown {
		return
	}
	interval := e.settings.Interval
	if interval <= 0 {
		interval = 2 * time.Minute
	}
	if e.paused && interval > e.watcher.BlockedInterval() {
		interval = e.watcher.BlockedInterval()
	}
	e.pollTimer = e.clock.AfterFunc(interval, func() {
		e.send(func() { e.startPoll(ctx) })
	})
}

// startPoll begins one poll cycle when none is running.
func (e *Engine) startPoll(ctx context.Context) {
	if e.shutdown || e.polling {
		return
	}
	e.reloadConfig()
	if e.paused {
		e.polling = true
		go func() {
			e.watcher.PausedPoll(ctx, e.cfg)
			e.send(func() {
				e.polling = false
				e.schedulePoll(ctx)
				e.decideAndDispatch(nil)
			})
		}()
		return
	}
	openRepos := e.openRepos()
	cfg := e.cfg
	e.polling = true
	go func() {
		result, err := e.watcher.Poll(ctx, cfg, openRepos)
		e.send(func() { e.handlePollResult(ctx, result, err) })
	}()
}

// openRepos are the lowercase repos of PRs the engine holds with observed
// state open, plus repos of docs that have open drafts or a request.
func (e *Engine) openRepos() map[string]bool {
	open := map[string]bool{}
	for key, pr := range e.prs {
		if pr.obs != nil && pr.obs.State == "open" {
			open[key.FullName()] = true
		}
	}
	for _, key := range e.book.Keys() {
		if open[key.FullName()] {
			continue
		}
		if e.book.Request(key) != nil || e.book.HasOpenDraft(key) {
			open[key.FullName()] = true
		}
	}
	return open
}

// handlePollResult applies one finished poll inside the actor.
func (e *Engine) handlePollResult(ctx context.Context, result watch.Result, err error) {
	e.polling = false
	now := e.clock.Now()
	if err != nil {
		e.logOnce("poll", "poll: %v", err)
		if result.Outcome != nil {
			e.watcher.RecordPoll(ctx, *result.Outcome)
		}
		e.schedulePoll(ctx)
		return
	}
	delete(e.loggedOnce, "poll")
	if result.Me != "" {
		e.me = result.Me
	}
	if result.Outcome == nil {
		result.Outcome = &watch.PollOutcome{}
	}
	outcome := result.Outcome
	watched := map[string]bool{}
	for _, res := range result.Repos {
		watched[res.Repo] = true
		if res.Skipped {
			continue
		}
		if res.Err != nil {
			outcome.RepoFailure(res.Repo, res.Err, now)
			continue
		}
		e.applyRepoPulls(res, now)
		if err := e.watcher.SavePullsCache(res); err != nil {
			e.logf("save pulls cache %s: %v", res.Repo, err)
		}
	}
	// Vanished: close every PR of the repo the engine knows, including PRs
	// only known from docs when they hold open work.
	vanishedSet := map[string]bool{}
	failed := map[string]error{}
	for _, repo := range result.Vanished {
		vanishedSet[repo] = true
		for key, pr := range e.prs {
			if key.FullName() != repo {
				continue
			}
			observedOpen := pr.obs != nil && pr.obs.State == "open"
			if !observedOpen && !(pr.obs == nil && e.hasOpenWork(key)) {
				continue
			}
			if err := e.closePull(ctx, key); err != nil {
				failed[repo] = err
			}
		}
	}
	unwatchedSet := map[string]bool{}
	for _, repo := range result.Unwatched {
		unwatchedSet[repo] = true
	}
	openNow := e.openRepos()
	e.watcher.ReconcileDone(watched, openNow, vanishedSet, unwatchedSet, failed)
	e.watcher.RecordPoll(ctx, *outcome)
	e.schedulePoll(ctx)
	// A poll can change scope for every PR (access, discovery), so decide all.
	e.decideAndDispatch(nil)
}

// hasOpenWork reports whether durable state holds an open draft or a request
// for the PR.
func (e *Engine) hasOpenWork(key state.PRKey) bool {
	return e.book.HasOpenDraft(key) || e.book.Request(key) != nil
}

// applyRepoPulls upserts the observations of one repo fetch and closes PRs
// that vanished from the open list.
func (e *Engine) applyRepoPulls(res watch.RepoPulls, now time.Time) {
	seen := map[int]bool{}
	for _, pull := range res.Pulls {
		seen[pull.Number] = true
		key := state.NewPRKey(res.Owner, res.RepoName, pull.Number)
		pr := e.pr(key)
		headSeen := now
		if pr.obs != nil && strings.EqualFold(pr.obs.HeadSHA, pull.HeadSHA) {
			headSeen = pr.obs.HeadSeenAt
		}
		if pr.obs == nil || !strings.EqualFold(pr.obs.HeadSHA, pull.HeadSHA) {
			pr.gen++
		}
		pr.obs = &policy.Observation{
			State:              "open",
			Draft:              pull.Draft,
			Locked:             pull.Locked,
			Author:             pull.Author,
			AuthorAssociation:  pull.AuthorAssociation,
			RequestedReviewers: pull.RequestedReviewers,
			HeadSHA:            pull.HeadSHA,
			HeadSeenAt:         headSeen,
		}
		pr.title = pull.Title
		pr.htmlURL = pull.HTMLURL
		pr.dirty = true
	}
	for key, pr := range e.prs {
		if key.FullName() != res.Repo || seen[key.Number] {
			continue
		}
		observedOpen := pr.obs != nil && pr.obs.State == "open"
		// The PR is missing from the open list: it closed. PRs known only
		// from docs (never observed, e.g. after a restart) close too when
		// they hold an open draft or a request.
		if !observedOpen && !(pr.obs == nil && e.hasOpenWork(key)) {
			continue
		}
		if err := e.closePull(nil, key); err != nil {
			e.logf("close %s: %v", key, err)
		}
	}
}

// closePull marks one PR closed: stops work, stales drafts, clears the
// request, deletes the margo ref and the observation. It returns the first
// durable-state failure so vanished repos can stay held for reconciliation.
func (e *Engine) closePull(ctx context.Context, key state.PRKey) error {
	pr := e.prs[key]
	if pr == nil {
		return nil
	}
	pr.obs = &policy.Observation{State: "closed"}
	pr.checks = nil
	pr.dirty = true
	if pr.running != nil && pr.running.cause == "" {
		pr.running.cause = causeStopped
		pr.running.cancel()
	}
	var firstErr error
	if err := e.book.MarkPRDraftsStale(key.Owner, key.Repo, key.Number); err != nil {
		e.logf("stale drafts %s: %v", key, err)
		firstErr = err
	}
	if err := e.book.ClearRequest(key); err != nil {
		e.logf("clear request %s: %v", key, err)
		if firstErr == nil {
			firstErr = err
		}
	}
	gitDir := e.repoGitDir(key)
	if gitDir != "" {
		refCtx := ctx
		if refCtx == nil {
			refCtx = context.Background()
		}
		if cmd, err := gitx.Command(refCtx, gitDir, "update-ref", "-d", fmt.Sprintf("refs/margo/pull/%d/head", key.Number)); err == nil {
			_ = perf.Run(refCtx, cmd)
		}
	}
	return firstErr
}

// repoGitDir locates the clone whose refs track a watched repo: the
// configured checkout when there is one, otherwise the cached discovery
// clone when it exists.
func (e *Engine) repoGitDir(key state.PRKey) string {
	for _, repoCfg := range e.cfg.Repos {
		if strings.EqualFold(strings.TrimSpace(repoCfg.Name), key.FullName()) && strings.TrimSpace(repoCfg.Path) != "" {
			return repoCfg.Path
		}
	}
	cached, err := runner.CachedRepoDir(key.Owner, key.Repo)
	if err != nil {
		return ""
	}
	if _, err := os.Stat(filepath.Join(cached, ".git")); err != nil {
		return ""
	}
	return cached
}
