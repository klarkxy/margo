package agent

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type retrySequenceStreamer struct {
	attempts []func(yield func(llm.Event, error) bool)
	calls    int
}

func (s *retrySequenceStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	idx := s.calls
	s.calls++
	return func(yield func(llm.Event, error) bool) {
		if idx < len(s.attempts) {
			s.attempts[idx](yield)
		}
	}
}

func TestRunAccumulatesUsageAcrossStreamRetries(t *testing.T) {
	origDelay := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = origDelay })

	t.Run("recovers on retry without losing failed attempt usage", func(t *testing.T) {
		streamer := &retrySequenceStreamer{
			attempts: []func(yield func(llm.Event, error) bool){
				func(yield func(llm.Event, error) bool) {
					if !yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, CacheRead: 400}}, nil) {
						return
					}
					yield(llm.Event{}, &llm.StreamIdleError{})
				},
				func(yield func(llm.Event, error) bool) {
					if !yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, CacheRead: 400, Output: 50}}, nil) {
						return
					}
					if !yield(llm.Event{Kind: llm.EventTextDelta, Text: "done"}, nil) {
						return
					}
					yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
				},
			},
		}
		res, err := Run(context.Background(), streamer, RunConfig{
			Model: "claude-sonnet-4-5",
		}, []llm.Part{{Kind: llm.PartText, Text: "check"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		want := llm.Usage{UncachedInput: 200, CacheRead: 800, Output: 50}
		if res.Usage != want {
			t.Fatalf("usage = %+v, want %+v", res.Usage, want)
		}
	})

	t.Run("preserves usage when all stream retries fail", func(t *testing.T) {
		failAttempt := func(yield func(llm.Event, error) bool) {
			if !yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, CacheWrite: 10}}, nil) {
				return
			}
			yield(llm.Event{}, &llm.StreamClosedError{})
		}
		streamer := &retrySequenceStreamer{
			attempts: []func(yield func(llm.Event, error) bool){failAttempt, failAttempt, failAttempt, failAttempt},
		}
		res, err := Run(context.Background(), streamer, RunConfig{
			Model: "claude-sonnet-4-5",
		}, []llm.Part{{Kind: llm.PartText, Text: "check"}})
		if err == nil {
			t.Fatal("expected error after exhausting retries")
		}
		want := llm.Usage{UncachedInput: 200, CacheWrite: 40}
		if res.Usage != want {
			t.Fatalf("usage = %+v, want %+v", res.Usage, want)
		}
	})
}

func TestRetryDelayUsesRemainingTime(t *testing.T) {
	prev := retryJitter
	t.Cleanup(func() { retryJitter = prev })
	retryJitter = func(time.Duration) time.Duration { return 0 }
	for _, d := range []time.Duration{30 * time.Second, 65 * time.Second} {
		now := time.Now()
		e := &llm.HTTPError{StatusCode: 429, RetryAfter: d, RetryAfterAt: now.Add(5 * time.Second)}
		if delay, ok := retryDelayFor(e, 1); !ok || delay > 5*time.Second || delay < 5*time.Second-time.Since(now) {
			t.Errorf("ignored elapsed body read, delay=%v retry=%t", delay, ok)
		}
		e.RetryAfterAt = now.Add(-time.Second)
		if delay, ok := retryDelayFor(e, 1); !ok || delay != 0 {
			t.Errorf("expired retry should proceed immediately, delay=%v retry=%t", delay, ok)
		}
	}
}

