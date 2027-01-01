package agent

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

var (
	retryBaseDelay          = 2 * time.Second
	retryRateLimitBaseDelay = 5 * time.Second
	retryMaxDelay           = 60 * time.Second
	retryJitter             = func(maxExtra time.Duration) time.Duration {
		if maxExtra <= 0 {
			return 0
		}
		return time.Duration(rand.Int64N(int64(maxExtra) + 1))
	}
)

func retryDelayFor(err error, retryNum int) (time.Duration, bool) {
	return retryDelayForWithCap(err, retryNum, 0)
}

func retryDelayForWithCap(err error, retryNum int, maxDelay time.Duration) (time.Duration, bool) {
	if maxDelay <= 0 {
		maxDelay = retryMaxDelay
	}
	if !retryable(err) {
		return 0, false
	}
	if errors.As(err, new(*llm.TurnTimeoutError)) {
		return 0, false
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.RetryAfter > 0 || !httpErr.RetryAfterAt.IsZero() {
			delay := httpErr.RetryAfter
			if !httpErr.RetryAfterAt.IsZero() {
				delay = max(0, time.Until(httpErr.RetryAfterAt))
			}
			if delay > maxDelay {
				return 0, false
			}
			extra := min(delay/4, 2*time.Second)
			return min(delay+retryJitter(extra), maxDelay), true
		}
		if httpErr.StatusCode == http.StatusTooManyRequests {
			if httpErr.UsageWindowLimited() {
				return 0, false
			}
			delay := min(time.Duration(1<<uint(retryNum-1))*retryRateLimitBaseDelay, maxDelay)
			return min(delay+retryJitter(delay/4), maxDelay), true
		}
	}
	delay := min(time.Duration(1<<uint(retryNum-1))*retryBaseDelay, maxDelay)
	return min(delay+retryJitter(delay/4), maxDelay), true
}

func stepDownEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "xhigh", "high", "medium":
		return "low"
	case "low", "minimal":
		return ""
	case "none":
		return "none"
	default:
		return ""
	}
}

func capEffortToLow(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "xhigh", "high", "medium":
		return "low"
	default:
		return effort
	}
}

func isEmptyOrTruncatedStreamDrop(ctx context.Context, err error, attemptUsage llm.Usage) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var closedErr *llm.StreamClosedError
	if errors.As(err, &closedErr) {
		return closedErr.Truncated || (attemptUsage.Total() == 0 && attemptUsage.Reasoning == 0)
	}
	var idleErr *llm.StreamIdleError
	if errors.As(err, &idleErr) {
		return attemptUsage.Total() == 0 && attemptUsage.Reasoning == 0
	}
	return false
}

// ErrActiveBudgetExhausted reports that the caller's active time budget
// expired before a retry could start, even if the cancellation callback has
// not run yet. It wraps context.DeadlineExceeded so callers checking for
// deadline exhaustion continue to match it.
var ErrActiveBudgetExhausted = fmt.Errorf("active time budget exhausted: %w", context.DeadlineExceeded)

type streamOptions struct {
	observer            StreamObserver
	remainingTime       func() (remaining, total time.Duration, ok bool)
	turnTimeout         time.Duration
	keepEffort          bool
	canFailover         func() bool
	first               func()
	event               func(llm.Event)
	retry               func(error, retryInfo)
	failedUsage         func(llm.Usage)
	logger              Logger
	totalDrops          *int
	maxConsecutiveDrops int
	maxRetryDelay       time.Duration
	degradedEffortCap   *string
}

func (opts streamOptions) activeBudgetFits(delay time.Duration) bool {
	if opts.remainingTime != nil {
		if remaining, _, ok := opts.remainingTime(); ok && remaining <= delay {
			return false
		}
	}
	return true
}

// Never turn a wait that would exhaust the parent or active budget into
// another potentially billable request.
func (opts streamOptions) retryFitsBudget(ctx context.Context, delay time.Duration) bool {
	if !opts.activeBudgetFits(delay) {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) > delay
}

