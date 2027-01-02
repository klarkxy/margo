package policy

import "time"

func (b *Breaker) RecordRateLimit(at time.Time, retryAfter time.Duration) {
	cooldown := clampRateLimitCooldown(retryAfter, b.RateLimitCooldown)
	b.recordRateLimitUntil(at, at.Add(cooldown), time.Time{})
}

func (s *BreakerSet) RecordReviewSuccess(endpoint string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.breakers[normalizeEndpointKey(endpoint)]; b != nil {
		b.resetFailures(time.Time{})
	}
}

func (s *BreakerSet) RecordRateLimit(endpoint string, at time.Time, retryAfter time.Duration) {
	if s == nil {
		return
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.breakers[key]
	if !ok {
		b = NewBreaker()
		s.breakers[key] = b
	}
	b.RecordRateLimit(at, retryAfter)
}

func (s *BreakerSet) RecordLimit(endpoint string, err error, at time.Time) bool {
	return s.RecordLimitForPR(endpoint, err, at, "")
}

func (s *BreakerSet) RecordError(endpoint string, err error, class ErrorClass, at time.Time) {
	s.RecordErrorForPR(endpoint, err, class, at, "")
}

func (s *BreakerSet) RecordAuth(endpoint string, success bool, at time.Time) bool {
	return s.RecordAuthForPR(endpoint, success, at, "")
}
