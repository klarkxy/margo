package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

var reconcileBackoffs = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second}

func (e *Engine) Run(ctx context.Context) error {
	e.bgCancel()
	e.bgCtx, e.bgCancel = context.WithCancel(ctx)
	defer e.bgCancel()
	defer e.pubCancel()

	readiness := e.recoverStartup(ctx)
	e.recoveryFailed = readiness == "recovery_failed"
	e.publishSnapshot(readiness)
	if !e.recoveryFailed {
		e.kickPoll(ctx)
	}
	e.armBatchTimer()
	if !e.lastBatchStart.IsZero() && !e.recoveryFailed {
		e.wakeBatchSlot(e.lastBatchStart)
	}
	e.loop(ctx)
	e.bgCancel()
	e.pubCancel()
	e.waitBackground()
	return nil
}

func (e *Engine) recoverStartup(ctx context.Context) string {
	readiness := "ready"
	now := e.clock.Now()
	started := map[string]*AttemptView{}
	finished := map[string]state.AttemptEvent{}
	published := map[string]*state.Publication{}
	appliedFinish := map[string]bool{}
	recoverFailed := false

	applyFinish := func(view *AttemptView, ev state.AttemptEvent) {
		if appliedFinish[view.ID] {
			return
		}
		appliedFinish[view.ID] = true
		if view.login == "" && ev.Login != "" {
			view.login = ev.Login
		}
		view.Outcome = ev.Outcome
		view.ErrorClass = policy.ErrorClass(ev.ErrorClass)
		view.Error = ev.Error
		view.Stage = ev.Stage
		view.FinishedAt = ev.At
		if ev.Head != "" {
			view.Head = ev.Head
		}
		view.Model = ev.Model
		view.ModelSource = ev.ModelSource
		view.DraftID = ev.DraftID
		if view.Publish == nil && ev.Publish != nil && ev.Publish.Status == PublicationDeferred {
			view.Publish = ev.Publish
		}
		view.LogDir = ev.LogDir
		view.Usage = ev.Usage
		view.Perf = ev.Perf
		e.syncAttemptIndex(view)
		delete(started, view.ID)
		key, err := state.ParsePRKey(view.PR)
		if err != nil {
			return
		}
		ts := ev.At
		if ts.IsZero() {
			ts = view.StartedAt
		}
		e.recordTokenSpend(ts, key.FullName(), ev.Usage, now)
		if view.ErrorClass == readHeldClass || view.ErrorClass == stoppedHeldClass {
			e.refundHeldStart(view)
			if view.ErrorClass == readHeldClass {
				return
			}
		}
		if view.ErrorClass == policy.ErrClassModelCapacity && ev.Usage == nil {
			e.refundHeldStart(view)
		}
		pr := e.pr(key)
		if view.Trigger == triggerRecheck {
			e.indexDraft(view)
			return
		}
		e.indexFinishedAttempt(pr, view)
		pr.summaries = append(pr.summaries, policy.AttemptSummary{
			ID: view.ID, Head: view.Head, Trigger: view.Trigger, Retry: view.Retry,
			RequestID: view.RequestID, FreshPending: ev.FreshPending, RetryNotBefore: ev.RetryNotBefore,
			RetryScope: ev.RetryScope, Model: view.Model,
			Outcome: view.Outcome, UserCanceled: ev.UserCanceled, ErrorClass: view.ErrorClass,
			StartedAt: view.StartedAt, FinishedAt: view.FinishedAt, JobTimeout: view.jobTimeout,
		})
	}

	_, scanErr := e.store.ScanAttempts(func(ev state.AttemptEvent) error {
		switch ev.Ev {
		case state.EvPreflightFailed:
			if key, err := state.ParsePRKey(ev.PR); err == nil {
				e.indexPreflightFailure(e.pr(key), ev)
			}
		case state.EvStarted:
			key, err := state.ParsePRKey(ev.PR)
			if err != nil {
				return nil
			}
			trigger := policy.Trigger(ev.Trigger)
			if trigger != policy.TriggerManual && trigger != policy.TriggerBatchRetry && trigger != triggerRecheck {
				trigger = policy.TriggerWatch
			}
			var paramsCopy *state.ReviewParams
			if ev.Params != nil {
				p := *ev.Params
				paramsCopy = &p
			}
			view := &AttemptView{
				login:     ev.Login,
				ID:        ev.ID,
				RequestID: ev.RequestID,
				PR:        ev.PR,
				Head:      ev.Head,
				Trigger:   trigger,
				Retry:     ev.Retry,
				Params:    paramsCopy,
				StartedAt: ev.At, jobTimeout: ev.JobTimeout,
			}
			started[ev.ID] = view
			e.indexStartedAttempt(view)
			pr := e.pr(key)
			pr.gen = 0
			if trigger == policy.TriggerBatchRetry && ev.At.After(e.lastBatchStart) {
				e.lastBatchStart = ev.At
			}
			if trigger != policy.TriggerManual && now.Sub(ev.At) < 24*time.Hour {
				e.watchStarts = append(e.watchStarts, ev.At)
			}
			if finEv, ok := finished[ev.ID]; ok {
				applyFinish(view, finEv)
				delete(finished, ev.ID)
			}
			if pub, ok := published[ev.ID]; ok {
				view.Publish = pub
				e.syncAttemptIndex(view)
				delete(published, ev.ID)
			}
		case state.EvFinished:
			if view, ok := e.attempts[ev.ID]; ok {
				applyFinish(view, ev)
			} else {
				finished[ev.ID] = ev
			}
		case state.EvPublished:
			if view, ok := e.attempts[ev.ID]; ok {
				view.Publish = replayPublication(view.Publish, ev.Publish)
				e.syncAttemptIndex(view)
			} else {
				published[ev.ID] = replayPublication(published[ev.ID], ev.Publish)
			}
		}
		return nil
	})
	e.replayedAttempts = len(e.order)
	if scanErr != nil {
		e.logf("scan attempt log: %v", scanErr)
		readiness = "recovery_failed"
	}
	// Replay the PR document's durable handoff before classifying a started
	// attempt as interrupted. Already journaled events only need acknowledgement.
	if scanErr == nil {
		for _, ev := range e.book.PendingAttemptFinishes() {
			view, ok := e.attempts[ev.ID]
			key, keyErr := state.ParsePRKey(ev.PR)
			if !ok || keyErr != nil || view.PR != ev.PR {
				e.logf("recover finish %s: missing or mismatched attempt", ev.ID)
				recoverFailed = true
				continue
			}
			if !appliedFinish[ev.ID] {
				if err := e.store.AppendAttempt(ev); err != nil {
					e.logf("recover finish %s: %v", ev.ID, err)
					delete(started, ev.ID) // A durable finish still awaits replay.
					recoverFailed = true
					continue
				}
				applyFinish(view, ev)
			} else if view.Outcome != ev.Outcome || view.DraftID != ev.DraftID {
				e.logf("recover finish %s: conflicting journal entry", ev.ID)
				recoverFailed = true
				continue
			}
			if view.Trigger != triggerRecheck && ev.Outcome == state.OutcomeSucceeded && ev.DraftID != "" {
				if err := e.finishDraftCheckpoint(key, ev); err != nil {
					e.logf("recover checkpoint finish %s: %v", ev.ID, err)
					recoverFailed = true
					continue
				}
			}
			if err := e.book.AcknowledgeAttemptFinish(key, ev.ID); err != nil {
				e.logf("acknowledge recovered finish %s: %v", ev.ID, err)
			}
		}
	}
	for _, id := range e.order {
		view, ok := started[id]
		if !ok || scanErr != nil {
			continue
		}
		ev := state.AttemptEvent{
			Ev: state.EvFinished, ID: view.ID, At: now,
			Head: view.Head, Outcome: state.OutcomeInterrupted,
		}
		if err := e.store.AppendAttempt(ev); err != nil {
			e.logf("recover attempt %s: %v", view.ID, err)
			recoverFailed = true
			continue
		}
		applyFinish(view, ev)
	}
	if recoverFailed {
		readiness = "recovery_failed"
	}

	if err := e.restoreBatches(); err != nil {
		e.logf("recover retry batches: %v", err)
		readiness = "recovery_failed"
	}

	settings, err := e.store.LoadSettings()
	if err != nil {
		e.logf("load settings: %v", err)
	}
	e.paused = settings.Paused

	for _, key := range e.book.Keys() {
		e.pr(key)
	}
	var nextRecovery time.Time
	for _, pr := range e.prs {
		if req := e.book.Request(pr.key); req != nil {
			pr.recovery = &recoveryPlan{next: &nextRecovery, requestID: req.ID, manual: true}
		} else if len(pr.summaries) > 0 {
			pr.recovery = &recoveryPlan{next: &nextRecovery}
		}
		if pr.obs != nil || len(pr.summaries) == 0 {
			continue
		}
		last := pr.summaries[len(pr.summaries)-1]
		if view := e.attempts[last.ID]; view != nil && (view.ErrorClass == policy.ErrClassUnverified || (view.ErrorClass == policy.ErrClassRefused && needsVerification(view.Error)) || (view.Publish != nil && needsVerification(view.Publish.Error))) {
			pr.awaitVerification("recovered_refusal")
			if view.ErrorClass == policy.ErrClassRefused {
				pr.summaries[len(pr.summaries)-1].ErrorClass = policy.ErrClassUnverified
			}
		}
	}

	e.reloadConfig()
	e.restoreRecoveredCooldowns(now)
	e.restoreDeferredPublications()

	if readiness != "recovery_failed" && e.publisher != nil {
		e.queuePendingReconciles(false)
		e.resumeReconciles()
	}

	if e.haveConfig {
		if dirs, err := runner.CachedRepoDirs(); err == nil {
			for _, dir := range dirs {
				source.PruneWorktrees(ctx, dir)
			}
		}
	}
	store.CleanupLogs(now, e.settings.Logs)
	return readiness
}

