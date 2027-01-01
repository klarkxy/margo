package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (e *Engine) startAttempt(pr *prState, now time.Time, target *targetJob) bool {
	return e.startAttemptWithLane(pr, now, target, nil)
}

func (e *Engine) startAttemptWithLane(pr *prState, now time.Time, target *targetJob, lane *review.PoolLane) bool {
	d := pr.decision
	if target != nil {
		d = policy.Decision{Trigger: triggerRecheck, Head: target.before.RecheckHead(target.request.Key()), RequestID: fmt.Sprint(target.request.ID)}
	} else if d.Trigger == policy.TriggerBatchRetry {
		live := pr.preparedDetail()
		if live == nil || live.State != "open" || !live.Matches(pr.key.Owner, pr.key.Repo, pr.key.Number) || !strings.EqualFold(live.HeadSHA, d.Head) {
			return false
		}
	}
	head := d.Head
	if head == "" && pr.obs != nil {
		head = pr.obs.HeadSHA
	}
	routeCtx := e.routeContextForPR(pr)
	timeout := e.settings.JobTimeout
	if d.RetryTimeLimit > 0 && d.RetryTimeLimit < timeout {
		timeout = d.RetryTimeLimit
	}
	attempt := Attempt{
		Preflight:          pr.preparedDetail(),
		ID:                 newAttemptID(now),
		PR:                 pr.key,
		Head:               head,
		Trigger:            d.Trigger,
		Priority:           target == nil && e.isPriorityDecision(pr, d),
		JobTimeout:         timeout,
		Retry:              d.Retry,
		RequestID:          d.RequestID,
		Params:             d.Params,
		Gen:                pr.gen,
		Me:                 routeCtx.Me,
		ReviewersKnown:     routeCtx.ReviewersKnown,
		RequestedReviewers: slices.Clone(routeCtx.RequestedReviewers),
		HasPostedDraft:     routeCtx.HasPostedDraft,
	}
	if req := e.book.Request(pr.key); req != nil && req.ID == d.RequestID {
		attempt.ExpectedHead = req.Head
		attempt.cliRetry = req.Via == ViaCLIRetry
		if owner := confirmedReviewAccount(req); owner != "" || req.AwaitingAccount {
			// CLI receipts, tray retries and batch retries use different
			// persisted fields. Pin the client before rechecking the owner,
			// including the in-process identity for requests admitted before
			// discovery.
			attempt.retryBinding = e.readClient().PinReads(owner)
			if owner != "" && !strings.EqualFold(owner, e.requestLogin(req)) ||
				req.AwaitingAccount && !e.matchesRequestOwner(pr, req) {
				return false
			}
			if owner != "" && attempt.Me == "" {
				attempt.Me = owner
			}
		}
	}
	// An unpinned manual request follows the PR, but an individual attempt
	// must never produce a draft on a different head than its start event.
	if attempt.Priority && attempt.Preflight != nil && attempt.ExpectedHead == "" {
		attempt.ExpectedHead = head
	}
	if target != nil {
		attempt.ExpectedHead = head
		if target.bound != nil {
			attempt.Pending = []followup.Recheck{*target.bound, target.request}
		}
	} else {
		attempt.Pending = e.pendingRechecks(pr.key)
	}
	if c := e.readClient(); c != nil {
		attempt.replyLogin, attempt.replyViewer = e.me, c.ViewerID(e.me)
	}
	ev := state.AttemptEvent{
		Ev: state.EvStarted, ID: attempt.ID, At: now, Login: e.displayLogin(),
		PR: pr.key.String(), Head: head, Gen: pr.gen,
		Trigger: string(attempt.Trigger), Retry: attempt.Retry,
		RequestID: attempt.RequestID, JobTimeout: attempt.JobTimeout,
	}
	var paramsCopy *state.ReviewParams
	if attempt.Params != (state.ReviewParams{}) {
		params := attempt.Params
		ev.Params = &params
		pCopy := attempt.Params
		paramsCopy = &pCopy
	}
	if err := e.store.AppendAttempt(ev); err != nil {
		e.logf("start attempt %s: %v", attempt.ID, err)
		return false
	}
	if target == nil && head != "" {
		if pr.obs != nil {
			e.replies.recordObservedHead(pr.key, pr.obs.State, pr.obs.HeadSHA)
		}
		e.replies.recordReviewHead(pr.key, head)
	}
	if target == nil && pr.recovery != nil {
		if pr.isRecoveredAttempt(d) {
			*pr.recovery.next = now.Add(time.Second)
		}
		pr.recovery = nil
	}
	if attempt.Trigger == policy.TriggerBatchRetry {
		e.markBatchStart(now)
	}
	if attempt.Trigger == policy.TriggerWatch || target != nil || attempt.Trigger == policy.TriggerBatchRetry {
		e.pruneWatchStarts(now)
		e.watchStarts = append(e.watchStarts, now)
	}
	var attemptCtx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		attemptCtx, cancel = context.WithTimeout(context.Background(), timeout)
	} else {
		attemptCtx, cancel = context.WithCancel(context.Background())
	}
	// A first review can have a nonzero retry after failed preflights.
	if attempt.Trigger == policy.TriggerManual && attempt.RequestID != "" && attempt.Params.Fresh {
		attemptCtx = review.TrackFreshCheckpoint(attemptCtx)
	}
	resolvedTarget := e.resolveTargetForPR(pr)
	ra := &runningAttempt{
		endpointConfig: e.cfg,
		selection:      resolvedTarget.Selection,
		resolved:       resolvedTarget,
		target:         target,
		lane:           lane,
		version:        e.pullVersion(pr.key),
		pendingScope:   e.scopeRevision,
		attempt:        attempt,
		cancel:         cancel,
		startedAt:      now,
		causeCtx:       attemptCtx,
	}
	candidates := resolvedTarget.breakerKeys()
	ra.admissionGens = e.breakers.Generations(candidates)
	ra.admissionSoftGens = e.breakers.SoftGenerations(candidates)
	var initialLease policy.ProbeLease
	if adm := e.breakers.AdmitFirstCandidate(candidates, attempt.ID, now); adm.Lease.Valid() {
		initialLease = adm.Lease
		ra.initialLease = initialLease
	}
	pr.running = ra
	pr.ready = false
	pr.dirty = true
	client, token := e.liveClient()
	view := &AttemptView{
		login: ev.Login, client: client, token: token,
		ID: attempt.ID, RequestID: attempt.RequestID, PR: pr.key.String(), Head: head, Trigger: attempt.Trigger,
		Retry: attempt.Retry, Params: paramsCopy, StartedAt: now,
	}
	e.indexStartedAttempt(view)
	cfg := e.cfg
	execCtx := review.WithPoolLane(e.readContext(attemptCtx), lane)
	execCtx = review.WithEndpointAuth(execCtx, func(name string, success bool) {
		if e.breakers.RecordAuthForPR(breakerKeyFor(cfg, name), success, e.clock.Now(), attempt.PR.String()) {
			e.send(func() { e.decideAndDispatch(nil) })
		}
	})
	execCtx = review.WithEndpointLimit(execCtx, func(name string, err error) {
		if e.breakers.RecordLimitForPR(breakerKeyFor(cfg, name), err, e.clock.Now(), attempt.PR.String()) {
			e.send(func() { e.decideAndDispatch(nil) })
		}
	})
	execCtx = review.WithEndpointSoftSignal(execCtx, func(name, sourceID, eventID string, err error) {
		if e.breakers.RecordSoftSignal(breakerKeyFor(cfg, name), attempt.ID+":"+sourceID, eventID, err, e.clock.Now()) {
			e.send(func() { e.decideAndDispatch(nil) })
		}
	})
	execCtx = review.WithEndpointProbe(execCtx, e.newEndpointProbeController(cfg, attempt.ID, initialLease, ra.admissionSoftGens))
	if target != nil {
		go e.executeTarget(execCtx, cfg, attempt, target)
		return true
	}
	if e.monitorsReplies(pr.key.FullName()) {
		attempt.RefreshPending = func(ctx context.Context) ([]followup.Recheck, error) { return e.refreshPending(ctx, pr, ra) }
	}
	if live := attempt.Preflight; live != nil && strings.EqualFold(head, live.HeadSHA) {
		execCtx = runner.WithPreparePR(execCtx, ra.version.host, ra.version.identity, *live, pr.preflight.receivedAt)
	}
	if pr.fastNoOpCheckedBaseline != "" && strings.EqualFold(pr.fastNoOpCheckedHead, head) {
		execCtx = runner.WithFastNoOpChecked(execCtx, ra.version.host, ra.version.identity, pr.key.Owner, pr.key.Repo, pr.key.Number, head, pr.fastNoOpCheckedBaseline)
	}
	pr.preflight = nil
	go func() {
		result := e.executor.Run(execCtx, cfg, attempt, func(p Progress) {
			e.send(func() {
				current, ok := e.prs[pr.key]
				if !ok || current.running == nil || current.running.attempt.ID != attempt.ID {
					return
				}
				changed := false
				if p.Stage != "" {
					stageNow := e.clock.Now()
					current.running.stage = p.Stage
					current.running.stageAt = stageNow
					if v, ok := e.attempts[attempt.ID]; ok {
						v.Stage = p.Stage
						v.StageAt = stageNow
					}
					changed = true
				}
				if p.Head != "" && current.running.attempt.Head == "" {
					current.running.attempt.Head = p.Head
					e.replies.recordReviewHead(pr.key, p.Head)
					if v, ok := e.attempts[attempt.ID]; ok {
						v.Head = p.Head
					}
					changed = true
					if current.running.cause == "" && current.obs != nil &&
						!strings.EqualFold(current.running.attempt.Head, current.obs.HeadSHA) {
						current.running.cause = causeSuperseded
						current.running.cancel()
					}
				}
				if p.Model != "" && (p.Model != current.running.activeModel || p.ModelSource != current.running.activeModelSource) {
					current.running.activeModel = p.Model
					current.running.activeModelSource = p.ModelSource
					if v, ok := e.attempts[attempt.ID]; ok {
						v.Model = p.Model
						if p.ModelSource != "" {
							v.ModelSource = p.ModelSource
						}
					}
					changed = true
				}
				if changed {
					current.dirty = true
					e.publishSnapshot("")
				}
			})
		})
		e.send(func() { e.finishAttempt(pr.key, attempt.ID, result) })
	}()
	return true
}

