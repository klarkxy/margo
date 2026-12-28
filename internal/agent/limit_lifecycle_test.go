package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestBetweenTurnsCancellation(t *testing.T) {
	for _, expired := range []bool{false, true} {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		var saved TurnCheckpoint
		hints := make(chan WrapUpHint, 1)
		hints <- WrapUpHint{Cause: "soft_output", Text: "Finish soon."}
		stream := &fakeStreamer{responses: [][]llm.Event{toolEvents("noop", `{}`)}}
		cfg := RunConfig{Model: "m", Tools: []Tool{dummyTool{}}, MaxTurns: UnlimitedTurns, WrapUpSignal: hints,
			RemainingTime: func() (time.Duration, time.Duration, bool) {
				if expired && ctx.Err() != nil {
					return 0, time.Minute, true
				}
				return time.Minute, time.Minute, true
			},
			OnCheckpoint: func(cp TurnCheckpoint) {
				saved = cp
				cancel(errors.New("between turns"))
			},
		}
		res, err := Run(ctx, stream, cfg, []llm.Part{{Text: "task"}})
		if !errors.Is(err, context.Canceled) || saved.CompletedTurns != 1 || (res.Stats.StopReason == StopReasonDeadline) != expired || (len(saved.WrapUpCauses) == 0) != expired {
			t.Fatalf("expired=%v cause=%s turns=%d hints=%v err=%v", expired, res.Stats.StopReason, saved.CompletedTurns, saved.WrapUpCauses, err)
		}
	}
}

func TestResumedFinalTurnsExpireOnlyOnTimeout(t *testing.T) {
	for _, expired := range []bool{false, true} {
		ctx, cancel := context.WithCancelCause(t.Context())
		cp := TurnCheckpoint{Model: "m", CompletedTurns: 3, DisabledToolTurns: 1, WrapUpCauses: []string{"soft_turn"}, Messages: []llm.Message{llm.TextMessage("user", "survey")}}
		saved := cp
		cfg := RunConfig{
			Model: "m", MaxTurns: 5, Resume: &cp, TextCompletion: &TextCompletion{},
			OnStart: func(accepted *TurnCheckpoint) {
				if accepted == nil {
					t.Fatal("did not restore checkpoint")
				}
				cancel(errors.New("interrupted before the answer"))
			},
			OnCheckpoint: func(next TurnCheckpoint) { saved = next },
			RemainingTime: func() (time.Duration, time.Duration, bool) {
				if expired {
					return 0, time.Minute, true
				}
				return time.Minute, time.Minute, true
			},
		}
		res, err := Run(ctx, &fakeStreamer{}, cfg, []llm.Part{{Text: "survey"}})
		if !errors.Is(err, context.Canceled) || res.Stats.StopReason != StopReasonTurns || saved.CompletedTurns != 3 ||
			(saved.DisabledToolTurns == 0) != expired || (len(saved.WrapUpCauses) == 0) != expired {
			t.Fatalf("expired=%v stop=%s progress=%d refusals=%d hints=%v err=%v", expired, res.Stats.StopReason, saved.CompletedTurns, saved.DisabledToolTurns, saved.WrapUpCauses, err)
		}
	}
}

func TestHardWrapUpNeverReenablesTools(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason StopReason
	}{
		{"deadline", StopReasonDeadline}, {"tokens", StopReasonTokens},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			tool := callbackTool{name: "noop", schema: `{"type":"object"}`, fn: func(context.Context, json.RawMessage) (string, error) { n++; return "ok", nil }}
			stream := &fakeStreamer{responses: [][]llm.Event{
				toolEvents("noop", `{}`), toolEvents("noop", `{}`), toolEvents("noop", `{}`),
				textEvents("bad", "stop"), textEvents(`{"ok":true}`, "stop"),
			}}
			cfg := RunConfig{Model: "m", MaxTurns: 12, Tools: []Tool{tool}, Finish: func(text string) (json.RawMessage, error) {
				if !json.Valid([]byte(text)) {
					return nil, errors.New("expected JSON")
				}
				return json.RawMessage(text), nil
			}}
			if tc.reason == StopReasonDeadline {
				cfg.RemainingTime = func() (time.Duration, time.Duration, bool) {
					if n == 1 && len(stream.requests) == 1 {
						return time.Second, time.Minute, true
					}
					return time.Minute, time.Minute, true
				}
			} else {
				cfg.MaxTokens = 13
			}
			res, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
			if err != nil || n != 1 || len(stream.requests) != 5 || res.Stats.StopReason != tc.reason || res.Stats.FormatRetries != 1 {
				t.Fatalf("invocations=%d requests=%d stats=%+v err=%v", n, len(stream.requests), res.Stats, err)
			}
			for i, req := range stream.requests[1:] {
				if req.ToolChoice != llm.ToolChoiceNone || len(req.Tools) != 1 {
					t.Fatalf("turn %d lost no-tools constraint", i+2)
				}
			}
		})
	}
}