// restoreRecoveredCooldowns normalizes replayed model names against the active
// config and re-hydrates still-unexpired endpoint cooldowns before first
// dispatch so a restart never triggers an immediate stampede into a cooling
// endpoint. Dead-process worker tickets, PR lanes, and half-open probe leases
// are never restored.
func (e *Engine) restoreRecoveredCooldowns(now time.Time) {
	if !e.haveConfig || e.breakers == nil {
		return
	}
	for _, pr := range e.prs {
		for i := range pr.summaries {
			s := &pr.summaries[i]
			if m := strings.TrimSpace(s.Model); m != "" && !store.IsPoolSyntax(m) {
				s.Model = store.CanonicalModelEndpoint(e.cfg, m)
			}
			if s.RetryScope != nil && len(s.RetryScope.Endpoints) > 0 {
				for _, ep := range s.RetryScope.Endpoints {
					if !ep.NotBefore.After(now) || strings.TrimSpace(ep.Model) == "" || store.IsPoolSyntax(ep.Model) {
						continue
					}
					key := breakerKeyFor(e.cfg, ep.Model)
					if ep.TargetHash != "" && shortTargetHash(key) != "" && ep.TargetHash != shortTargetHash(key) {
						continue
					}
					e.breakers.RestoreCooldown(key, ep.NotBefore, ep.ErrorClass, now)
				}
				continue
			}
			if s.RetryNotBefore.After(now) && s.Model != "" && !store.IsPoolSyntax(s.Model) {
				switch s.ErrorClass {
				case policy.ErrClassProviderTransient, policy.ErrClassProviderStreamBreaker:
					e.breakers.RestoreCooldown(breakerKeyFor(e.cfg, s.Model), s.RetryNotBefore, string(s.ErrorClass), now)
				}
			}
		}
	}
}