// The stream reader enforces output inactivity. When opts.turnTimeout > 0,
// one logical-turn deadline spans the initial request plus all retries and
// backoff within this turn while keeping parent cancellation and review-budget
// expiration distinct.
func callWithRetries(ctx context.Context, client Streamer, req llm.Request, opts streamOptions) (streamReply, llm.Usage, error) {
	maxConsecutiveDrops := opts.maxConsecutiveDrops
	if maxConsecutiveDrops <= 0 {
		maxConsecutiveDrops = defaultMaxConsecutiveStreamDrops
	}
	turnStart := time.Now()
	turnCtx := ctx
	var turnCancel context.CancelFunc
	var turnCause error
	var turnDeadline time.Time
	if opts.turnTimeout > 0 {
		turnDeadline = turnStart.Add(opts.turnTimeout)
		turnCause = &llm.TurnTimeoutError{Timeout: opts.turnTimeout}
		turnCtx, turnCancel = context.WithTimeoutCause(ctx, opts.turnTimeout, turnCause)
		defer turnCancel()
	}
	turnTimedOut := func(retries int) error {
		if turnCause == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 0 {
			return context.DeadlineExceeded
		}
		if turnCtx.Err() == nil && time.Until(turnDeadline) > 0 {
			return nil
		}
		if turnCtx.Err() != nil && !errors.Is(context.Cause(turnCtx), turnCause) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return turnCtx.Err()
		}
		if !opts.activeBudgetFits(0) {
			return ErrActiveBudgetExhausted
		}
		return &llm.TurnTimeoutError{
			Timeout: opts.turnTimeout,
			Elapsed: time.Since(turnStart),
			Retries: retries,
		}
	}
	// A successful turn ends this retry loop and resets the consecutive count.
	drops := 0
	origEffort := req.Effort
	steppedDownToLow := false
	var last error
	var failedUsage llm.Usage
	var failedTime time.Duration
	var metrics StreamMetrics
	if opts.observer != nil {
		defer func() {
			if metrics != (StreamMetrics{}) {
				opts.observer.OnStreamMetrics(metrics)
			}
		}()
	}
	for attempt := 0; attempt < 4; attempt++ {
		// The backoff timer and cancellation can become ready together.
		if err := ctx.Err(); err != nil {
			return streamReply{}, failedUsage, err
		}
		if err := turnTimedOut(attempt); err != nil {
			return streamReply{}, failedUsage, err
		}
		metrics.Retries = attempt
		info := retryInfo{start: time.Now(), attempt: attempt + 1}
		reply, err := consumeStream(turnCtx, client, req, opts.first, info.observe(opts.event))
		// A terminal frame may arrive concurrently with the deadline.
		// Account for its usage but never append a late answer to history.
		if err == nil {
			err = turnCtx.Err()
		} else {
			// A failed-usage observer can cancel the turn and mask a 401.
			llm.ObserveStreamResult(ctx, err)
		}
		if err == nil {
			if steppedDownToLow && opts.degradedEffortCap != nil && *opts.degradedEffortCap == "" {
				*opts.degradedEffortCap = "low"
			}
			return reply, failedUsage, nil
		}
		failedUsage.Add(reply.usage)
		// A failed request can still be billed. Publish it once, without
		// treating the failed response as a completed turn or a cache probe.
		if opts.failedUsage != nil && reply.usage != (llm.Usage{}) {
			opts.failedUsage(reply.usage)
		}
		info.elapsed = time.Since(info.start)
		failedTime += info.elapsed
		last = err
		var idleErr *llm.StreamIdleError
		var phase *StreamIdleMetrics
		afterOutput := !info.firstOutput.IsZero()
		if errors.As(err, &idleErr) {
			afterOutput = afterOutput || idleErr.AfterOutput
			switch {
			case idleErr.BeforeHeaders:
				phase = &metrics.IdleBeforeHeaders
			case !afterOutput:
				phase = &metrics.IdleBeforeOutput
			default:
				phase = &metrics.IdleAfterOutput
			}
			phase.Count++
		}
		if ctx.Err() != nil {
			if errors.Is(err, ctx.Err()) {
				return streamReply{}, failedUsage, err
			}
			return streamReply{}, failedUsage, ctx.Err()
		}
		if turnErr := turnTimedOut(attempt); turnErr != nil {
			return streamReply{}, failedUsage, turnErr
		}
		// Exclude backoff from provider time. Give even a slow request one
		// replay, then stop the turn when the failures consumed an idle window.
		idle := req.IdleTimeout
		if idle <= 0 {
			idle = 2 * time.Minute
		}
		slow := attempt >= 1 && failedTime >= idle
		// Silence alone says nothing about reasoning effort. Preserve the
		// request and its cache prefix, without granting another attempt.
		// A wrapped rejection or a truncated stream keeps its own retry policy.
		silent := idleErr != nil && !afterOutput && reply.usage == (llm.Usage{}) &&
			!errors.As(err, new(*llm.HTTPError)) && !errors.As(err, new(*llm.StreamClosedError))
		if isEmptyOrTruncatedStreamDrop(ctx, err, reply.usage) {
			drops++
			if opts.totalDrops != nil {
				*opts.totalDrops++
			}
			nextEffort := req.Effort
			if !silent && !opts.keepEffort {
				nextEffort = stepDownEffort(req.Effort)
			}
			log(opts.logger, "stream_drop", map[string]any{
				"attempt":           attempt + 1,
				"consecutive_drops": drops,
				"max_drops":         maxConsecutiveDrops,
				"effort":            req.Effort,
				"next_effort":       nextEffort,
				"error":             llm.SanitizeErrorText(err.Error()),
			})
			// An early stop after repeated slow drops must also prevent
			// replaying the entire job on the same endpoint.
			if drops >= maxConsecutiveDrops || (slow && drops >= 2) {
				return streamReply{}, failedUsage, &llm.StreamBreakerError{Drops: drops, FailedTime: failedTime, Cause: last}
			}
			if nextEffort != req.Effort {
				if nextEffort == "low" && capEffortToLow(origEffort) == "low" && strings.ToLower(strings.TrimSpace(origEffort)) != "low" {
					steppedDownToLow = true
				}
				req.Effort = nextEffort
			}
		} else {
			drops = 0
		}
		// When a healthy backup exists, stop retrying a hung endpoint after
		// one full pre-headers idle timeout instead of burning a second wait.
		beforeHeadersFailover := silent && idleErr.BeforeHeaders && opts.canFailover != nil && opts.canFailover()
		if attempt == 3 || slow || beforeHeadersFailover || attempt >= 1 && err == emptyStream && opts.canFailover != nil && opts.canFailover() {
			break
		}
		delay, ok := retryDelayForWithCap(err, attempt+1, opts.maxRetryDelay)
		if !ok {
			return streamReply{}, failedUsage, err
		}
		originalDelay := delay
		if attempt == 0 && silent && info.elapsed >= idle &&
			(opts.canFailover == nil || !opts.canFailover()) && opts.retryFitsBudget(turnCtx, originalDelay) {
			// Spread simultaneous timeouts over the latter half of the
			// already sampled delay, without extending the retry window.
			delay = delay/2 + retryJitter(delay/2)
		}
		if flash, ok := client.(*flashRecovery); ok {
			flash.observeInput(req, reply.usage)
			if limitErr := flash.boundOutput(&req, failedUsage.Total()); limitErr != nil {
				return streamReply{}, failedUsage, limitErr
			}
		}
		if opts.retry != nil {
			info.delay = delay
			opts.retry(last, info)
		}
		// Synchronous retry notifications can consume the margin that made
		// a shorter backoff safe. Keep the original sample, including jitter.
		if delay < originalDelay && !opts.retryFitsBudget(turnCtx, originalDelay) {
			log(opts.logger, "stream_retry_rescheduled", map[string]any{
				"attempt": info.attempt, "previous_delay_ms": delay.Milliseconds(),
				"delay_ms": originalDelay.Milliseconds(),
			})
			delay = originalDelay
		}
		start := time.Now()
		timer := time.NewTimer(delay)
		select {
		case <-turnCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
		wait := time.Since(start).Milliseconds()
		metrics.RetryWaitMs += wait
		if phase != nil {
			phase.RetryWaitMs += wait
		}
		if err := ctx.Err(); err != nil {
			return streamReply{}, failedUsage, err
		}
		if turnErr := turnTimedOut(attempt); turnErr != nil {
			return streamReply{}, failedUsage, turnErr
		}
		// The budget timer may be due while its cancellation callback is
		// still pending. Do not issue a replay in that gap.
		if silent && ctx.Err() == nil {
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 0 {
				return streamReply{}, failedUsage, context.DeadlineExceeded
			}
			if !opts.activeBudgetFits(0) {
				return streamReply{}, failedUsage, ErrActiveBudgetExhausted
			}
		}
	}
	return streamReply{}, failedUsage, last
}

func retryable(err error) bool {
	return llm.IsTransientError(err)
}
