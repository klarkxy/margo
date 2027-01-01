package policy

import (
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func matchBatchContinuation(all []AttemptSummary, request *state.Request, lastFinishedID string, settings store.WatchSettings) (attempts []AttemptSummary, last AttemptSummary, handoff bool, limit time.Duration, pending bool) {
	if request == nil || request.Via != string(TriggerBatchRetry) {
		return nil, AttemptSummary{}, false, 0, false
	}
	if request.BatchAttemptID == lastFinishedID {
		return nil, AttemptSummary{}, false, 0, true
	}
	var found bool
	for _, attempt := range all {
		if attempt.Trigger == TriggerBatchRetry && attempt.RequestID == request.ID && strings.EqualFold(attempt.Head, request.Head) {
			attempts = append(attempts, attempt)
			if attempt.ID == lastFinishedID {
				last, found = attempt, true
			}
		}
	}
	if !found || last.UserCanceled {
		return nil, AttemptSummary{}, false, 0, false
	}
	handoff = last.Outcome == state.OutcomeInterrupted && (last.ErrorClass == ErrClassHandoff || last.ErrorClass == ErrClassModelCapacity)
	if !handoff && (last.Outcome != state.OutcomeFailed || last.Retry >= EffectiveMaxRetries(settings) || !last.resumableModelFailure()) {
		return nil, AttemptSummary{}, false, 0, false
	}
	var exhausted bool
	limit, exhausted = retryTimeLimit(attempts, settings.JobTimeout)
	if exhausted {
		return nil, AttemptSummary{}, false, 0, false
	}
	return attempts, last, handoff, limit, true
}

// BatchAttemptPending reports whether request still has an initial run,
// handoff continuation, or resumable model retry remaining, independent of
// transient repository access blocks.
func BatchAttemptPending(attempts []AttemptSummary, request *state.Request, lastFinishedID string, settings store.WatchSettings) bool {
	_, _, _, _, pending := matchBatchContinuation(attempts, request, lastFinishedID, settings)
	return pending
}

func pendingBatch(in Input, initial Decision) (Decision, bool) {
	request := in.Request
	if request.BatchAttemptID == in.LastFinishedID {
		return batchRetry(in, initial), true
	}
	attempts, last, handoff, limit, ok := matchBatchContinuation(in.Attempts, request, in.LastFinishedID, in.Settings)
	if !ok {
		return initial, false
	}
	decision := batchRetry(in, initial)
	if decision.ClearRequest {
		return decision, true
	}
	decision.RetryTimeLimit = limit
	decision.Retry = last.Retry
	if handoff {
		if last.Retry > 0 {
			decision.FailedAttemptID = handoffFailureID(attempts, last.Retry)
		}
		return decision, true
	}
	decision.Retry++
	decision.FailedAttemptID = last.ID
	due, _ := retryDeadline(attempts, &last, decision.Retry, in.TargetCandidates)
	if due.After(in.Now) && (decision.Action == ActionRun || !decision.At.IsZero() && due.After(decision.At)) {
		decision.Action, decision.Reason, decision.At = ActionWait, ReasonRetryBackoff, due
	}
	return decision, true
}

func handoffFailureID(attempts []AttemptSummary, retry int) string {
	var best AttemptSummary
	found := false
	for _, a := range attempts {
		if a.Outcome != state.OutcomeFailed && a.Outcome != state.OutcomeTimedOut {
			continue
		}
		if a.Retry >= retry {
			continue
		}
		if !found || a.Retry > best.Retry || a.Retry == best.Retry && a.StartedAt.After(best.StartedAt) {
			best, found = a, true
		}
	}
	if found {
		return best.ID
	}
	return latestFailureID(attempts)
}
