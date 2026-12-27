package engine

import (
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

const readHeldClass policy.ErrorClass = "github_read_held"
const stoppedHeldClass policy.ErrorClass = "batch_stopped_read_held"

// A wire-time denial finishes the journal entry but leaves the previous retry sequence intact.
func (e *Engine) refundHeldStart(v *AttemptView) {
	if v.Trigger != policy.TriggerWatch && v.Trigger != policy.TriggerBatchRetry && v.Trigger != triggerRecheck {
		return
	}
	for i, at := range e.watchStarts {
		if at.Equal(v.StartedAt) {
			e.watchStarts = append(e.watchStarts[:i], e.watchStarts[i+1:]...)
			return
		}
	}
}

// All startup candidates share one admission time, owned by the event loop.
// A new request or head bypasses the startup backlog.
type recoveryPlan struct {
	next      *time.Time
	requestID string
	manual    bool
}

func (pr *prState) isRecoveredAttempt(d policy.Decision) bool {
	if d.Trigger == policy.TriggerManual || d.Trigger == policy.TriggerBatchRetry {
		return pr.recovery.manual && pr.recovery.requestID == d.RequestID
	}
	return len(pr.summaries) > 0 && strings.EqualFold(pr.summaries[len(pr.summaries)-1].Head, d.Head)
}

func (e *Engine) recoveredDecision(pr *prState, d policy.Decision, now time.Time) policy.Decision {
	if d.Action != policy.ActionRun {
		return d
	}
	// Resume an interrupted retry at its original ordinal. Only a completed
	// transient failure consumes another step in the retry sequence.
	for i := len(pr.summaries) - 1; i >= 0; i-- {
		a := pr.summaries[i]
		if a.Trigger != d.Trigger || a.RequestID != d.RequestID || (d.Head != "" && !strings.EqualFold(a.Head, d.Head)) {
			continue
		}
		if a.Outcome == state.OutcomeInterrupted {
			d.Retry = max(d.Retry, a.Retry)
		}
		break
	}
	// A guarded head change is refused before the runner opens a checkpoint.
	// Restore the request's ordinal before either a failed GET or a start
	// can be journaled, even when replaying the refusal on a different head.
	if req := e.priorityRequest(pr, d); req != nil && req.ID != "" && len(pr.summaries) > 0 {
		last := pr.summaries[len(pr.summaries)-1]
		if last.RequestID == req.ID && last.Outcome == state.OutcomeSuperseded && last.ErrorClass == policy.ErrClassRefused {
			d.Retry = max(d.Retry, last.Retry)
			prior := e.attempts[last.ID]
			d.Params.Fresh = req.Params.Fresh && d.Retry == 0 && prior != nil && prior.Params != nil && prior.Params.Fresh
		}
	}
	if pr.recovery == nil || !pr.isRecoveredAttempt(d) {
		return d
	}
	if next := *pr.recovery.next; next.After(now) {
		d.Action, d.Reason, d.At = policy.ActionWait, policy.ReasonRetryBackoff, next
	}
	return d
}