type pendingReconcile struct {
	draftID, intentID, repo string
	blocked                 *policy.GitHubReadKey
	notBefore               time.Time
	receiptDelay            time.Duration // Nonzero for uncertain auto-posts. Never resume a write.
}

const (
	firstReceiptDelay = 5 * time.Second
	maxReceiptDelay   = 15 * time.Minute
)

func (e *Engine) queueAutoReceipt(draftID string) {
	draft, err := e.book.LoadDraft(draftID)
	if err != nil || draft.PublishIntent == nil || draft.PublishIntent.ID == "" {
		return
	}
	for i, job := range e.reconciles {
		if job.draftID == draftID && job.intentID == draft.PublishIntent.ID {
			e.reconciles[i].receiptDelay = max(job.receiptDelay, firstReceiptDelay)
			return
		}
	}
	now := e.clock.Now()
	// Bound the wait even when the recorded write and engine clocks differ.
	delay := min(maxReceiptDelay, max(firstReceiptDelay, draft.PublishIntent.StartedAt.Sub(now)))
	e.reconciles = append(e.reconciles, pendingReconcile{
		draftID: draftID, intentID: draft.PublishIntent.ID, repo: draft.Owner + "/" + draft.Repo,
		receiptDelay: firstReceiptDelay, notBefore: now.Add(delay),
	})
}

