package policy

import (
	"math"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func ProviderRetryTime(class ErrorClass, err error, retry int, at time.Time) time.Time {
	var due time.Time
	switch class {
	case ErrClassProviderStreamBreaker:
		due = at.Add(time.Duration(1+min(2, max(0, retry))) * 5 * time.Minute)
	case ErrClassProviderTransient:
	default:
		return time.Time{}
	}
	limits := endpointLimits(err, at, DefaultRateLimitCooldown, false)
	if limits.retryUntil.After(due) && limits.retryUntil.After(at) {
		due = limits.retryUntil
	}
	if limits.rateUntil.After(due) && limits.rateUntil.After(at) {
		due = limits.rateUntil
	}
	return due
}

func (last AttemptSummary) resumableModelFailure() bool {
	return last.ErrorClass == ErrClassProviderTransient || last.ErrorClass == ErrClassIncompleteRetry ||
		last.ErrorClass == ErrClassProviderStreamBreaker && last.RetryNotBefore.After(last.FinishedAt)
}

func (last AttemptSummary) retryDue(next int) time.Time {
	due := last.FinishedAt.Add(retryBackoff(last, next))
	if last.RetryNotBefore.After(due) {
		return last.RetryNotBefore
	}
	return due
}

func (last AttemptSummary) isEndpointScopedError() bool {
	if last.RetryScope != nil {
		switch last.RetryScope.Kind {
		case "endpoint":
			return true
		case "shared", "pr":
			return false
		}
	}
	switch last.ErrorClass {
	case ErrClassProviderTransient, ErrClassProviderStreamBreaker, ErrClassIncompleteRetry:
		return true
	default:
		return false
	}
}

// retryDueForCandidates evaluates retry wait time against the PR's current
// target candidates. Endpoint-specific cooldowns apply only to matching
// candidates; switching to a healthy alternative does not inherit another
// model's cooldown, while PR/shared constraints remain enforced.
func (last AttemptSummary) retryDueForCandidates(next int, candidates []string) time.Time {
	if len(candidates) == 0 || !last.isEndpointScopedError() {
		return last.retryDue(next)
	}
	baseDue := last.FinishedAt.Add(retryBackoff(last, next))
	var prFloor time.Time
	var endpointDeadlines []state.EndpointRetryDeadline
	if last.RetryScope != nil {
		prFloor = last.RetryScope.PRNotBefore
		endpointDeadlines = last.RetryScope.Endpoints
	}
	if len(endpointDeadlines) == 0 {
		// Legacy journal record without explicit RetryScope: attribute only if
		// the failed concrete model can be identified unambiguously; otherwise
		// conservatively preserve the legacy deadline.
		m := strings.TrimSpace(last.Model)
		if m == "" || store.IsPoolSyntax(m) {
			return last.retryDue(next)
		}
		endpointDeadlines = []state.EndpointRetryDeadline{{
			Model:     m,
			NotBefore: last.retryDue(next),
		}}
	}
	var earliest time.Time
	for _, cand := range candidates {
		cand = strings.TrimSpace(cand)
		candDue := prFloor
		for _, ep := range endpointDeadlines {
			if strings.EqualFold(strings.TrimSpace(ep.Model), cand) {
				if ep.NotBefore.After(candDue) {
					candDue = ep.NotBefore
				}
				if baseDue.After(candDue) {
					candDue = baseDue
				}
			}
		}
		if candDue.IsZero() {
			return time.Time{}
		}
		if earliest.IsZero() || candDue.Before(earliest) {
			earliest = candDue
		}
	}
	return earliest
}

// explicitFailureDueForCandidates evaluates the first-watch delay caused by a
// prior manual/batch failure against the current target candidates.
func (last AttemptSummary) explicitFailureDueForCandidates(candidates []string) time.Time {
	var legacyDue time.Time
	if delay := longFailureDelay(last); delay > 0 {
		legacyDue = last.FinishedAt.Add(delay)
	}
	if last.RetryNotBefore.After(legacyDue) {
		legacyDue = last.RetryNotBefore
	}
	if legacyDue.IsZero() || len(candidates) == 0 || !last.isEndpointScopedError() {
		return legacyDue
	}
	var prFloor time.Time
	if delay := longFailureDelay(last); delay > 0 {
		// Long-failure cost protection stays at PR scope so switching models
		// cannot bypass costly-failure cooldown.
		prFloor = last.FinishedAt.Add(delay)
	}
	var endpointDeadlines []state.EndpointRetryDeadline
	if last.RetryScope != nil {
		if last.RetryScope.PRNotBefore.After(prFloor) {
			prFloor = last.RetryScope.PRNotBefore
		}
		endpointDeadlines = last.RetryScope.Endpoints
	}
	if len(endpointDeadlines) == 0 {
		m := strings.TrimSpace(last.Model)
		if m == "" || store.IsPoolSyntax(m) {
			return legacyDue
		}
		endpointDeadlines = []state.EndpointRetryDeadline{{
			Model:     m,
			NotBefore: last.RetryNotBefore,
		}}
	}
	var earliest time.Time
	for _, cand := range candidates {
		cand = strings.TrimSpace(cand)
		candDue := prFloor
		for _, ep := range endpointDeadlines {
			if strings.EqualFold(strings.TrimSpace(ep.Model), cand) && ep.NotBefore.After(candDue) {
				candDue = ep.NotBefore
			}
		}
		if candDue.IsZero() {
			return time.Time{}
		}
		if earliest.IsZero() || candDue.Before(earliest) {
			earliest = candDue
		}
	}
	return earliest
}

// A short failure keeps the ordinary schedule. A long failure waits for
// one sixth of its duration, up to a quarter hour.
func retryBackoff(last AttemptSummary, next int) time.Duration {
	return max(Backoff(next), longFailureDelay(last))
}

func longFailureDelay(a AttemptSummary) time.Duration {
	elapsed := a.FinishedAt.Sub(a.StartedAt)
	if a.StartedAt.IsZero() || elapsed < 30*time.Minute {
		return 0
	}
	return min(elapsed/6, 15*time.Minute)
}

func latestFailureID(seq []AttemptSummary) string {
	for i := len(seq) - 1; i >= 0; i-- {
		if seq[i].Outcome == state.OutcomeFailed || seq[i].Outcome == state.OutcomeTimedOut {
			return seq[i].ID
		}
	}
	return ""
}

func (d *Decision) exhaustRetryTime(seq []AttemptSummary) {
	d.Action, d.Reason = ActionIdle, ReasonFailed
	d.FailedAttemptID = latestFailureID(seq)
	if d.FailedAttemptID == "" {
		d.InterruptedBudgetID = seq[len(seq)-1].ID
	}
}

// ManualRetryTimeExhausted reconstructs the result after an unwatched
// manual request has been cleared. Without an ID we cannot separate legacy
// requests once their creation timestamps are gone.
func ManualRetryTimeExhausted(history []AttemptSummary, latestID string, job time.Duration) bool {
	return len(history) > 0 && history[len(history)-1].ID == latestID && exhaustedManualAttempts(history, job) != nil
}

// Keep the last request's evidence after clearing it. The per-head budget
// can include older attempts from different requests and accounts.
func exhaustedManualAttempts(history []AttemptSummary, job time.Duration) []AttemptSummary {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	if last.Trigger != TriggerManual || last.RequestID == "" || last.Outcome != state.OutcomeInterrupted {
		return nil
	}
	seq := manualAttempts(history, &state.Request{ID: last.RequestID})
	if _, exhausted := retryTimeLimit(seq, job); exhausted {
		return seq
	}
	return nil
}

// A fresh manual or batch request has its own allowance. Before launching more automatic work, watch
// counts failed, timed-out and interrupted PR reviews of the same head.
// Targeted rechecks and time between attempts are outside this budget.
func retryTimeLimit(seq []AttemptSummary, job time.Duration) (time.Duration, bool) {
	if job <= 0 {
		return 0, false
	}
	remaining := job + min(job/2, math.MaxInt64-job)
	for _, a := range seq {
		if a.Trigger != TriggerWatch && a.Trigger != TriggerManual && a.Trigger != TriggerBatchRetry {
			continue
		}
		if a.Outcome != state.OutcomeFailed && a.Outcome != state.OutcomeInterrupted && a.Outcome != state.OutcomeTimedOut {
			continue
		}
		if a.StartedAt.IsZero() || !a.FinishedAt.After(a.StartedAt) {
			continue
		}
		elapsed := a.FinishedAt.Sub(a.StartedAt)
		if a.Outcome == state.OutcomeInterrupted {
			// An accepted service handoff continues this attempt. It keeps
			// the previous failures' time charges and all recorded token usage.
			if a.ErrorClass == ErrClassHandoff {
				continue
			}
			// An orphan's exact stop time is unknown. Charge the upper bound
			// through restart, including possible downtime before the historical
			// deadline, so crashes cannot reset retries.
			limit := a.JobTimeout
			if limit <= 0 { // Legacy start events did not record the effective cap.
				limit = job
			}
			elapsed = min(elapsed, limit)
		}
		remaining -= elapsed
		if remaining <= 0 {
			return 0, true
		}
	}
	if remaining >= job {
		return 0, false
	}
	return remaining, false
}

// RecordAuth observes a completed model request or an authentication rejection.
// It never clears ordinary failures, quota or rate limits. The return value
// indicates a change in availability that may require a scheduling update.
func (s *BreakerSet) RecordAuth(endpoint string, success bool, at time.Time) bool {
	return s.RecordAuthForPR(endpoint, success, at, "")
}

func (s *BreakerSet) RecordAuthForPR(endpoint string, success bool, at time.Time, pr string) bool {
	if s == nil {
		return false
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.breakers[key]
	if b == nil {
		b = NewBreaker()
		s.breakers[key] = b
	}
	before := b.OpenUntil(at)
	wasProbing := b.probeID != ""
	if success {
		b.recordAuthSuccess(at)
	} else {
		b.recordAuthFailure(at, pr)
	}
	return !before.Equal(b.OpenUntil(at)) || (wasProbing && b.probeID == "")
}

func (b *Breaker) recordAuthSuccess(at time.Time) {
	if at.Before(b.lastAuth) {
		return
	}
	b.lastAuth = at
	b.authCooldown = 0
	b.authUntil = time.Time{}
	b.authHalfOpen = false
	if !b.halfOpen {
		b.probeID = ""
		b.probeGen = 0
	}
}

func (b *Breaker) recordAuthFailure(at time.Time, pr string) {
	if at.Before(b.lastAuth) {
		return
	}
	b.lastAuth = at
	// Concurrent requests rejected during the same cooldown count once.
	if at.Before(b.authUntil) {
		return
	}
	if at.Sub(b.authUntil) >= time.Hour {
		b.authCooldown = 0
	}
	b.authCooldown = min(16*time.Minute, max(DefaultAuthCooldown, 2*b.authCooldown))
	b.authUntil = at.Add(b.authCooldown)
	b.authCause = BreakerCause{At: at, Reason: "auth", HTTPStatus: 401, PR: pr}
	b.authHalfOpen = true
	b.generation++
	b.probeID = ""
	b.probeGen = 0
}
