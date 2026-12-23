package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
)

type callbackTool struct {
	name   string
	schema string
	fn     func(context.Context, json.RawMessage) (string, error)
}

func (t callbackTool) Name() string            { return t.name }
func (t callbackTool) Description() string     { return t.name + " description" }
func (t callbackTool) Schema() json.RawMessage { return json.RawMessage(t.schema) }
func (t callbackTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	return t.fn(ctx, args)
}

func toolResultsFromReq(req llm.Request) []*llm.ToolResult {
	var out []*llm.ToolResult
	for _, msg := range req.Messages {
		for _, p := range msg.Parts {
			if p.Kind == llm.PartToolResult && p.ToolResult != nil {
				out = append(out, p.ToolResult)
			}
		}
	}
	return out
}

func TestToolArgRecoveryAndCoercionInRun(t *testing.T) {
	var seenArgs json.RawMessage
	read := callbackTool{
		name:   "read_file",
		schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer","minimum":1},"outline":{"type":"boolean"}}}`,
		fn: func(_ context.Context, args json.RawMessage) (string, error) {
			seenArgs = append(json.RawMessage(nil), args...)
			return "ok", nil
		},
	}
	var seenPaths []string
	multi := callbackTool{
		name:   "read_diff",
		schema: `{"type":"object","required":["paths"],"properties":{"paths":{"type":"array","minItems":1,"items":{"type":"string"}}}}`,
		fn: func(_ context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Paths []string `json:"paths"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			seenPaths = a.Paths
			return "diff", nil
		},
	}

	streamer := &fakeStreamer{responses: [][]llm.Event{
		toolEvents("read_file", `{"path":"a.go","start_line":"42","outline":"true"}<|start|><|channel|>final<|message|>`),
		toolEvents("read_diff", `{"paths":"a.go"}<|end|>`),
		textEvents("done", "stop"),
	}}
	cfg := RunConfig{
		Model:    "fake",
		System:   "sys",
		Tools:    []Tool{read, multi},
		MaxTurns: 5,
	}
	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Text != "done" {
		t.Fatalf("text = %q, want done", res.Text)
	}
	var parsed struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		Outline   bool   `json:"outline"`
	}
	if err := json.Unmarshal(seenArgs, &parsed); err != nil {
		t.Fatalf("unmarshal seenArgs %s: %v", seenArgs, err)
	}
	if parsed.Path != "a.go" || parsed.StartLine != 42 || !parsed.Outline {
		t.Fatalf("parsed args = %+v", parsed)
	}
	if len(seenPaths) != 1 || seenPaths[0] != "a.go" {
		t.Fatalf("seenPaths = %#v, want [a.go]", seenPaths)
	}
	results := toolResultsFromReq(streamer.requests[2])
	for i, r := range results {
		if r.IsError {
			t.Fatalf("tool result %d unexpectedly failed: %s", i, r.Content)
		}
	}
}

func TestToolFailureStreakEscalationAndReset(t *testing.T) {
	failTool := callbackTool{
		name:   "grep",
		schema: `{"type":"object","required":["pattern"],"properties":{"pattern":{"type":"string"}}}`,
		fn: func(_ context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Pattern string `json:"pattern"`
			}
			_ = json.Unmarshal(args, &a)
			if a.Pattern == "ok" {
				return "matched", nil
			}
			return "", errors.New("invalid regular expression")
		},
	}
	otherTool := callbackTool{
		name:   "read_file",
		schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`,
		fn: func(_ context.Context, _ json.RawMessage) (string, error) {
			return "", errors.New("access to .env is denied")
		},
	}

	streamer := &fakeStreamer{responses: [][]llm.Event{
		toolEvents("grep", `{"pattern":"[bad"}`),       // grep streak 1
		toolEvents("grep", `{"pattern":"[bad"}`),       // grep streak 2 -> warning
		toolEvents("grep", `{"pattern":"[bad"}`),       // grep streak 3 -> stop retrying
		toolEvents("read_file", `{"path":".env"}`),     // read_file streak 1 (independent)
		toolEvents("grep", `{"pattern":"ok"}`),         // grep succeeds -> resets streak
		toolEvents("grep", `{"pattern":"[bad-again"}`), // grep streak 1 again (plain)
		textEvents("done", "stop"),
	}}
	cfg := RunConfig{
		Model:    "fake",
		System:   "sys",
		Tools:    []Tool{failTool, otherTool},
		MaxTurns: 10,
	}
	if _, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}}); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	results := toolResultsFromReq(streamer.requests[len(streamer.requests)-1])
	if len(results) != 6 {
		t.Fatalf("got %d tool results, want 6", len(results))
	}
	// 1st failure: plain error
	if !results[0].IsError || results[0].Content != "invalid regular expression" {
		t.Fatalf("result[0] = %+v", results[0])
	}
	// 2nd failure: explicit corrective warning
	if !results[1].IsError || !strings.Contains(results[1].Content, "2nd consecutive failure") {
		t.Fatalf("result[1] = %+v, want 2nd consecutive failure warning", results[1])
	}
	// 3rd failure: stop retrying guidance
	if !results[2].IsError || !strings.Contains(results[2].Content, "Stop retrying this failing call") || !strings.Contains(results[2].Content, "3 consecutive times") {
		t.Fatalf("result[2] = %+v, want stop-retrying escalation", results[2])
	}
	// Other tool has independent counter (streak 1)
	if !results[3].IsError || results[3].Content != "access to .env is denied" {
		t.Fatalf("result[3] = %+v, want plain error for independent tool", results[3])
	}
	// Success resets grep streak
	if results[4].IsError || results[4].Content != "matched" {
		t.Fatalf("result[4] = %+v, want success", results[4])
	}
	// Next grep failure is back at streak 1
	if !results[5].IsError || results[5].Content != "invalid regular expression" {
		t.Fatalf("result[5] = %+v, want reset plain error", results[5])
	}
}

