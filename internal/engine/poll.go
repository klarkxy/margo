package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func (e *Engine) kickPoll(ctx context.Context) {
	e.pollTimer = e.clock.AfterFunc(0, func() {
		e.send(func() { e.startPoll(ctx) })
	})
}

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

func (e *Engine) startPoll(ctx context.Context) {
	if e.shutdown || e.recoveryFailed || e.polling {
		return
	}
	e.reloadConfig()
	pollCtx := e.bgCtx
	if e.paused {
		cfg := e.cfg
		e.polling = true
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			e.watcher.PausedPoll(pollCtx, cfg)
			e.send(func() {
				e.polling = false
				if e.shutdown {
					return
				}
				e.schedulePoll(ctx)
				e.decideAndDispatch(nil)
			})
		}()
		return
	}
	now := e.clock.Now()
	openRepos := e.openRepos(now)
	probeCandidates := e.unwatchedProbeCandidates(now)
	cfg := e.cfg
	e.polling = true
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		result, err := e.watcher.Poll(pollCtx, cfg, openRepos)
		var probed map[state.PRKey]watch.ProbedPR
		if err == nil && len(probeCandidates) > 0 {
			if prober, ok := e.watcher.(PRProber); ok {
				covered := make(map[string]bool, len(result.Watched)+len(result.Repos)+len(result.Vanished))
				for repo, ok := range result.Watched {
					if ok {
						covered[repo] = true
					}
				}
				for _, res := range result.Repos {
					if res.Repo != "" {
						covered[res.Repo] = true
					}
				}
				for _, repo := range result.Vanished {
					covered[repo] = true
				}
				unwatched := make([]state.PRKey, 0, len(probeCandidates))
				for _, key := range probeCandidates {
					if !covered[key.FullName()] {
						unwatched = append(unwatched, key)
					}
				}
				if len(unwatched) > 0 {
					probed = prober.ProbePRs(pollCtx, unwatched)
				}
			}
		}
		e.send(func() { e.handlePollResult(ctx, result, probed, err) })
	}()
}

func isClosedPRRefusalText(errText string) bool {
	return strings.Contains(errText, " is closed; only open PRs can be reviewed") ||
		strings.Contains(errText, " not found on GitHub (HTTP ")
}

func (e *Engine) hasRecentFailure(pr *prState, now time.Time) bool {
	if pr == nil || len(pr.summaries) == 0 {
		return false
	}
	last := pr.summaries[len(pr.summaries)-1]
	if last.FinishedAt.IsZero() || now.Sub(last.FinishedAt) >= 7*24*time.Hour {
		return false
	}
	if last.Outcome == state.OutcomeFailed || last.Outcome == state.OutcomeTimedOut {
		return true
	}
	view := e.attempts[last.ID]
	return view != nil && view.Publish != nil && view.Publish.Status == "failed"
}

func (e *Engine) unwatchedProbeCandidates(now time.Time) []state.PRKey {
	var keys []state.PRKey
	for key, pr := range e.prs {
		if pr.obs != nil && pr.obs.State == "closed" {
			continue
		}
		if pr.running != nil || e.hasOpenWork(key) || e.hasRecentFailure(pr, now) {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].FullName() != keys[j].FullName() {
			return keys[i].FullName() < keys[j].FullName()
		}
		return keys[i].Number > keys[j].Number
	})
	return keys
}

