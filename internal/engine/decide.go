package engine

import (
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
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
	// Dispatch callbacks and published snapshots retain this list across
	// reloads, even when the loader reuses its backing array.
	cfg.Providers = slices.Clone(cfg.Providers)
	cfg.Owners = store.CloneOwners(cfg.Owners)
	changed := !e.haveConfig || !reflect.DeepEqual(cfg, e.cfg)
	if changed {
		tuning := hadConfig && samePendingReviewPolicy(previous, cfg)
		for _, pr := range e.prs {
			if ra := pr.running; tuning && ra != nil && ra.target == nil && !ra.pendingRevoked && ra.pendingScope == e.scopeRevision {
				ra.pendingScope = e.scopeRevision + 1
			}
			pr.cancelChecks()
			pr.cancelDetail()
		}
		e.stopReplies()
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
	if !e.followupEnabled() {
		for _, pr := range e.prs {
			if pr.running != nil && pr.running.target != nil && (pr.running.cause == "" || pr.running.cause == causeSuperseded) {
				pr.running.cause = causeStopped
				pr.running.cancel()
			}
		}
	}
	e.pool.SetPolicy(
		store.EffectiveWorkerConcurrency(cfg),
		func(endpoint string) string { return store.CanonicalModelEndpoint(cfg, endpoint) },
		func(endpoint string) int { return store.ModelConcurrency(cfg, endpoint) },
	)
	e.pool.SetDefaultBuckets(store.DefaultWorkerBuckets(cfg))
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

func (e *Engine) dailyTokenBudget(now time.Time, repo string) policy.TokenBudget {
	var budget policy.TokenBudget
	if owner := store.FindOwner(e.cfg, repo); owner != nil {
		budget.OwnerLimit = owner.TokensPerDay
	}
	if rc := store.FindRepo(e.cfg, repo); rc != nil {
		budget.RepoLimit = rc.TokensPerDay
	}
	dayStart, nextDay := policy.DayWindow(now)
	repoKey := store.RepoKey(repo)
	owner, _, _ := strings.Cut(repoKey, "/")
	prefix := owner + "/"
	for _, s := range e.tokenSpends {
		if s.at.Before(dayStart) || !s.at.Before(nextDay) {
			continue
		}
		budget.GlobalUsed += s.tokens
		if strings.HasPrefix(s.repo, prefix) {
			budget.OwnerUsed += s.tokens
			if s.repo == repoKey {
				budget.RepoUsed += s.tokens
			}
		}
	}
	return budget
}

func (e *Engine) hasAnyTokenBudget() bool {
	if e.settings.TokensPerDay > 0 {
		return true
	}
	for _, owner := range e.cfg.Owners {
		if owner.TokensPerDay > 0 {
			return true
		}
	}
	for _, r := range e.cfg.Repos {
		if r.TokensPerDay > 0 {
			return true
		}
	}
	return false
}

func (e *Engine) routeContextForPR(pr *prState) store.RouteContext {
	tracked, hasPosted, _ := e.book.Facts(pr.key)
	ctx := store.RouteContext{
		RepoName:       pr.key.FullName(),
		Me:             e.me,
		HasPostedDraft: tracked && hasPosted,
	}
	if pr.obs != nil {
		ctx.Author = pr.obs.Author
		ctx.AuthorAssociation = pr.obs.AuthorAssociation
		ctx.ReviewersKnown = pr.obs.ReviewersKnown
		ctx.RequestedReviewers = pr.obs.RequestedReviewers
	}
	return ctx
}

func (e *Engine) effectiveAutoPostForPR(pr *prState) bool {
	if pr == nil {
		return false
	}
	enabled, _ := e.cfg.EffectiveAutoPostFor(e.routeContextForPR(pr))
	return enabled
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
		RecheckRetryCI:      e.preflightClient() != nil,
		VerificationPending: pr.verificationPending,
		Now:                 now,
		Settings:            e.settings,
		Routes:              store.EffectiveRoutesFor(e.cfg, pr.key.FullName()),
		RepoName:            pr.key.FullName(),
		AutoPost:            e.effectiveAutoPostForPR(pr),
		Me:                  e.me,
		Paused:              e.paused,
		Repo:                scope,
		Pull:                pr.obs,
		Checks:              checks,
		Doc: policy.DocFacts{
			Tracked:        tracked,
			HasPostedDraft: hasPosted,
			ReviewedHeads:  reviewedHeads,
			CoveredHeads:   e.book.CoveredHeads(pr.key),
		},
		LastFinishedID:   e.batchBasis(pr),
		Attempts:         pr.summaries,
		Request:          e.book.Request(pr.key),
		WatchStarts:      watchStarts,
		BreakerOpenUntil: e.breakerOpenUntilForSelection(e.targetSelectionForPR(pr), now),
		TokenBudget:      e.dailyTokenBudget(now, pr.key.FullName()),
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
	if pr.obs != nil {
		e.replies.recordObservedHead(pr.key, pr.obs.State, pr.obs.HeadSHA)
	}
	if d.Trigger == policy.TriggerBatchRetry && d.RequestID != "" && e.batchCleanup[pr.key] == d.RequestID {
		d = policy.Decision{Action: policy.ActionWait, Reason: policy.ReasonPersistenceFailed, MatchedRuleIndex: -1}
	}
	if !d.NeedChecks && pr.checksCancel != nil {
		pr.cancelChecks()
	}
	d = e.nextAction(pr, e.recoveredDecision(pr, d, now), now)
	if d.NeedChecks && pr.checksHeldUntil.After(now) {
		d.NeedChecks = false
		d.At = pr.checksHeldUntil
		if d.Reason == policy.ReasonChecksPending {
			deadline := pr.obs.HeadSeenAt.Add(policy.ChecksPendingLimit)
			if deadline.Before(d.At) {
				d.At = deadline
			}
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
			if pr.running.attempt.Trigger == policy.TriggerWatch || pr.running.target != nil {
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
		delay := d.At.Sub(e.clock.Now())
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
	pr.checksHeldUntil = time.Time{}
	pr.cancelChecks()
}

// A pause cancels pending reads without forgetting a failed head or its backoff.
func (pr *prState) cancelChecks() {
	if pr.checksCancel != nil {
		pr.checksCancel()
		pr.checksCancel = nil
	}
}

func (e *Engine) dispatch(now time.Time) {
	if e.shutdown || e.recoveryFailed {
		e.pool.SetPriorityWaiters(nil, 0)
		return
	}
	keys := make([]state.PRKey, 0, len(e.prs))
	for k := range e.prs {
		keys = append(keys, k)
	}
	prKeyOrder(keys)
	e.dispatchReady(keys, now)
	// Planning can consume a pending deadline before its timer callback.
	// Dispatch before reserving more reads against the old capacity.
	for e.planChecks(keys, now) {
		e.dispatchReady(keys, now)
	}
	e.dispatchRechecks(keys, now)
}

func (e *Engine) availablePRSlots() int {
	prSlots := e.concurrency() - e.runningCount()
	if prSlots <= 0 {
		return 0
	}
	workerSlots := e.pool.AvailableSlots()
	if workerSlots < prSlots {
		return workerSlots
	}
	return prSlots
}

func (e *Engine) admissionEndpointsForPR(pr *prState) []string {
	sel := strings.TrimSpace(e.targetSelectionForPR(pr))
	if sel == "" {
		return nil
	}
	if !store.IsPoolSyntax(sel) {
		return []string{store.CanonicalModelEndpoint(e.cfg, sel)}
	}
	members, poolCfg, _, err := store.ExpandModelCandidates(e.cfg, sel)
	if err != nil || len(members) == 0 {
		return nil
	}
	healthy := make([]string, 0, len(members))
	for _, member := range members {
		if e.breakers.IsAvailableFor(breakerKeyFor(e.cfg, member), "", e.clock.Now()) {
			healthy = append(healthy, store.CanonicalModelEndpoint(e.cfg, member))
		}
	}
	if len(healthy) == 0 {
		for _, member := range members {
			healthy = append(healthy, store.CanonicalModelEndpoint(e.cfg, member))
		}
	}
	if poolCfg != nil && poolCfg.EffectiveStrategy() == store.PoolStrategyFailover && len(healthy) > 0 {
		return healthy[:1]
	}
	// Admission compares sets. The runner gets the original order from the
	// model configuration, including the round-robin cursor and failover order.
	slices.Sort(healthy)
	return slices.Compact(healthy)
}

func (e *Engine) poolCanStartPR(pr *prState) bool {
	return e.pool.CanReserveLane(e.admissionEndpointsForPR(pr)...)
}

const expressConcurrency = 1

func isDirectLocalVia(via string) bool {
	switch strings.ToLower(strings.TrimSpace(via)) {
	case "cli", ViaCLIRetry, "tray", "api", "legacy":
		return true
	default:
		return false
	}
}

func (e *Engine) priorityRequest(pr *prState, d policy.Decision) *state.Request {
	if pr == nil || d.Trigger != policy.TriggerManual {
		return nil
	}
	req := e.book.Request(pr.key)
	if req == nil || d.RequestID != "" && req.ID != d.RequestID || !isDirectLocalVia(req.Via) {
		return nil
	}
	return req
}

func (e *Engine) isPriorityDecision(pr *prState, d policy.Decision) bool {
	return e.priorityRequest(pr, d) != nil
}

func (e *Engine) isPriorityPR(pr *prState) bool {
	return pr != nil && e.isPriorityDecision(pr, pr.decision)
}

func (e *Engine) runningBreakdown() (total, priority int) {
	for _, pr := range e.prs {
		if pr.running != nil {
			total++
			if pr.running.attempt.Priority {
				priority++
			}
		}
	}
	return total, priority
}

func (e *Engine) dispatchReady(keys []state.PRKey, now time.Time) {
	for _, k := range keys {
		e.checkPreflight(e.prs[k])
	}
	watchStarted := false
	for {
		workerSlots := e.pool.AvailableSlots()
		base := e.concurrency()
		total, priorityRunning := e.runningBreakdown()
		// Reads and running attempts share the PR budget. A cached result
		// needs a free slot again before it can turn into a running attempt.
		preparing := len(e.preparing) + len(e.preparingPriority)
		inFlight := total + preparing
		priorityActive := priorityRunning + len(e.preparingPriority)
		// A read-ahead can coexist with a prepared PR, but it cannot
		// occupy the express slot a second time when background work runs.
		openSlots := base + expressConcurrency - inFlight
		priorityLimit := base - priorityRunning
		canRunPriority := openSlots > 0 && priorityLimit > 0
		canRunNormal := total < base && inFlight < base+min(priorityActive, expressConcurrency) && workerSlots > 0
		refreshes := e.priorityRefreshes(keys)
		// Each protected refresh is already counted in inFlight. Only that
		// read can turn its slot into a start without another PR opening.
		protectedSlots := min(priorityLimit, openSlots+len(refreshes))
		if !canRunNormal && !canRunPriority {
			e.pool.SetPriorityWaiters(refreshes, protectedSlots)
			break
		}

		preflight := e.preflightClient() != nil
		// The single read-ahead can overlap a full pool without consuming
		// either a normal PR slot or the last worker for an unrelated model.
		normalReads := preparing - min(len(e.preparingPriority), expressConcurrency)
		canPrepareNormal := total+normalReads < base && normalReads < workerSlots
		canPreparePriority := canRunPriority && priorityActive < base &&
			(preparing < workerSlots || len(e.preparingPriority) < expressConcurrency)
		var priorityReads, prepared []*prState
		var pick *prState
		for _, k := range keys {
			pr := e.prs[k]
			if !pr.ready || pr.running != nil || pr.publishing || e.replies.isWriting(k.FullName()) {
				continue
			}
			prio := e.isPriorityPR(pr)
			needsRead := preflight && pr.preparedDetail() == nil
			if prio {
				if !canRunPriority {
					continue
				}
				if needsRead {
					if canPreparePriority && e.preparingPriority[k] == nil {
						priorityReads = append(priorityReads, pr)
					}
					continue
				}
				prepared = append(prepared, pr)
				continue
			}
			if !canRunNormal || needsRead && (!canPrepareNormal || e.preparing[k.FullName()] != nil) {
				continue
			}
			if pr.decision.Trigger == policy.TriggerBatchRetry {
				preparedBatch := pr.preflight != nil && pr.preflight.batch
				if !e.batchSlotAvailable() || !preparedBatch && now.Before(e.lastBatchStart.Add(batchStartInterval)) {
					continue
				}
			}
			// Only background attempts wait behind an active half-open probe.
			// Priority (manual) requests intentionally bypass breaker holds
			// (matching policy.Decide), while pool selections with a healthy
			// backup still steer them away from the probed member via
			// healthyKeyForAttempt.
			if e.breakerProbeBlocksPR(pr, now) {
				continue
			}
			if !e.pool.CanPrepare(false, e.admissionEndpointsForPR(pr)...) {
				continue
			}
			if pick == nil || e.beforeCandidate(pr, pick) {
				pick = pr
			}
		}
		slices.SortFunc(prepared, e.comparePriority)
		var waiting [][]string
		for _, pr := range prepared {
			waiting = append(waiting, e.admissionEndpointsForPR(pr))
		}
		// Keep expired but previously verified requests behind fresh ones
		// until the actor can start their refresh. Clearing them first would
		// synchronously wake a background waiter on the same model.
		queue := review.PriorityQueue{
			Ready: waiting, Refreshing: refreshes,
			OpenSlots: openSlots, Limit: protectedSlots,
		}
		for _, pr := range priorityReads {
			if pr.preflight != nil {
				queue.Expired = append(queue.Expired, e.admissionEndpointsForPR(pr))
			}
		}
		if i, lane := e.pool.TryAdmitPriorityQueue(queue); lane != nil {
			pr := prepared[i]
			e.applyDecision(pr, policy.Decide(e.input(pr, now)), now)
			if pr.decision.Action != policy.ActionRun || !e.isPriorityPR(pr) || !e.detailReady(pr) {
				if pr.preflight != nil && pr.preflight.detail == nil {
					e.pool.RequeueExpiredPriority(lane)
				} else {
					e.pool.RollbackPriority(lane)
				}
				continue
			}
			repo := pr.key.FullName()
			if !e.tryEnterActorRepo(repo) {
				e.pool.RollbackPriority(lane)
				continue
			}
			started := e.startAttemptWithLane(pr, now, nil, lane)
			e.leaveActorRepo(repo)
			if !started {
				e.pool.RollbackPriority(lane)
				pr.ready = false
			}
			continue
		}
		// Check admission only after publishing this scan's waiters. A refresh
		// may have just started or timed out. A GET can still run in parallel.
		if pick != nil && (!preflight || pick.preparedDetail() != nil) && !e.poolCanStartPR(pick) {
			pick = nil
		}
		// A completed read already waiting on the same endpoints covers the
		// next opening. Let a different model prepare even if that one is full.
		var refresh *prState
		var oldest time.Time
		hasViableWaiter := workerSlots == 0 && slices.ContainsFunc(waiting, func(models []string) bool {
			return e.pool.CanPrepare(true, models...)
		})
		for _, pr := range priorityReads {
			endpoints := e.admissionEndpointsForPR(pr)
			if waitingForEndpoints(waiting, endpoints) {
				continue
			}
			if cached := pr.preflight; cached != nil {
				if !e.pool.CanPrepare(true, endpoints...) {
					continue
				}
				// With no free worker, give first reads the next turn. One
				// fresh waiter is enough: completing a slow refresh must
				// not immediately trigger another expired request's GET.
				if workerSlots == 0 {
					at := cached.receivedAt
					if !hasViableWaiter && (refresh == nil || at.Before(oldest) || at.Equal(oldest) && e.comparePriority(pr, refresh) < 0) {
						refresh, oldest = pr, at
					}
					continue
				}
			}
			if pick == nil || e.beforeCandidate(pr, pick) {
				pick = pr
			}
		}
		if pick == nil {
			pick = refresh
		}
		if pick == nil {
			break
		}
		d := policy.Decide(e.input(pick, now))
		e.applyDecision(pick, d, now)
		if pick.decision.Action != policy.ActionRun {
			continue
		}
		prio := e.isPriorityDecision(pick, pick.decision)
		if prio && !canRunPriority || !prio && !canRunNormal {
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
				continue
			}
			if pick.preparedDetail() == nil {
				if prio {
					if !canPreparePriority || e.preparingPriority[pick.key] != nil {
						continue
					}
					if e.preparingPriority == nil {
						e.preparingPriority = make(map[state.PRKey]*detailRead)
					}
					decision := pick.decision
					e.preparingPriority[pick.key] = e.readDetail(pick, client, false, &decision)
					if pick.preflight != nil {
						e.protectPriorityRefresh(pick.key, e.preparingPriority[pick.key])
					}
					pick.ready = false
					continue
				}
				if !canPrepareNormal || e.preparing[repo] != nil {
					continue
				}
				if e.preparing == nil {
					e.preparing = make(map[string]*detailRead)
				}
				decision := pick.decision
				if decision.Trigger == policy.TriggerBatchRetry {
					if e.readStatus(repo, "get_pr").Probe {
						e.readProbe = pick
					}
					e.markBatchStart(now)
				}
				e.preparing[repo] = e.readDetail(pick, client, false, &decision)
				pick.ready = false
				e.lastRepo = repo
				continue
			}
		}
		if prio {
			// A decision that just became ready must join the ordered scan.
			continue
		}
		if !e.detailReady(pick) {
			continue
		}
		lane := e.pool.TryReserveLane(e.admissionEndpointsForPR(pick)...)
		if lane == nil {
			// Capacity changed after the scan. Yield to the actor so a release,
			// refresh completion or timeout can make progress.
			break
		}
		if !e.tryEnterActorRepo(repo) {
			e.pool.ReleaseLane(lane)
			continue
		}
		started := e.startAttemptWithLane(pick, now, nil, lane)
		e.leaveActorRepo(repo)
		if !started {
			e.pool.ReleaseLane(lane)
			pick.ready = false
			continue
		}
		e.lastRepo = repo
		if d.Trigger == policy.TriggerBatchRetry {
			watchStarted = true
		}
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

func (e *Engine) attemptClass(pr *prState, d policy.Decision) int {
	if d.Trigger == policy.TriggerManual {
		if e.isPriorityDecision(pr, d) {
			return 0
		}
		return 1
	}
	// Alternate with watch starts while keeping explicit manual work first.
	batchTurn := len(e.watchStarts) > 0 && e.watchStarts[len(e.watchStarts)-1].After(e.lastBatchStart)
	if d.Trigger == policy.TriggerBatchRetry {
		if batchTurn {
			return 2
		}
		return 5
	}
	if (d.Retry == 0) == e.preferFresh {
		return 3
	}
	return 4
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
	routeCtx := e.routeContextForPR(pr)
	person := store.FindPerson(e.cfg, routeCtx.Author)
	resolved, err := store.ResolveRunFor(e.cfg, store.RunScope{
		Repo:               repoEntry,
		Person:             person,
		RepoName:           repoFullName,
		Author:             routeCtx.Author,
		AuthorAssociation:  routeCtx.AuthorAssociation,
		Me:                 routeCtx.Me,
		ReviewersKnown:     routeCtx.ReviewersKnown,
		RequestedReviewers: routeCtx.RequestedReviewers,
		HasPostedDraft:     routeCtx.HasPostedDraft,
	})
	if err == nil && resolved.Model != "" {
		return resolved.Model
	}
	return e.cfg.Model
}

func (e *Engine) breakerKeysForSelection(selection string) []string {
	selection = strings.TrimSpace(selection)
	if selection == "" {
		return []string{""}
	}
	candidates, _, _, err := store.ExpandModelCandidates(e.cfg, selection)
	if err != nil {
		return []string{breakerKeyFor(e.cfg, selection)}
	}
	for i, name := range candidates {
		candidates[i] = breakerKeyFor(e.cfg, name)
	}
	return candidates
}

func (e *Engine) breakerOpenUntilForSelection(selection string, now time.Time) time.Time {
	return e.breakers.OpenUntilForCandidates(e.breakerKeysForSelection(selection), now)
}

func (e *Engine) breakerProbeBlocksPR(pr *prState, now time.Time) bool {
	return e.breakers.ProbeBlockedForCandidates(e.breakerKeysForSelection(e.targetSelectionForPR(pr)), now)
}
