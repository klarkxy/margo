package watch

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

type Health struct {
	LastFullCoverageAt   *time.Time
	LastSuccessfulPollAt *time.Time
	PollSummary          *PollSummary
}

type PollSummary struct {
	FailureKind      string
	FailedOwners     int
	FailedRepos      int
	SkippedRepos     int
	RateLimited      bool
	RateLimitResetAt *time.Time
}

func (w *Watcher) Health() Health {
	w.mu.Lock()
	defer w.mu.Unlock()
	health := w.health
	if at := w.discovery.lastFullCoverage; !at.IsZero() {
		health.LastFullCoverageAt = &at
	}
	if health.LastSuccessfulPollAt != nil {
		at := *health.LastSuccessfulPollAt
		health.LastSuccessfulPollAt = &at
	}
	if health.PollSummary != nil {
		summary := *health.PollSummary
		if summary.RateLimitResetAt != nil {
			reset := *summary.RateLimitResetAt
			summary.RateLimitResetAt = &reset
		}
		health.PollSummary = &summary
	}
	return health
}

type PollOutcome struct {
	OpenPullsErr error
	Summary      PollSummary
	FailedRepos  map[string]struct{}
	Cancelled    bool
}

// Budget expiry preserves incremental results, but is not a successful poll.
func (o *PollOutcome) recordDeadline(ctx context.Context) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && o.Summary.FailureKind == "" {
		o.Summary.FailureKind = "timeout"
	}
}

func (o *PollOutcome) RateLimited(reset, now time.Time) {
	o.Summary.RateLimited = true
	if reset.After(now) && (o.Summary.RateLimitResetAt == nil || reset.After(*o.Summary.RateLimitResetAt)) {
		o.Summary.RateLimitResetAt = &reset
	}
}

func (o *PollOutcome) RecordRateError(err error, now time.Time) {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) {
		return
	}
	if !apiErr.RateLimited && !(apiErr.Status == http.StatusForbidden && strings.Contains(strings.ToLower(apiErr.Message), "rate limit")) {
		return
	}
	reset := apiErr.ResetAt
	if apiErr.RetryAfter > 0 {
		reset = now.Add(apiErr.RetryAfter)
	}
	o.RateLimited(reset, now)
}

func (o *PollOutcome) OwnerFailure(err error, now time.Time) {
	if errors.Is(err, context.Canceled) {
		o.Cancelled = true
		return
	}
	o.Summary.FailedOwners++
	o.RecordRateError(err, now)
}

func (o *PollOutcome) RepoFailure(repo string, err error, now time.Time) {
	if errors.Is(err, context.Canceled) {
		o.Cancelled = true
		return
	}
	if o.FailedRepos == nil {
		o.FailedRepos = make(map[string]struct{})
	}
	o.FailedRepos[strings.ToLower(repo)] = struct{}{}
	o.Summary.FailedRepos = len(o.FailedRepos)
	o.RecordRateError(err, now)
}

func (w *Watcher) RecordPoll(ctx context.Context, outcome PollOutcome) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if outcome.Cancelled || ctx.Err() != nil {
		return
	}
	if outcome.Summary == (PollSummary{}) {
		now := w.now()
		w.health.LastSuccessfulPollAt = &now
		w.health.PollSummary = nil
	} else {
		w.health.PollSummary = &outcome.Summary
	}
}
