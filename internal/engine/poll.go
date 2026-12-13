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
	"github.com/klarkxy/margo/internal/store"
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
	revision := e.scopeRevision
	candidates, versions := e.probeSnapshot(now)
	cfg := e.cfg
	e.polling = true
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		result, err := e.watcher.Poll(pollCtx, cfg, openRepos)
		var probed map[state.PRKey]watch.ProbedPR
		if err == nil {
			missing := missingPulls(result, candidates)
			if len(missing) > 0 {
				// Freeze automatic work for these keys while the direct reads are in flight.
				e.send(func() {
					if e.shutdown || e.scopeRevision != revision {
						return
					}
					for _, key := range missing {
						if e.pullVersion(key) == versions[key] {
							e.pr(key).awaitVerification("awaiting_probe")
						}
					}
					e.publishSnapshot("")
				})
				if prober, ok := e.watcher.(PRProber); ok {
					probed = prober.ProbePRs(pollCtx, missing)
				}
			}
		}
		e.send(func() { e.handlePollResult(ctx, result, probed, err, revision, versions) })
	}()
}

// A refusal is only a hint to verify, never closure evidence.
func needsVerification(text string) bool {
	return strings.Contains(text, " is closed; only open PRs can be reviewed") ||
		strings.Contains(strings.ToLower(text), "not found") || strings.Contains(text, "cannot verify PR")
}

type pullVersion struct {
	scope, seq uint64
	requestID  string
	requested  bool
}

func (e *Engine) pullVersion(key state.PRKey) pullVersion {
	v := pullVersion{scope: e.scopeRevision}
	if pr := e.prs[key]; pr != nil {
		v.seq = pr.observationSeq
	}
	if req := e.book.Request(key); req != nil {
		v.requestID = req.ID
		v.requested = true
	}
	return v
}

func (pr *prState) awaitVerification(reason string) {
	if pr.obs != nil && pr.obs.State == "closed" {
		return
	}
	pr.verificationPending = true
	pr.verificationReason = reason
	pr.dirty = true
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

type probeCandidate struct {
	key       state.PRKey
	localWork bool
}

// Freeze work and versions on the actor. The background poll never reads e.prs.
func (e *Engine) probeSnapshot(now time.Time) ([]probeCandidate, map[state.PRKey]pullVersion) {
	for _, key := range e.book.Keys() {
		if e.hasOpenWork(key) {
			e.pr(key)
		}
	}
	versions := make(map[state.PRKey]pullVersion, len(e.prs))
	var keys []probeCandidate
	scopes := make(map[string]policy.RepoScope)
	for key, pr := range e.prs {
		versions[key] = e.pullVersion(key)
		if pr.obs != nil && pr.obs.State == "closed" {
			if pr.cleanup != nil {
				_ = e.retryCloseCleanup(pr)
			}
			continue
		}
		repo := key.FullName()
		scope, ok := scopes[repo]
		if !ok {
			scope = e.watcher.Scope(e.cfg, repo)
			scopes[repo] = scope
		}
		if scope.Blocked {
			continue
		}
		local := pr.running != nil || pr.verificationPending || e.hasOpenWork(key) || e.hasRecentFailure(pr, now)
		if local || (pr.obs != nil && scope.Watched) {
			keys = append(keys, probeCandidate{key: key, localWork: local})
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i].key, keys[j].key
		if x, y := e.prs[a].lastProbe, e.prs[b].lastProbe; !x.Equal(y) {
			return x.Before(y)
		}
		if a.FullName() != b.FullName() {
			return a.FullName() < b.FullName()
		}
		return a.Number < b.Number
	})
	return keys, versions
}

