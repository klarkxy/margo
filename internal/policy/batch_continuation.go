package policy

import (
	"strings"

	"github.com/klarkxy/margo/internal/state"
)

func pendingBatch(in Input, initial Decision) (Decision, bool) {
	request := in.Request
	if request.BatchAttemptID == in.LastFinishedID {
		return batchRetry(in, initial), true
	}
	var attempts []AttemptSummary
	for _, attempt := range in.Attempts {
		if attempt.Trigger == TriggerBatchRetry && attempt.RequestID == request.ID && strings.EqualFold(attempt.Head, request.Head) {
			attempts = append(attempts, attempt)
		}
	}
	if len(attempts) == 0 {
		return initial, false
	}
	last := attempts[len(attempts)-1]
	if last.ID != in.LastFinishedID || last.UserCanceled {
		return initial, false
	}
	handoff := last.Outcome == state.OutcomeInterrupted && last.ErrorClass == ErrClassHandoff
	if !handoff && (last.Outcome != state.OutcomeFailed || last.Retry >= EffectiveMaxRetries(in.Settings) || !last.resumableModelFailure()) {
		return initial, false
	}
	limit, exhausted := retryTimeLimit(attempts, in.Settings.JobTimeout)
	if exhausted {
		return initial, false
	}
	decision := batchRetry(in, initial)
	if decision.ClearRequest {
		return decision, true
	}
	decision.RetryTimeLimit = limit
	decision.Retry = last.Retry
	if handoff {
		return decision, true
	}
	decision.Retry++
	decision.FailedAttemptID = last.ID
	due := last.retryDue(decision.Retry)
	if due.After(in.Now) && (decision.Action == ActionRun || !decision.At.IsZero() && due.After(decision.At)) {
		decision.Action, decision.Reason, decision.At = ActionWait, ReasonRetryBackoff, due
	}
	return decision, true
}
