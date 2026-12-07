package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

type Readiness string

const (
	Starting       Readiness = "starting"
	Ready          Readiness = "ready"
	RecoveryFailed Readiness = "recovery_failed"
)

type Health struct {
	Readiness            Readiness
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

func (s *Service) Health() Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	health := s.health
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

type pollOutcome struct {
	openPullsErr error
	summary      PollSummary
	failedRepos  map[string]struct{}
	cancelled    bool
}

func (o *pollOutcome) rateLimited(reset, now time.Time) {
	o.summary.RateLimited = true
	if reset.After(now) && (o.summary.RateLimitResetAt == nil || reset.After(*o.summary.RateLimitResetAt)) {
		o.summary.RateLimitResetAt = &reset
	}
}

func (o *pollOutcome) recordRateError(err error, now time.Time) {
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
	o.rateLimited(reset, now)
}

func (o *pollOutcome) ownerFailure(err error, now time.Time) {
	if errors.Is(err, context.Canceled) {
		o.cancelled = true
		return
	}
	o.summary.FailedOwners++
	o.recordRateError(err, now)
}

func (o *pollOutcome) repoFailure(repo string, err error, now time.Time) {
	if errors.Is(err, context.Canceled) {
		o.cancelled = true
		return
	}
	if o.failedRepos == nil {
		o.failedRepos = make(map[string]struct{})
	}
	o.failedRepos[strings.ToLower(repo)] = struct{}{}
	o.summary.FailedRepos = len(o.failedRepos)
	o.recordRateError(err, now)
}

func (s *Service) recordPoll(ctx context.Context, outcome pollOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if outcome.cancelled || ctx.Err() != nil {
		return
	}
	if outcome.summary == (PollSummary{}) {
		now := s.now()
		s.health.LastSuccessfulPollAt = &now
		s.health.PollSummary = nil
	} else {
		s.health.PollSummary = &outcome.summary
	}
}
