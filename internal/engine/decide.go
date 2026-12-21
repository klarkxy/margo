package engine

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func (e *Engine) reloadConfig() {
	previous, hadConfig := e.cfg, e.haveConfig
	var cfg store.Config
	var revision string
	var err error
	if e.loadActive != nil {
		cfg, revision, err = e.loadActive()
	} else {
		cfg, err = e.loadConfig()
	}
	if err != nil {
		e.logOnce("config", "load config: %v", err)
		return
	}
	delete(e.loggedOnce, "config")
	changed := !e.haveConfig || !reflect.DeepEqual(cfg, e.cfg)
	if changed {
		for _, pr := range e.prs {
			pr.cancelChecks()
			pr.cancelDetail()
		}
		e.scopeRevision++
	}
	e.discovery.revision = revision
	e.cfg = cfg
	e.haveConfig = true
	if changed {
		e.reconfigureWatch(previous, hadConfig)
	}
	settings, err := store.ResolveWatch(cfg)
	if err != nil {
		e.logOnce("settings", "resolve watch settings: %v", err)
	} else {
		delete(e.loggedOnce, "settings")
		e.settings = settings
	}
	e.pool.SetModelPolicy(
		func(endpoint string) string { return store.CanonicalModelEndpoint(cfg, endpoint) },
		func(endpoint string) int { return store.ModelConcurrency(cfg, endpoint) },
		store.DefaultWorkerLimit(cfg),
	)
	if e.onPriority != nil {
		e.onPriority(cfg)
	}
}

func (e *Engine) concurrency() int {
	if e.cfg.Concurrency > 0 {
		return e.cfg.Concurrency
	}
	return 2
}