// Startup also recovers ambiguous submissions. An account change only
// rechecks already submitted reviews, never initiates a new publication.
func (e *Engine) queuePendingReconciles(receiptsOnly bool) {
	queued := make(map[string]string, len(e.reconciles))
	for _, job := range e.reconciles {
		queued[job.draftID] = job.intentID
	}
	for _, id := range e.book.PendingIntents() {
		draft, err := e.book.LoadDraft(id)
		if err != nil || draft.PublishIntent == nil || draft.PublishIntent.ID == "" || queued[id] == draft.PublishIntent.ID {
			continue
		}
		if receiptsOnly && (draft.Posted == nil || draft.Posted.Partial || draft.Reply != nil) {
			continue
		}
		job := pendingReconcile{draftID: id, intentID: draft.PublishIntent.ID, repo: draft.Owner + "/" + draft.Repo}
		if v := e.attempts[e.lastByDraft[id]]; draft.Posted == nil && draft.Reply == nil && v != nil && v.Publish != nil && v.Publish.Reconcile {
			job.receiptDelay = firstReceiptDelay
		}
		e.reconciles = append(e.reconciles, job)
	}
}

// Leave held drafts unclaimed. Independent repositories can still make progress.
func (e *Engine) resumeReconciles() {
	if e.shutdown || e.recoveryFailed || e.reconciling || e.publisher == nil {
		return
	}
	// Coalesce switches during a running reconciliation. Rescan only after
	// its claim is released and preserve any existing read cooldown.
	if e.recheckReceipts {
		e.recheckReceipts = false
		e.queuePendingReconciles(true)
	}
	for i, job := range e.reconciles {
		status := e.readStatus(job.repo, "get")
		if status.Allowed && job.blocked != nil {
			if c := e.readClient(); c == nil {
				status = e.reads.Check(*job.blocked)
			} else if host, id := c.ReadIdentity(); host == job.blocked.Host && id == job.blocked.Identity {
				status = e.readStatus(job.blocked.Repo, job.blocked.Operation)
			}
		}
		if job.notBefore.After(e.clock.Now()) && job.notBefore.After(status.Until) {
			status.Allowed, status.Until = false, job.notBefore
		}
		if !status.Allowed {
			e.watchRead(status)
			continue
		}
		job.notBefore = time.Time{}
		job.blocked = nil
		e.reconciles = slices.Delete(e.reconciles, i, i+1)
		e.reconciling = true
		e.inFlightPubs++
		e.pubWG.Add(1)
		go e.reconcilePending(job)
		return
	}
}

func (e *Engine) reconcilePending(job pendingReconcile) {
	draftID, intentID := job.draftID, job.intentID
	defer e.pubWG.Done()
	var lastErr error
	for attempt := 0; attempt <= len(reconcileBackoffs); attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(reconcileBackoffs[attempt-1])
			select {
			case <-e.bgCtx.Done():
				timer.Stop()
				lastErr = e.bgCtx.Err()
				goto finish
			case <-timer.C:
			}
		}
		callCtx, cancel := context.WithTimeout(gh.WithReadLimits(e.readContext(e.pubCtx), 2*time.Minute, e.clock.Now), 2*time.Minute)
		var err error
		if job.receiptDelay == 0 {
			err = e.publisher.Reconcile(callCtx, draftID, intentID)
		} else if p, ok := e.publisher.(interface {
			reconcileReceipt(context.Context, string, string) error
		}); ok {
			err = p.reconcileReceipt(callCtx, draftID, intentID)
		} else {
			// Never fall back to a publisher that can resume writes.
			err = store.ErrPublishPending
		}
		cancel()
		lastErr = err
		var api *gh.APIError
		if errors.As(err, &api) && api.RateLimited {
			if at := api.RetryNotBefore(e.clock.Now()); !at.IsZero() {
				job.notBefore = at
				break
			}
		}
		// Release the shared worker between receipt checks, even for transient failures.
		if job.receiptDelay > 0 || err == nil || e.bgCtx.Err() != nil {
			break
		}
		if errors.Is(err, store.ErrPublishPending) {
			draft, loadErr := e.book.LoadDraft(draftID)
			if loadErr != nil || draft.PublishIntent == nil || draft.PublishIntent.ID != intentID {
				break
			}
			// Rebind only for a saved receipt, using the bounded backoffs
			// above. A rotation cannot authorize resending a review.
			if draft.Posted != nil && errors.Is(err, gh.ErrPublicationCredentialChanged) {
				continue
			}
			if draft.Posted == nil && !draft.PublishIntent.RateLimited &&
				!draft.PublishIntent.Rejected422 && !draft.PublishIntent.RejectedWithoutReview {
				startedAt := draft.PublishIntent.StartedAt
				if startedAt.IsZero() {
					startedAt = draft.CreatedAt
				}
				if !startedAt.IsZero() {
					if deadline := startedAt.Add(runner.AmbiguousPublishGrace); deadline.After(e.clock.Now()) {
						job.notBefore = deadline
						break
					}
				}
			}
		}
		if !gh.IsTransient(err) {
			break
		}
	}
