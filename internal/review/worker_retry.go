package review

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

// DefaultWorkerRetries bounds in-pass restarts of a failed direction or
// recheck worker before marking it failed and releasing its pool slot.
const DefaultWorkerRetries = 3

// Longer waits yield to the service scheduler at both request and worker boundaries.
const managedRetryMaxDelay = 30 * time.Second

// workerNoProgressFailureLimit caps consecutive in-pass transient endpoint
// failures of a single worker without intervening checkpoint advancement so
// one broken worker stops local replay without poisoning healthy siblings.
const workerNoProgressFailureLimit = 2

var (
	workerRetryMu           sync.RWMutex
	workerRetryDelays       = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second}
	workerRetryMaxDelay     = 60 * time.Second
	workerRetryMinRemaining = 2 * time.Minute
	workerRetryJitter       = func(maxExtra time.Duration) time.Duration {
		if maxExtra <= 0 {
			return 0
		}
		return time.Duration(rand.Int64N(int64(maxExtra) + 1))
	}
)

// SetWorkerRetryDelaysForTest overrides in-pass worker retry backoff delays
// and disables random jitter, returning a restore function.
func SetWorkerRetryDelaysForTest(delays []time.Duration) func() {
	workerRetryMu.Lock()
	prevDelays := append([]time.Duration(nil), workerRetryDelays...)
	prevJitter := workerRetryJitter
	workerRetryDelays = append([]time.Duration(nil), delays...)
	workerRetryJitter = func(time.Duration) time.Duration { return 0 }
	workerRetryMu.Unlock()
	return func() {
		workerRetryMu.Lock()
		workerRetryDelays = prevDelays
		workerRetryJitter = prevJitter
		workerRetryMu.Unlock()
	}
}

func workerRetryDelay(retryNum int) (time.Duration, time.Duration, func(time.Duration) time.Duration) {
	workerRetryMu.RLock()
	defer workerRetryMu.RUnlock()
	var base time.Duration
	if len(workerRetryDelays) > 0 {
		idx := max(0, min(retryNum-1, len(workerRetryDelays)-1))
		base = workerRetryDelays[idx]
	}
	return base, workerRetryMaxDelay, workerRetryJitter
}

func workerRetryMinBudget() time.Duration {
	workerRetryMu.RLock()
	defer workerRetryMu.RUnlock()
	return workerRetryMinRemaining
}

func workerRetryMaxWait() time.Duration {
	workerRetryMu.RLock()
	defer workerRetryMu.RUnlock()
	return workerRetryMaxDelay
}

// A resumed checkpoint and a failed turn both contribute to Stats.Turns.
// Only a live TurnDone proves progress in this worker attempt.
type workerTurnTiming struct {
	started    time.Time
	slowest    time.Duration
	lastTurn   int
	progressed bool
	advanced   bool
}

func (w *workerTurnTiming) observe(next func(agent.LiveEvent)) func(agent.LiveEvent) {
	return func(ev agent.LiveEvent) {
		switch ev.Kind {
		case agent.LiveEventTurnStart:
			w.started = time.Now()
		case agent.LiveEventTurnDone:
			w.progressed = true
			w.lastTurn = ev.Turn
			w.slowest = max(w.slowest, time.Since(w.started))
		}
		if next != nil {
			next(ev)
		}
	}
}

func (w *workerTurnTiming) markToolRound(p *workerRetryProgress) {
	if p == nil || w.lastTurn <= p.maxCompletedTurn {
		return
	}
	p.maxCompletedTurn = w.lastTurn
	w.advanced = true
}

// workerRetryProgress tracks meaningful turn advancement across in-pass
// retries of a single worker so repeated no-progress endpoint failures stop
// local replay without tripping the endpoint for healthy siblings.
type workerRetryProgress struct {
	maxCompletedTurn   int
	noProgressFailures int
}

func (p *workerRetryProgress) seed(cp *agent.TurnCheckpoint) {
	if p != nil && cp != nil && cp.CompletedTurns > p.maxCompletedTurn {
		p.maxCompletedTurn = cp.CompletedTurns
	}
}

// recordAttempt updates the worker's consecutive no-progress streak after a
// failed attempt and reports whether local replay should stop immediately.
func (p *workerRetryProgress) recordAttempt(err error, advanced bool) bool {
	if p == nil {
		return false
	}
	if errors.As(err, new(*llm.TurnTimeoutError)) {
		return true
	}
	if advanced {
		p.noProgressFailures = 0
		return false
	}
	if !isTransientEndpointFailure(err) {
		return false
	}
	p.noProgressFailures++
	return p.noProgressFailures >= workerNoProgressFailureLimit
}

// The agent has already replayed this turn. Don't start the same stalled
// worker from scratch after it spent an idle window and the full retry
// reserve without completing a single new turn. Fast drops still recover.
func (w workerTurnTiming) stalled(err error, idle time.Duration) bool {
	var breaker *llm.StreamBreakerError
	return !w.progressed && !w.started.IsZero() && errors.As(err, &breaker) && breaker.Drops >= 2 &&
		breaker.FailedTime >= max(idle, workerRetryMinBudget())
}

