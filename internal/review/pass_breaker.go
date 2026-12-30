package review

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

const passEndpointFailureThreshold = 2

type endpointTrippedError struct {
	endpoint string
	cause    error
}

func (e *endpointTrippedError) Error() string {
	if e.endpoint == "" {
		return fmt.Sprintf("skipped after endpoint tripped: %v", e.cause)
	}
	return fmt.Sprintf("skipped after endpoint %s tripped: %v", e.endpoint, e.cause)
}

func (e *endpointTrippedError) Unwrap() error { return e.cause }

type passEndpointState struct {
	failedWorkers map[string]struct{}
	tripped       bool
	tripErr       error
	trippedCh     chan struct{}
}

// passEndpointTracker shares consecutive provider failures across concurrent
// workers within a single review pass so a dead or rejected endpoint stops
// launching sibling workers and aborts redundant in-pass retries early.
type passEndpointTracker struct {
	mu          sync.Mutex
	home        string
	canFailover func() bool
	states      map[string]*passEndpointState
}

func newPassEndpointTracker(home string, canFailover func() bool) *passEndpointTracker {
	return &passEndpointTracker{
		home:        home,
		canFailover: canFailover,
		states:      make(map[string]*passEndpointState),
	}
}

func (t *passEndpointTracker) stateLocked(endpoint string) *passEndpointState {
	st := t.states[endpoint]
	if st == nil {
		st = &passEndpointState{}
		t.states[endpoint] = st
	}
	return st
}

func (t *passEndpointTracker) recordSuccess(endpoint string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if st := t.states[endpoint]; st != nil && !st.tripped {
		clear(st.failedWorkers)
	}
}

func (t *passEndpointTracker) recordFailure(endpoint, worker string, err error) bool {
	if t == nil || err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrReviewTimeout) {
		return false
	}
	hard := isHardEndpointFailure(err)
	transient := !hard && isTransientEndpointFailure(err)
	if !hard && !transient {
		return false
	}
	failover := t.canFailover != nil && t.canFailover()
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(endpoint)
	if st.tripped {
		return true
	}
	spilled := endpoint != t.home
	shouldTrip := hard || (transient && (spilled || failover))
	if !shouldTrip && transient {
		if st.failedWorkers == nil {
			st.failedWorkers = make(map[string]struct{})
		}
		st.failedWorkers[worker] = struct{}{}
		shouldTrip = len(st.failedWorkers) >= passEndpointFailureThreshold
	}
	if shouldTrip {
		st.tripped = true
		st.tripErr = err
		if st.trippedCh == nil {
			st.trippedCh = make(chan struct{})
		}
		close(st.trippedCh)
		return true
	}
	return false
}

func (t *passEndpointTracker) isTripped(endpoint string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.states[endpoint]
	return st != nil && st.tripped
}

func (t *passEndpointTracker) trippedError(endpoint string) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.states[endpoint]
	if st == nil || !st.tripped {
		return nil
	}
	return &endpointTrippedError{endpoint: endpoint, cause: st.tripErr}
}

func (t *passEndpointTracker) trippedCh(endpoint string) <-chan struct{} {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(endpoint)
	if st.trippedCh == nil {
		st.trippedCh = make(chan struct{})
		if st.tripped {
			close(st.trippedCh)
		}
	}
	return st.trippedCh
}

func remainingRetryAfter(e *llm.HTTPError) time.Duration {
	if e == nil {
		return 0
	}
	if !e.RetryAfterAt.IsZero() {
		return max(0, time.Until(e.RetryAfterAt))
	}
	return e.RetryAfter
}

func isHardEndpointFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrReviewTimeout) {
		return false
	}
	if errors.Is(err, llm.ErrMissingAPIKey) || errors.As(err, new(*ReportedAuthError)) {
		return true
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusUnauthorized, http.StatusNotFound:
			return true
		}
		if httpErr.IsQuotaExhausted() {
			return true
		}
		if httpErr.StatusCode == http.StatusTooManyRequests {
			if httpErr.UsageWindowLimited() {
				return true
			}
			if maxDelay := workerRetryMaxWait(); maxDelay > 0 && remainingRetryAfter(httpErr) > maxDelay {
				return true
			}
		}
	}
	var streamErr *llm.StreamError
	if errors.As(err, &streamErr) {
		for _, token := range []string{streamErr.Code, streamErr.Type} {
			switch strings.ToLower(strings.TrimSpace(token)) {
			case "401", "402", "404",
				"authentication_error", "invalid_api_key",
				"not_found_error", "model_not_found",
				"insufficient_quota", "billing_hard_limit_reached",
				"credits_exhausted", "insufficient_balance":
				return true
			}
		}
	}
	return false
}

func isTransientEndpointFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrReviewTimeout) {
		return false
	}
	if errors.As(err, new(*llm.StreamBreakerError)) ||
		errors.As(err, new(*llm.TransportError)) ||
		errors.As(err, new(*llm.StreamClosedError)) ||
		errors.As(err, new(*llm.StreamIdleError)) ||
		errors.As(err, new(*llm.TurnTimeoutError)) ||
		errors.As(err, new(*llm.StreamProtocolError)) {
		return true
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) && httpErr.Retryable() {
		return true
	}
	var streamErr *llm.StreamError
	if errors.As(err, &streamErr) && streamErr.Retryable() {
		return true
	}
	return false
}
