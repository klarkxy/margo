package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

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