finish:
	e.send(func() {
		e.inFlightPubs--
		e.reconciling = false
		defer e.resumeReconciles()
		// Another confirmation may have replaced the intent since the
		// worker released its claim. Check the book at actor delivery.
		draft, loadErr := e.book.LoadDraft(draftID)
		var held *heldRead
		confirmed := loadErr == nil && draft.Posted != nil && draft.Posted.PublishID == intentID && !draft.Posted.Partial
		receiptDone := confirmed && job.receiptDelay > 0 && lastErr == nil
		if !e.shutdown && !e.recoveryFailed && loadErr == nil && !receiptDone && draft.PublishIntent != nil && draft.PublishIntent.ID == intentID &&
			(errors.As(lastErr, &held) || !job.notBefore.IsZero() || job.receiptDelay > 0) {
			if job.receiptDelay > 0 {
				job.receiptDelay = min(2*job.receiptDelay, maxReceiptDelay)
				if next := e.clock.Now().Add(job.receiptDelay); next.After(job.notBefore) {
					job.notBefore = next
				}
			}
			if held != nil {
				job.blocked = &held.key
			}
			e.reconciles = append(e.reconciles, job)
			return
		}
		if lastErr != nil {
			e.logf("reconcile publish %s: %v", draftID, lastErr)
		} else if receiptDone || (loadErr == nil && draft.Status == store.DraftPosted && draft.PublishIntent == nil &&
			draft.Posted != nil && draft.Posted.PublishID == intentID) {
			e.recordReconciledPublish(draftID, *draft.Posted)
			if receiptDone && draft.PublishIntent != nil {
				// Only the saved primary permits normal reconciliation. It checks
				// the publishing account again before completing remote effects.
				if !e.shutdown && !e.recoveryFailed && draft.PublishIntent.ID == intentID {
					e.reconciles = append(e.reconciles, pendingReconcile{draftID: draftID, intentID: intentID, repo: job.repo})
				}
			} else {
				e.enqueueAutoReplies(draftID)
			}
		}
		if e.shutdown {
			return
		}
		if loadErr == nil {
			k := state.NewPRKey(draft.Owner, draft.Repo, draft.Number)
			e.decideAndDispatch([]state.PRKey{k})
		} else {
			e.decideAndDispatch(nil)
		}
	})
}

func (e *Engine) recordReconciledPublish(draftID string, rec store.PostRecord) {
	v := e.attempts[e.lastByDraft[draftID]]
	if v == nil {
		return
	}
	// A reconciled receipt ends any deferred retry for the same attempt, even
	// when the posted event was already journaled.
	delete(e.deferred, v.ID)
	if v.Publish != nil && v.Publish.Status == "posted" {
		return
	}
	pub := state.Publication{
		Status:   "posted",
		ReviewID: rec.ReviewID,
		HTMLURL:  rec.HTMLURL,
	}
	pev := state.AttemptEvent{
		Ev:      state.EvPublished,
		ID:      v.ID,
		At:      e.clock.Now(),
		DraftID: draftID,
		Publish: &pub,
	}
	if err := e.store.AppendAttempt(pev); err != nil {
		e.logf("reconcile publish event %s: %v", v.ID, err)
		return
	}
	pubCopy := pub
	v.Publish = &pubCopy
	e.syncAttemptIndex(v)
	if key, err := state.ParsePRKey(v.PR); err == nil {
		if pr, ok := e.prs[key]; ok {
			pr.dirty = true
		}
	}
}

func (e *Engine) pr(key state.PRKey) *prState {
	pr, ok := e.prs[key]
	if !ok {
		pr = &prState{key: key}
		e.prs[key] = pr
	}
	return pr
}

func (e *Engine) send(fn func()) {
	select {
	case e.events <- fn:
	case <-e.loopDone:
	}
}