func (e *Engine) pruneWatchStarts(now time.Time) {
	cutoff := now.Add(-24 * time.Hour)
	kept := e.watchStarts[:0]
	for _, at := range e.watchStarts {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	e.watchStarts = kept
}

func (e *Engine) pruneTokenSpends(now time.Time) {
	cutoff := now.Add(-48 * time.Hour)
	kept := e.tokenSpends[:0]
	for _, s := range e.tokenSpends {
		if s.at.After(cutoff) {
			kept = append(kept, s)
		}
	}
	e.tokenSpends = kept
}

func (e *Engine) recordTokenSpend(at time.Time, repo string, usage *state.Usage, now time.Time) {
	if usage == nil {
		return
	}
	tokens := usage.Total()
	if tokens <= 0 {
		return
	}
	e.pruneTokenSpends(now)
	if !at.After(now.Add(-48 * time.Hour)) {
		return
	}
	e.tokenSpends = append(e.tokenSpends, tokenSpend{
		at:     at,
		repo:   store.RepoKey(repo),
		tokens: tokens,
	})
}

func (e *Engine) dailyTokenUsage(now time.Time, repo string) (globalUsed, repoUsed int64) {
	dayStart, nextDay := policy.DayWindow(now)
	repoKey := store.RepoKey(repo)
	for _, s := range e.tokenSpends {
		if s.at.Before(dayStart) || !s.at.Before(nextDay) {
			continue
		}
		globalUsed += s.tokens
		if repoKey != "" && s.repo == repoKey {
			repoUsed += s.tokens
		}
	}
	return globalUsed, repoUsed
}

func (e *Engine) hasAnyTokenBudget() bool {
	if e.settings.TokensPerDay > 0 {
		return true
	}
	for _, r := range e.cfg.Repos {
		if r.TokensPerDay > 0 {
			return true
		}
	}
	return false
}

func (e *Engine) input(pr *prState, now time.Time) policy.Input {
	tracked, hasPosted, reviewedHeads := e.book.Facts(pr.key)
	var watchStarts []time.Time
	cutoff := now.Add(-24 * time.Hour)
	for _, at := range e.watchStarts {
		if at.After(cutoff) {
			watchStarts = append(watchStarts, at)
		}
	}
	var checks *policy.Checks
	if pr.checks != nil && pr.obs != nil && strings.EqualFold(pr.checksSha, pr.obs.HeadSHA) {
		checks = pr.checks
	}
	scope := e.watcher.Scope(e.cfg, pr.key.FullName())
	if e.discovery.awaitingCoverage && scope.AutoHoldReason == "" {
		scope.AutoHoldReason = "scan_unverified"
	}
	var repoLimit int64
	if repoCfg := store.FindRepo(e.cfg, pr.key.FullName()); repoCfg != nil {
		repoLimit = repoCfg.TokensPerDay
	}
	globalUsed, repoUsed := e.dailyTokenUsage(now, pr.key.FullName())
	in := policy.Input{
		RecheckRetryCI:      e.preflightClient() != nil,
		VerificationPending: pr.verificationPending,
		Now:                 now,
		Settings:            e.settings,
		AutoPost:            e.cfg.EffectiveAutoPost(pr.key.FullName()),
		Me:                  e.me,
		Paused:              e.paused,
		Repo:                scope,
		Pull:                pr.obs,
		Checks:              checks,
		Doc: policy.DocFacts{
			Tracked:        tracked,
			HasPostedDraft: hasPosted,
			ReviewedHeads:  reviewedHeads,
		},
		Attempts:         pr.summaries,
		Request:          e.book.Request(pr.key),
		WatchStarts:      watchStarts,
		BreakerOpenUntil: e.breakerOpenUntilForSelection(e.targetSelectionForPR(pr), now),
		TokenBudget: policy.TokenBudget{
			GlobalUsed: globalUsed,
			RepoUsed:   repoUsed,
			RepoLimit:  repoLimit,
		},
	}
	return in
}

func (e *Engine) decideAndDispatch(keys []state.PRKey) {
	now := e.clock.Now()
	e.pruneWatchStarts(now)
	e.pruneTokenSpends(now)
	if keys == nil {
		keys = make([]state.PRKey, 0, len(e.prs))
		for k := range e.prs {
			keys = append(keys, k)
		}
		prKeyOrder(keys)
		// Let a different PR confirm recovery when only one detail endpoint fails.
		if e.preflightClient() != nil {
			slices.SortStableFunc(keys, func(a, b state.PRKey) int { return e.prs[a].lastProbe.Compare(e.prs[b].lastProbe) })
		}
	}
	for _, key := range keys {
		pr, ok := e.prs[key]
		if !ok {
			continue
		}
		e.applyDecision(pr, policy.Decide(e.input(pr, now)), now)
	}
	e.resumeReconciles()
	e.retryDeferredPublications(now)
	e.dispatch(now)
	e.publishSnapshot("")
}

func (e *Engine) applyDecision(pr *prState, d policy.Decision, now time.Time) {
	d = e.nextAction(pr, pr.recoveredDecision(d, now), now)
	if d.Reason == policy.ReasonVerificationPending && !pr.lastProbe.IsZero() && pr.detail == nil && !e.probeActive(pr.key) && !e.paused && d.At.IsZero() {
		if at := pr.lastProbe.Add(e.settings.Interval); at.After(now) {
			d.At = at
		}
	}
	if pr.decision != d {
		pr.dirty = true
	}
	pr.decision = d
	if d.Tracked {
		if err := e.book.SetTracked(pr.key); err != nil {
			e.logf("track %s: %v", pr.key, err)
		}
	}
	if d.ClearRequest && d.Reason != policy.ReasonClosed {
		if err := e.book.ClearRequest(pr.key); err != nil {
			e.logf("clear request %s: %v", pr.key, err)
		}
	}
	if pr.running != nil && (pr.running.cause == "" || pr.running.cause == causeSuperseded) {
		switch d.Stop {
		case policy.StopAll:
			pr.running.cause = causeStopped
			pr.running.cancel()
		case policy.StopWatch:
			if pr.running.attempt.Trigger == policy.TriggerWatch {
				pr.running.cause = causeStopped
				pr.running.cancel()
			}
		}
	}
	if pr.running != nil && pr.running.cause == "" && pr.obs != nil &&
		pr.running.attempt.Head != "" && !strings.EqualFold(pr.running.attempt.Head, pr.obs.HeadSHA) {
		pr.running.cause = causeSuperseded
		pr.running.cancel()
	}
	pr.timerEpoch++
	if pr.timerStop != nil {
		pr.timerStop()
		pr.timerStop = nil
	}
	if !e.shutdown && d.Action == policy.ActionWait && d.At.After(now) && !isReadWait(d.Reason) {
		epoch, version := pr.timerEpoch, e.pullVersion(pr.key)
		key := pr.key
		delay := d.At.Sub(now)
		pr.timerStop = e.clock.AfterFunc(delay, func() {
			e.send(func() {
				if e.shutdown || e.prs[key] != pr || pr.timerEpoch != epoch || version != e.pullVersion(key) {
					return
				}
				pr.timerStop = nil
				e.decideAndDispatch(nil)
			})
		})
	}
	if !e.shutdown && !e.paused && d.NeedChecks && pr.obs != nil && pr.checksCancel == nil {
		if pr.checks == nil || !strings.EqualFold(pr.checksSha, pr.obs.HeadSHA) ||
			!now.Before(pr.checks.At.Add(policy.CheckInterval(e.settings.Interval))) {
			e.fetchChecks(pr)
		}
	}
	if d.Action == policy.ActionRun && !pr.ready {
		pr.ready = true
		pr.readyAt = now
	}
	if d.Action != policy.ActionRun {
		pr.ready = false
	}
}

func (pr *prState) invalidateChecks() {
	pr.checks = nil
	pr.cancelChecks()
}

// A pause cancels pending reads without forgetting a failed head or its backoff.
func (pr *prState) cancelChecks() {
	pr.checksEpoch++
	if pr.checksCancel != nil {
		pr.checksCancel()
		pr.checksCancel = nil
	}
}

func (e *Engine) fetchChecks(pr *prState) {
	key, sha, me := pr.key, pr.obs.HeadSHA, e.me
	epoch, interval := pr.checksEpoch, policy.CheckInterval(e.settings.Interval)
	version, gen := e.pullVersion(key), pr.gen
	client := e.readClient()
	ctx, cancel := context.WithCancel(e.readContext(e.bgCtx))
	if pr.refreshChecks {
		ctx = watch.WithFreshHeadChecks(ctx)
	}
	pr.checksCancel = cancel
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		defer cancel()
		result, err := e.watcher.HeadChecks(ctx, interval, key.Owner, key.Repo, sha)
		e.send(func() {
			p := e.prs[key]
			if e.readProbe == pr && p == pr && p.checksEpoch == epoch {
				e.readProbe = nil
				defer e.wakeReads()
			}
			if e.shutdown || p != pr || p.checksEpoch != epoch {
				return
			}
			p.checksCancel = nil
			current := e.pullVersion(key)
			if client != e.readClient() || gen != p.gen || version.scope != current.scope || version.requestID != current.requestID || !strings.EqualFold(me, e.me) || p.obs == nil || !strings.EqualFold(p.obs.HeadSHA, sha) {
				e.decideAndDispatch([]state.PRKey{key})
				return
			}
			if errors.Is(err, errReadHeld) {
				e.decideAndDispatch([]state.PRKey{key})
				return
			}
			logKey := "checks:" + key.String()
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					e.logOnce(logKey, "head checks %s: %v", key, err)
				}
				if p.checks != nil && strings.EqualFold(p.checksSha, sha) && p.checks.State == gh.ChecksFailed {
					result = gh.ChecksFailed
				}
			} else {
				delete(e.loggedOnce, logKey)
			}
			p.refreshChecks = false
			p.checks = policy.RecordChecks(p.checks, result, err, e.clock.Now())
			p.checksSha = sha
			e.decideAndDispatch([]state.PRKey{key})
		})
	}()
}

