package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type recordedStreamCall struct {
	req llm.Request
}

type scriptedDropStreamer struct {
	calls    []recordedStreamCall
	handlers []func(call int, req llm.Request, yield func(llm.Event, error) bool)
}

func (s *scriptedDropStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	idx := len(s.calls)
	s.calls = append(s.calls, recordedStreamCall{req: req})
	return func(yield func(llm.Event, error) bool) {
		if idx < len(s.handlers) {
			s.handlers[idx](idx, req, yield)
			return
		}
		if len(s.handlers) > 0 {
			s.handlers[len(s.handlers)-1](idx, req, yield)
		}
	}
}

func TestStreamBreakerTripsAfterConsecutiveTruncatedDropsAndStepsDownEffort(t *testing.T) {
	origBase, origJitter := retryBaseDelay, retryJitter
	retryBaseDelay = time.Millisecond
	retryJitter = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() {
		retryBaseDelay = origBase
		retryJitter = origJitter
	})

	drop := func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
		if !yield(llm.Event{Kind: llm.EventReasoningDelta, Text: "half-sentence thinking", Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolOpenAIChat, TextDelta: "half-sentence thinking"}}, nil) {
			return
		}
		yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "stream ended mid-reasoning without finish_reason or usage"})
	}
	streamer := &scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){drop, drop, drop, drop}}
	cfg := runCfg()
	cfg.Effort = "medium"

	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "review"}})
	var breakerErr *llm.StreamBreakerError
	if !errors.As(err, &breakerErr) {
		t.Fatalf("err = %v, want *llm.StreamBreakerError", err)
	}
	if breakerErr.Drops != defaultMaxConsecutiveStreamDrops {
		t.Fatalf("breaker Drops = %d, want %d", breakerErr.Drops, defaultMaxConsecutiveStreamDrops)
	}
	if len(streamer.calls) != 3 {
		t.Fatalf("expected breaker to stop after 3 attempts (not 4), got %d", len(streamer.calls))
	}
	wantEfforts := []string{"medium", "low", ""}
	for i, want := range wantEfforts {
		if got := streamer.calls[i].req.Effort; got != want {
			t.Errorf("attempt %d effort = %q, want %q", i, got, want)
		}
	}
	if res.Stats.StreamDrops != 3 {
		t.Fatalf("Stats.StreamDrops = %d, want 3", res.Stats.StreamDrops)
	}
	if res.Stats.FormatRetries != 0 {
		t.Fatalf("FormatRetries = %d, want 0 (truncated drops must not pollute messages or burn format retries)", res.Stats.FormatRetries)
	}
	if len(res.Messages) != 1 {
		t.Fatalf("expected broken reasoning not appended to messages, got %d messages", len(res.Messages))
	}
}

func TestStreamBreakerTripsOnConsecutiveEmptyZeroUsageDoneResponses(t *testing.T) {
	origBase, origJitter := retryBaseDelay, retryJitter
	retryBaseDelay = time.Millisecond
	retryJitter = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() {
		retryBaseDelay = origBase
		retryJitter = origJitter
	})

	emptyDone := func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
		yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
	}
	streamer := &scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){emptyDone}}
	cfg := runCfg()
	cfg.Effort = "high"

	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "review"}})
	var breakerErr *llm.StreamBreakerError
	if !errors.As(err, &breakerErr) || breakerErr.Drops != 3 {
		t.Fatalf("err = %v, want *llm.StreamBreakerError with Drops=3", err)
	}
	if len(streamer.calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(streamer.calls))
	}
	if res.Stats.FormatRetries != 0 || len(res.Messages) != 1 {
		t.Fatalf("empty zero-usage drops must not enter format retries or pollute messages: retries=%d msgs=%d", res.Stats.FormatRetries, len(res.Messages))
	}
}

func TestStreamBreakerEffortDegradationRecoveryAndReset(t *testing.T) {
	origBase, origJitter := retryBaseDelay, retryJitter
	retryBaseDelay = time.Millisecond
	retryJitter = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() {
		retryBaseDelay = origBase
		retryJitter = origJitter
	})

	streamer := &scriptedDropStreamer{
		handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			// Turn 1 attempt 0 (medium): drops mid-reasoning.
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "mid-reasoning drop"})
			},
			// Turn 1 attempt 1 (stepped down to low): succeeds with tool call.
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				for _, ev := range toolEvents("read_file", `{"path":"a.go"}`) {
					yield(ev, nil)
				}
			},
			// Turn 2 attempt 0 (kept capped at low): drops once, then succeeds on retry with "".
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "transient drop"})
			},
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				for _, ev := range textEvents("final answer", "stop") {
					yield(ev, nil)
				}
			},
		},
	}
	cfg := runCfg()
	cfg.Effort = "medium"

	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "review"}})
	if err != nil {
		t.Fatalf("expected recovery after effort step-down, got err=%v", err)
	}
	if res.Text != "final answer" {
		t.Fatalf("text = %q, want final answer", res.Text)
	}
	if res.Stats.StreamDrops != 2 {
		t.Fatalf("StreamDrops = %d, want 2 (1 on turn 1 + 1 on turn 2, reset after turn 1 succeeded)", res.Stats.StreamDrops)
	}
	wantEfforts := []string{"medium", "low", "low", ""}
	if len(streamer.calls) != len(wantEfforts) {
		t.Fatalf("calls = %d, want %d", len(streamer.calls), len(wantEfforts))
	}
	for i, want := range wantEfforts {
		if got := streamer.calls[i].req.Effort; got != want {
			t.Errorf("call %d effort = %q, want %q", i, got, want)
		}
	}
}

