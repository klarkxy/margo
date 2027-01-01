package policy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
)

const (
	SoftDegradeWindow    = 30 * time.Second
	SoftDegradeDuration  = 30 * time.Second
	SoftDegradeThreshold = 2
	maxSoftSignalEvents  = 128
)

type softSignalEntry struct {
	sourceID string
	eventID  string
	at       time.Time
}

// IsSoftDegradeEligible reports whether err is a model-endpoint transport/5xx/
// stream-stall failure that should contribute to early soft degradation.
// Normal long thinking, tool waits, user cancellation, single content
// rejections (400/422), and GitHub/git errors are explicitly excluded.
func IsSoftDegradeEligible(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	// gh.IsTransient also matches generic network errors and unexpected EOF
	// inside typed model errors. Exclude only explicit GitHub and git failures.
	if _, ok := gh.ReadFailureOf(err); ok || errors.As(err, new(*gh.APIError)) || gitx.IsTransient(err) {
		return false
	}
	if errors.As(err, new(*llm.RequestError)) {
		return false
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		switch httpErr.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	if errors.As(err, new(*llm.StreamBreakerError)) ||
		errors.As(err, new(*llm.StreamIdleError)) ||
		errors.As(err, new(*llm.TransportError)) {
		return true
	}
	var closedErr *llm.StreamClosedError
	if errors.As(err, &closedErr) && closedErr != nil {
		return true
	}
	return false
}

// RecordSoftSignal records a request-level failure signal for early soft
// degradation without touching the review-level hard breaker failure counter.
// Distinct eventIDs are deduplicated within SoftDegradeWindow; at least
// SoftDegradeThreshold distinct sourceIDs (execution roles or attempts) within
// SoftDegradeWindow trigger SoftDegradeDuration of soft degradation.
func (s *BreakerSet) RecordSoftSignal(endpoint, sourceID, eventID string, err error, at time.Time) bool {
	if s == nil || !IsSoftDegradeEligible(err) {
		return false
	}
	key := normalizeEndpointKey(endpoint)
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		sourceID = eventID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.breakers[key]
	if !ok {
		b = NewBreaker()
		s.breakers[key] = b
	}
	// Prune stale soft signals outside the rolling window.
	cutoff := at.Add(-SoftDegradeWindow)
	kept := b.softSignals[:0]
	for _, entry := range b.softSignals {
		if !entry.at.Before(cutoff) {
			kept = append(kept, entry)
		}
	}
	b.softSignals = kept

	// Deduplicate repeated deliveries of the same local request event.
	if eventID != "" {
		for _, entry := range b.softSignals {
			if entry.eventID == eventID {
				return false
			}
		}
	}
	b.softSignals = append(b.softSignals, softSignalEntry{
		sourceID: sourceID,
		eventID:  eventID,
		at:       at,
	})
	// Preserve each role's latest signal during a burst. Evict the oldest
	// redundant event first, or the oldest source if every role is unique.
	distinct := make(map[string]struct{}, len(b.softSignals))
	evict := 0
	for i := len(b.softSignals) - 1; i >= 0; i-- {
		source := b.softSignals[i].sourceID
		if _, seen := distinct[source]; seen {
			evict = i
		}
		distinct[source] = struct{}{}
	}
	if len(b.softSignals) > maxSoftSignalEvents {
		b.softSignals = slices.Delete(b.softSignals, evict, evict+1)
	}
	if len(distinct) < SoftDegradeThreshold {
		return false
	}
	// Hard breaker supersedes soft degradation.
	if !b.OpenUntil(at).IsZero() {
		return false
	}
	wasDegraded := b.degradedUntil.After(at)
	nextUntil := at.Add(SoftDegradeDuration)
	if nextUntil.After(b.degradedUntil) {
		b.degradedUntil = nextUntil
	}
	b.softGen++
	b.degradedCause = failureCause(err, ClassifyError(err), providerLimits{}, at, "")
	return !wasDegraded
}

// SoftGeneration returns the monotonic soft-degradation generation for endpoint.
func (s *BreakerSet) SoftGeneration(endpoint string) uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.breakers[normalizeEndpointKey(endpoint)]; b != nil {
		return b.softGen
	}
	return 0
}

// SoftGenerations captures the current soft-degradation generations for all
// known endpoints plus the provided candidates at request admission.
func (s *BreakerSet) SoftGenerations(endpoints []string) map[string]uint64 {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]uint64, len(endpoints)+len(s.breakers))
	for key, b := range s.breakers {
		if b != nil {
			out[key] = b.softGen
		}
	}
	for _, ep := range endpoints {
		key := normalizeEndpointKey(ep)
		if _, ok := out[key]; !ok {
			out[key] = 0
		}
	}
	return out
}

// ClearSoftDegradeForGeneration clears active soft degradation on a validated
// success only when no newer soft failure has advanced softGen since admission.
func (s *BreakerSet) ClearSoftDegradeForGeneration(endpoint string, admissionSoftGen uint64, now time.Time) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.breakers[normalizeEndpointKey(endpoint)]
	if b == nil || !b.degradedUntil.After(now) {
		return false
	}
	if admissionSoftGen != b.softGen {
		return false
	}
	b.degradedUntil = time.Time{}
	b.softSignals = nil
	return true
}

// DegradedUntil returns the active soft-degradation expiry for endpoint if
// healthy wrt hard breaker and currently soft-degraded, or zero otherwise.
func (s *BreakerSet) DegradedUntil(endpoint string, now time.Time) time.Time {
	if s == nil {
		return time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.breakers[normalizeEndpointKey(endpoint)]
	if b == nil || !b.OpenUntil(now).IsZero() || b.needsProbe(now) {
		return time.Time{}
	}
	if b.degradedUntil.After(now) {
		return b.degradedUntil
	}
	return time.Time{}
}

// IsDegraded reports whether endpoint is currently in early soft degradation.
func (s *BreakerSet) IsDegraded(endpoint string, now time.Time) bool {
	return !s.DegradedUntil(endpoint, now).IsZero()
}

// RestoreCooldown re-hydrates an unexpired endpoint cooldown discovered during
// startup journal recovery so restarting the service does not immediately
// stampede a still-cooling endpoint. It never restores dead-process probe leases.
func (s *BreakerSet) RestoreCooldown(endpoint string, until time.Time, reason string, now time.Time) bool {
	if s == nil || !until.After(now) {
		return false
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.breakers[key]
	if !ok {
		b = NewBreaker()
		s.breakers[key] = b
	}
	if !until.After(b.cooldownUntil) {
		return false
	}
	b.cooldownUntil = until
	if reason == "" {
		reason = string(ErrClassProviderTransient)
	}
	b.cooldownCause = BreakerCause{At: now, Reason: reason}
	b.halfOpen = true
	b.probeID = ""
	b.probeGen = 0
	return true
}