func (e *Engine) dispatch(now time.Time) {
	if e.shutdown || e.recoveryFailed {
		return
	}
	keys := make([]state.PRKey, 0, len(e.prs))
	for k := range e.prs {
		keys = append(keys, k)
	}
	prKeyOrder(keys)
	watchStarted := false
	refreshing := false
	for e.runningCount() < e.concurrency() {
		var pick *prState
		classes := [3]int{0, 1, 2}
		if e.preferFresh {
			classes[1], classes[2] = 2, 1
		}
		for _, class := range classes {
			if pick != nil {
				break
			}
			for _, k := range keys {
				pr := e.prs[k]
				if !pr.ready || pr.running != nil || pr.publishing || attemptClass(pr.decision) != class {
					continue
				}
				if refreshing && pr.refreshChecks {
					continue
				}
				if pr.prepared == nil && e.preflightClient() != nil && (len(e.preparing) >= e.concurrency() || e.preparing[k.FullName()] != nil) {
					continue
				}
				if pick == nil || e.beforeCandidate(pr, pick) {
					pick = pr
				}
			}
		}
		if pick == nil {
			break
		}
		d := policy.Decide(e.input(pick, now))
		e.applyDecision(pick, d, now)
		if pick.decision.Action != policy.ActionRun {
			continue
		}
		repo := pick.key.FullName()
		if client := e.preflightClient(); client != nil {
			if client != e.readClient() {
				pick.ready = false
				continue
			}
			if pick.decision.Trigger == policy.TriggerWatch && pick.refreshChecks && e.settings.WaitForChecks && pick.checks != nil {
				pick.invalidateChecks()
				e.applyDecision(pick, policy.Decide(e.input(pick, now)), now)
				// Refresh one deferred CI result per dispatch, leaving healthy work eligible.
				refreshing = true
				continue
			}
			if pick.prepared == nil {
				if e.preparing == nil {
					e.preparing = make(map[string]*detailRead)
				}
				decision := pick.decision
				e.preparing[repo] = e.readDetail(pick, client, false, &decision)
				pick.ready = false
				e.lastRepo = repo
				continue
			}
		}
		if !e.startAttempt(pick, now) {
			pick.ready = false
			continue
		}
		e.lastRepo = repo
		if d.Trigger == policy.TriggerWatch {
			e.preferFresh = pick.decision.Retry > 0
			watchStarted = true
		}
	}
	if watchStarted {
		for _, k := range keys {
			pr := e.prs[k]
			if pr.running != nil {
				continue
			}
			e.applyDecision(pr, policy.Decide(e.input(pr, now)), now)
		}
	}
}

