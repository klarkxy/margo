package agent

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type observerScriptedStreamer struct {
	turns   [][]llm.Event
	turnIdx int
}

func (s *observerScriptedStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	idx := s.turnIdx
	s.turnIdx++
	if idx >= len(s.turns) {
		idx = len(s.turns) - 1
	}
	events := s.turns[idx]
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

type observerStubTool struct {
	name   string
	schema json.RawMessage
	call   func(ctx context.Context, args json.RawMessage) (string, error)
}

func (t observerStubTool) Name() string            { return t.name }
func (t observerStubTool) Description() string     { return t.name }
func (t observerStubTool) Schema() json.RawMessage { return t.schema }
func (t observerStubTool) ReadOnly() bool          { return true }
func (t observerStubTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	return t.call(ctx, args)
}

func TestAgentObserverCapturesCausesTimingsAndToolRecords(t *testing.T) {
	t.Run("search_checkpoint_and_format_retry_and_tools", func(t *testing.T) {
		var observed []TurnEvent
		readTool := observerStubTool{
			name:   "read_file",
			schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"}}}`),
			call: func(ctx context.Context, args json.RawMessage) (string, error) {
				time.Sleep(2 * time.Millisecond)
				return "a.go (lines 1-20 of 100)\n" + strings.Repeat("line\n", 20), nil
			},
		}
		grepTool := observerStubTool{
			name:   "grep",
			schema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"}}}`),
			call: func(ctx context.Context, args json.RawMessage) (string, error) {
				return "Found 0 matches in 0 files (showing 0, offset 0)\n", nil
			},
		}
		streamer := &observerScriptedStreamer{
			turns: [][]llm.Event{
				// Turn 1: tool call -> triggers search_checkpoint (SearchCheckpointAfter=1)
				{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "t1", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go","start_line":1,"end_line":20}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 1, ID: "t2", Name: "grep"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 1, Args: `{"pattern":"missing"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 1}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 1000, Output: 50}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				},
				// Turn 2: invalid JSON -> triggers format_retry; omit usage to test EstimatedPromptTokens
				{
					{Kind: llm.EventTextDelta, Text: "not-json"},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
				// Turn 3: valid JSON
				{
					{Kind: llm.EventTextDelta, Text: `{"ok":true}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 200, CacheRead: 900, Output: 20}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
			},
		}
		res, err := Run(context.Background(), streamer, RunConfig{
			Model:                 "fake",
			System:                "system prompt",
			Tools:                 []Tool{readTool, grepTool},
			MaxTurns:              10,
			SearchCheckpointAfter: 1,
			Finish: func(text string) (json.RawMessage, error) {
				if !strings.HasPrefix(text, "{") {
					return nil, context.DeadlineExceeded
				}
				return json.RawMessage(text), nil
			},
			Observer: ObserverFunc(func(ev TurnEvent) {
				observed = append(observed, ev)
			}),
		}, []llm.Part{{Kind: llm.PartText, Text: "start"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Stats.Turns != 3 || len(observed) != 3 {
			t.Fatalf("turns=%d observed=%d, want 3", res.Stats.Turns, len(observed))
		}
		if observed[0].InjectedCause != "search_checkpoint" {
			t.Fatalf("turn 1 InjectedCause = %q, want search_checkpoint", observed[0].InjectedCause)
		}
		if len(observed[0].ToolCalls) != 2 || observed[0].ToolCalls[0].ReadPath != "a.go" || !observed[0].ToolCalls[1].ZeroMatch {
			t.Fatalf("unexpected turn 1 ToolCalls: %+v", observed[0].ToolCalls)
		}
		if observed[0].ToolDuration <= 0 || observed[0].ToolCalls[0].Duration <= 0 {
			t.Fatalf("expected positive tool duration, got wall=%v call0=%v", observed[0].ToolDuration, observed[0].ToolCalls[0].Duration)
		}
		for i, ev := range observed {
			if ev.RequestStart.IsZero() || ev.ResponseEnd.IsZero() || ev.ResponseEnd.Before(ev.RequestStart) || ev.Timestamp.Before(ev.ResponseEnd) {
				t.Fatalf("turn %d invalid timestamps: reqStart=%v respEnd=%v ts=%v", i+1, ev.RequestStart, ev.ResponseEnd, ev.Timestamp)
			}
		}
		if observed[1].RequestStart.Sub(observed[0].ResponseEnd) < observed[0].ToolDuration {
			t.Fatalf("expected turn 2 RequestStart - turn 1 ResponseEnd (%v) >= turn 1 ToolDuration (%v)",
				observed[1].RequestStart.Sub(observed[0].ResponseEnd), observed[0].ToolDuration)
		}
		if observed[1].InjectedCause != "format_retry" {
			t.Fatalf("turn 2 InjectedCause = %q, want format_retry", observed[1].InjectedCause)
		}
		if observed[1].PromptTokens != 0 || observed[1].EstimatedPromptTokens <= 0 {
			t.Fatalf("expected zero PromptTokens with positive EstimatedPromptTokens, got prompt=%d est=%d", observed[1].PromptTokens, observed[1].EstimatedPromptTokens)
		}
		if observed[2].InjectedCause != "" || observed[2].PromptTokens != 1100 {
			t.Fatalf("unexpected turn 3 event: %+v", observed[2])
		}
	})

	t.Run("safety_fuse_and_peer_wrapup_and_limit_reminder", func(t *testing.T) {
		noopTool := observerStubTool{
			name:   "read_file",
			schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			call: func(ctx context.Context, args json.RawMessage) (string, error) {
				return "a.go (lines 1-1 of 1)\n1  x\n", nil
			},
		}
		toolTurn := func(usage llm.Usage) []llm.Event {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
				{Kind: llm.EventUsage, Usage: &usage},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		}
		finalTurn := []llm.Event{
			{Kind: llm.EventTextDelta, Text: "done"},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 10}},
			{Kind: llm.EventDone, StopReason: "stop"},
		}

		// safety_fuse
		var fuseEvents []TurnEvent
		_, err := Run(context.Background(), &observerScriptedStreamer{
			turns: [][]llm.Event{toolTurn(llm.Usage{UncachedInput: 950, Output: 10}), finalTurn},
		}, RunConfig{
			Model:         "fake",
			Tools:         []Tool{noopTool},
			MaxTurns:      10,
			ContextWindow: 1000,
			Observer:      ObserverFunc(func(ev TurnEvent) { fuseEvents = append(fuseEvents, ev) }),
		}, []llm.Part{{Kind: llm.PartText, Text: "go"}})
		if err != nil {
			t.Fatalf("safety_fuse run failed: %v", err)
		}
		if len(fuseEvents) != 2 || fuseEvents[0].InjectedCause != "safety_fuse" || fuseEvents[0].StopReason != StopReasonContextWindow {
			t.Fatalf("unexpected safety_fuse events: %+v", fuseEvents)
		}

		// peer_wrapup
		wrapCh := make(chan WrapUpHint, 1)
		wrapCh <- WrapUpHint{Cause: "peer_sibling", Text: "Peers finished. Please wrap up."}
		var wrapEvents []TurnEvent
		_, err = Run(context.Background(), &observerScriptedStreamer{
			turns: [][]llm.Event{toolTurn(llm.Usage{UncachedInput: 100, Output: 10}), finalTurn},
		}, RunConfig{
			Model:        "fake",
			Tools:        []Tool{noopTool},
			MaxTurns:     10,
			WrapUpSignal: wrapCh,
			Observer:     ObserverFunc(func(ev TurnEvent) { wrapEvents = append(wrapEvents, ev) }),
		}, []llm.Part{{Kind: llm.PartText, Text: "go"}})
		if err != nil {
			t.Fatalf("peer_wrapup run failed: %v", err)
		}
		if len(wrapEvents) != 2 || wrapEvents[0].InjectedCause != "peer_sibling" {
			t.Fatalf("unexpected peer_wrapup events: %+v", wrapEvents)
		}

		// limit_reminder (turn limit)
		var limitEvents []TurnEvent
		_, err = Run(context.Background(), &observerScriptedStreamer{
			turns: [][]llm.Event{toolTurn(llm.Usage{UncachedInput: 100, Output: 10}), finalTurn},
		}, RunConfig{
			Model:    "fake",
			Tools:    []Tool{noopTool},
			MaxTurns: 3, // turn 1 -> turnsLeft = 2 <= 2 -> StopReasonTurns
			Observer: ObserverFunc(func(ev TurnEvent) { limitEvents = append(limitEvents, ev) }),
		}, []llm.Part{{Kind: llm.PartText, Text: "go"}})
		if err != nil {
			t.Fatalf("limit_reminder run failed: %v", err)
		}
		if len(limitEvents) != 2 || limitEvents[0].InjectedCause != "limit_reminder" || limitEvents[0].StopReason != StopReasonTurns {
			t.Fatalf("unexpected limit_reminder events: %+v", limitEvents)
		}
	})
}
