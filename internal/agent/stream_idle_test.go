package agent

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestSilentIdleRetryKeepsRequestAndEffort(t *testing.T) {
	for _, headers := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			const idle = 2 * time.Minute
			original := retryJitter
			defer func() { retryJitter = original }()
			retryJitter = func(time.Duration) time.Duration { return 0 }
			start := time.Now()
			s := &fakeStreamer{
				delays:    []time.Duration{idle},
				errs:      []error{&llm.StreamIdleError{Idle: idle, BeforeHeaders: headers}},
				responses: [][]llm.Event{nil, toolEvents("read_file", `{"path":"x"}`), textEvents("done", "stop")},
			}
			cfg := runCfg()
			cfg.Effort, cfg.IdleTimeout = "high", idle
			res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "review"}})
			if err != nil || len(s.requests) != 3 || res.Text != "done" || res.Stats.StreamDrops != 1 || res.Stats.Turns != 2 {
				t.Fatalf("calls=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
			}
			if !reflect.DeepEqual(s.requests[0], s.requests[1]) || s.requests[2].Effort != cfg.Effort {
				t.Errorf("silent timeout changed request or capped subsequent effort: %q, %q, %q",
					s.requests[0].Effort, s.requests[1].Effort, s.requests[2].Effort)
			}
			if wait := time.Since(start) - idle; wait != retryBaseDelay/2 {
				t.Errorf("minimum silent retry wait = %s, want %s", wait, retryBaseDelay/2)
			}
		})
	}
}

func TestStreamRetryDoesNotStartAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := &retrySequenceStreamer{}
	_, _, err := callWithRetries(ctx, s, llm.Request{}, streamOptions{})
	if !errors.Is(err, context.Canceled) || s.calls != 0 {
		t.Fatalf("calls=%d err=%v", s.calls, err)
	}
}

func TestSilentIdleRetryRespectsOriginalWaitAndBudgets(t *testing.T) {
	for _, tc := range []struct {
		name                                                   string
		failover, billed, partial, maxJitter, deadline, active bool
		rejection                                              error
		wait                                                   time.Duration
	}{
		{name: "upper bound", maxJitter: true, wait: 2500 * time.Millisecond},
		{name: "failover", failover: true, wait: 2 * time.Second},
		{name: "retry after", rejection: &llm.HTTPError{StatusCode: 429, RetryAfter: 8 * time.Second}, wait: 8 * time.Second},
		{name: "truncation", rejection: &llm.StreamClosedError{Truncated: true}, wait: 2 * time.Second},
		{name: "reported usage", billed: true, wait: 2 * time.Second},
		{name: "partial response", partial: true, wait: 2 * time.Second},
		{name: "parent deadline", deadline: true, wait: 1500 * time.Millisecond},
		{name: "active time", active: true, wait: 1500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const idle = time.Minute
				original := retryJitter
				defer func() { retryJitter = original }()
				retryJitter = func(maxExtra time.Duration) time.Duration {
					if tc.maxJitter {
						return maxExtra
					}
					return 0
				}
				start := time.Now()
				ctx := t.Context()
				cfg := runCfg()
				cfg.IdleTimeout = idle
				cfg.CanFailover = func() bool { return tc.failover }
				if tc.deadline {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, idle+tc.wait)
					defer cancel()
				}
				if tc.active {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
					time.AfterFunc(idle+tc.wait, cancel)
					cfg.RemainingTime = func() (time.Duration, time.Duration, bool) {
						return idle + tc.wait - time.Since(start), idle + tc.wait, true
					}
				}
				s := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
					func(yield func(llm.Event, error) bool) {
						if tc.billed {
							yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 7}}, nil)
						}
						if tc.partial {
							yield(llm.Event{Kind: llm.EventTextDelta, Text: "partial"}, nil)
						}
						time.Sleep(idle)
						yield(llm.Event{}, errors.Join(tc.rejection, &llm.StreamIdleError{Idle: idle}))
					},
					func(yield func(llm.Event, error) bool) {
						yield(llm.Event{Kind: llm.EventTextDelta, Text: "done"}, nil)
						yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
					},
				}}
				res, err := Run(ctx, s, cfg, []llm.Part{{Text: "review"}})
				if got := time.Since(start) - idle; got != tc.wait {
					t.Fatalf("wait = %s, want %s", got, tc.wait)
				}
				if tc.active || tc.deadline {
					if s.calls != 1 || !errors.Is(err, ctx.Err()) || llm.IsFailoverEligibleError(err) {
						t.Fatalf("cancellation: calls=%d err=%v", s.calls, err)
					}
				} else if s.calls != 2 || err != nil || res.Text != "done" || tc.billed && res.Usage.UncachedInput != 7 {
					t.Fatalf("recovery: calls=%d usage=%+v err=%v", s.calls, res.Usage, err)
				}
			})
		})
	}
}