func TestExploratoryNotFoundErrorsExemptFromFailureStreak(t *testing.T) {
	missErrors := []error{
		fmt.Errorf("read a.go: %w", os.ErrNotExist),
		&layerfs.Error{Code: "NotFound", Message: "missing"},
		errors.New("read b.go: open /repo/b.go: no such file or directory"),
		errors.New("read c.go: open repo\\c.go: The system cannot find the file specified."),
		errors.New("read base d.go: fatal: path 'd.go' does not exist in 'abc1234'"),
		errors.New("no matches found for pattern"),
	}
	callIdx := 0
	probe := callbackTool{
		name:   "read_file",
		schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`,
		fn: func(_ context.Context, _ json.RawMessage) (string, error) {
			err := missErrors[callIdx]
			callIdx++
			return "", err
		},
	}

	var responses [][]llm.Event
	for i := range missErrors {
		responses = append(responses, toolEvents("read_file", fmt.Sprintf(`{"path":"missing-%d.go"}`, i)))
	}
	responses = append(responses, textEvents("done", "stop"))

	streamer := &fakeStreamer{responses: responses}
	cfg := RunConfig{
		Model:    "fake",
		System:   "sys",
		Tools:    []Tool{probe},
		MaxTurns: 12,
	}
	if _, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}}); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	results := toolResultsFromReq(streamer.requests[len(streamer.requests)-1])
	if len(results) != len(missErrors) {
		t.Fatalf("got %d results, want %d", len(results), len(missErrors))
	}
	for i, r := range results {
		if !r.IsError {
			t.Fatalf("result[%d] expected IsError=true", i)
		}
		if strings.Contains(r.Content, "consecutive") || strings.Contains(r.Content, "Stop retrying") {
			t.Fatalf("exploratory not-found result[%d] unexpectedly escalated: %q", i, r.Content)
		}
	}
}

func TestStopReasonTypesOnGraceRoundAndHardLimits(t *testing.T) {
	t.Run("turns grace round", func(t *testing.T) {
		streamer := &fakeStreamer{responses: [][]llm.Event{
			toolEvents("read_file", `{"path":"a.go"}`),
			textEvents(`{"ok":true}`, "stop"),
		}}
		cfg := runCfg()
		cfg.MaxTurns = 3 // after turn 1, turnsLeft == 2 -> limit reminder fires
		cfg.Finish = func(text string) (json.RawMessage, error) { return json.RawMessage(text), nil }
		res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonTurns {
			t.Fatalf("stats = %+v, want LimitReminderFired=true StopReason=turns", res.Stats)
		}
	})

	t.Run("tokens grace round", func(t *testing.T) {
		heavyToolTurn := []llm.Event{
			{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
			{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
			{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 950, Output: 50}},
			{Kind: llm.EventDone, StopReason: "tool_use"},
		}
		streamer := &fakeStreamer{responses: [][]llm.Event{heavyToolTurn, textEvents(`{"ok":true}`, "stop")}}
		cfg := runCfg()
		cfg.MaxTurns = 10
		cfg.MaxTokens = 1000
		cfg.Finish = func(text string) (json.RawMessage, error) { return json.RawMessage(text), nil }
		res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonTokens {
			t.Fatalf("stats = %+v, want LimitReminderFired=true StopReason=tokens", res.Stats)
		}
	})

	t.Run("context_window grace round", func(t *testing.T) {
		widePromptTurn := []llm.Event{
			{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
			{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
			{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, CacheRead: 850, Output: 20}},
			{Kind: llm.EventDone, StopReason: "tool_use"},
		}
		streamer := &fakeStreamer{responses: [][]llm.Event{widePromptTurn, textEvents(`{"ok":true}`, "stop")}}
		cfg := runCfg()
		cfg.MaxTurns = 10
		cfg.ContextWindow = 1000
		cfg.Finish = func(text string) (json.RawMessage, error) { return json.RawMessage(text), nil }
		res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonContextWindow {
			t.Fatalf("stats = %+v, want LimitReminderFired=true StopReason=context_window", res.Stats)
		}
	})

	t.Run("deadline grace round", func(t *testing.T) {
		streamer := &fakeStreamer{
			responses: [][]llm.Event{toolEvents("read_file", `{"path":"a.go"}`), textEvents(`{"ok":true}`, "stop")},
			delays:    []time.Duration{400 * time.Millisecond},
		}
		cfg := runCfg()
		cfg.MaxTurns = 10
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		res, err := Run(ctx, streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonDeadline {
			t.Fatalf("stats = %+v, want LimitReminderFired=true StopReason=deadline", res.Stats)
		}
	})

	t.Run("clean run leaves stop_reason empty", func(t *testing.T) {
		streamer := &fakeStreamer{responses: [][]llm.Event{textEvents("done", "stop")}}
		res, err := Run(context.Background(), streamer, runCfg(), []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonNone {
			t.Fatalf("stats = %+v, want clean stats", res.Stats)
		}
		raw, err := json.Marshal(res.Stats)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "stop_reason") {
			t.Fatalf("expected stop_reason omitted when empty, got %s", raw)
		}
	})
}

func TestCheckpointPreservesStopReasonAndFailureStreaks(t *testing.T) {
	prev := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = prev })

	var saved *TurnCheckpoint
	run1 := &scriptedTurnStreamer{
		fn: func(call int, _ llm.Request) ([]llm.Event, error) {
			switch call {
			case 1, 2:
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: fmt.Sprintf("c%d", call), Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{}`}}, // missing required path
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 500, Output: 50}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}, nil
			default:
				return nil, &llm.HTTPError{StatusCode: 503, Body: "overloaded"}
			}
		},
	}

	_, err := Run(context.Background(), run1, RunConfig{
		Model:           "m1",
		CheckpointModel: "m1",
		Tools:           []Tool{readTool()},
		MaxTurns:        10,
		MaxTokens:       1000, // hit after turn 2 (1100 >= 900)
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
	}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err == nil {
		t.Fatal("expected run 1 to fail on turn 3")
	}
	if saved == nil || saved.StopReason != StopReasonTokens || saved.ToolFailureStreaks["read_file"] != 2 {
		t.Fatalf("saved checkpoint = %+v, want StopReason=tokens and read_file streak=2", saved)
	}

	var seenReq llm.Request
	run2 := &scriptedTurnStreamer{
		fn: func(call int, req llm.Request) ([]llm.Event, error) {
			seenReq = req
			if call == 1 {
				return toolEvents("read_file", `{}`), nil // 3rd consecutive failure after resume
			}
			return textEvents("done", "stop"), nil
		},
	}
	res2, err := Run(context.Background(), run2, RunConfig{
		Model:           "m1",
		CheckpointModel: "m1",
		Tools:           []Tool{readTool()},
		MaxTurns:        10,
		MaxTokens:       5000,
		Resume:          saved,
	}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if !res2.Stats.LimitReminderFired || res2.Stats.StopReason != StopReasonTokens {
		t.Fatalf("resumed stats = %+v, want LimitReminderFired=true StopReason=tokens", res2.Stats)
	}
	results := toolResultsFromReq(seenReq)
	last := results[len(results)-1]
	if !strings.Contains(last.Content, "3 consecutive times") || !strings.Contains(last.Content, "Stop retrying") {
		t.Fatalf("resumed 3rd failure did not escalate from checkpointed streak: %q", last.Content)
	}
}