func (e *Engine) openRepos(now time.Time) map[string]bool {
	open := map[string]bool{}
	for key, pr := range e.prs {
		if pr.obs != nil && pr.obs.State == "open" {
			open[key.FullName()] = true
			continue
		}
		if pr.obs == nil && e.hasRecentFailure(pr, now) {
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

func (e *Engine) handlePollResult(ctx context.Context, result watch.Result, probed map[state.PRKey]watch.ProbedPR, err error) {
	e.polling = false
	if e.shutdown {
		return
	}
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
	for repo, ok := range result.Watched {
		if ok {
			watched[repo] = true
		}
	}
	for _, res := range result.Repos {
		if res.Repo != "" {
			watched[res.Repo] = true
		}
		if res.Skipped {
			continue
		}
		if res.Err != nil {
			e.logOnce("pulls:"+res.Repo, "poll %s: %v", res.Repo, res.Err)
			outcome.RepoFailure(res.Repo, res.Err, now)
			continue
		}
		delete(e.loggedOnce, "pulls:"+res.Repo)
		if err := e.applyRepoPulls(res, now); err != nil {
			outcome.RepoFailure(res.Repo, err, now)
			continue
		}
		if err := e.watcher.SavePullsCache(res); err != nil {
			e.logf("save pulls cache %s: %v", res.Repo, err)
		}
	}
	vanishedSet := map[string]bool{}
	failed := map[string]error{}
	for _, repo := range result.Vanished {
		vanishedSet[repo] = true
		for key, pr := range e.prs {
			if key.FullName() != repo {
				continue
			}
			if pr.obs != nil && pr.obs.State == "closed" {
				continue
			}
			observedOpen := pr.obs != nil && pr.obs.State == "open"
			if observedOpen || pr.running != nil || e.hasOpenWork(key) || e.hasRecentFailure(pr, now) {
				if err := e.closePull(key); err != nil {
					failed[repo] = err
				}
			} else {
				markPullClosedState(pr)
			}
		}
	}
	for key, p := range probed {
		if p.Closed {
			if err := e.closePull(key); err != nil {
				e.logf("close probed %s: %v", key, err)
			}
			continue
		}
		if p.Pull.State == "open" {
			e.observeOpenPull(key, p.Pull, now)
		}
	}
	unwatchedSet := map[string]bool{}
	for _, repo := range result.Unwatched {
		unwatchedSet[repo] = true
	}
	openNow := e.openRepos(now)
	e.watcher.ReconcileDone(watched, openNow, vanishedSet, unwatchedSet, failed)
	e.watcher.RecordPoll(ctx, *outcome)
	e.schedulePoll(ctx)
	e.decideAndDispatch(nil)
}

func (e *Engine) hasOpenWork(key state.PRKey) bool {
	return e.book.HasPendingDraft(key) || e.book.Request(key) != nil
}

func (e *Engine) observeOpenPull(key state.PRKey, pull gh.Pull, now time.Time) {
	pr := e.pr(key)
	headSeen := now
	reviewers := pull.RequestedReviewers
	if pr.obs != nil {
		if strings.EqualFold(pr.obs.HeadSHA, pull.HeadSHA) && !pr.obs.HeadSeenAt.IsZero() {
			headSeen = pr.obs.HeadSeenAt
		}
		if reviewers == nil {
			reviewers = pr.obs.RequestedReviewers
		}
	}
	if pr.obs == nil || pr.obs.State != "open" || !strings.EqualFold(pr.obs.HeadSHA, pull.HeadSHA) {
		pr.gen++
	}
	pr.obs = &policy.Observation{
		State:              "open",
		Draft:              pull.Draft,
		Locked:             pull.Locked,
		Author:             pull.Author,
		AuthorAssociation:  pull.AuthorAssociation,
		RequestedReviewers: reviewers,
		HeadSHA:            pull.HeadSHA,
		HeadSeenAt:         headSeen,
	}
	if pull.Title != "" {
		pr.title = pull.Title
	}
	if pull.HTMLURL != "" {
		pr.htmlURL = pull.HTMLURL
	}
	pr.dirty = true
}

func (e *Engine) applyRepoPulls(res watch.RepoPulls, now time.Time) error {
	seen := map[int]bool{}
	for _, pull := range res.Pulls {
		seen[pull.Number] = true
		key := state.NewPRKey(res.Owner, res.RepoName, pull.Number)
		e.observeOpenPull(key, pull, now)
	}
	var firstErr error
	for key, pr := range e.prs {
		if key.FullName() != res.Repo || seen[key.Number] {
			continue
		}
		if pr.obs != nil && pr.obs.State == "closed" {
			continue
		}
		observedOpen := pr.obs != nil && pr.obs.State == "open"
		if observedOpen || pr.running != nil || e.hasOpenWork(key) || e.hasRecentFailure(pr, now) {
			if err := e.closePull(key); err != nil {
				e.logf("close %s: %v", key, err)
				if firstErr == nil {
					firstErr = err
				}
			}
		} else {
			markPullClosedState(pr)
		}
	}
	return firstErr
}

func markPullClosedState(pr *prState) {
	if pr == nil {
		return
	}
	pr.obs = &policy.Observation{State: "closed"}
	pr.decision = policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonClosed}
	pr.checks = nil
	pr.dirty = true
}

func (e *Engine) closePull(key state.PRKey) error {
	pr := e.prs[key]
	if pr == nil {
		return nil
	}
	markPullClosedState(pr)
	if pr.running != nil && (pr.running.cause == "" || pr.running.cause == causeSuperseded) {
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
	configuredPath := e.configuredRepoPath(key)
	baseCtx := e.bgCtx
	e.bgWG.Add(1)
	go func(key state.PRKey, path string) {
		defer e.bgWG.Done()
		gitDir := path
		if gitDir == "" {
			cached, err := runner.CachedRepoDir(key.Owner, key.Repo)
			if err != nil {
				return
			}
			if _, err := os.Stat(filepath.Join(cached, ".git")); err != nil {
				return
			}
			gitDir = cached
		}
		refCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
		defer cancel()
		if cmd, err := gitx.Command(refCtx, gitDir, "update-ref", "-d", fmt.Sprintf("refs/margo/pull/%d/head", key.Number)); err == nil {
			_ = perf.Run(refCtx, cmd)
		}
	}(key, configuredPath)
	return firstErr
}

func (e *Engine) configuredRepoPath(key state.PRKey) string {
	for _, repoCfg := range e.cfg.Repos {
		if strings.EqualFold(strings.TrimSpace(repoCfg.Name), key.FullName()) && strings.TrimSpace(repoCfg.Path) != "" {
			return repoCfg.Path
		}
	}
	return ""
}