func (e *Engine) finishAttempt(key state.PRKey, id string, result ExecResult) {
	pr, ok := e.prs[key]
	if !ok || pr.running == nil || pr.running.attempt.ID != id {
		return
	}
	ra := pr.running
	now := e.clock.Now()
	// Decide whether the shortened job reached its deadline exactly once.
	// While waiting for the inbox writer, a cancellation or push can still
	// suppress publication of the completed draft.
	var partialDraftDeadline bool
	if !ra.awaitingHandoff && result.retryIfTime != nil && result.Err == nil {
		spent := ra.attempt.JobTimeout > 0 && now.Sub(ra.startedAt) >= ra.attempt.JobTimeout
		partialDraftDeadline = spent || errors.Is(ra.causeCtx.Err(), context.DeadlineExceeded)
		noFollowUp := partialDraftDeadline ||
			ra.attempt.Retry >= policy.EffectiveMaxRetries(e.settings) ||
			ra.stopAfterHold && ra.attempt.Trigger == policy.TriggerBatchRetry
		if !noFollowUp || ra.cause != "" || result.Draft == nil {
			result.Err = result.retryIfTime
			result.Draft = nil
		}
	}
	repo := key.FullName()
	var leaveRepo func()
	willSaveShutdownDraft := ra.cause == causeShutdown && ra.target == nil && result.Draft != nil && (!e.handoff || result.completedReview())
	if result.Err == nil && (ra.cause == "" || ra.awaitingHandoff || willSaveShutdownDraft) {
		if !e.enterActorOrAfterWrite(repo, func() { e.finishAttempt(key, id, result) }) {
			// Whole-review execution is complete. A later cancellation can stop
			// publication but cannot revoke the draft while the inbox drains.
			ra.awaitingHandoff = ra.target == nil && result.Draft != nil
			return
		}
		left := false
		leaveRepo = func() {
			if !left {
				left = true
				e.leaveActorRepo(repo)
			}
		}
		defer leaveRepo()
	}
	pr.running = nil
	e.pool.ReleaseLane(ra.lane)
	defer ra.cancel()
	pr.dirty = true
	view := e.attempts[id]

	var outcome, errText string
	var errClass policy.ErrorClass
	var draftID string
	// A complete review may already have retired its checkpoint before
	// cancellation reached it. Save it through the normal shutdown path,
	// which defers publication until the successor verifies the live PR.
	if e.handoff && ra.cause == causeShutdown && !result.completedReview() {
		outcome, errClass = state.OutcomeInterrupted, policy.ErrClassHandoff
	} else if result.Err == nil {
		switch {
		case ra.awaitingHandoff:
			outcome = state.OutcomeSucceeded
		case ra.cause == causeStopped || ra.cause == causeUserCanceled:
			outcome = state.OutcomeStopped
		case ra.cause == causeSuperseded:
			outcome = state.OutcomeSuperseded
		default:
			outcome = state.OutcomeSucceeded
		}
	} else {
		switch {
		case ra.cause == causeStopped || ra.cause == causeUserCanceled:
			outcome = state.OutcomeStopped
		case ra.cause == causeShutdown:
			outcome = state.OutcomeInterrupted
		case ra.attempt.Priority && errors.Is(result.Err, runner.ErrRefused) &&
			result.Pull != nil && result.Pull.Number == key.Number && result.Pull.ValidOpen() &&
			ra.attempt.ExpectedHead != "" && !strings.EqualFold(result.Pull.HeadSHA, ra.attempt.ExpectedHead):
			// The fact expired during executor setup. Record the old attempt
			// as superseded and let policy re-evaluate the live observation.
			outcome, errClass = state.OutcomeSuperseded, policy.ErrClassRefused
		case ra.cause == causeSuperseded:
			outcome = state.OutcomeSuperseded
		case errors.Is(result.Err, gh.ErrReadHeld):
			outcome, errClass = state.OutcomeInterrupted, readHeldClass
			if ra.stopAfterHold {
				errClass = stoppedHeldClass
			}
		case errors.Is(result.Err, review.ErrModelCapacity):
			outcome, errClass = state.OutcomeInterrupted, policy.ErrClassModelCapacity
		case errors.Is(ra.causeCtx.Err(), context.DeadlineExceeded):
			outcome = state.OutcomeTimedOut
			errClass = policy.ErrClassTimeout
			errText = fmt.Sprintf("job timed out after %s", ra.attempt.JobTimeout)
		default:
			outcome = state.OutcomeFailed
			errClass = policy.ClassifyError(result.Err)
			errText = llm.SanitizeErrorText(result.Err.Error())
		}
	}
	current := ra.version == e.pullVersion(key) && ra.cause == ""
	verifiedClosed := current && ((result.ClosedPR != nil && result.ClosedPR.State == "closed" && result.ClosedPR.Matches(key.Owner, key.Repo, key.Number)) ||
		(!result.PRUnverified && errClass == policy.ErrClassRefused && strings.Contains(errText, "is closed; only open PRs can be reviewed")))
	if (outcome == state.OutcomeFailed || outcome == state.OutcomeTimedOut) && !verifiedClosed &&
		(result.PRUnverified || result.ClosedPR != nil || (errClass == policy.ErrClassRefused && needsVerification(errText))) {
		errClass = policy.ErrClassUnverified
	}
	head := ra.attempt.Head
	// An unpinned attempt may have observed a push between scheduling and
	// execution. Attribute the durable result to the revision actually read.
	if ra.target == nil && outcome == state.OutcomeSucceeded {
		switch {
		case result.Draft != nil && result.Draft.HeadSHA != "":
			head = result.Draft.HeadSHA
		case result.SkippedNoOp && result.Pull != nil && result.Pull.Number == key.Number && result.Pull.HeadSHA != "":
			head = result.Pull.HeadSHA
		}
	}
	if head == "" && result.Draft != nil {
		head = result.Draft.HeadSHA
	}
	if head == "" && result.Pull != nil {
		head = result.Pull.HeadSHA
	}
	userCanceled := ra.cause == causeUserCanceled
	stale := ra.awaitingHandoff && result.Draft != nil && pr.obs != nil && (pr.obs.State == "closed" || (pr.obs.HeadSHA != "" && !strings.EqualFold(pr.obs.HeadSHA, result.Draft.HeadSHA)))
	delivery := publicationTrigger(ra.attempt.Trigger, &ra.attempt.Params)
	suppressPost := ra.awaitingHandoff && (stale || ra.cause == causeUserCanceled || ra.cause == causeSuperseded || ra.cause == causeStopped)
	var finishLogin string
	if view.login == "" && e.me != "" && e.currentOwner(pr, view) {
		finishLogin = e.me
	}
	// An unbound manual draft must never inherit a later viewer's authority.
	if ra.attempt.Trigger == policy.TriggerManual && view.login == "" && finishLogin == "" {
		delivery = policy.TriggerManual
	}
	ev := state.AttemptEvent{
		Ev: state.EvFinished, ID: id, At: now, Login: finishLogin, PR: key.String(),
		Head: head, Outcome: outcome, UserCanceled: userCanceled,
		ErrorClass: string(errClass), Error: errText,
		Stage: ra.stage, Model: result.Model, ModelSource: result.ModelSource,
		LogDir: result.LogDir, Usage: result.Usage, Perf: result.Perf,
	}
	if errClass == policy.ErrClassHandoff {
		ev.FreshPending = review.FreshCheckpointPending(ra.causeCtx)
	}
	if ra.target != nil {
		if userCanceled {
			// Drop copies collected while this attempt ran. A bound handoff can retry on the next poll.
			canceled := ra.target.request.Key()
			pr.rechecks = slices.DeleteFunc(pr.rechecks, func(q followup.Recheck) bool { return q.Key() == canceled })
		}
		result.Draft = nil
		e.finishTarget(pr, ra, result, &ev)
		draftID = ev.DraftID
		outcome, errClass, errText = ev.Outcome, policy.ErrorClass(ev.ErrorClass), ev.Error
	}
	if outcome == state.OutcomeSucceeded && result.Draft != nil {
		draft := *result.Draft
		checked := ra.attempt
		if result.RecheckInput != nil {
			checked.Pending = result.RecheckInput
		}
		consumed := consumedRechecks(checked, draft)
		unread, pendingAuthStripped := e.protectUnread(pr, checked, &draft, result.rejected)
		if len(pendingAuthStripped) > 0 {
			consumed = slices.DeleteFunc(consumed, func(k state.RecheckKey) bool {
				return pendingAuthStripped[k.FindingID]
			})
		}
		var rejected []state.RecheckKey
		for k := range result.rejected {
			rejected = append(rejected, k)
		}
		if stale {
			draft.Status = store.DraftStale
			unread = nil
			consumed = nil
		}
		// The book retains this hold atomically with the draft only if the
		// bound requests can complete it. Mirror that decision after saving.
		if result.retryIfTime == nil && !suppressPost && (delivery == policy.TriggerWatch || delivery == policy.TriggerBatchRetry) && e.effectiveAutoPostForPR(pr) {
			ev.Publish = &state.Publication{Status: PublicationDeferred, Reason: ReasonRecheckPending}
		}
		checked.closedRequests = result.closedRequests
		replies := e.reviewReplies(checked, draft, consumed)
		// Rejected evidence alone does not reserve a normal resolved reply slot.
		for _, reply := range replies {
			if reply.Reply == nil {
				continue
			}
			if draft.ReplyRequests == nil {
				draft.ReplyRequests = make(map[string]int64)
			}
			draft.ReplyRequests[reply.Reply.FindingID] = reply.Reply.RequestID
		}
		if err := e.book.SaveDraftWithReplies(&draft, ev, consumed, unread, replies, rejected...); err != nil {
			outcome = state.OutcomeFailed
			errClass = policy.ErrClassInternal
			ev.Publish = nil
			errText = fmt.Sprintf("save draft: %v", err)
			ev.Outcome, ev.ErrorClass, ev.Error = outcome, string(errClass), errText
		} else {
			draftID = draft.ID
			ev.DraftID = draftID
			result.Draft = &draft
			if !draft.CanWaitForRechecks() {
				ev.Publish = nil
			}
			if len(draft.PendingRechecks) > 0 {
				pr.rechecks = e.pendingRechecks(key)
			}
		}
	}
	endpoint, failures := ra.endpointFailures(result, outcome)
	if outcome == state.OutcomeFailed && ra.target == nil && !ra.stopAfterHold && ra.attempt.Retry < policy.EffectiveMaxRetries(e.settings) &&
		!errors.Is(result.Err, context.Canceled) && !errors.Is(result.Err, runner.ErrRefused) && !errors.Is(result.Err, runner.ErrUsage) {
		failoverFailures := ra.groupEndpointErrors(result.failoverLimits)
		ev.RetryNotBefore = ra.providerRetryTime(errClass, endpoint, failures, failoverFailures, e.breakers, now)
		ev.RetryScope = ra.buildRetryScope(errClass, endpoint, result.Model, failures, failoverFailures, e.breakers, ev.RetryNotBefore, now)
	}
	if err := e.store.AppendAttempt(ev); err != nil {
		e.logf("finish attempt %s: %v", id, err)
		failures = nil
		outcome = state.OutcomeInterrupted
		errClass = policy.ErrClassInternal
		errText = "could not save attempt completion; restart the service to recover"
		e.recoveryFailed = true
	} else if draftID != "" || (ra.target != nil && outcome == state.OutcomeSucceeded) {
		// Publish the cutoff before acknowledging the replayable handoff.
		var markerErr error
		if ra.target == nil && outcome == state.OutcomeSucceeded {
			markerErr = e.finishDraftCheckpoint(key, ev)
		}
		if markerErr != nil {
			e.logf("record checkpoint finish %s: %v", id, markerErr)
			e.recoveryFailed = true
		} else if err := e.book.AcknowledgeAttemptFinish(key, id); err != nil {
			e.logf("acknowledge finish %s: %v", id, err)
		}
	}
	if ra.target == nil && outcome == state.OutcomeSucceeded && head != "" && !stale &&
		!strings.EqualFold(ra.attempt.Head, head) && (pr.obs == nil || strings.EqualFold(pr.obs.HeadSHA, head)) {
		e.replies.recordReviewHead(key, head)
	}
	if leaveRepo != nil {
		leaveRepo()
	}

	prevBreaker := e.breakers.OpenUntil(endpoint, now)
	breakerChanged := false
	if ra.initialLease.Valid() && e.breakers.ReleaseProbeLease(ra.initialLease) {
		breakerChanged = true
	}
	if e.breakers.ReleaseProbe(id) {
		breakerChanged = true
	}
	if len(failures) == 0 && (outcome == state.OutcomeFailed || outcome == state.OutcomeTimedOut) {
		e.breakers.RecordErrorForPR(endpoint, result.Err, errClass, now, key.String())
	}
	if outcome == state.OutcomeSucceeded && !result.SkippedNoOp && failures[endpoint] == nil && (result.Draft == nil || !result.Draft.HasReviewFailures()) {
		if e.breakers.RecordReviewSuccessForGeneration(endpoint, ra.admissionGen(endpoint), now) {
			breakerChanged = true
		}
		if e.breakers.ClearSoftDegradeForGeneration(endpoint, ra.admissionSoftGen(endpoint), now) {
			breakerChanged = true
		}
	}
	for name, cause := range failures {
		before := e.breakers.OpenUntil(name, now)
		e.breakers.RecordErrorForPR(name, cause, policy.ClassifyError(cause), now, key.String())
		if !e.breakers.OpenUntil(name, now).Equal(before) {
			breakerChanged = true
		}
	}
	breakerChanged = breakerChanged || !e.breakers.OpenUntil(endpoint, now).Equal(prevBreaker)

	if view.login == "" && finishLogin != "" {
		view.login = finishLogin
	}
	view.Outcome = outcome
	view.ErrorClass = errClass
	view.Error = errText
	view.FinishedAt = now
	view.Stage = ra.stage
	view.StageAt = ra.stageAt
	if head != "" {
		view.Head = head
	}
	view.DraftID = draftID
	view.Model = result.Model
	view.ModelSource = result.ModelSource
	view.LogDir = result.LogDir
	view.Usage = result.Usage
	view.Perf = result.Perf
	e.syncAttemptIndex(view)
	e.recordTokenSpend(now, key.FullName(), ev.Usage, now)
	if e.recoveryFailed && (ra.target != nil || errClass == readHeldClass) {
		e.publishSnapshot("recovery_failed")
		return
	}
	if errClass == readHeldClass || errClass == stoppedHeldClass {
		e.refundHeldStart(view)
		if errClass == readHeldClass {
			e.decideAndDispatch(nil)
			return
		}
	}
	if errClass == policy.ErrClassModelCapacity && ev.Usage == nil {
		e.refundHeldStart(view)
	}
	if ra.target != nil {
		e.indexDraft(view)
		if outcome == state.OutcomeSucceeded && draftID != "" && !e.recoveryFailed {
			reply, err := e.book.LoadDraft(draftID)
			if err != nil || reply.Status != store.DraftOpen || reply.HeadSHA != head || reply.PublishIntent != nil {
				e.recordPublication(pr, id, draftID, state.Publication{Status: "skipped", Reason: ReasonDraftHandled})
			} else if ra.target.before.HasRecheckHandoff() {
				e.recordPublication(pr, id, draftID, state.Publication{Status: "skipped", Reason: "review_handoff"})
			} else if result.closedRequests[ra.target.request.ID] {
				e.recordPublication(pr, id, draftID, state.Publication{Status: "skipped", Reason: "thread_closed"})
			} else {
				ok, reason := policy.ShouldAutoPost(e.input(pr, now), policy.TriggerWatch)
				if ok {
					e.startAutoPost(pr, id, draftID, head, policy.TriggerWatch, e.publishingAccount(id))
				} else if deferrableAutoPostReason(reason) {
					e.deferAutoPost(pr, id, draftID, head, policy.TriggerWatch, string(reason))
				} else {
					if reason == "" {
						reason = ReasonAutoPostDisabled
					}
					e.recordPublication(pr, id, draftID, state.Publication{Status: "skipped", Reason: string(reason)})
				}
			}
		}
		e.decideAndDispatch(nil)
		return
	}
	e.indexFinishedAttempt(pr, view)
	summaryModel := store.CanonicalModelEndpoint(ra.endpointConfig, strings.TrimSpace(result.Model))
	if summaryModel == "" {
		summaryModel = store.CanonicalModelEndpoint(ra.endpointConfig, ra.selection)
	}
	pr.summaries = append(pr.summaries, policy.AttemptSummary{
		ID: id, Head: head, Trigger: ra.attempt.Trigger, Retry: ra.attempt.Retry,
		RequestID: ra.attempt.RequestID, FreshPending: ev.FreshPending, RetryNotBefore: ev.RetryNotBefore,
		RetryScope: ev.RetryScope, Model: summaryModel,
		Outcome: outcome, UserCanceled: userCanceled, ErrorClass: errClass,
		StartedAt: ra.startedAt, FinishedAt: now, JobTimeout: ra.attempt.JobTimeout,
	})
	if errClass == stoppedHeldClass {
		// Retain the interrupted batch in policy history so it cannot seed a watch.
		if err := e.clearBatchRequest(key, ra.attempt.RequestID); err != nil {
			e.logf("clear stopped held batch request %s: %v", key, err)
			e.armBatchTimer()
		}
		e.decideAndDispatch(nil)
		return
	}
	if e.recoveryFailed {
		e.publishSnapshot("recovery_failed")
		return
	}
	if ra.stopAfterHold && ra.attempt.Trigger == policy.TriggerBatchRetry && outcome != state.OutcomeSucceeded {
		if err := e.clearBatchRequest(key, ra.attempt.RequestID); err != nil {
			e.logf("clear stopped batch request %s: %v", key, err)
			e.armBatchTimer()
		}
	}
	if verifiedClosed {
		_ = e.closePull(key)
	} else if errClass == policy.ErrClassUnverified && (current || (ra.version.requested && ra.version.requestID == e.pullVersion(key).requestID)) {
		pr.requireVerification("execution_unverified")
	} else if current && !pr.verificationPending && result.Pull != nil && result.Pull.Number == key.Number && result.Pull.State == "open" && result.Pull.HeadSHA != "" {
		// Preparation fetched this pull before the model ran. A different
		// process may already have observed and checkpointed a newer push.
		e.updateOpenPull(key, *result.Pull, now)
	}
	// The original observation may have skipped this worker's leased key.
	// Only revisit its revision. Replaying a stale observation with a new
	// cutoff could delete a newer head already saved by another process.
	if scheduled := ra.attempt.Head; scheduled != "" && pr.obs != nil && (pr.obs.State == "closed" ||
		(pr.obs.HeadSHA != "" && !strings.EqualFold(pr.obs.HeadSHA, scheduled))) {
		cutoff := ra.obsoleteAt
		if cutoff.IsZero() {
			// Preparation may have fetched another revision before the
			// model ran. Its response is not a fresh observation at exit.
			cutoff = ra.startedAt
		}
		_ = e.queueCheckpointCleanup(key, "", scheduled, false, cutoff)
	}
	if !e.shutdown && e.cleaningLogs.CompareAndSwap(false, true) {
		logSettings := e.settings.Logs
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			defer e.cleaningLogs.Store(false)
			store.CleanupLogs(now, logSettings)
		}()
	}

	if outcome == state.OutcomeSucceeded && result.SkippedNoOp && draftID == "" {
		if err := e.book.RecordCoveredHead(key, head); err != nil {
			e.logf("record covered head %s: %v", key, err)
		} else if head != "" {
			if err := e.queueCheckpointCleanup(key, "", head, true, ev.At); err != nil {
				e.logf("record checkpoint finish %s: %v", id, err)
			}
		}
		e.recordPublication(pr, id, "", state.Publication{
			Status:   "skipped",
			Reason:   string(policy.ReasonAlreadyReviewed),
			Warnings: []string{"Skipped no-op incremental review: 0 PR files changed since the last published review."},
		})
	} else if outcome == state.OutcomeSucceeded && draftID != "" {
		ok, reason := policy.ShouldAutoPost(e.input(pr, now), delivery)
		switch {
		case suppressPost:
			why := string(policy.ReasonCanceled)
			if stale {
				why = ReasonHeadChanged
			}
			e.recordPublication(pr, id, draftID, state.Publication{Status: "skipped", Reason: why})
		case result.retryIfTime != nil:
			msg := "Review ended without remaining retries. Completed directions are saved locally for manual review."
			if partialDraftDeadline {
				msg = "The job deadline expired. Completed directions are saved locally for manual review."
			}
			e.recordPublication(pr, id, draftID, state.Publication{Status: "skipped", Reason: ReasonDraftIncomplete, Warnings: []string{msg}})
		case ev.Publish != nil:
			e.queueDeferred(pr, id, draftID, head, delivery, *ev.Publish)
		case result.Draft != nil && result.Draft.BlocksAutoPost():
			if ok || deferrableAutoPostReason(reason) {
				e.recordPublication(pr, id, draftID, incompletePublication(draftID, len(result.Draft.PendingRechecks) > 0))
			}
		case !ok:
			// A hold that can clear later keeps the draft queued for a retry.
			if deferrableAutoPostReason(reason) {
				e.deferAutoPost(pr, id, draftID, head, delivery, string(reason))
			}
		case e.shutdown:
			// A review that only finishes during graceful shutdown is queued
			// for the next start, which confirms the scope before publishing.
			e.deferAutoPost(pr, id, draftID, head, delivery, ReasonShutdown)
		case e.hasPendingAuthRechecks(key):
			e.deferAutoPost(pr, id, draftID, head, delivery, ReasonRecheckPending)
		default:
			account := ""
			if ra.attempt.Trigger == policy.TriggerManual {
				account = e.publishingAccount(id)
			}
			e.startAutoPost(pr, id, draftID, head, delivery, account)
		}
	}
	if breakerChanged || (ev.Usage != nil && ev.Usage.Total() > 0 && e.hasAnyTokenBudget()) {
		e.decideAndDispatch(nil)
	} else {
		e.decideAndDispatch([]state.PRKey{key})
	}
}

