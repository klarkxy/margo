package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type countingTool struct {
	name  string
	calls int
}

func (t *countingTool) Name() string        { return t.name }
func (t *countingTool) Description() string { return "test tool" }
func (t *countingTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
}
func (t *countingTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	t.calls++
	return "file content line 1", nil
}

type scriptedTurnStreamer struct {
	calls int
	fn    func(call int, req llm.Request) ([]llm.Event, error)
}

func (s *scriptedTurnStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.calls++
	call := s.calls
	events, err := s.fn(call, req)
	return func(yield func(llm.Event, error) bool) {
		if err != nil {
			yield(llm.Event{}, err)
			return
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestTransportErrorRetriesInTurn(t *testing.T) {
	prev := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = prev })

	streamer := &scriptedTurnStreamer{
		fn: func(call int, req llm.Request) ([]llm.Event, error) {
			if call < 3 {
				return nil, &llm.TransportError{Err: errors.New("connection reset by peer")}
			}
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "recovered"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 5}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		},
	}

	res, err := Run(context.Background(), streamer, RunConfig{Model: "m1"}, []llm.Part{{Kind: llm.PartText, Text: "hello"}})
	if err != nil {
		t.Fatalf("expected TransportError to retry in-turn, got err: %v", err)
	}
	if res.Text != "recovered" || streamer.calls != 3 {
		t.Fatalf("res.Text=%q calls=%d, want recovered / 3", res.Text, streamer.calls)
	}
}