// This is admission only. Backoff doesn't consume active time when all
// slots are idle, but siblings and the service clock can keep running.
func workerRetryFits(ctx context.Context, delay time.Duration) bool {
	var reserve time.Duration
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil {
		left, total := budget.retryWindow()
		// The first tool round inside the agent's last fifth forces a
		// truncated answer. Keep the existing margin for shorter jobs.
		reserve = max(total/5, min(workerRetryMinBudget(), total/4))
		if left-delay <= reserve {
			return false
		}
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline)-delay <= reserve {
		return false
	}
	return true
}

// shouldRetryWorkerInPass reports whether a failed direction or recheck worker
// should release its slot, wait delay, and restart within the current pass.
//
// Everything is retried up to opts.WorkerRetries except three fail-fast classes:
//  1. external cancellation, review timeout, or insufficient remaining time budget,
//  2. deterministic auth, quota, config, or non-retryable 4xx/request rejections,
//  3. exhausted-budget hard limits (turn limit, context window, token limit, truncation).
//
// In pool mode, failover-eligible provider errors on a spilled overflow member
// or on home while a healthy backup exists defer to runner failover/overflow
// recovery so endpoint breakers and backup selection run promptly.
func shouldRetryWorkerInPass(ctx context.Context, opts Options, slot agentSlot, err error, stats agent.Stats, retryNum int) (time.Duration, bool) {
	if err == nil || opts.WorkerRetries <= 0 || retryNum < 1 || retryNum > opts.WorkerRetries {
		return 0, false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrReviewTimeout) {
		return 0, false
	}
	if errors.As(err, new(*llm.TurnTimeoutError)) {
		return 0, false
	}
	if errors.Is(err, ErrEndpointProbeBlocked) {
		if slot.spilled {
			return 0, workerRetryFits(ctx, 0)
		}
		return 0, false
	}
	if errors.Is(err, llm.ErrMissingAPIKey) ||
		errors.Is(err, errWorkerWindow) ||
		errors.As(err, new(*llm.RequestError)) ||
		errors.As(err, new(*ReportedAuthError)) {
		return 0, false
	}
	if errors.Is(err, agent.ErrTurnLimit) ||
		errors.Is(err, errTruncatedRecheck) ||
		isTruncatedStop(stats) ||
		stats.StopReason == agent.StopReasonContextWindow ||
		stats.StopReason == agent.StopReasonTokens ||
		stats.StopReason == agent.StopReasonTurns {
		return 0, false
	}
	switch classifyFailure(err) {
	case store.FailureTurnLimit, store.FailureBudget:
		return 0, false
	}

	base, maxDelay, jitter := workerRetryDelay(retryNum)
	// Match runAgent's service-managed limit. A yielded request must not
	// start another long wait at the worker layer.
	if observe, _ := ctx.Value(endpointSoftKey{}).(func(string, string, string, error)); observe != nil {
		maxDelay = min(maxDelay, managedRetryMaxDelay)
	}
	var serverDelay time.Duration
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.IsQuotaExhausted() || httpErr.UsageWindowLimited() || !httpErr.Retryable() {
			return 0, false
		}
		if httpErr.RetryAfter > 0 || !httpErr.RetryAfterAt.IsZero() {
			d := httpErr.RetryAfter
			if !httpErr.RetryAfterAt.IsZero() {
				d = max(0, time.Until(httpErr.RetryAfterAt))
			}
			if maxDelay > 0 && d > maxDelay {
				return 0, false
			}
			serverDelay = d
		}
	}
	var breakerErr *llm.StreamBreakerError
	if !errors.As(err, &breakerErr) {
		var streamErr *llm.StreamError
		if errors.As(err, &streamErr) && !streamErr.Retryable() {
			return 0, false
		}
	}
	if llm.IsFailoverEligibleError(err) && (slot.spilled || opts.canFailover()) {
		return 0, false
	}

	delay := max(base, serverDelay)
	if delay > 0 && jitter != nil {
		delay += jitter(delay / 4)
	}
	if maxDelay > 0 && delay > maxDelay {
		delay = maxDelay
	}
	if !workerRetryFits(ctx, delay) {
		return 0, false
	}
	return delay, true
}

func waitWorkerRetryOrAbort(ctx context.Context, delay time.Duration, abort <-chan struct{}) (error, bool) {
	if err := ctx.Err(); err != nil {
		return err, false
	}
	if abort != nil {
		select {
		case <-abort:
			return nil, true
		default:
		}
	}
	if delay <= 0 {
		return nil, false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err(), false
	case <-abort:
		return nil, true
	case <-timer.C:
		return nil, false
	}
}

func isStreamBreakerRetry(err error) bool {
	return errors.As(err, new(*llm.StreamBreakerError))
}

func shouldStepDownWorkerRetryEffort(client agent.Streamer, model string, err error) bool {
	return isStreamBreakerRetry(err) && !agent.EffortScopedCache(client, model)
}

func capWorkerRetryEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "xhigh", "high", "medium":
		return "low"
	default:
		return effort
	}
}
