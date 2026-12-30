package llm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/klarkxy/margo/internal/store"
)

var poolCursors sync.Map // map[string]*atomic.Uint64

func ResetPoolCursorsForTest() {
	poolCursors.Clear()
}

func nextRoundRobinIndex(poolKey string, count int) int {
	if count <= 1 {
		return 0
	}
	actual, _ := poolCursors.LoadOrStore(strings.ToLower(poolKey), &atomic.Uint64{})
	counter := actual.(*atomic.Uint64)
	n := counter.Add(1) - 1
	return int(n % uint64(count))
}

func NextPoolCandidates(cfg store.Config, selection string, isHealthy func(candidate string) bool) ([]string, *store.PoolConfig, string, error) {
	members, pool, poolKey, err := store.ExpandModelCandidates(cfg, selection)
	if err != nil {
		return nil, nil, "", err
	}
	if pool == nil || len(members) <= 1 {
		return members, pool, poolKey, nil
	}
	ordered := members
	if pool.EffectiveStrategy() == store.PoolStrategyRoundRobin {
		start := nextRoundRobinIndex(poolKey, len(members))
		ordered = make([]string, 0, len(members))
		ordered = append(ordered, members[start:]...)
		ordered = append(ordered, members[:start]...)
	}
	if isHealthy == nil {
		return ordered, pool, poolKey, nil
	}
	healthy := make([]string, 0, len(ordered))
	degraded := make([]string, 0, len(ordered))
	for _, candidate := range ordered {
		if isHealthy(candidate) {
			healthy = append(healthy, candidate)
		} else {
			degraded = append(degraded, candidate)
		}
	}
	return append(healthy, degraded...), pool, poolKey, nil
}

func IsTransientError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var breakerErr *StreamBreakerError
	if errors.As(err, &breakerErr) {
		return false
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Retryable()
	}
	var transportErr *TransportError
	if errors.As(err, &transportErr) {
		return true
	}
	var closedErr *StreamClosedError
	if errors.As(err, &closedErr) {
		return true
	}
	var idleErr *StreamIdleError
	if errors.As(err, &idleErr) {
		return true
	}
	var turnTimeoutErr *TurnTimeoutError
	if errors.As(err, &turnTimeoutErr) {
		return true
	}
	var streamErr *StreamError
	if errors.As(err, &streamErr) {
		return streamErr.Retryable()
	}
	return false
}

func IsFailoverEligibleError(err error) bool {
	// Cancellation or an expired deadline still stops the whole operation.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return hasFailoverCause(err)
}

// A rejected request from one worker must not hide a sibling whose endpoint
// failed. Keep the complete error tree for classification and breaker updates.
func hasFailoverCause(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		switch e := err.(type) {
		case *StreamBreakerError, *HTTPError, *TransportError, *StreamClosedError, *StreamIdleError, *StreamProtocolError, *TurnTimeoutError:
			return true
		case *StreamError:
			if e.Retryable() {
				return true
			}
			// A non-retryable stream error can still wrap an HTTP rejection.
		case interface{ Unwrap() []error }:
			for _, child := range e.Unwrap() {
				if hasFailoverCause(child) {
					return true
				}
			}
			return false
		}
	}
	return false
}
