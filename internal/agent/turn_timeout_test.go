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
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		stream := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
			func(yield func(llm.Event, error) bool) {
				time.Sleep(time.Minute + time.Second)
				for _, ev := range textEvents("late answer", "stop") {
					if !yield(ev, nil) {
						return
					}
				}
			},
		}}
		var billed llm.Usage
		reply, usage, err := callWithRetries(ctx, stream, llm.Request{}, streamOptions{failedUsage: func(u llm.Usage) { billed.Add(u) }})
		if !errors.Is(err, context.DeadlineExceeded) || stream.calls != 1 || assistantText(reply.message) != "" || billed != usage ||
			usage != (llm.Usage{UncachedInput: 10, Output: 2}) {
			t.Fatalf("calls=%d reply=%+v billed=%+v usage=%+v err=%v", stream.calls, reply, billed, usage, err)
		}
	})
}

func TestFlashRecoveryAtParentDeadlineKeepsUsageAndToolHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		s := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			func(n int, _ llm.Request, yield func(llm.Event, error) bool) {
				var events []llm.Event
				switch n {
				case 0:
					events = toolEvents("read_file", `{"path":"x"}`)
				case 1:
					time.Sleep(time.Minute)
					yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{CacheRead: 40, Output: 60, Reasoning: 60}}, nil)
					yield(llm.Event{Kind: llm.EventDone, StopReason: "length"}, nil)
					return
				default:
					// Exceeds the parent's deadline while replying to length recovery.
					time.Sleep(time.Minute + time.Second)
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
		res, err := Run(ctx, s, cfg, task)
		if !errors.Is(err, context.DeadlineExceeded) || llm.IsFailoverEligibleError(err) || res.Text != "" ||
			len(s.calls) != 3 || res.Stats.FormatRetries != 1 || res.Stats.ToolCalls["read_file"] != 1 {
			t.Fatalf("calls=%d stats=%+v text=%q err=%v", len(s.calls), res.Stats, res.Text, err)
		}
		before, replay := s.calls[1].req, s.calls[2].req
		if before.MaxTokens != 500 || replay.MaxTokens != 400 || !strings.Contains(lastUserText(t, replay), "Output limit reached") {
			t.Fatalf("replay escaped the remaining budget: before=%d replay=%d", before.MaxTokens, replay.MaxTokens)
		}
		want := llm.Usage{UncachedInput: 20, CacheRead: 40, Output: 64, Reasoning: 60}
		if res.Usage != want || saved.PriorUsage != want || saved.PriorBudgetOutput() != 64 ||
			!saved.FlashRecoveryUsed || saved.CompletedTurns != 1 || !reflect.DeepEqual(saved.Messages, before.Messages) {
			t.Fatalf("late response altered history or lost usage: result=%+v checkpoint=%+v used=%v", res.Usage, saved.PriorUsage, saved.FlashRecoveryUsed)
		}

		cfg.Resume = &saved
		next := flashStreamer{&fakeStreamer{responses: [][]llm.Event{textEvents("", "length"), textEvents("ok", "stop")}}}
		got, err := Run(t.Context(), next, cfg, task)
		if err != nil || got.Text != "ok" || got.Usage.Total() != 24 || len(next.requests) != 2 ||
			next.requests[0].MaxTokens != cfg.MaxTokens-want.Total() || strings.Contains(lastUserText(t, next.requests[1]), "Output limit reached") {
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
		for range 36 {
			select {
			case <-ctx.Done():
				yield(llm.Event{}, ctx.Err())
				return
			case <-ticker.C:
				if !yield(llm.Event{Kind: llm.EventReasoningDelta, Text: "."}, nil) {
					return
				}
			}
		}
		if yield(llm.Event{Kind: llm.EventTextDelta, Text: "done"}, nil) {
			yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
		}
	}
}

func TestActiveReplayOnlyBoundedByParentDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{3 * time.Minute, 15 * time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			s := &trickleStreamer{}
			start := time.Now()
			res, err := Run(ctx, s, RunConfig{Model: "test"}, []llm.Part{{Text: "review"}})
			if s.calls != 2 || res.Usage.Output != 24 {
				t.Fatalf("calls=%d elapsed=%s result=%+v err=%v", s.calls, time.Since(start), res, err)
			}
			if timeout == 3*time.Minute {
				if !errors.Is(err, context.DeadlineExceeded) || llm.IsFailoverEligibleError(err) || time.Since(start) != timeout || res.Text != "" {
					t.Fatalf("parent deadline changed: %v", err)
				}
			} else if err != nil || res.Text != "done" || time.Since(start) < 11*time.Minute {
				t.Fatalf("active replay ended after %s: text=%q err=%v", time.Since(start), res.Text, err)
			}
		})
	}
}