func TestRepeatedDisabledToolCallsStopWithPairedResults(t *testing.T) {
	stream := &fakeStreamer{}
	for range 12 {
		stream.responses = append(stream.responses, toolEvents("noop", `{}`))
	}
	res, err := Run(t.Context(), stream, RunConfig{Model: "m", Tools: []Tool{dummyTool{}}, ToolChoice: llm.ToolChoiceNone, MaxTurns: 20}, []llm.Part{{Text: "finish"}})
	if err == nil || !strings.Contains(err.Error(), "disabled tools") || len(stream.requests) != maxFormatRetries+1 {
		t.Fatalf("got %d requests, err=%v", len(stream.requests), err)
	}
	last := res.Messages[len(res.Messages)-1]
	if last.Role != "user" || len(last.Parts) != 1 || last.Parts[0].ToolResult == nil || !last.Parts[0].ToolResult.IsError {
		t.Fatalf("missing final rejection: %+v", last)
	}
}

func TestIndependentWrapUpHintsStaySoft(t *testing.T) {
	hints := make(chan WrapUpHint, 2)
	hints <- WrapUpHint{Cause: "soft_output", Text: "Finish your current check."}
	hints <- WrapUpHint{Cause: "soft_turn", Text: "Return results soon."}
	stream := &fakeStreamer{responses: [][]llm.Event{toolEvents("noop", `{}`), toolEvents("noop", `{}`), textEvents("ok", "stop")}}
	var events []TurnEvent
	res, err := Run(t.Context(), stream, RunConfig{Model: "m", Tools: []Tool{dummyTool{}}, MaxTurns: 12, WrapUpSignal: hints,
		Observer: ObserverFunc(func(ev TurnEvent) { events = append(events, ev) })}, []llm.Part{{Text: "task", Cache: true}})
	if err != nil || res.Stats.LimitReminderFired || len(events) != 3 || events[0].InjectedCause != "soft_output" || events[1].InjectedCause != "soft_turn" {
		t.Fatalf("stats=%+v events=%+v err=%v", res.Stats, events, err)
	}
	for _, req := range stream.requests {
		if req.ToolChoice != "" || len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Text != "task" || !req.Messages[0].Parts[0].Cache {
			t.Fatal("soft reminder modified the cache prefix or disabled tools")
		}
	}
}

