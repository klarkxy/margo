package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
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

type idleMetrics struct{ StreamMetrics }

func (m *idleMetrics) OnStreamMetrics(s StreamMetrics) { m.Add(s) }

func TestSilentIdleRetryRechecksBudgetAfterCallbacks(t *testing.T) {
	for _, callback := range []string{"failover", "retry", "active budget", "late cancellation"} {
		t.Run(callback, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const idle = time.Minute
				const budget = idle + 2050*time.Millisecond
				original := retryJitter
				defer func() { retryJitter = original }()
				retryJitter = func(time.Duration) time.Duration { return 0 }
				start := time.Now()
				ctx := t.Context()
				var cancel context.CancelFunc
				var metrics idleMetrics
				opts := streamOptions{observer: &metrics}
				if callback == "active budget" || callback == "late cancellation" {
					ctx, cancel = context.WithCancel(ctx)
					if callback == "active budget" {
						time.AfterFunc(budget, cancel)
					}
					opts.remainingTime = func() (time.Duration, time.Duration, bool) {
						return budget - time.Since(start), budget, true
					}
				} else {
					ctx, cancel = context.WithTimeout(ctx, budget)
				}
				defer cancel()
				if callback == "failover" {
					opts.canFailover = func() bool {
						time.Sleep(100 * time.Millisecond)
						return false
					}
				} else {
					opts.retry = func(error, retryInfo) { time.Sleep(100 * time.Millisecond) }
				}
				s := &fakeStreamer{
					delays:    []time.Duration{idle},
					errs:      []error{&llm.StreamIdleError{Idle: idle}},
					responses: [][]llm.Event{nil, textEvents("unexpected", "stop")},
				}
				_, usage, err := callWithRetries(ctx, s, llm.Request{IdleTimeout: idle}, opts)
				wantErr, wait := ctx.Err(), int64(1950)
				if callback == "late cancellation" {
					// The active budget has expired but its cancel function has not run.
					wantErr, wait = context.DeadlineExceeded, 2000
				}
				want := StreamMetrics{IdleBeforeOutput: StreamIdleMetrics{Count: 1, RetryWaitMs: wait}, RetryWaitMs: wait}
				if len(s.requests) != 1 || wantErr == nil || !errors.Is(err, wantErr) ||
					time.Since(start) != idle+100*time.Millisecond+time.Duration(wait)*time.Millisecond ||
					metrics.StreamMetrics != want || usage != (llm.Usage{}) {
					t.Fatalf("calls=%d elapsed=%s metrics=%+v usage=%+v err=%v", len(s.requests), time.Since(start), metrics, usage, err)
				}
			})
		})
	}
}

type idleTransport func(*http.Request) (*http.Response, error)

func (f idleTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIdleRetryUsesTransportProgress(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, frame string
		progress              bool
	}{
		{"chat arguments", llm.ProtocolOpenAIChat, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`, true},
		{"responses arguments", llm.ProtocolOpenAIResponses, `{"type":"response.function_call_arguments.delta","item_id":"a","delta":"{}"}`, true},
		{"summary", llm.ProtocolOpenAIResponses, `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"first"}]}}`, true},
		{"reasoning", llm.ProtocolOpenAIResponses, `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"detail"}]}}`, true},
		{"redacted", llm.ProtocolAnthropic, `{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"opaque"}}`, true},
		{"metadata", llm.ProtocolOpenAIResponses, `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"a","status":"completed"}}`, false},
		{"blank", llm.ProtocolOpenAIResponses, `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","summary":[{"type":"summary_text","text":" "}]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const idle = time.Minute
				original := retryJitter
				defer func() { retryJitter = original }()
				retryJitter = func(time.Duration) time.Duration { return 0 }
				r, w := io.Pipe()
				defer w.Close()
				go func() {
					time.Sleep(10 * time.Second)
					_, _ = io.WriteString(w, "data: "+tc.frame+"\n\n")
				}()
				client := &llm.Client{
					Provider: llm.Provider{Protocol: tc.protocol, BaseURL: "https://provider.invalid", APIKey: "test-key"},
					HTTPClient: &http.Client{Transport: idleTransport(func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusOK, Body: r}, nil
					})},
				}
				s := &scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
					func(_ int, req llm.Request, yield func(llm.Event, error) bool) {
						client.Stream(t.Context(), req)(yield)
					},
					func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
						for _, ev := range textEvents("ok", "stop") {
							if !yield(ev, nil) {
								return
							}
						}
					},
				}}
				var metrics idleMetrics
				start := time.Now()
				req := llm.Request{Model: "m", Effort: "high", IdleTimeout: idle}
				reply, failed, err := callWithRetries(t.Context(), s, req, streamOptions{observer: &metrics})
				effort, elapsed := "high", idle+time.Second
				want := StreamMetrics{IdleBeforeOutput: StreamIdleMetrics{Count: 1, RetryWaitMs: 1000}, Retries: 1, RetryWaitMs: 1000}
				if tc.progress {
					effort, elapsed = "low", idle+12*time.Second
					want = StreamMetrics{IdleAfterOutput: StreamIdleMetrics{Count: 1, RetryWaitMs: 2000}, Retries: 1, RetryWaitMs: 2000}
				}
				if err != nil || len(s.calls) != 2 || s.calls[1].req.Effort != effort || metrics.StreamMetrics != want ||
					time.Since(start) != elapsed || failed != (llm.Usage{}) || reply.usage != (llm.Usage{UncachedInput: 10, Output: 2}) {
					t.Fatalf("calls=%+v metrics=%+v elapsed=%s failed=%+v usage=%+v err=%v", s.calls, metrics, time.Since(start), failed, reply.usage, err)
				}
			})
		})
	}
}

