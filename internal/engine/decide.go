package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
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
	in := policy.Input{
		VerificationPending: pr.verificationPending,
		Now:                 now,
		Settings:            e.settings,
		AutoPost:            e.cfg.Watch.AutoPost,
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
	}
	return in
}

func (e *Engine) decideAndDispatch(keys []state.PRKey) {
	now := e.clock.Now()
	e.pruneWatchStarts(now)
	if keys == nil {
		keys = make([]state.PRKey, 0, len(e.prs))
		for k := range e.prs {
			keys = append(keys, k)
		}
		prKeyOrder(keys)
	}
	for _, key := range keys {
		pr, ok := e.prs[key]
		if !ok {
			continue
		}
		e.applyDecision(pr, policy.Decide(e.input(pr, now)), now)
	}
	e.dispatch(now)
	e.publishSnapshot("")
}

func (e *Engine) applyDecision(pr *prState, d policy.Decision, now time.Time) {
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
	if pr.timerStop != nil {
		pr.timerStop()
		pr.timerStop = nil
	}
	if !e.shutdown && d.Action == policy.ActionWait && d.At.After(now) {
		key := pr.key
		delay := d.At.Sub(now)
		pr.timerStop = e.clock.AfterFunc(delay, func() {
			e.send(func() {
				if p, ok := e.prs[key]; ok {
					p.timerStop = nil
				}
				e.decideAndDispatch([]state.PRKey{key})
			})
		})
	}
	if !e.shutdown && !e.paused && d.NeedChecks && pr.obs != nil && !pr.checksInFlight {
		stale := pr.checks == nil || !strings.EqualFold(pr.checksSha, pr.obs.HeadSHA) ||
			(e.settings.Interval > 0 && now.Sub(pr.checksAt) >= e.settings.Interval)
		if stale {
			pr.checksInFlight = true
			key := pr.key
			owner, repo := pr.key.Owner, pr.key.Repo
			sha := pr.obs.HeadSHA
			interval := e.settings.Interval
			checksCtx := e.bgCtx
			e.bgWG.Add(1)
			go func() {
				defer e.bgWG.Done()
				stateOut, err := e.watcher.HeadChecks(checksCtx, interval, owner, repo, sha)
				e.send(func() {
					p, ok := e.prs[key]
					if !ok {
						return
					}
					p.checksInFlight = false
					if e.shutdown {
						return
					}
					logKey := "checks:" + key.String()
					if err != nil {
						if !errors.Is(err, context.Canceled) {
							e.logOnce(logKey, "head checks %s: %v", key, err)
						}
					} else {
						delete(e.loggedOnce, logKey)
					}
					p.checks = &policy.Checks{State: stateOut, Failed: err != nil}
					p.checksSha = sha
					p.checksAt = e.clock.Now()
					e.decideAndDispatch([]state.PRKey{key})
				})
			}()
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
	for e.runningCount() < e.concurrency() {
		var pick *prState
		for class := 0; class < 3 && pick == nil; class++ {
			for _, k := range keys {
				pr := e.prs[k]
				if !pr.ready || pr.running != nil || pr.publishing || attemptClass(pr.decision) != class {
					continue
				}
				if pick == nil || pr.readyAt.Before(pick.readyAt) {
					pick = pr
				}
			}
		}
		if pick == nil {
			break
		}
		d := policy.Decide(e.input(pick, now))
		e.applyDecision(pick, d, now)
		if d.Action != policy.ActionRun {
			continue
		}
		if !e.startAttempt(pick, now) {
			pick.ready = false
			continue
		}
		if d.Trigger == policy.TriggerWatch {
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
