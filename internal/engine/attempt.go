package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (e *Engine) startAttempt(pr *prState, now time.Time) bool {
	d := pr.decision
	head := d.Head
	if head == "" && pr.obs != nil {
		head = pr.obs.HeadSHA
	}
	attempt := Attempt{
		ID:        newAttemptID(now),
		PR:        pr.key,
		Head:      head,
		Trigger:   d.Trigger,
		Retry:     d.Retry,
		RequestID: d.RequestID,
		Params:    d.Params,
		Gen:       pr.gen,
	}
	ev := state.AttemptEvent{
		Ev: state.EvStarted, ID: attempt.ID, At: now,
		PR: pr.key.String(), Head: head, Gen: pr.gen,
		Trigger: string(attempt.Trigger), Retry: attempt.Retry,
		RequestID: attempt.RequestID,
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
	if attempt.Trigger == policy.TriggerWatch {
		e.pruneWatchStarts(now)
		e.watchStarts = append(e.watchStarts, now)
	}
	var attemptCtx context.Context
	var cancel context.CancelFunc
	timeout := e.settings.JobTimeout
	if timeout > 0 {
		attemptCtx, cancel = context.WithTimeout(context.Background(), timeout)
	} else {
		attemptCtx, cancel = context.WithCancel(context.Background())
	}
	ra := &runningAttempt{
		version:   e.pullVersion(pr.key),
		attempt:   attempt,
		cancel:    cancel,
		startedAt: now,
		causeCtx:  attemptCtx,
	}
	pr.running = ra
	pr.ready = false
	pr.dirty = true
	view := &AttemptView{
		ID: attempt.ID, PR: pr.key.String(), Head: head, Trigger: attempt.Trigger,
		Retry: attempt.Retry, Params: paramsCopy, StartedAt: now,
	}
	e.indexStartedAttempt(view)
	cfg := e.cfg
	go func() {
		result := e.executor.Run(attemptCtx, cfg, attempt, func(p Progress) {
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
	pr.running = nil
	defer ra.cancel()
	pr.dirty = true
	now := e.clock.Now()
	view := e.attempts[id]

	var outcome, errText string
	var errClass policy.ErrorClass
	var draftID string
	saveDraft := false

	if result.Err == nil {
		switch {
		case ra.cause == causeStopped || ra.cause == causeUserCanceled:
			outcome = state.OutcomeStopped
		case ra.cause == causeSuperseded:
			outcome = state.OutcomeSuperseded
		default:
			saveDraft = true
		}
		if outcome == "" && saveDraft {
			outcome = state.OutcomeSucceeded
		}
	} else {
		switch {
		case ra.cause == causeStopped || ra.cause == causeUserCanceled:
			outcome = state.OutcomeStopped
		case ra.cause == causeSuperseded:
			outcome = state.OutcomeSuperseded
		case ra.cause == causeShutdown:
			outcome = state.OutcomeInterrupted
		case errors.Is(ra.causeCtx.Err(), context.DeadlineExceeded):
			outcome = state.OutcomeTimedOut
			errClass = policy.ErrClassTimeout
			errText = fmt.Sprintf("job timed out after %s", e.settings.JobTimeout)
		default:
			outcome = state.OutcomeFailed
			errClass = policy.ClassifyError(result.Err)
			errText = llm.SanitizeErrorText(result.Err.Error())
		}
	}
	current := ra.version == e.pullVersion(key) && ra.cause == ""
	verifiedClosed := current && result.ClosedPR != nil && result.ClosedPR.State == "closed" && result.ClosedPR.Matches(key.Owner, key.Repo, key.Number)
	if (outcome == state.OutcomeFailed || outcome == state.OutcomeTimedOut) && !verifiedClosed &&
		(result.PRUnverified || result.ClosedPR != nil || (errClass == policy.ErrClassRefused && needsVerification(errText))) {
		errClass = policy.ErrClassUnverified
	}
	head := ra.attempt.Head
	if head == "" && result.Draft != nil {
		head = result.Draft.HeadSHA
	}
	userCanceled := ra.cause == causeUserCanceled
	ev := state.AttemptEvent{
		Ev: state.EvFinished, ID: id, At: now, PR: key.String(),
		Head: head, Outcome: outcome, UserCanceled: userCanceled,
		ErrorClass: string(errClass), Error: errText,
		Stage: ra.stage, Model: result.Model, ModelSource: result.ModelSource,
		LogDir: result.LogDir, Usage: result.Usage, Perf: result.Perf,
	}
	if outcome == state.OutcomeSucceeded && result.Draft != nil {
		draft := *result.Draft
		if err := e.book.SaveDraftWithAttemptFinish(&draft, ev); err != nil {
			outcome = state.OutcomeFailed
			errClass = policy.ErrClassInternal
			errText = fmt.Sprintf("save draft: %v", err)
			ev.Outcome, ev.ErrorClass, ev.Error = outcome, string(errClass), errText
		} else {
			draftID = draft.ID
			ev.DraftID = draftID
		}
	}
	if err := e.store.AppendAttempt(ev); err != nil {
		e.logf("finish attempt %s: %v", id, err)
		outcome = state.OutcomeInterrupted
		errClass = policy.ErrClassInternal
		errText = "could not save attempt completion; restart the service to recover"
		e.recoveryFailed = true
	} else if draftID != "" {
		if err := e.book.AcknowledgeAttemptFinish(key, id); err != nil {
			e.logf("acknowledge finish %s: %v", id, err)
		}
	}

	endpoint := strings.TrimSpace(result.Model)
	if endpoint == "" {
		endpoint = e.targetSelectionForPR(pr)
	}
	prevBreaker := e.breakers.OpenUntil(endpoint, now)
	if outcome == state.OutcomeSucceeded {
		e.breakers.Record(endpoint, "", now)
	} else if outcome == state.OutcomeFailed || outcome == state.OutcomeTimedOut {
		e.breakers.Record(endpoint, errClass, now)
	}
	breakerChanged := !e.breakers.OpenUntil(endpoint, now).Equal(prevBreaker)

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
	e.recordTokenSpend(now, key.FullName(), ev.Usage, now)
	e.indexFinishedAttempt(pr, view)
	pr.summaries = append(pr.summaries, policy.AttemptSummary{
		ID: id, Head: head, Trigger: ra.attempt.Trigger, Retry: ra.attempt.Retry,
		RequestID: ra.attempt.RequestID,
		Outcome:   outcome, UserCanceled: userCanceled, ErrorClass: errClass,
		StartedAt: ra.startedAt, FinishedAt: now,
	})
	if e.recoveryFailed {
		e.publishSnapshot("recovery_failed")
		return
	}
	if verifiedClosed {
		_ = e.closePull(key)
	} else if errClass == policy.ErrClassUnverified && (current || (ra.version.requested && ra.version.requestID == e.pullVersion(key).requestID)) {
		pr.awaitVerification("execution_unverified")
	} else if current && result.Pull != nil && result.Pull.Number == key.Number && result.Pull.State == "open" && result.Pull.HeadSHA != "" {
		e.observeOpenPull(key, *result.Pull, now)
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

	if !e.shutdown && outcome == state.OutcomeSucceeded && draftID != "" {
		in := e.input(pr, now)
		if ok, _ := policy.ShouldAutoPost(in, ra.attempt.Trigger); ok {
			if result.Draft != nil && result.Draft.IsIncomplete() {
				warn := incompleteAutoPostWarning(draftID)
				e.logf("attempt %s: %s", id, warn)
				publication := state.Publication{
					Status:   "skipped",
					Warnings: []string{warn},
				}
				pev := state.AttemptEvent{
					Ev: state.EvPublished, ID: id, At: now,
					DraftID: draftID, Publish: &publication,
				}
				if err := e.store.AppendAttempt(pev); err != nil {
					e.logf("publish event %s: %v", id, err)
				}
				if view != nil {
					pub := publication
					view.Publish = &pub
				}
			} else {
				pr.publishing = true
				pr.dirty = true
				draftIDC := draftID
				attemptID := id
				version := e.pullVersion(key)
				e.inFlightPubs++
				e.pubWG.Add(1)
				go func() {
					defer e.pubWG.Done()
					ctx, cancel := context.WithTimeout(e.pubCtx, 2*time.Minute)
					publication := state.Publication{Status: "skipped"}
					// Check before dispatch and again with the runner's live GetPR
					// before starting a new publish intent. No extra network read.
					allow := func(live *gh.PR) bool {
						ok, err := callActorDuringDrain(e, ctx, live != nil, func() (bool, error) {
							if version != e.pullVersion(key) || e.prs[key] != pr {
								return false, nil
							}
							if live != nil {
								if !live.Matches(key.Owner, key.Repo, key.Number) || live.State != "open" ||
									pr.obs == nil || !strings.EqualFold(live.HeadSHA, pr.obs.HeadSHA) {
									return false, nil
								}
								e.observeOpenPull(key, live.Pull(), e.clock.Now())
								version = e.pullVersion(key)
							}
							ok, _ := policy.ShouldAutoPost(e.input(pr, e.clock.Now()), ra.attempt.Trigger)
							return ok, nil
						})
						return err == nil && ok
					}
					if allow(nil) {
						publication = e.publisher.AutoPost(ctx, draftIDC, func(live gh.PR) bool { return allow(&live) })
					}
					cancel()
					e.send(func() {
						e.inFlightPubs--
						if p, ok := e.prs[key]; ok {
							p.publishing = false
							p.dirty = true
						}
						pev := state.AttemptEvent{
							Ev: state.EvPublished, ID: attemptID, At: e.clock.Now(),
							DraftID: draftIDC, Publish: &publication,
						}
						if err := e.store.AppendAttempt(pev); err != nil {
							e.logf("publish event %s: %v", attemptID, err)
						}
						if v, ok := e.attempts[attemptID]; ok {
							pub := publication
							v.Publish = &pub
						}
						if publication.Status == "failed" && version == e.pullVersion(key) && needsVerification(publication.Error) {
							pr.awaitVerification("publication_unverified")
						}
						if e.shutdown {
							e.publishSnapshot("")
							return
						}
						e.decideAndDispatch([]state.PRKey{key})
					})
				}()
			}
		}
	}
	if breakerChanged || (ev.Usage != nil && ev.Usage.Total() > 0 && e.hasAnyTokenBudget()) {
		e.decideAndDispatch(nil)
	} else {
		e.decideAndDispatch([]state.PRKey{key})
	}
}