func (e *Engine) loop(ctx context.Context) {
	defer func() {
		if e.shutdownGraceTimer != nil {
			e.shutdownGraceTimer.Stop()
		}
		if e.degradeTimer != nil {
			e.degradeTimer()
			e.degradeTimer = nil
		}
		close(e.loopDone)
		e.replies.clearCompletedWrites()
	}()
	done := ctx.Done()
	for {
		replyWriting := e.replies.hasWriters() && e.replies.cancel != nil
		if e.shutdown && ((len(e.runningAttempts()) == 0 && e.inFlightPubs == 0 && !replyWriting) || e.shutdownGraceExpired) {
			return
		}
		// A canceled probe can disappear before admission, so the gate may
		// never signal. Revisit earlier waiters after the whole actor event.
		if p := e.readProbe; !e.shutdown && p != nil && p.detail == nil && p.checksCancel == nil {
			e.readProbe = nil
			e.wakeReads()
			continue
		}
		select {
		case <-e.readChanged:
			e.wakeReads()
		case <-e.poolReady:
			e.wakePool()
		case fn := <-e.events:
			fn()
		case <-done:
			e.beginShutdown()
			done = nil
		}
	}
}

func (e *Engine) wakePool() {
	// Pausing watch does not pause an explicit local request.
	if e.shutdown || e.recoveryFailed {
		e.pool.SetPriorityWaiters(nil, 0)
		return
	}
	e.dispatch(e.clock.Now())
	e.publishSnapshot("")
}

func (e *Engine) runningAttempts() []*runningAttempt {
	var out []*runningAttempt
	for _, pr := range e.prs {
		if pr.running != nil {
			out = append(out, pr.running)
		}
	}
	return out
}

// BeginHandoff closes admission on the actor before returning. Run stays
// responsible for draining checkpoint and background writes before the
// caller can release the service lock.
func (e *Engine) BeginHandoff(ctx context.Context) error {
	return e.BeginHandoffIf(ctx, nil)
}

// BeginHandoffIf consumes a live successor's offer on the actor, after all
// checks pass and immediately before closing admission.
func (e *Engine) BeginHandoffIf(ctx context.Context, accept func() error) error {
	return e.beginDrain(ctx, true, accept)
}

func (e *Engine) BeginStop(ctx context.Context) error {
	return e.beginDrain(ctx, false, nil)
}

func (e *Engine) beginDrain(ctx context.Context, restart bool, accept func() error) error {
	return e.call(ctx, func() error {
		if restart && e.recoveryFailed {
			return errors.New("cannot hand off after engine recovery failed")
		}
		if e.inFlightPubs != 0 || e.reconciling || e.replies.hasWriters() || e.replies.cancel != nil {
			return ErrHandoffBusy
		}
		if accept != nil {
			if err := accept(); err != nil {
				return err
			}
		}
		e.handoff = true
		e.beginShutdown()
		return nil
	})
}

func (e *Engine) beginShutdown() {
	if e.shutdown {
		return
	}
	e.shutdown = true
	e.stopReplies()
	if e.batchTimer != nil {
		e.batchTimer()
	}
	if e.readStop != nil {
		e.readStop()
	}
	e.bgCancel()
	if e.pollTimer != nil {
		e.pollTimer()
		e.pollTimer = nil
	}
	for _, pr := range e.prs {
		if pr.timerStop != nil {
			pr.timerStop()
			pr.timerStop = nil
		}
		if pr.running != nil && pr.running.cause == "" {
			pr.running.cause = causeShutdown
			pr.running.cancel()
		}
	}
	// Withdrawing interest wakes queued workers synchronously. Cancel their
	// attempts first so no newly granted worker can start another call.
	e.pool.SetPriorityWaiters(nil, 0)
	if !e.handoff && (e.inFlightPubs > 0 || len(e.runningAttempts()) > 0 || (e.replies.hasWriters() && e.replies.cancel != nil)) {
		e.shutdownGraceTimer = time.AfterFunc(e.shutdownGrace, func() {
			e.pubCancel()
			e.send(func() {
				e.shutdownGraceExpired = true
			})
		})
	}
}

func (e *Engine) waitBackground() {
	done := make(chan struct{})
	go func() {
		e.bgWG.Wait()
		e.pubWG.Wait()
		close(done)
	}()
	if e.handoff {
		<-done
		return
	}
	capWait := e.shutdownGrace
	if e.shutdownGraceExpired && capWait > 200*time.Millisecond {
		capWait = 200 * time.Millisecond
	}
	timer := time.NewTimer(capWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}