func TestAgentResumesFromTurnCheckpointPreservingCacheMarksAndReasoning(t *testing.T) {
	prev := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = prev })

	tool := &countingTool{name: "read_file"}
	var saved *TurnCheckpoint

	initial := []llm.Part{
		{Kind: llm.PartText, Text: "L1 repo", Cache: false},
		{Kind: llm.PartText, Text: "L2 diff", Cache: true},
		{Kind: llm.PartText, Text: "task"},
	}

	// Run 1: Turn 1 (tool call) and Turn 2 (tool call) succeed; Turn 3 fails with persistent 503.
	run1Streamer := &scriptedTurnStreamer{
		fn: func(call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return []llm.Event{
					{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: llm.ProtocolAnthropic, Text: "think-1", Signature: "sig-1", Complete: true}},
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, CacheWrite: 50, Output: 20}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}, nil
			case 2:
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c2", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"b.go"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 30, CacheRead: 100, Output: 15}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}, nil
			default:
				return nil, &llm.HTTPError{StatusCode: 503, Body: "overloaded"}
			}
		},
	}

	res1, err := Run(context.Background(), run1Streamer, RunConfig{
		Model:           "claude-sonnet-4-5",
		CheckpointModel: "anthropic/claude-sonnet-4-5",
		Tools:           []Tool{tool},
		OnCheckpoint: func(cp TurnCheckpoint) {
			raw, merr := json.Marshal(cp)
			if merr != nil {
				t.Fatalf("marshal checkpoint: %v", merr)
			}
			var roundTrip TurnCheckpoint
			if uerr := json.Unmarshal(raw, &roundTrip); uerr != nil {
				t.Fatalf("unmarshal checkpoint: %v", uerr)
			}
			saved = &roundTrip
		},
	}, initial)
	if err == nil {
		t.Fatal("expected run 1 to fail on turn 3")
	}
	if tool.calls != 2 {
		t.Fatalf("tool.calls after run 1 = %d, want 2", tool.calls)
	}
	if saved == nil || saved.CompletedTurns != 2 {
		t.Fatalf("saved checkpoint = %+v, want CompletedTurns=2", saved)
	}
	if res1.Usage.Total() != 315 {
		t.Fatalf("run 1 delta usage = %d, want 315", res1.Usage.Total())
	}

	// Run 2: Resume from JSON-round-tripped checkpoint; must NOT re-execute tool calls 1 & 2,
	// must preserve Cache:true on Part[1] and Reasoning.Signature on Turn 1 assistant message,
	// and must return ONLY delta usage for Turn 3!
	var turn3Req llm.Request
	run2Streamer := &scriptedTurnStreamer{
		fn: func(call int, req llm.Request) ([]llm.Event, error) {
			turn3Req = req
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `{"ok":true}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, CacheRead: 150, Output: 12}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		},
	}

	res2, err := Run(context.Background(), run2Streamer, RunConfig{
		Model:           "claude-sonnet-4-5",
		CheckpointModel: "anthropic/claude-sonnet-4-5",
		Tools:           []Tool{tool},
		Resume:          saved,
	}, initial)
	if err != nil {
		t.Fatalf("run 2 resume failed: %v", err)
	}
	if tool.calls != 2 {
		t.Fatalf("tool.calls after resume = %d, want 2 (no duplicate tool calls)", tool.calls)
	}
	if res2.Stats.Turns != 3 || res2.Stats.ToolCalls["read_file"] != 2 {
		t.Fatalf("resumed stats = %+v, want Turns=3 ToolCalls[read_file]=2", res2.Stats)
	}
	if res2.Usage.Total() != 172 {
		t.Fatalf("resumed delta usage = %d, want 172 (without double-counting run 1)", res2.Usage.Total())
	}
	if len(turn3Req.Messages) != 5 {
		t.Fatalf("turn 3 messages len = %d, want 5", len(turn3Req.Messages))
	}
	if !turn3Req.Messages[0].Parts[1].Cache || turn3Req.Messages[0].Parts[0].Cache {
		t.Fatalf("Cache marks not preserved across JSON round-trip: %+v", turn3Req.Messages[0].Parts)
	}
	if r := turn3Req.Messages[1].Parts[0].Reasoning; r == nil || r.Signature != "sig-1" || r.Protocol != llm.ProtocolAnthropic {
		t.Fatalf("Reasoning block signature lost across resume: %+v", r)
	}
}

func TestAgentIgnoresCheckpointFromDifferentModel(t *testing.T) {
	cp := &TurnCheckpoint{
		Model:          "anthropic/claude-sonnet-4-5",
		CompletedTurns: 2,
		BaseHistoryLen: 0,
		Messages: []llm.Message{
			llm.TextMessage("user", "task"),
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolAnthropic, Signature: "sig"}}}},
			llm.TextMessage("user", "tool"),
		},
	}
	var seenMsgs int
	streamer := &scriptedTurnStreamer{
		fn: func(call int, req llm.Request) ([]llm.Event, error) {
			seenMsgs = len(req.Messages)
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "fresh on backup"},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		},
	}
	res, err := Run(context.Background(), streamer, RunConfig{
		Model:           "gpt-5",
		CheckpointModel: "openai/gpt-5",
		Resume:          cp,
	}, []llm.Part{{Kind: llm.PartText, Text: "fresh start"}})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if seenMsgs != 1 || res.Stats.Turns != 1 {
		t.Fatalf("seenMsgs=%d turns=%d, want 1/1 (foreign checkpoint ignored)", seenMsgs, res.Stats.Turns)
	}
}

func TestCheckpointMessagesPreservesHistoricalRemindersAndStripsTrailing(t *testing.T) {
	call1 := llm.ToolUse{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}
	call2 := llm.ToolUse{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"path":"b.go"}`)}

	// Completed historical turn (msg 2) has an AttemptOnly reminder; trailing
	// uncommitted user turn (msg 4) also has an AttemptOnly reminder.
	msgs := []llm.Message{
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "task", Cache: true}}},
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &call1}}},
		{Role: "user", Parts: []llm.Part{
			toolResultPart(call1, "content-1", false),
			{Kind: llm.PartText, Text: "turn-1 reminder", AttemptOnly: true},
		}},
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &call2}}},
		{Role: "user", Parts: []llm.Part{
			toolResultPart(call2, "content-2", false),
			{Kind: llm.PartText, Text: "uncommitted trailing reminder", AttemptOnly: true},
		}},
	}

	clean, marks := CheckpointMessages(msgs)
	if len(clean) != 5 || len(marks) != 1 || marks[0] != [2]int{0, 0} {
		t.Fatalf("unexpected clean len=%d marks=%v", len(clean), marks)
	}
	if len(clean[2].Parts) != 2 || clean[2].Parts[1].Text != "turn-1 reminder" || clean[2].Parts[1].AttemptOnly {
		t.Fatalf("historical reminder lost or still tagged AttemptOnly: %+v", clean[2].Parts)
	}
	if len(clean[4].Parts) != 1 || clean[4].Parts[0].ToolResult.Content != "content-2" {
		t.Fatalf("uncommitted trailing reminder was not stripped: %+v", clean[4].Parts)
	}
	// Live slice must not be mutated.
	if !msgs[2].Parts[1].AttemptOnly || len(msgs[4].Parts) != 2 || !msgs[4].Parts[1].AttemptOnly {
		t.Fatal("CheckpointMessages mutated caller's live messages")
	}

	// Trailing standalone bridge + AttemptOnly user message is dropped cleanly.
	bridged := []llm.Message{
		llm.TextMessage("user", "task"),
		llm.TextMessage("assistant", inlineBridgeAckText),
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "ephemeral", AttemptOnly: true}}},
	}
	cleanBridged, _ := CheckpointMessages(bridged)
	if len(cleanBridged) != 1 || cleanBridged[0].Parts[0].Text != "task" {
		t.Fatalf("bridged trailing reminder not dropped: %+v", cleanBridged)
	}

	// Completed transcript ending with assistant summary keeps all historical reminders.
	completed := append(msgs[:4], llm.TextMessage("assistant", "final survey summary"))
	cleanCompleted, _ := CheckpointMessages(completed)
	if len(cleanCompleted) != 5 || len(cleanCompleted[2].Parts) != 2 || cleanCompleted[2].Parts[1].Text != "turn-1 reminder" {
		t.Fatalf("completed transcript lost historical reminder: %+v", cleanCompleted)
	}
}

