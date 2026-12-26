package policy

import (
	"math"
	"time"

	"github.com/klarkxy/margo/internal/state"
)

// A short failure keeps the ordinary schedule. A long failure waits for
// one sixth of its duration, up to a quarter hour.
func retryBackoff(last AttemptSummary, next int) time.Duration {
	delay := Backoff(next)
	if !last.StartedAt.IsZero() {
		if elapsed := last.FinishedAt.Sub(last.StartedAt); elapsed >= 30*time.Minute {
			delay = max(delay, min(elapsed/6, 15*time.Minute))
		}
	}
	return delay
}

// Charge failed or interrupted attempts to one watch head or one explicit
// request. The persisted timestamps survive restarts. Time between attempts
// (debounce, cooldown and queueing) is free. Reserve half a job beyond the
// initial job budget. A new request or a new head gets a fresh allowance.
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
			// Startup recovery timestamps an orphan at restart. Downtime
			// beyond the old job deadline cannot have been execution time.
			elapsed = min(elapsed, job)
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

func (b *Breaker) recordAuthFailure(at time.Time) {
	// Concurrent requests rejected during the same cooldown count once.
	if at.Before(b.authUntil) {
		return
	}
	if at.Sub(b.authUntil) >= time.Hour {
		b.authCooldown = 0
	}
	b.authCooldown = min(16*time.Minute, max(DefaultAuthCooldown, 2*b.authCooldown))
	b.authUntil = at.Add(b.authCooldown)
	if b.authUntil.After(b.cooldownUntil) {
		b.cooldownUntil = b.authUntil
	}
}