func (ra *runningAttempt) admissionGen(endpoint string) uint64 {
	if ra == nil || ra.admissionGens == nil {
		return 0
	}
	key := strings.TrimSpace(endpoint)
	if key == "" {
		key = "(default)"
	}
	return ra.admissionGens[key]
}

func (ra *runningAttempt) admissionSoftGen(endpoint string) uint64 {
	if ra == nil || ra.admissionSoftGens == nil {
		return 0
	}
	key := strings.TrimSpace(endpoint)
	if key == "" {
		key = "(default)"
	}
	return ra.admissionSoftGens[key]
}

func shortTargetHash(breakerKey string) string {
	_, hash, ok := strings.Cut(breakerKey, "\x00")
	if !ok || len(hash) == 0 {
		return ""
	}
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

func (ra *runningAttempt) buildRetryScope(class policy.ErrorClass, endpoint, resultModel string, failures, failoverFailures map[string]error, breakers *policy.BreakerSet, retryNotBefore, now time.Time) *state.RetryScope {
	switch class {
	case policy.ErrClassProviderTransient, policy.ErrClassProviderStreamBreaker, policy.ErrClassIncompleteRetry:
	default:
		if retryNotBefore.IsZero() {
			return nil
		}
		return &state.RetryScope{Kind: "pr", PRNotBefore: retryNotBefore}
	}
	addEndpoint := func(dst *[]state.EndpointRetryDeadline, modelName, bKey string, due time.Time, errClass policy.ErrorClass) {
		canon := store.CanonicalModelEndpoint(ra.endpointConfig, strings.TrimSpace(modelName))
		if canon == "" || store.IsPoolSyntax(canon) {
			return
		}
		for i := range *dst {
			if strings.EqualFold((*dst)[i].Model, canon) {
				if due.After((*dst)[i].NotBefore) {
					(*dst)[i].NotBefore = due
				}
				return
			}
		}
		*dst = append(*dst, state.EndpointRetryDeadline{
			Model:      canon,
			TargetHash: shortTargetHash(bKey),
			NotBefore:  due,
			ErrorClass: string(errClass),
		})
	}
	var endpoints []state.EndpointRetryDeadline
	if store.IsPoolSyntax(ra.selection) {
		if members, _, _, err := store.ExpandModelCandidates(ra.endpointConfig, ra.selection); err == nil {
			for _, name := range members {
				key := breakerKeyFor(ra.endpointConfig, name)
				candErr := errors.Join(failures[key], failoverFailures[key])
				if candErr == nil {
					continue
				}
				candClass := policy.ClassifyError(candErr)
				due := policy.ProviderRetryTime(candClass, candErr, ra.attempt.Retry, now)
				if breakers != nil {
					if openUntil := breakers.OpenUntil(key, now); openUntil.After(due) {
						due = openUntil
					}
				}
				addEndpoint(&endpoints, name, key, due, candClass)
			}
		}
	}
	if len(endpoints) == 0 {
		m := strings.TrimSpace(resultModel)
		if m == "" {
			m = ra.selection
		}
		if m != "" && !store.IsPoolSyntax(m) {
			due := retryNotBefore
			if breakers != nil {
				if openUntil := breakers.OpenUntil(endpoint, now); openUntil.After(due) {
					due = openUntil
				}
			}
			addEndpoint(&endpoints, m, endpoint, due, class)
		}
	}
	if len(endpoints) == 0 {
		return nil
	}
	return &state.RetryScope{
		Kind:      "endpoint",
		Endpoints: endpoints,
	}
}

func (ra *runningAttempt) groupEndpointErrors(errs map[string]error) map[string]error {
	if len(errs) == 0 {
		return nil
	}
	// Aggregate aliases before either resetting or tripping a breaker. The
	// journal, draft and checkpoint retain the original selection.
	grouped := make(map[string]error, len(errs))
	for name, cause := range errs {
		key := breakerKeyFor(ra.endpointConfig, name)
		grouped[key] = errors.Join(grouped[key], cause)
	}
	return grouped
}

func (ra *runningAttempt) endpointFailures(result ExecResult, outcome string) (string, map[string]error) {
	selection := strings.TrimSpace(result.Model)
	if selection == "" {
		selection = ra.selection
	}
	endpoint := breakerKeyFor(ra.endpointConfig, selection)
	var failures map[string]error
	switch outcome {
	case state.OutcomeSucceeded:
		failures = result.endpointLimits
	case state.OutcomeFailed, state.OutcomeTimedOut:
		failures = review.EndpointFailuresWithLimits(result.Err, selection, result.endpointLimits)
	}
	return endpoint, ra.groupEndpointErrors(failures)
}

func (ra *runningAttempt) providerRetryTime(class policy.ErrorClass, endpoint string, failures, failoverFailures map[string]error, breakers *policy.BreakerSet, now time.Time) time.Time {
	if class != policy.ErrClassProviderTransient || !store.IsPoolSyntax(ra.selection) {
		return policy.ProviderRetryTime(class, failures[endpoint], ra.attempt.Retry, now)
	}
	candidates, _, _, err := store.ExpandModelCandidates(ra.endpointConfig, ra.selection)
	if err != nil {
		return time.Time{}
	}
	var first time.Time
	for _, name := range candidates {
		key := breakerKeyFor(ra.endpointConfig, name)
		candErr := errors.Join(failures[key], failoverFailures[key])
		var due time.Time
		if candErr != nil {
			candClass := policy.ErrClassProviderTransient
			if errors.As(candErr, new(*llm.StreamBreakerError)) {
				candClass = policy.ErrClassProviderStreamBreaker
			}
			due = policy.ProviderRetryTime(candClass, candErr, ra.attempt.Retry, now)
		}
		if breakers != nil {
			if openUntil := breakers.OpenUntil(key, now); openUntil.After(due) {
				due = openUntil
			}
		}
		if due.IsZero() {
			return time.Time{}
		}
		if first.IsZero() || due.Before(first) {
			first = due
		}
	}
	return first
}

func (result *ExecResult) completedReview() bool {
	if result.Err != nil {
		return false
	}
	d := result.Draft
	if d == nil {
		return result.SkippedNoOp
	}
	if d.IsIncomplete() || d.Coverage.IsIncomplete() {
		return false
	}
	for _, r := range d.Rechecks {
		if r.ExecutionFailed {
			return false
		}
	}
	return true
}

// startAutoPost publishes a completed draft through the publisher. Eligibility
// is checked before dispatch and again with the runner's live GetPR before a
// new publish intent starts.
func (e *Engine) startAutoPost(pr *prState, attemptID, draftID, head string, trigger policy.Trigger, account string) {
	key := pr.key
	if status := e.readStatus(key.FullName(), "get_pr"); !status.Allowed {
		e.watchRead(status)
		// A permission hold clears only after the account gains access, so it
		// ends the publication instead of queueing a retry that cannot publish.
		if refusal, handled := autoPostReadRefusal(status); handled {
			e.recordPublication(pr, attemptID, draftID, refusal)
			e.logf("attempt %s: auto-post skipped (%s)", attemptID, refusal.Reason)
			return
		}
		if _, waiting := e.deferred[attemptID]; !waiting {
			e.deferAutoPost(pr, attemptID, draftID, head, trigger, "github_read_"+status.Reason)
		} else {
			e.updateDeferredHold(pr, attemptID, "github_read_"+status.Reason, status.Until)
		}
		return
	}
	delete(e.deferred, attemptID)
	pr.publishing = true
	e.draftMetaRev.Add(1) // withdrawal is no longer possible before the publisher claims the draft
	pr.dirty = true
	version := e.pullVersion(key)
	e.inFlightPubs++
	e.pubWG.Add(1)
	go func() {
		defer e.pubWG.Done()
		ctx, cancel := context.WithTimeout(e.readContext(e.pubCtx), 2*time.Minute)
		publication := state.Publication{Status: "skipped"}
		// A refused gate is settled on the actor: a hold that can still clear
		// keeps the draft deferred instead of recording a terminal skip.
		var refused *autoPostGate
		// Check before dispatch and again with the runner's live GetPR
		// before starting a new publish intent. No extra network read.
		allow := func(live *gh.PR, current store.Config) bool {
			gate, err := callActorDuringDrain(e, ctx, live != nil, func() (autoPostGate, error) {
				// A deferred draft may only resume under its own account. The
				// check runs again here, after the queue was read, so a switch
				// during the wait cannot publish the old draft.
				if reason := e.accountRefusal(account); reason != "" {
					return autoPostGate{reason: reason}, nil
				}
				return e.autoPostGate(pr, key, version, trigger, head, live, current), nil
			})
			if err != nil {
				if g := gateRefusal(err); g != nil {
					refused = g
				}
				return false
			}
			if gate.observed {
				version = gate.version
			}
			if !gate.ok {
				refused = &gate
				return false
			}
			return true
		}
		if allow(nil, store.Config{}) {
			gate := func(live gh.PR, current store.Config) bool { return allow(&live, current) }
			publication = e.publisher.AutoPost(ctx, draftID, gate)
		}
		cancel()
		e.send(func() {
			e.inFlightPubs--
			if attemptID != draftID {
				e.enqueueAutoReplies(draftID)
			}
			if p, ok := e.prs[key]; ok {
				p.publishing = false
				e.draftMetaRev.Add(1)
				p.dirty = true
			}
			switch {
			case publication.Status == PublicationDeferred:
				status := e.readStatus(key.FullName(), "get_pr")
				if status.Until.After(publication.RetryAt) {
					publication.RetryAt = status.Until
				}
				if !publication.RetryAt.After(e.clock.Now()) && publication.Reason != "github_read_permit" {
					publication.RetryAt = e.clock.Now().Add(time.Minute)
				}
				e.queueDeferred(pr, attemptID, draftID, head, trigger, publication)
			case refused != nil && publication.ReviewID == 0 && publication.HTMLURL == "":
				e.settleAutoPost(pr, attemptID, draftID, head, trigger, *refused, publication)
			case head != "" && strings.EqualFold(e.book.CanceledHead(key), head) &&
				publication.Status != "posted" && publication.ReviewID == 0 && publication.HTMLURL == "" &&
				!publication.Reconcile && !e.hasPublishIntent(draftID):
				if publication.Error != "" {
					e.logf("attempt %s: auto-post superseded by cancel (prior failure: %s)", attemptID, publication.Error)
				}
				e.settleAutoPost(pr, attemptID, draftID, head, trigger, autoPostGate{reason: policy.Reason(ReasonCanceledHead)}, state.Publication{Status: "skipped"})
			default:
				e.recordPublication(pr, attemptID, draftID, publication)
				if publication.Reconcile && !e.shutdown && !e.recoveryFailed {
					e.queueAutoReceipt(draftID)
				}
				if publication.Status == "skipped" {
					e.markObsoleteDraftStale(draftID, publication.Reason)
				}
				if publication.Status == "failed" && version == e.pullVersion(key) && needsVerification(publication.Error) {
					pr.requireVerification("publication_unverified")
				}
			}
			if e.shutdown {
				e.publishSnapshot("")
				return
			}
			e.decideAndDispatch([]state.PRKey{key})
		})
	}()
}

func (e *Engine) hasPublishIntent(draftID string) bool {
	if draftID == "" || e.book == nil {
		return false
	}
	d, err := e.book.LoadDraft(draftID)
	return err == nil && d.PublishIntent != nil
}
