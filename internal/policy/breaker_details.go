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

// EndpointHealth is a read-only, sanitized health snapshot for one breaker key.
// It never includes private endpoint keys, URLs, credentials, or upstream bodies.
type EndpointHealth struct {
	State   string       `json:"state"`
	Until   time.Time    `json:"until,omitempty,omitzero"`
	Probing bool         `json:"probing,omitempty"`
	Cause   BreakerCause `json:"cause,omitempty"`
}

func breakerActiveCause(b *Breaker, until time.Time) BreakerCause {
	if b == nil {
		return BreakerCause{}
	}
	if !until.IsZero() {
		switch {
		case until.Equal(b.authoritativeUntil):
			return b.authoritativeCause
		case until.Equal(b.cooldownUntil):
			return b.cooldownCause
		case until.Equal(b.authUntil):
			return b.authCause
		}
	}
	if b.openCause.Reason != "" {
		return b.openCause
	}
	if b.authoritativeCause.Reason != "" {
		return b.authoritativeCause
	}
	if b.cooldownCause.Reason != "" {
		return b.cooldownCause
	}
	return b.authCause
}

// EndpointStatuses returns per-key health snapshots in input order under a single lock.
func (s *BreakerSet) EndpointStatuses(keys []string, now time.Time) []EndpointHealth {
	out := make([]EndpointHealth, len(keys))
	if s == nil {
		for i := range out {
			out[i].State = "healthy"
		}
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, key := range keys {
		b := s.breakers[normalizeEndpointKey(key)]
		if b == nil {
			out[i] = EndpointHealth{State: "healthy"}
			continue
		}
		until := b.OpenUntil(now)
		if !until.IsZero() {
			out[i] = EndpointHealth{
				State: "open",
				Until: until,
				Cause: breakerActiveCause(b, until),
			}
			continue
		}
		if b.needsProbe(now) {
			st := "half_open"
			probing := false
			if b.probeID != "" {
				st = "probing"
				probing = true
			}
			out[i] = EndpointHealth{
				State:   st,
				Probing: probing,
				Cause:   breakerActiveCause(b, time.Time{}),
			}
			continue
		}
		if b.degradedUntil.After(now) {
			out[i] = EndpointHealth{
				State: "degraded",
				Until: b.degradedUntil,
				Cause: b.degradedCause,
			}
			continue
		}
		out[i] = EndpointHealth{State: "healthy"}
	}
	return out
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
		out = append(out, BreakerDetail{BreakerCause: breakerActiveCause(b, until), Until: until})
	}
	return out
}