func TestRetryDelayForRateLimitsAndJitter(t *testing.T) {
	origBase, origRL, origMax, origJitter := retryBaseDelay, retryRateLimitBaseDelay, retryMaxDelay, retryJitter
	t.Cleanup(func() {
		retryBaseDelay = origBase
		retryRateLimitBaseDelay = origRL
		retryMaxDelay = origMax
		retryJitter = origJitter
	})
	retryBaseDelay = 2 * time.Second
	retryRateLimitBaseDelay = 5 * time.Second
	retryMaxDelay = 60 * time.Second

	// Zero jitter baseline.
	retryJitter = func(time.Duration) time.Duration { return 0 }
	if d, ok := retryDelayFor(&llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 10 * time.Second}, 1); !ok || d != 10*time.Second {
		t.Fatalf("429 Retry-After 10s (no jitter) = %v, %v", d, ok)
	}
	if d, ok := retryDelayFor(&llm.HTTPError{StatusCode: http.StatusTooManyRequests}, 1); !ok || d != 5*time.Second {
		t.Fatalf("429 default attempt 1 = %v, %v, want 5s", d, ok)
	}
	if d, ok := retryDelayFor(&llm.HTTPError{StatusCode: http.StatusTooManyRequests}, 3); !ok || d != 20*time.Second {
		t.Fatalf("429 default attempt 3 = %v, %v, want 20s", d, ok)
	}
	window := &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."}
	if d, ok := retryDelayFor(window, 1); ok || d != 0 || !llm.IsFailoverEligibleError(window) {
		t.Fatalf("long usage window should fail over without in-turn retries, got %v, %v", d, ok)
	}
	window.RetryAfter = 8 * time.Second
	if d, ok := retryDelayFor(window, 1); !ok || d != 8*time.Second {
		t.Fatalf("explicit retry delay should win, got %v, %v", d, ok)
	}
	if d, ok := retryDelayFor(&llm.HTTPError{StatusCode: http.StatusServiceUnavailable}, 2); !ok || d != 4*time.Second {
		t.Fatalf("503 attempt 2 = %v, %v, want 4s", d, ok)
	}
	if d, ok := retryDelayFor(&llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 90 * time.Second}, 1); ok || d != 0 {
		t.Fatalf("429 Retry-After > max must short-circuit, got %v, %v", d, ok)
	}
	if d, ok := retryDelayFor(&llm.HTTPError{StatusCode: http.StatusBadRequest}, 1); ok || d != 0 {
		t.Fatalf("400 must not retry, got %v, %v", d, ok)
	}

	// Max jitter adds bounded positive offset without shrinking below Retry-After.
	retryJitter = func(maxExtra time.Duration) time.Duration { return maxExtra }
	if d, ok := retryDelayFor(&llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 10 * time.Second}, 1); !ok || d != 12*time.Second {
		t.Fatalf("429 Retry-After 10s (max jitter) = %v, %v, want 12s", d, ok)
	}
	if d, ok := retryDelayFor(&llm.HTTPError{StatusCode: http.StatusServiceUnavailable}, 2); !ok || d != 5*time.Second {
		t.Fatalf("503 attempt 2 (max jitter) = %v, %v, want 5s", d, ok)
	}
}

func TestCallWithRetriesShortCircuitsLongRetryAfterAndHonorsShortRetryAfter(t *testing.T) {
	origMax, origJitter := retryMaxDelay, retryJitter
	t.Cleanup(func() {
		retryMaxDelay = origMax
		retryJitter = origJitter
	})
	retryMaxDelay = 60 * time.Second
	retryJitter = func(time.Duration) time.Duration { return 0 }

	t.Run("long Retry-After fails immediately for upstream failover", func(t *testing.T) {
		streamer := &retrySequenceStreamer{
			attempts: []func(yield func(llm.Event, error) bool){
				func(yield func(llm.Event, error) bool) {
					yield(llm.Event{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 5 * time.Minute, Body: "hourly quota"})
				},
			},
		}
		_, _, err := callWithRetries(context.Background(), streamer, llm.Request{Model: "m1"}, streamOptions{})
		var httpErr *llm.HTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("err = %v, want 429 HTTPError", err)
		}
		if streamer.calls != 1 {
			t.Fatalf("calls = %d, want 1 (must not sleep/retry on long Retry-After)", streamer.calls)
		}
	})

	t.Run("short Retry-After waits and succeeds on next attempt", func(t *testing.T) {
		streamer := &retrySequenceStreamer{
			attempts: []func(yield func(llm.Event, error) bool){
				func(yield func(llm.Event, error) bool) {
					yield(llm.Event{}, &llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 15 * time.Millisecond})
				},
				func(yield func(llm.Event, error) bool) {
					if !yield(llm.Event{Kind: llm.EventTextDelta, Text: "ok"}, nil) {
						return
					}
					yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
				},
			},
		}
		start := time.Now()
		reply, _, err := callWithRetries(context.Background(), streamer, llm.Request{Model: "m1"}, streamOptions{})
		if err != nil {
			t.Fatalf("callWithRetries failed: %v", err)
		}
		if streamer.calls != 2 || assistantText(reply.message) != "ok" {
			t.Fatalf("calls=%d reply=%+v, want 2 attempts and the successful reply", streamer.calls, reply.message)
		}
		if elapsed := time.Since(start); elapsed < 10*time.Millisecond {
			t.Fatalf("elapsed = %v, expected Retry-After wait", elapsed)
		}
	})
}
