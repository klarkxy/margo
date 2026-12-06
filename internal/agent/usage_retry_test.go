package agent

import (
	"context"
	"iter"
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