func TestStreamBreakerRespectsCustomLimitAndContextCancel(t *testing.T) {
	origBase, origJitter := retryBaseDelay, retryJitter
	retryBaseDelay = time.Millisecond
	retryJitter = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() {
		retryBaseDelay = origBase
		retryJitter = origJitter
	})

	t.Run("custom MaxConsecutiveStreamDrops=2", func(t *testing.T) {
		streamer := &scriptedDropStreamer{
			handlers: []func(int, llm.Request, func(llm.Event, error) bool){
				func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
					yield(llm.Event{}, &llm.StreamIdleError{Idle: time.Second})
				},
			},
		}
		cfg := runCfg()
		cfg.MaxConsecutiveStreamDrops = 2
		_, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "review"}})
		var breakerErr *llm.StreamBreakerError
		if !errors.As(err, &breakerErr) || breakerErr.Drops != 2 {
			t.Fatalf("err = %v, want *llm.StreamBreakerError with Drops=2", err)
		}
		if len(streamer.calls) != 2 {
			t.Fatalf("calls = %d, want 2", len(streamer.calls))
		}
	})

	t.Run("context cancellation is not misclassified as StreamBreakerError", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		streamer := &scriptedDropStreamer{
			handlers: []func(int, llm.Request, func(llm.Event, error) bool){
				func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
					yield(llm.Event{}, context.Canceled)
				},
			},
		}
		_, err := Run(ctx, streamer, runCfg(), []llm.Part{{Kind: llm.PartText, Text: "review"}})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		var breakerErr *llm.StreamBreakerError
		if errors.As(err, &breakerErr) {
			t.Fatalf("cancellation must not wrap StreamBreakerError: %v", err)
		}
	})

	t.Run("explicit effort none is preserved across drop retries without escalating to provider default", func(t *testing.T) {
		if got := stepDownEffort("none"); got != "none" {
			t.Fatalf("stepDownEffort(\"none\") = %q, want \"none\"", got)
		}
		if got := stepDownEffort(" NONE "); got != "none" {
			t.Fatalf("stepDownEffort(\" NONE \") = %q, want \"none\"", got)
		}
		streamer := &scriptedDropStreamer{
			handlers: []func(int, llm.Request, func(llm.Event, error) bool){
				func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
					yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "drop 1"})
				},
				func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
					yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "drop 2"})
				},
				func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
					for _, ev := range textEvents("ok", "stop") {
						yield(ev, nil)
					}
				},
			},
		}
		cfg := runCfg()
		cfg.Effort = "none"
		res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "review"}})
		if err != nil {
			t.Fatalf("expected recovery on 3rd attempt, got %v", err)
		}
		if res.Text != "ok" || len(streamer.calls) != 3 {
			t.Fatalf("text=%q calls=%d, want ok and 3 calls", res.Text, len(streamer.calls))
		}
		for i, call := range streamer.calls {
			if call.req.Effort != "none" {
				t.Errorf("attempt %d effort = %q, want \"none\"", i, call.req.Effort)
			}
		}
	})
}

