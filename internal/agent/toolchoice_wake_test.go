package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

type recordingStreamer struct {
	reqs []llm.Request
	run  func(turn int, req llm.Request) iter.Seq2[llm.Event, error]
}

func (s *recordingStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.reqs = append(s.reqs, req)
	return s.run(len(s.reqs), req)
}

type dummyTool struct{}

func (dummyTool) Name() string                                          { return "noop" }
func (dummyTool) Description() string                                   { return "noop" }
func (dummyTool) Schema() json.RawMessage                               { return json.RawMessage(`{"type":"object"}`) }
func (dummyTool) Call(context.Context, json.RawMessage) (string, error) { return "ok", nil }

func TestToolChoiceNoneOnFormatRetryAndFinalTurn(t *testing.T) {
	st := &recordingStreamer{
		run: func(turn int, req llm.Request) iter.Seq2[llm.Event, error] {
			return func(yield func(llm.Event, error) bool) {
				if turn == 1 {
					yield(llm.Event{Kind: llm.EventTextDelta, Text: "not-json"}, nil)
				} else {
					yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"ok":true}`}, nil)
				}
				yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
			}
		},
	}
	cfg := RunConfig{
		Model:    "m",
		System:   "sys",
		Tools:    []Tool{dummyTool{}},
		MaxTurns: 5,
		Finish: func(text string) (json.RawMessage, error) {
			if text != `{"ok":true}` {
				return nil, errors.New("bad json")
			}
			return json.RawMessage(text), nil
		},
	}
	if _, err := Run(context.Background(), st, cfg, []llm.Part{{Kind: llm.PartText, Text: "go"}}); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(st.reqs) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(st.reqs))
	}
	if st.reqs[0].ToolChoice != "" {
		t.Fatalf("expected turn 1 ToolChoice empty, got %q", st.reqs[0].ToolChoice)
	}
	if st.reqs[1].ToolChoice != llm.ToolChoiceNone || len(st.reqs[1].Tools) != 1 {
		t.Fatalf("expected format retry turn to set ToolChoice=none while preserving Tools, got choice=%q tools=%d", st.reqs[1].ToolChoice, len(st.reqs[1].Tools))
	}
}

func TestOnFirstResponseFiresBeforeEventDone(t *testing.T) {
	woke := make(chan struct{})
	gate := make(chan struct{})
	st := &recordingStreamer{
		run: func(turn int, req llm.Request) iter.Seq2[llm.Event, error] {
			return func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "hello"}, nil)
				<-gate
				yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
			}
		},
	}
	done := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), st, RunConfig{
			Model:  "m",
			System: "sys",
			OnFirstResponse: func() {
				close(woke)
			},
		}, []llm.Part{{Kind: llm.PartText, Text: "go"}})
		done <- err
	}()
	<-woke
	close(gate)
	if err := <-done; err != nil {
		t.Fatalf("Run failed: %v", err)
	}
}

func TestDisabledToolsAreNeverInvokedEvenIfProviderIgnoresChoice(t *testing.T) {
	for _, retry := range []bool{false, true} {
		choice := llm.ToolChoiceNone
		turns := [][]llm.Event{toolEvents("noop", `{}`), textEvents(`{"ok":true}`, "stop")}
		if retry {
			choice = ""
			turns = append([][]llm.Event{textEvents("bad", "stop")}, turns...)
		}
		st := &fakeStreamer{responses: turns}
		invoked := false
		tool := callbackTool{name: "noop", schema: `{"type":"object"}`, fn: func(context.Context, json.RawMessage) (string, error) {
			invoked = true
			return "unexpected", nil
		}}
		res, err := Run(t.Context(), st, RunConfig{
			Model: "m", Tools: []Tool{tool}, ToolChoice: choice, MaxTurns: 6,
			Finish: func(text string) (json.RawMessage, error) {
				if !json.Valid([]byte(text)) {
					return nil, errors.New("expected JSON")
				}
				return json.RawMessage(text), nil
			},
		}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil || invoked || res.Text != `{"ok":true}` {
			t.Fatalf("retry=%t invoked=%t result=%q err=%v", retry, invoked, res.Text, err)
		}
		req := st.requests[len(st.requests)-1]
		results := toolResultsFromReq(req)
		if len(req.Tools) != 1 || len(results) != 1 || !results[0].IsError || results[0].ToolUseID != "call-1" ||
			!strings.Contains(results[0].Content, "disabled") {
			t.Fatalf("missing tool definition or paired rejection: %+v", req)
		}
	}
}
