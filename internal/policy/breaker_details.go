package policy

import (
	"errors"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

// Keep only structured evidence. Provider bodies and private endpoint keys
// must never be copied into public status.
type BreakerCause struct {
	At         time.Time     `json:"at"`
	Reason     string        `json:"reason"`
	HTTPStatus int           `json:"http_status,omitempty"`
	PR         string        `json:"pr,omitempty"`
	Drops      int           `json:"drops,omitempty"`
	Idle       time.Duration `json:"idle_ns,omitempty"`
}

type BreakerDetail struct {
	BreakerCause
	Model string    `json:"model"`
	Until time.Time `json:"until"`
}

func (l providerLimits) cause(until, at time.Time, pr string) BreakerCause {
	if until.Equal(l.rateUntil) {
		return BreakerCause{At: at, Reason: "rate_limit", HTTPStatus: 429, PR: pr}
	}
	return BreakerCause{At: at, Reason: string(ErrClassProviderQuota), HTTPStatus: l.quotaStatus, PR: pr}
}

func failureCause(err error, class ErrorClass, l providerLimits, at time.Time, pr string) BreakerCause {
	if l.undatedQuota || class == ErrClassProviderQuota && l.quotaUntil.IsZero() && !l.reportedQuota && !l.expiredDatedQuota {
		return BreakerCause{At: at, Reason: string(ErrClassProviderQuota), HTTPStatus: l.quotaStatus, PR: pr}
	}
	if l.rateLimited {
		return l.cause(l.rateUntil, at, pr)
	}
	c := BreakerCause{At: at, PR: pr, Reason: string(ErrClassProviderTransient)}
	var httpErr *llm.HTTPError
	var stream *llm.StreamBreakerError
	var idle *llm.StreamIdleError
	switch {
	case errors.As(err, &stream) && stream != nil:
		c.Reason = string(ErrClassProviderStreamBreaker)
		c.Drops = stream.Drops
		if errors.As(stream.Cause, &idle) && idle != nil {
			c.Idle = idle.Idle
		}
	case class == ErrClassProviderStreamBreaker:
		c.Reason = string(class)
	case errors.As(err, &httpErr) && httpErr != nil && httpErr.StatusCode >= 500:
		c.HTTPStatus = httpErr.StatusCode
	case errors.As(err, &idle) && idle != nil:
		c.Reason = "stream_idle"
		c.Idle = idle.Idle
	case errors.As(err, new(*llm.StreamClosedError)):
		c.Reason = "stream_closed"
	case errors.As(err, new(*llm.TransportError)):
		c.Reason = "transport"
	}
	return c
}

// CandidateDetails returns one entry per input in order, only when the
// whole selection is blocked. Read all deadlines and causes under one lock.
func (s *BreakerSet) CandidateDetails(keys []string, now time.Time) []BreakerDetail {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []BreakerDetail
	for _, key := range keys {
		b := s.breakers[normalizeEndpointKey(key)]
		if b == nil {
			return nil
		}
		until := b.OpenUntil(now)
		if until.IsZero() {
			return nil
		}
		cause := b.openCause
		switch {
		case until.Equal(b.authoritativeUntil):
			cause = b.authoritativeCause
		case until.Equal(b.cooldownUntil):
			cause = b.cooldownCause
		case until.Equal(b.authUntil):
			cause = b.authCause
		}
		out = append(out, BreakerDetail{BreakerCause: cause, Until: until})
	}
	return out
}
