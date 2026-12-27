package agent

import (
	"context"
	"errors"
	"iter"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type trickleStreamer struct{ calls int }

func TestSlowRepeatedDropsOpenBreakerWithoutReplayingJob(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			idle := func(yield func(llm.Event, error) bool) {
				time.Sleep(time.Minute)
				yield(llm.Event{}, &llm.StreamIdleError{Idle: time.Minute})
			}
			first := idle
			if mixed {
				first = func(yield func(llm.Event, error) bool) {
					yield(llm.Event{}, &llm.HTTPError{StatusCode: 503})
				}
			}
			s := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){first, idle}}
			res, err := Run(t.Context(), s, RunConfig{Model: "m", IdleTimeout: time.Minute}, []llm.Part{{Text: "review"}})
			var breaker *llm.StreamBreakerError
			if s.calls != 2 || !llm.IsFailoverEligibleError(err) || llm.IsTransientError(err) != mixed ||
				errors.As(err, &breaker) == mixed || !mixed && (breaker.Drops != 2 || res.Stats.StreamDrops != 2) {
				t.Fatalf("mixed=%v calls=%d drops=%d err=%v", mixed, s.calls, res.Stats.StreamDrops, err)
			}
		})
	}
}

func TestLateSuccessfulReplyStillChargesUsage(t *testing.T) {
	for _, parentFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			want := error(errModelTurnLimit)
			if parentFirst {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Minute)
				defer cancel()
				want = context.DeadlineExceeded
			}
			stream := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
				func(yield func(llm.Event, error) bool) {
					time.Sleep(maxModelTurn + time.Second)
					for _, ev := range textEvents("late answer", "stop") {
						if !yield(ev, nil) {
							return
						}
					}
				},
			}}
			var billed llm.Usage
			reply, usage, err := callWithRetries(ctx, stream, llm.Request{}, streamOptions{failedUsage: func(u llm.Usage) { billed.Add(u) }})
			if !errors.Is(err, want) || stream.calls != 1 || assistantText(reply.message) != "" || billed != usage ||
				usage != (llm.Usage{UncachedInput: 10, Output: 2}) {
				t.Fatalf("calls=%d reply=%+v billed=%+v usage=%+v err=%v", stream.calls, reply, billed, usage, err)
			}
		})
	}
}

func TestReasoningOnlyGatewayErrorReplaysWithoutChangingHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		streamer := &scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 120, Output: 42, Reasoning: 42}}, nil)
				yield(llm.Event{}, &llm.StreamError{Type: "api_error", Summary: "an empty reply - cut at its length, the whole output spent on reasoning"})
			},
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				for _, ev := range textEvents("recovered", "stop") {
					yield(ev, nil)
				}
			},
		}}
		cfg := runCfg()
		cfg.Effort = "medium"
		res, err := Run(t.Context(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "review"}})
		if err != nil || res.Text != "recovered" || res.Stats.FormatRetries != 0 || res.Stats.StreamDrops != 1 || res.Stats.Turns != 1 {
			t.Fatalf("result = %+v, error = %v", res, err)
		}
		if len(streamer.calls) != 2 || streamer.calls[1].req.Effort != "low" || len(streamer.calls[1].req.Messages) != 1 ||
			streamer.calls[1].req.ToolChoice != streamer.calls[0].req.ToolChoice {
			t.Fatalf("unexpected replay: %+v", streamer.calls)
		}
		if want := (llm.Usage{UncachedInput: 130, Output: 44, Reasoning: 42}); res.Usage != want {
			t.Fatalf("usage = %+v, want %+v", res.Usage, want)
		}
	})
}