func missingPulls(result watch.Result, candidates []probeCandidate) []state.PRKey {
	listed := make(map[string]bool, len(result.Repos))
	seen := make(map[state.PRKey]bool)
	for _, res := range result.Repos {
		repo := store.RepoKey(res.Repo)
		listed[repo] = !res.Skipped && res.Err == nil
		if !listed[repo] {
			continue
		}
		for _, p := range res.Pulls {
			if p.State == "open" && p.HeadSHA != "" {
				seen[state.NewPRKey(res.Owner, res.RepoName, p.Number)] = true
			}
		}
	}
	var missing []state.PRKey
	for _, candidate := range candidates {
		key := candidate.key
		if seen[key] {
			continue
		}
		// The inventory can change during Poll. Only real local work warrants
		// a probe outside it. A failed, skipped or access-blocked watched list
		// is not evidence that any individual PR went missing.
		repo := key.FullName()
		complete, attempted := listed[repo]
		if complete || (!attempted && !result.Watched[repo] && candidate.localWork) {
			missing = append(missing, key)
		}
	}
	return missing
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

func (e *Engine) handlePollResult(ctx context.Context, result watch.Result, probed map[state.PRKey]watch.ProbedPR, err error, revision uint64, versions map[state.PRKey]pullVersion) {
	e.polling = false
	if e.shutdown {
		return
	}
	now := e.clock.Now()
	// Advance fairness for actual attempts even if their observations are
	// discarded. A configuration edit must not starve the tail of the queue.
	for key := range probed {
		if pr := e.prs[key]; pr != nil {
			pr.lastProbe = now
		}
	}
	if revision != e.scopeRevision {
		e.kickPoll(ctx)
		return
	}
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
		if e.me != "" && !strings.EqualFold(e.me, result.Me) {
			e.scopeRevision++
			e.me = result.Me
			e.kickPoll(ctx)
			return
		}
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
		e.applyRepoPulls(res, now, versions)
		if err := e.watcher.SavePullsCache(res); err != nil {
			e.logf("save pulls cache %s: %v", res.Repo, err)
		}
	}
	vanishedSet := map[string]bool{}
	failed := map[string]error{}
	for _, repo := range result.Vanished {
		vanishedSet[repo] = true
	}
	for key, p := range probed {
		version, ok := versions[key]
		if !ok || version != e.pullVersion(key) {
			continue
		}
		pr := e.pr(key)
		if !pr.verificationPending {
			continue
		}
		switch {
		case p.State == watch.ProbeClosed && p.Pull.State == "closed" && p.Pull.Number == key.Number:
			if err := e.closePull(key); err != nil {
				failed[key.FullName()] = err
			}
		case p.State == watch.ProbeOpen && p.Pull.State == "open" && p.Pull.Number == key.Number && p.Pull.HeadSHA != "":
			e.observeOpenPull(key, p.Pull, now)
		default:
			pr.awaitVerification(p.Reason)
		}
	}
	unwatchedSet := map[string]bool{}
	for _, repo := range result.Unwatched {
		unwatchedSet[repo] = true
	}
	// The snapshot retries closed PRs without probing them again. Keep the
	// reconciliation hold through repeated I/O failures and asynchronous ref cleanup.
	for key, pr := range e.prs {
		if pr.cleanup != nil && failed[key.FullName()] == nil {
			failed[key.FullName()] = fmt.Errorf("close cleanup pending for %s", key)
		}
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
	pr.observationSeq++
	pr.verificationPending = false
	pr.verificationReason = ""
	if pr.cleanup != nil && pr.cleanup.cancelRef != nil {
		pr.cleanup.cancelRef()
	}
	pr.cleanup = nil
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

func (e *Engine) applyRepoPulls(res watch.RepoPulls, now time.Time, versions map[state.PRKey]pullVersion) {
	for _, pull := range res.Pulls {
		if pull.State != "open" || pull.HeadSHA == "" || pull.Number <= 0 {
			continue
		}
		key := state.NewPRKey(res.Owner, res.RepoName, pull.Number)
		if e.prs[key] != nil && versions[key] != e.pullVersion(key) {
			continue
		}
		e.observeOpenPull(key, pull, now)
	}
}

type closeCleanup struct {
	drafts, request, ref bool
	cancelRef            context.CancelFunc
}

// Called only with confirmed, version-matched closure. Retry failed operations
// individually; drafts carrying a publication intent belong to reconciliation.
func (e *Engine) closePull(key state.PRKey) error {
	pr := e.pr(key)
	if pr.obs != nil && pr.obs.State == "closed" {
		return nil
	}
	pr.observationSeq++
	pr.verificationPending = false
	pr.verificationReason = ""
	pr.obs = &policy.Observation{State: "closed"}
	pr.decision = policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonClosed}
	pr.checks = nil
	pr.dirty = true
	if pr.running != nil && (pr.running.cause == "" || pr.running.cause == causeSuperseded) {
		pr.running.cause = causeStopped
		pr.running.cancel()
	}
	pr.cleanup = &closeCleanup{drafts: true, request: e.book.Request(key) != nil, ref: true}
	return e.retryCloseCleanup(pr)
}

func (e *Engine) retryCloseCleanup(pr *prState) error {
	key, c := pr.key, pr.cleanup
	var firstErr error
	if c.drafts {
		if err := e.book.MarkPRDraftsStale(key.Owner, key.Repo, key.Number); err != nil {
			e.logf("stale drafts %s: %v", key, err)
			firstErr = err
		} else {
			c.drafts = false
		}
	}
	if c.request {
		if err := e.book.ClearRequest(key); err != nil {
			e.logf("clear request %s: %v", key, err)
			if firstErr == nil {
				firstErr = err
			}
		} else {
			c.request = false
			pr.dirty = true
		}
	}
	if c.ref && c.cancelRef == nil {
		path := e.configuredRepoPath(key)
		ctx, cancel := context.WithTimeout(e.bgCtx, 5*time.Second)
		c.cancelRef = cancel
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			defer cancel()
			err := removePullRef(ctx, key, path)
			e.send(func() {
				if pr.cleanup != c {
					return
				}
				c.cancelRef = nil
				c.ref = err != nil
				if err != nil {
					e.logf("remove pull ref %s: %v", key, err)
				}
				if !c.drafts && !c.request && !c.ref {
					pr.cleanup = nil
				}
			})
		}()
	} else if !c.drafts && !c.request && !c.ref {
		pr.cleanup = nil
	}
	return firstErr
}

func removePullRef(ctx context.Context, key state.PRKey, path string) error {
	if path == "" {
		cached, err := runner.CachedRepoDir(key.Owner, key.Repo)
		if err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(cached, ".git")); os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
		path = cached
	}
	cmd, err := gitx.Command(ctx, path, "update-ref", "-d", fmt.Sprintf("refs/margo/pull/%d/head", key.Number))
	if err != nil {
		return err
	}
	return perf.Run(ctx, cmd)
}

func (e *Engine) configuredRepoPath(key state.PRKey) string {
	if r := store.FindRepo(e.cfg, key.FullName()); r != nil && strings.TrimSpace(r.Path) != "" {
		return r.Path
	}
	return ""
}
