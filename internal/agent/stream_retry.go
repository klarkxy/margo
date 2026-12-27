package agent

import (
	"context"
	"errors"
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
	if !retryable(err) {
		return 0, false
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.RetryAfter > 0 || !httpErr.RetryAfterAt.IsZero() {
			delay := httpErr.RetryAfter
			if !httpErr.RetryAfterAt.IsZero() {
				delay = max(0, time.Until(httpErr.RetryAfterAt))
			}
			if delay > retryMaxDelay {
				return 0, false
			}
			extra := min(delay/4, 2*time.Second)
			return min(delay+retryJitter(extra), retryMaxDelay), true
		}
		if httpErr.StatusCode == http.StatusTooManyRequests {
			if httpErr.UsageWindowLimited() {
				return 0, false
			}
			delay := min(time.Duration(1<<uint(retryNum-1))*retryRateLimitBaseDelay, retryMaxDelay)
			return min(delay+retryJitter(delay/4), retryMaxDelay), true
		}
	}
	delay := min(time.Duration(1<<uint(retryNum-1))*retryBaseDelay, retryMaxDelay)
	return min(delay+retryJitter(delay/4), retryMaxDelay), true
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
	var streamErr *llm.StreamError
	if errors.As(err, &streamErr) {
		return streamErr.ReasoningOnlyTruncation()
	}
	var idleErr *llm.StreamIdleError
	if errors.As(err, &idleErr) {
		return attemptUsage.Total() == 0 && attemptUsage.Reasoning == 0
	}
	return false
}

type streamOptions struct {
	keepEffort          bool
	canFailover         func() bool
	first               func()
	event               func(llm.Event)
	retry               func(error, retryInfo)
	failedUsage         func(llm.Usage)
	logger              Logger
	totalDrops          *int
	maxConsecutiveDrops int
	degradedEffortCap   *string
}

// Bound the entire model turn, including retries and backoff. An endpoint
// trickling real tokens can evade the shorter output-idle timeout.
const maxModelTurn = 8 * time.Minute

var errModelTurnLimit = &llm.StreamError{Code: "timeout", Summary: "model turn exceeded " + maxModelTurn.String()}

func callWithRetries(ctx context.Context, client Streamer, req llm.Request, opts streamOptions) (streamReply, llm.Usage, error) {
	turn, cancel := context.WithTimeoutCause(ctx, maxModelTurn, errModelTurnLimit)
	defer cancel()
	reply, usage, err := retryStream(turn, client, req, opts)
	if err != nil && context.Cause(turn) == errModelTurnLimit {
		// This is a provider timeout, not cancellation of the whole review.
		// Preserve billed usage and allow the runner to switch endpoints.
		return streamReply{}, usage, errModelTurnLimit
	}
	return reply, usage, err
}

func retryStream(ctx context.Context, client Streamer, req llm.Request, opts streamOptions) (streamReply, llm.Usage, error) {
	maxConsecutiveDrops := opts.maxConsecutiveDrops
	if maxConsecutiveDrops <= 0 {
		maxConsecutiveDrops = defaultMaxConsecutiveStreamDrops
	}
	// A successful turn ends this retry loop and resets the consecutive count.
	drops := 0
	origEffort := req.Effort
	steppedDownToLow := false
	var last error
	var failedUsage llm.Usage
	var failedTime time.Duration
	for attempt := 0; attempt < 4; attempt++ {
		observe := opts.event
		info := retryInfo{start: time.Now(), attempt: attempt + 1}
		if opts.retry != nil {
			observe = info.observe(observe)
		}
		reply, err := consumeStream(ctx, client, req, opts.first, observe)
		// A terminal frame may arrive concurrently with the deadline.
		// Account for its usage but never append a late answer to history.
		if err == nil {
			err = ctx.Err()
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
		if ctx.Err() != nil {
			if errors.Is(err, ctx.Err()) {
				return streamReply{}, failedUsage, err
			}
			return streamReply{}, failedUsage, ctx.Err()
		}
		// Exclude backoff from provider time. Give even a slow request one
		// replay, then stop the turn when the failures consumed an idle window.
		idle := req.IdleTimeout
		if idle <= 0 {
			idle = 2 * time.Minute
		}
		slow := attempt >= 1 && failedTime >= idle
		pendingRecovery := false
		if flash, ok := client.(*flashRecovery); ok {
			pendingRecovery = flash.pending
		}
		if isEmptyOrTruncatedStreamDrop(ctx, err, reply.usage) {
			drops++
			if opts.totalDrops != nil {
				*opts.totalDrops++
			}
			nextEffort := req.Effort
			if !opts.keepEffort {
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
			// replaying the entire job on the same endpoint, while still
			// letting Flash execute its one-shot compact recovery hint.
			if drops >= maxConsecutiveDrops || (slow && drops >= 2 && !pendingRecovery) {
				return streamReply{}, failedUsage, &llm.StreamBreakerError{Drops: drops, Cause: last}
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
		if attempt == 3 || (slow && !pendingRecovery) || attempt >= 1 && err == emptyStream && opts.canFailover != nil && opts.canFailover() {
			break
		}
		delay, ok := retryDelayFor(err, attempt+1)
		if !ok {
			return streamReply{}, failedUsage, err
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
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return streamReply{}, failedUsage, ctx.Err()
		case <-timer.C:
		}
	}
	return streamReply{}, failedUsage, last
}

func retryable(err error) bool {
	return llm.IsTransientError(err)
}
