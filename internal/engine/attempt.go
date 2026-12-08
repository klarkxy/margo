package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// startAttempt launches the ready attempt of one PR.
func (e *Engine) startAttempt(pr *prState, now time.Time) {
	d := pr.decision
	head := d.Head
	if head == "" && pr.obs != nil {
		head = pr.obs.HeadSHA
	}
	attempt := Attempt{
		ID:      newAttemptID(now),
		PR:      pr.key,
		Head:    head,
		Trigger: d.Trigger,
		Retry:   d.Retry,
		Params:  d.Params,
		Gen:     pr.gen,
	}
	ev := state.AttemptEvent{
		Ev: state.EvStarted, ID: attempt.ID, At: now,
		PR: pr.key.String(), Head: head, Gen: pr.gen,
		Trigger: string(attempt.Trigger), Retry: attempt.Retry,
	}
	if attempt.Params != (state.ReviewParams{}) {
		params := attempt.Params
		ev.Params = &params
	}
	if err := e.store.AppendAttempt(ev); err != nil {
		e.logf("start attempt %s: %v", attempt.ID, err)
		return
	}
	if attempt.Trigger == policy.TriggerWatch {
		e.watchStarts = append(e.watchStarts, now)
	}
	attemptCtx, cancel := context.WithCancel(context.Background())
	timeout := e.settings.JobTimeout
	if timeout > 0 {
		attemptCtx, cancel = context.WithTimeout(attemptCtx, timeout)
	}
	ra := &runningAttempt{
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
		Retry: attempt.Retry, StartedAt: now,
	}
	e.attempts[attempt.ID] = view
	e.order = append(e.order, attempt.ID)
	cfg := e.cfg
	go func() {
		result := e.executor.Run(attemptCtx, cfg, attempt, func(p Progress) {
			e.send(func() {
				current, ok := e.prs[pr.key]
				if !ok || current.running == nil || current.running.attempt.ID != attempt.ID {
					return
				}
				if p.Stage != "" {
					current.running.stage = p.Stage
					current.running.stageAt = e.clock.Now()
					current.dirty = true
				}
				if p.Head != "" && current.running.attempt.Head == "" {
					current.running.attempt.Head = p.Head
					if v, ok := e.attempts[attempt.ID]; ok {
						v.Head = p.Head
					}
				}
			})
		})
		e.send(func() { e.finishAttempt(pr.key, attempt.ID, result) })
	}()
}

// finishAttempt processes one executor result inside the actor.
func (e *Engine) finishAttempt(key state.PRKey, id string, result ExecResult) {
	pr, ok := e.prs[key]
	if !ok || pr.running == nil || pr.running.attempt.ID != id {
		return
	}
	ra := pr.running
	pr.running = nil
	pr.dirty = true
	now := e.clock.Now()
	view := e.attempts[id]

	var outcome, errText string
	var errClass policy.ErrorClass
	var draftID string
	saveDraft := false

	if result.Err == nil {
		switch {
		case ra.cause == causeStopped:
			outcome = state.OutcomeStopped
		case ra.cause == causeSuperseded && result.Draft != nil && pr.obs != nil &&
			!strings.EqualFold(result.Draft.HeadSHA, pr.obs.HeadSHA):
			outcome = state.OutcomeSuperseded
		default:
			saveDraft = true
		}
		if outcome == "" && saveDraft && result.Draft != nil {
			draft := *result.Draft
			if err := e.book.SaveDraft(&draft); err != nil {
				outcome = state.OutcomeFailed
				errClass = policy.ErrClassInternal
				errText = fmt.Sprintf("save draft: %v", err)
				saveDraft = false
			} else {
				outcome = state.OutcomeSucceeded
				draftID = draft.ID
			}
		} else if outcome == "" && saveDraft {
			outcome = state.OutcomeSucceeded
		}
	} else {
		switch {
		case ra.cause == causeSuperseded:
			outcome = state.OutcomeSuperseded
		case ra.cause == causeStopped:
			outcome = state.OutcomeStopped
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
	if outcome == state.OutcomeSucceeded {
		e.breaker.Record("", now)
	} else if outcome == state.OutcomeFailed || outcome == state.OutcomeTimedOut {
		e.breaker.Record(errClass, now)
	}

	view.Outcome = outcome
	view.ErrorClass = errClass
	view.Error = errText
	view.FinishedAt = now
	view.Stage = ra.stage
	view.StageAt = ra.stageAt
	if ra.attempt.Head != "" {
		view.Head = ra.attempt.Head
	}
	view.DraftID = draftID
	view.Model = result.Model
	view.ModelSource = result.ModelSource
	view.LogDir = result.LogDir
	view.Usage = result.Usage
	view.Perf = result.Perf

	ev := state.AttemptEvent{
		Ev: state.EvFinished, ID: id, At: now,
		Outcome: outcome, ErrorClass: string(errClass), Error: errText,
		Stage: ra.stage, Model: result.Model, ModelSource: result.ModelSource,
		DraftID: draftID, LogDir: result.LogDir,
		Usage: result.Usage, Perf: result.Perf,
	}
	if err := e.store.AppendAttempt(ev); err != nil {
		e.logf("finish attempt %s: %v", id, err)
	}
	pr.summaries = append(pr.summaries, policy.AttemptSummary{
		ID: id, Head: ra.attempt.Head, Trigger: ra.attempt.Trigger, Retry: ra.attempt.Retry,
		Outcome: outcome, ErrorClass: errClass,
		StartedAt: ra.startedAt, FinishedAt: now,
	})
	store.CleanupLogs(now, e.settings.Logs)

	// Auto-post.
	if outcome == state.OutcomeSucceeded && draftID != "" {
		in := e.input(pr, now)
		if ok, _ := policy.ShouldAutoPost(in, ra.attempt.Trigger); ok {
			pr.publishing = true
			pr.dirty = true
			draftIDC := draftID
			attemptID := id
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				publication := e.publisher.AutoPost(ctx, draftIDC)
				cancel()
				e.send(func() {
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
					e.decideAndDispatch([]state.PRKey{key})
				})
			}()
		}
	}
	e.decideAndDispatch([]state.PRKey{key})
}
