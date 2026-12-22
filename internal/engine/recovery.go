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

func (pr *prState) recoveredDecision(d policy.Decision, now time.Time) policy.Decision {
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
	if pr.recovery == nil || !pr.isRecoveredAttempt(d) {
		return d
	}
	if next := *pr.recovery.next; next.After(now) {
		d.Action, d.Reason, d.At = policy.ActionWait, policy.ReasonRetryBackoff, next
	}
	return d
}