func TestStreamBreakerCheckpointResumePreservesDegradedEffortCapAndDrops(t *testing.T) {
	origBase, origJitter := retryBaseDelay, retryJitter
	retryBaseDelay = time.Millisecond
	retryJitter = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() {
		retryBaseDelay = origBase
		retryJitter = origJitter
	})

	// Run 1: Turn 1 drops once at "high", steps down to "low", succeeds with a tool call,
	// saves TurnCheckpoint, then Turn 2 fails with a non-retryable error so Run 1 stops.
	var saved *TurnCheckpoint
	run1Streamer := &scriptedDropStreamer{
		handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "turn 1 drop"})
			},
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				for _, ev := range toolEvents("read_file", `{"path":"a.go"}`) {
					yield(ev, nil)
				}
			},
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 400, Body: "stop for resume"})
			},
		},
	}
	cfg1 := runCfg()
	cfg1.Effort = "high"
	cfg1.OnCheckpoint = func(cp TurnCheckpoint) {
		raw, err := json.Marshal(cp)
		if err != nil {
			t.Fatalf("marshal checkpoint: %v", err)
		}
		var roundTrip TurnCheckpoint
		if err := json.Unmarshal(raw, &roundTrip); err != nil {
			t.Fatalf("unmarshal checkpoint: %v", err)
		}
		saved = &roundTrip
	}

	_, err := Run(context.Background(), run1Streamer, cfg1, []llm.Part{{Kind: llm.PartText, Text: "review"}})
	if err == nil {
		t.Fatal("expected run 1 to stop on turn 2 error")
	}
	if saved == nil {
		t.Fatal("expected checkpoint saved after turn 1")
	}
	if saved.DegradedEffortCap != "low" || saved.StreamDrops != 1 {
		t.Fatalf("checkpoint degradedEffortCap=%q streamDrops=%d, want low and 1", saved.DegradedEffortCap, saved.StreamDrops)
	}

	// Run 2: Resume from checkpoint with cfg.Effort="high". Turn 2 must stay capped at "low"
	// and preserve cumulative StreamDrops across resume.
	run2Streamer := &scriptedDropStreamer{
		handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "turn 2 drop"})
			},
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				for _, ev := range textEvents("resumed ok", "stop") {
					yield(ev, nil)
				}
			},
		},
	}
	cfg2 := runCfg()
	cfg2.Effort = "high"
	cfg2.Resume = saved
	res2, err := Run(context.Background(), run2Streamer, cfg2, []llm.Part{{Kind: llm.PartText, Text: "review"}})
	if err != nil {
		t.Fatalf("resumed Run failed: %v", err)
	}
	if res2.Text != "resumed ok" {
		t.Fatalf("text = %q, want resumed ok", res2.Text)
	}
	wantEfforts := []string{"low", ""}
	if len(run2Streamer.calls) != len(wantEfforts) {
		t.Fatalf("resumed calls = %d, want %d", len(run2Streamer.calls), len(wantEfforts))
	}
	for i, want := range wantEfforts {
		if got := run2Streamer.calls[i].req.Effort; got != want {
			t.Errorf("resumed call %d effort = %q, want %q", i, got, want)
		}
	}
	if res2.Stats.StreamDrops != 2 {
		t.Fatalf("resumed Stats.StreamDrops = %d, want 2 (1 before checkpoint + 1 after resume)", res2.Stats.StreamDrops)
	}
}

func TestStreamBreakerContextCancelOnThirdAttemptDoesNotTripBreaker(t *testing.T) {
	origBase, origJitter := retryBaseDelay, retryJitter
	retryBaseDelay = time.Millisecond
	retryJitter = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() {
		retryBaseDelay = origBase
		retryJitter = origJitter
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamer := &scriptedDropStreamer{
		handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "drop 1"})
			},
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Reason: "drop 2"})
			},
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				cancel()
				// Simulate body-read error racing with ctx cancellation.
				yield(llm.Event{}, &llm.StreamClosedError{Truncated: true, Err: errors.New("use of closed network connection")})
			},
		},
	}

	res, err := Run(ctx, streamer, runCfg(), []llm.Part{{Kind: llm.PartText, Text: "review"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var breakerErr *llm.StreamBreakerError
	if errors.As(err, &breakerErr) {
		t.Fatalf("cancellation after 2 drops must not return StreamBreakerError: %v", err)
	}
	if res.Stats.StreamDrops != 2 {
		t.Fatalf("StreamDrops = %d, want 2 (cancel on attempt 3 must not count as a drop)", res.Stats.StreamDrops)
	}
}

func TestConsumeStreamReasoningOnlyWithExplicitFinishReasonWithoutUsageDoesNotDrop(t *testing.T) {
	streamer := &scriptedDropStreamer{
		handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			// Upstream omits EventUsage but returns reasoning + explicit finish_reason="length".
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				if !yield(llm.Event{
					Kind:      llm.EventReasoningDelta,
					Text:      "reasoning hit output token limit",
					Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolOpenAIChat, TextDelta: "reasoning hit output token limit"},
				}, nil) {
					return
				}
				yield(llm.Event{Kind: llm.EventDone, StopReason: "length"}, nil)
			},
			// After truncatedStop compact-reply feedback, model produces final text.
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				for _, ev := range textEvents("compact final answer", "stop") {
					yield(ev, nil)
				}
			},
		},
	}
	cfg := runCfg()
	cfg.Effort = "high"

	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "review"}})
	if err != nil {
		t.Fatalf("expected truncatedStop recovery rather than stream drop failure, got %v", err)
	}
	if res.Text != "compact final answer" {
		t.Fatalf("text = %q, want compact final answer", res.Text)
	}
	if res.Stats.StreamDrops != 0 {
		t.Fatalf("StreamDrops = %d, want 0", res.Stats.StreamDrops)
	}
	if res.Stats.FormatRetries != 1 {
		t.Fatalf("FormatRetries = %d, want 1 (truncatedStop feedback)", res.Stats.FormatRetries)
	}
	if len(streamer.calls) != 2 || streamer.calls[0].req.Effort != "high" || streamer.calls[1].req.Effort != "high" {
		t.Fatalf("expected effort preserved across truncatedStop (not stepped down as stream drop), calls=%+v", streamer.calls)
	}
}