func TestAgentResumePreservesHistoricalReminderPrefixByteIdentical(t *testing.T) {
	prev := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = prev })

	tool := &countingTool{name: "read_file"}
	var saved *TurnCheckpoint
	var interruptedReq llm.Request

	run1Streamer := &scriptedTurnStreamer{
		fn: func(call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolEvents("read_file", `{"path":"a.go"}`), nil
			case 2:
				return toolEvents("read_file", `{"path":"b.go"}`), nil
			default:
				interruptedReq = req
				return nil, &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour}
			}
		},
	}

	initial := []llm.Part{{Kind: llm.PartText, Text: "review task", Cache: true}}
	turnReminder := func(completedTurn int) string {
		if completedTurn == 1 {
			return "turn-1 soft reminder"
		}
		return ""
	}
	_, err := Run(context.Background(), run1Streamer, RunConfig{
		Model:           "m1",
		CheckpointModel: "p/m1",
		Tools:           []Tool{tool},
		TurnReminder:    turnReminder,
		OnCheckpoint: func(cp TurnCheckpoint) {
			raw, merr := json.Marshal(cp)
			if merr != nil {
				t.Fatalf("marshal checkpoint: %v", merr)
			}
			var rt TurnCheckpoint
			if uerr := json.Unmarshal(raw, &rt); uerr != nil {
				t.Fatalf("unmarshal checkpoint: %v", uerr)
			}
			saved = &rt
		},
	}, initial)
	if err == nil || saved == nil || saved.CompletedTurns != 2 {
		t.Fatalf("run1 err=%v saved=%+v", err, saved)
	}

	var resumedReq llm.Request
	run2Streamer := &scriptedTurnStreamer{
		fn: func(call int, req llm.Request) ([]llm.Event, error) {
			resumedReq = req
			return textEvents(`{"ok":true}`, "stop"), nil
		},
	}
	_, err = Run(context.Background(), run2Streamer, RunConfig{
		Model:           "m1",
		CheckpointModel: "p/m1",
		Tools:           []Tool{tool},
		TurnReminder:    turnReminder,
		Resume:          saved,
	}, initial)
	if err != nil {
		t.Fatalf("run2 failed: %v", err)
	}
	gotJSON, err := json.Marshal(resumedReq.Messages)
	if err != nil {
		t.Fatalf("marshal resumed messages: %v", err)
	}
	wantJSON, err := json.Marshal(interruptedReq.Messages)
	if err != nil {
		t.Fatalf("marshal interrupted messages: %v", err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("resumed serialized prefix drifted from interrupted turn:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
	}
	if !reflect.DeepEqual(ExtractCacheMarks(resumedReq.Messages), ExtractCacheMarks(interruptedReq.Messages)) {
		t.Fatalf("resumed cache marks drifted: got %v want %v", ExtractCacheMarks(resumedReq.Messages), ExtractCacheMarks(interruptedReq.Messages))
	}
}