func TestLogicalTurnTimeoutStopsRunawayStreamAndChargesUsageOnce(t *testing.T) {
	t.Run("runaway trickle stream hits logical turn ceiling without unwrapping DeadlineExceeded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
			defer cancel()
			turnAware := &turnAwareTrickleStreamer{toolFirst: true}
			var saved TurnCheckpoint
			var failedEvents int
			var failedSum llm.Usage
			cfg := runCfg()
			cfg.Model = "test"
			cfg.TurnTimeout = 10 * time.Minute
			cfg.OnCheckpoint = func(cp TurnCheckpoint) { saved = cp }
			cfg.OnLiveEvent = func(ev LiveEvent) {
				if ev.Kind == LiveEventFailedUsage && ev.Usage != nil {
					failedEvents++
					failedSum.Add(*ev.Usage)
				}
			}
			start := time.Now()
			res, err := Run(ctx, turnAware, cfg, []llm.Part{{Text: "review"}})
			var turnErr *llm.TurnTimeoutError
			if !errors.As(err, &turnErr) {
				t.Fatalf("err = %v, want *llm.TurnTimeoutError", err)
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				t.Fatalf("TurnTimeoutError must not unwrap to context deadline/cancel: %v", err)
			}
			if !llm.IsTransientError(err) || !llm.IsFailoverEligibleError(err) {
				t.Fatalf("TurnTimeoutError must be transient and failover-eligible: %v", err)
			}
			if turnErr.Timeout != 10*time.Minute || turnErr.Elapsed != 10*time.Minute || turnErr.Retries != 0 {
				t.Fatalf("turnErr = %+v, want timeout=10m elapsed=10m retries=0", turnErr)
			}
			if elapsed := time.Since(start); elapsed != 10*time.Minute {
				t.Fatalf("elapsed = %s, want 10m", elapsed)
			}
			if turnAware.calls != 2 {
				t.Fatalf("calls = %d, want 2 (1 tool turn + 1 timed-out turn, no same-turn retry)", turnAware.calls)
			}
			wantTurn1 := llm.Usage{UncachedInput: 10, Output: 2}
			wantFailed := llm.Usage{UncachedInput: 50, Output: 12}
			wantTotal := wantTurn1
			wantTotal.Add(wantFailed)
			if res.Usage != wantTotal || failedEvents != 1 || failedSum != wantFailed {
				t.Fatalf("double or missing failed usage: res.Usage=%+v failedEvents=%d failedSum=%+v", res.Usage, failedEvents, failedSum)
			}
			if res.Stats.StopReason != StopReasonNone {
				t.Fatalf("StopReason = %q, want empty (not StopReasonDeadline)", res.Stats.StopReason)
			}
			// Prior completed turn checkpoint must be preserved (not expired) with failed usage accounted once.
			if saved.CompletedTurns != 1 || saved.PriorUsage != wantTotal || !saved.ValidFor("test", 0) {
				t.Fatalf("checkpoint corrupted or expired on TurnTimeoutError: %+v", saved)
			}
			if len(res.Messages) != 3 {
				t.Fatalf("partial timed-out output appended to history: len(Messages)=%d, want 3", len(res.Messages))
			}
		})
	})

	t.Run("logical turn shares one ceiling across retries and backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			original := retryJitter
			defer func() { retryJitter = original }()
			retryJitter = func(time.Duration) time.Duration { return 0 }

			s := &ctxRetrySequenceStreamer{attempts: []func(context.Context, func(llm.Event, error) bool){
				func(ctx context.Context, yield func(llm.Event, error) bool) {
					yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 4}}, nil)
					select {
					case <-time.After(6 * time.Minute):
						yield(llm.Event{}, &llm.HTTPError{StatusCode: 503})
					case <-ctx.Done():
						yield(llm.Event{}, ctx.Err())
					}
				},
				func(ctx context.Context, yield func(llm.Event, error) bool) {
					yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 20, Output: 6}}, nil)
					<-ctx.Done()
					yield(llm.Event{}, ctx.Err())
				},
			}}
			var billed llm.Usage
			var billedCount int
			start := time.Now()
			_, usage, err := callWithRetries(t.Context(), s, llm.Request{Model: "m"}, streamOptions{
				turnTimeout: 10 * time.Minute,
				failedUsage: func(u llm.Usage) {
					billedCount++
					billed.Add(u)
				},
			})
			var turnErr *llm.TurnTimeoutError
			if !errors.As(err, &turnErr) || turnErr.Timeout != 10*time.Minute || turnErr.Retries != 1 {
				t.Fatalf("err = %v (%+v), want TurnTimeoutError(10m, retries=1)", err, turnErr)
			}
			if s.calls != 2 || time.Since(start) != 10*time.Minute {
				t.Fatalf("calls=%d elapsed=%s, want calls=2 elapsed=10m", s.calls, time.Since(start))
			}
			wantUsage := llm.Usage{UncachedInput: 30, Output: 10}
			if usage != wantUsage || billed != wantUsage || billedCount != 2 {
				t.Fatalf("usage=%+v billed=%+v billedCount=%d, want %+v (2 events)", usage, billed, billedCount, wantUsage)
			}
		})
	})

	t.Run("parent deadline takes precedence over longer TurnTimeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			s := &turnAwareTrickleStreamer{}
			start := time.Now()
			_, err := Run(ctx, s, RunConfig{Model: "test", TurnTimeout: 10 * time.Minute}, []llm.Part{{Text: "review"}})
			var turnErr *llm.TurnTimeoutError
			if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &turnErr) || llm.IsFailoverEligibleError(err) {
				t.Fatalf("parent deadline misclassified: err=%v", err)
			}
			if time.Since(start) != 3*time.Minute {
				t.Fatalf("elapsed=%s, want 3m", time.Since(start))
			}
		})
	})

	t.Run("parent cancellation with TurnTimeout never returns TurnTimeoutError", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := &ctxRetrySequenceStreamer{attempts: []func(context.Context, func(llm.Event, error) bool){
				func(streamCtx context.Context, yield func(llm.Event, error) bool) {
					time.AfterFunc(30*time.Second, cancel)
					<-streamCtx.Done()
					yield(llm.Event{}, streamCtx.Err())
				},
			}}
			_, err := Run(ctx, s, RunConfig{Model: "test", TurnTimeout: 10 * time.Minute}, []llm.Part{{Text: "review"}})
			var turnErr *llm.TurnTimeoutError
			if !errors.Is(err, context.Canceled) || errors.As(err, &turnErr) || llm.IsFailoverEligibleError(err) || llm.IsTransientError(err) {
				t.Fatalf("parent cancellation misclassified: err=%v", err)
			}
		})
	})

	t.Run("exhausted active budget is not misclassified as TurnTimeoutError", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &ctxRetrySequenceStreamer{attempts: []func(context.Context, func(llm.Event, error) bool){
				func(ctx context.Context, yield func(llm.Event, error) bool) {
					<-ctx.Done()
					yield(llm.Event{}, ctx.Err())
				},
			}}
			start := time.Now()
			_, _, err := callWithRetries(t.Context(), s, llm.Request{Model: "m"}, streamOptions{
				turnTimeout: 5 * time.Minute,
				remainingTime: func() (time.Duration, time.Duration, bool) {
					rem := max(0, 5*time.Minute-time.Since(start))
					return rem, 5 * time.Minute, true
				},
			})
			var turnErr *llm.TurnTimeoutError
			if !errors.Is(err, ErrActiveBudgetExhausted) || !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &turnErr) {
				t.Fatalf("err = %v, want ErrActiveBudgetExhausted (not TurnTimeoutError)", err)
			}
		})
	})

	t.Run("late terminal reply concurrent with TurnTimeout charges usage once and discards text", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &ctxRetrySequenceStreamer{attempts: []func(context.Context, func(llm.Event, error) bool){
				func(_ context.Context, yield func(llm.Event, error) bool) {
					time.Sleep(time.Minute + time.Second)
					for _, ev := range textEvents("late answer", "stop") {
						if !yield(ev, nil) {
							return
						}
					}
				},
			}}
			var billed llm.Usage
			var billedCount int
			reply, usage, err := callWithRetries(t.Context(), s, llm.Request{Model: "m"}, streamOptions{
				turnTimeout: time.Minute,
				failedUsage: func(u llm.Usage) {
					billedCount++
					billed.Add(u)
				},
			})
			var turnErr *llm.TurnTimeoutError
			if !errors.As(err, &turnErr) || errors.Is(err, context.DeadlineExceeded) ||
				assistantText(reply.message) != "" || billedCount != 1 || billed != usage ||
				usage != (llm.Usage{UncachedInput: 10, Output: 2}) {
				t.Fatalf("reply=%+v billed=%+v count=%d usage=%+v err=%v", reply, billed, billedCount, usage, err)
			}
		})
	})
}

type turnAwareTrickleStreamer struct {
	toolFirst bool
	calls     int
}

func (s *turnAwareTrickleStreamer) Stream(ctx context.Context, _ llm.Request) iter.Seq2[llm.Event, error] {
	s.calls++
	call := s.calls
	return func(yield func(llm.Event, error) bool) {
		if s.toolFirst && call == 1 {
			for _, ev := range toolEvents("read_file", `{"path":"x"}`) {
				if !yield(ev, nil) {
					return
				}
			}
			return
		}
		if !yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 12}}, nil) {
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
				if !yield(llm.Event{Kind: llm.EventReasoningDelta, Text: "."}, nil) {
					return
				}
			}
		}
	}
}

type ctxRetrySequenceStreamer struct {
	calls    int
	attempts []func(context.Context, func(llm.Event, error) bool)
}

func (s *ctxRetrySequenceStreamer) Stream(ctx context.Context, _ llm.Request) iter.Seq2[llm.Event, error] {
	idx := s.calls
	s.calls++
	return func(yield func(llm.Event, error) bool) {
		if idx < len(s.attempts) {
			s.attempts[idx](ctx, yield)
		}
	}
}