func TestDisabledToolRetryLimitSurvivesCheckpoint(t *testing.T) {
	tool := &countingTool{name: "read_file"}
	var saved TurnCheckpoint
	cfg := RunConfig{
		Model: "m", MaxTurns: 12, Tools: []Tool{tool},
		Finish: func(text string) (json.RawMessage, error) {
			if !json.Valid([]byte(text)) {
				return nil, errors.New("invalid JSON")
			}
			return json.RawMessage(text), nil
		},
		OnCheckpoint: func(cp TurnCheckpoint) { saved = cp },
	}
	refused := toolEvents("read_file", `{"path":"a.go"}`)
	interrupted := &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour}
	first := &fakeStreamer{
		responses: [][]llm.Event{textEvents("invalid", "stop"), refused, refused, nil},
		errs:      []error{nil, nil, nil, interrupted},
	}
	initial := []llm.Part{{Kind: llm.PartText, Text: "task"}}
	if _, err := Run(t.Context(), first, cfg, initial); !errors.Is(err, interrupted) || saved.CompletedTurns != 0 || saved.FormatRetries != 0 || saved.DisabledToolTurns != 2 || len(saved.Messages) != 1 {
		t.Fatalf("unexpected interruption: turn=%d retries=%d err=%v", saved.CompletedTurns, saved.FormatRetries, err)
	}
	if got := saved.ToolFailureStreaks["read_file"]; got != 0 {
		t.Fatalf("disabled tool calls created a failure streak of %d", got)
	}
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var restored TurnCheckpoint
	if err = json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	cfg.Resume = &restored
	// Corrections are attempt-local. A new correction disables tools again,
	// but it must not grant two more retries to the same worker.
	second := &fakeStreamer{responses: [][]llm.Event{textEvents("invalid", "stop"), refused, textEvents(`{}`, "stop")}}
	res, err := Run(t.Context(), second, cfg, initial)
	if err == nil || !strings.Contains(err.Error(), "disabled tools") || len(second.requests) != 2 || second.requests[0].ToolChoice == llm.ToolChoiceNone || second.requests[1].ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("rejected tool retry budget reset: requests=%d err=%v", len(second.requests), err)
	}
	if tool.calls != 0 || res.Stats.FormatRetries != 1 || res.Stats.Turns != 2 || res.Usage != (llm.Usage{UncachedInput: 20, Output: 4}) {
		t.Fatalf("tool calls=%d stats=%+v delta=%+v", tool.calls, res.Stats, res.Usage)
	}
	last := res.Messages[len(res.Messages)-1]
	if last.Role != "user" || len(last.Parts) != 1 || last.Parts[0].ToolResult == nil || !last.Parts[0].ToolResult.IsError {
		t.Fatalf("missing rejection for resumed tool request: %+v", last)
	}
}

func TestBudgetOutputKeepsBilledStreamsAcrossResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tool := &countingTool{name: "read_file"}
		var saved TurnCheckpoint
		cfg := RunConfig{Model: "m", MaxTurns: 16, Tools: []Tool{tool}, OnCheckpoint: func(cp TurnCheckpoint) { saved = cp }}
		fail := func(usage llm.Usage, delay time.Duration) func(func(llm.Event, error) bool) {
			return func(yield func(llm.Event, error) bool) {
				if yield(llm.Event{Kind: llm.EventUsage, Usage: &usage}, nil) {
					yield(llm.Event{}, &llm.HTTPError{StatusCode: 503, RetryAfter: delay})
				}
			}
		}
		// First request fails within a turn, the retry completes the tool
		// round, and the next request fails with billed reasoning only.
		stream := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
			fail(llm.Usage{Reasoning: 11}, time.Millisecond),
			func(yield func(llm.Event, error) bool) {
				for _, ev := range toolEvents("read_file", `{"path":"a.go"}`) {
					if !yield(ev, nil) {
						return
					}
				}
			},
			fail(llm.Usage{Reasoning: 7}, time.Hour),
		}}
		initial := []llm.Part{{Kind: llm.PartText, Text: "review"}}
		first, err := Run(t.Context(), stream, cfg, initial)
		want := llm.Usage{UncachedInput: 10, Output: 2, Reasoning: 18}
		if err == nil || first.Usage != want || saved.CompletedTurns != 1 || saved.PriorUsage != want || saved.PriorBudgetOutput() != 20 || len(saved.Messages) != 3 {
			t.Fatalf("failed attempts: err=%v usage=%+v turn=%d prior=%+v budget=%d messages=%d", err, first.Usage, saved.CompletedTurns, saved.PriorUsage, saved.PriorBudgetOutput(), len(saved.Messages))
		}
		cfg.Resume = &saved
		next := &fakeStreamer{responses: [][]llm.Event{textEvents("ok", "stop")}}
		res, err := Run(t.Context(), next, cfg, initial)
		if err != nil || res.Usage != (llm.Usage{UncachedInput: 10, Output: 2}) || res.Stats.Turns != 2 || tool.calls != 1 {
			t.Fatalf("resume: err=%v usage=%+v turns=%d tools=%d", err, res.Usage, res.Stats.Turns, tool.calls)
		}
	})
}