func attemptClass(d policy.Decision) int {
	if d.Trigger == policy.TriggerManual {
		return 0
	}
	if d.Retry > 0 {
		return 1
	}
	return 2
}

func (e *Engine) runningCount() int {
	n := 0
	for _, pr := range e.prs {
		if pr.running != nil {
			n++
		}
	}
	return n
}

func (e *Engine) targetSelectionForPR(pr *prState) string {
	if pr == nil {
		return e.cfg.Model
	}
	if req := e.book.Request(pr.key); req != nil && strings.TrimSpace(req.Params.Model) != "" {
		return strings.TrimSpace(req.Params.Model)
	}
	repoFullName := pr.key.FullName()
	repoEntry := store.FindRepo(e.cfg, repoFullName)
	author, assoc := "", ""
	if pr.obs != nil {
		author = pr.obs.Author
		assoc = pr.obs.AuthorAssociation
	}
	person := store.FindPerson(e.cfg, author)
	resolved, err := store.ResolveRunFor(e.cfg, store.RunScope{
		Repo:              repoEntry,
		Person:            person,
		RepoName:          repoFullName,
		Author:            author,
		AuthorAssociation: assoc,
	})
	if err == nil && resolved.Model != "" {
		return resolved.Model
	}
	return e.cfg.Model
}

func (e *Engine) breakerOpenUntilForSelection(selection string, now time.Time) time.Time {
	selection = strings.TrimSpace(selection)
	if selection == "" {
		return e.breakers.OpenUntil("", now)
	}
	candidates, _, _, err := store.ExpandModelCandidates(e.cfg, selection)
	if err != nil {
		return e.breakers.OpenUntil(selection, now)
	}
	return e.breakers.OpenUntilForCandidates(candidates, now)
}