func TestBeforeHeadersFastFailoverWhenBackupHealthy(t *testing.T) {
	for _, tc := range []struct {
		name          string
		beforeHeaders bool
		canFailover   bool
		billed        bool
		partial       bool
		wantCalls     int
		wantErr       bool
	}{
		{name: "before headers with healthy backup fails over after 1 idle", beforeHeaders: true, canFailover: true, wantCalls: 1, wantErr: true},
		{name: "before headers without backup still retries once", beforeHeaders: true, canFailover: false, wantCalls: 2, wantErr: false},
		{name: "after headers with healthy backup still retries once", beforeHeaders: false, canFailover: true, wantCalls: 2, wantErr: false},
		{name: "before headers with usage still retries once", beforeHeaders: true, canFailover: true, billed: true, wantCalls: 2, wantErr: false},
		{name: "before headers with partial output still retries once", beforeHeaders: true, canFailover: true, partial: true, wantCalls: 2, wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const idle = 2 * time.Minute
				original := retryJitter
				defer func() { retryJitter = original }()
				retryJitter = func(time.Duration) time.Duration { return 0 }

				var metrics idleMetrics
				s := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
					func(yield func(llm.Event, error) bool) {
						if tc.billed {
							yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 5}}, nil)
						}
						if tc.partial {
							yield(llm.Event{Kind: llm.EventTextDelta, Text: "partial"}, nil)
						}
						time.Sleep(idle)
						yield(llm.Event{}, &llm.StreamIdleError{Idle: idle, BeforeHeaders: tc.beforeHeaders})
					},
					func(yield func(llm.Event, error) bool) {
						for _, ev := range textEvents("recovered", "stop") {
							if !yield(ev, nil) {
								return
							}
						}
					},
				}}
				start := time.Now()
				reply, _, err := callWithRetries(t.Context(), s, llm.Request{Model: "m", IdleTimeout: idle}, streamOptions{
					observer:    &metrics,
					canFailover: func() bool { return tc.canFailover },
				})
				elapsed := time.Since(start)
				if s.calls != tc.wantCalls {
					t.Fatalf("calls = %d, want %d (elapsed=%s, err=%v)", s.calls, tc.wantCalls, elapsed, err)
				}
				if tc.wantErr {
					var idleErr *llm.StreamIdleError
					if !errors.As(err, &idleErr) || !idleErr.BeforeHeaders || !llm.IsFailoverEligibleError(err) {
						t.Fatalf("err = %v, want failover-eligible BeforeHeaders StreamIdleError", err)
					}
					if elapsed != idle || metrics.IdleBeforeHeaders.Count != 1 || metrics.RetryWaitMs != 0 {
						t.Fatalf("fast-failover burned extra time: elapsed=%s metrics=%+v", elapsed, metrics)
					}
				} else if err != nil || assistantText(reply.message) != "recovered" {
					t.Fatalf("expected retry recovery, got text=%q err=%v", assistantText(reply.message), err)
				}
			})
		})
	}
}