func TestFlashRecoveryAtTurnDeadlineKeepsUsageAndToolHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cut := &llm.StreamError{Type: "api_error", Summary: reasoningCut}
		s := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			func(n int, _ llm.Request, yield func(llm.Event, error) bool) {
				var events []llm.Event
				switch n {
				case 0:
					events = toolEvents("read_file", `{"path":"x"}`)
				case 1:
					time.Sleep(time.Minute)
					yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{CacheRead: 40, Output: 60, Reasoning: 60}}, nil)
					yield(llm.Event{}, cut)
					return
				default:
					// The answer would fit a fresh deadline. The first attempt
					// and backoff have already spent part of this turn.
					time.Sleep(maxModelTurn - time.Minute)
					events = textEvents("late", "stop")
				}
				for _, ev := range events {
					if !yield(ev, nil) {
						return
					}
				}
			},
		}}}
		var saved TurnCheckpoint
		cfg := runCfg()
		cfg.Model, cfg.Effort, cfg.MaxTokens = flashModel, "low", 512
		cfg.OnCheckpoint = func(cp TurnCheckpoint) { saved = cp }
		task := []llm.Part{{Text: "review", Cache: true}}
		res, err := Run(t.Context(), s, cfg, task)
		if !errors.Is(err, errModelTurnLimit) || !llm.IsFailoverEligibleError(err) || res.Text != "" ||
			len(s.calls) != 3 || res.Stats.StreamDrops != 1 || res.Stats.ToolCalls["read_file"] != 1 {
			t.Fatalf("calls=%d stats=%+v text=%q err=%v", len(s.calls), res.Stats, res.Text, err)
		}
		before, replay := s.calls[1].req, s.calls[2].req
		if before.MaxTokens != 500 || replay.MaxTokens != 400 || !strings.Contains(lastUserText(t, replay), "Output limit reached") {
			t.Fatalf("replay escaped the remaining budget: before=%d replay=%d", before.MaxTokens, replay.MaxTokens)
		}
		want := llm.Usage{UncachedInput: 20, CacheRead: 40, Output: 64, Reasoning: 60}
		if res.Usage != want || saved.PriorUsage != want || saved.PriorBudgetOutput() != 64 ||
			!saved.FlashRecoveryUsed || saved.CompletedTurns != 1 || !reflect.DeepEqual(saved.Messages, before.Messages) ||
			!reflect.DeepEqual(res.Messages, before.Messages) {
			t.Fatalf("late response altered history or lost usage: result=%+v checkpoint=%+v used=%v", res.Usage, saved.PriorUsage, saved.FlashRecoveryUsed)
		}

		cfg.Resume = &saved
		next := flashStreamer{&fakeStreamer{responses: [][]llm.Event{nil, textEvents("ok", "stop")}, errs: []error{cut}}}
		got, err := Run(t.Context(), next, cfg, task)
		if err != nil || got.Text != "ok" || got.Usage.Total() != 12 || len(next.requests) != 2 ||
			next.requests[1].MaxTokens != cfg.MaxTokens-want.Total() || !reflect.DeepEqual(next.requests[1].Messages, before.Messages) {
			t.Fatalf("resume reused the recovery or lost its charges: calls=%d usage=%+v err=%v", len(next.requests), got.Usage, err)
		}
	})
}

func (s *trickleStreamer) Stream(ctx context.Context, _ llm.Request) iter.Seq2[llm.Event, error] {
	s.calls++
	return func(yield func(llm.Event, error) bool) {
		if !yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 12}}, nil) {
			return
		}
		if s.calls == 1 {
			time.Sleep(time.Minute)
			yield(llm.Event{}, &llm.StreamError{Code: "gateway_timeout"})
			return
		}
		ticker := time.NewTicker(17 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				yield(llm.Event{}, ctx.Err())
				return
			case <-ticker.C:
				if !yield(llm.Event{Kind: llm.EventTextDelta, Text: "."}, nil) {
					return
				}
			}
		}
	}
}

func TestTurnTimeoutCoversReplaysAndPreservesUsage(t *testing.T) {
	for _, parentFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			want := maxModelTurn
			parentTimeout := want + time.Minute
			if parentFirst {
				want = 3 * time.Minute
				parentTimeout = want
			}
			ctx, cancel := context.WithTimeout(t.Context(), parentTimeout)
			defer cancel()
			s := &trickleStreamer{}
			start := time.Now()
			res, err := Run(ctx, s, RunConfig{Model: "test"}, []llm.Part{{Text: "review"}})
			if s.calls != 2 || time.Since(start) != want || res.Usage.Output != 24 || res.Text != "" {
				t.Fatalf("calls=%d elapsed=%s result=%+v err=%v", s.calls, time.Since(start), res, err)
			}
			if parentFirst {
				if !errors.Is(err, context.DeadlineExceeded) || llm.IsFailoverEligibleError(err) {
					t.Fatalf("parent deadline changed: %v", err)
				}
			} else if !errors.Is(err, errModelTurnLimit) || !llm.IsFailoverEligibleError(err) || ctx.Err() != nil {
				t.Fatalf("turn deadline should permit switching models: %v, parent=%v", err, ctx.Err())
			}
		})
	}
}
