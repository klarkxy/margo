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

type fakeStreamer struct {
	responses [][]llm.Event
	requests  []llm.Request
}

func (f *fakeStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	idx := len(f.requests)
	f.requests = append(f.requests, req)
	if idx >= len(f.responses) {
		idx = len(f.responses) - 1
	}
	events := f.responses[idx]
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

type testTool struct {
	name   string
	schema string
	out    string
}

func (t testTool) Name() string            { return t.name }
func (t testTool) Description() string     { return t.name + " description" }
func (t testTool) Schema() json.RawMessage { return json.RawMessage(t.schema) }
func (t testTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	return t.out, nil
}

func terminalTool() Tool {
	return testTool{name: "submit_findings", schema: `{"type":"object","required":["findings"],"properties":{"findings":{"type":"array"}}}`}
}

func verdictTool() Tool {
	return testTool{name: "submit_verdicts", schema: `{"type":"object","required":["verdicts"],"properties":{"verdicts":{"type":"array"}}}`}
}

func readTool() Tool {
	return testTool{name: "read_file", schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`, out: "file text"}
}

func toolEvents(name, args string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "call-1", Name: name}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: args}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
}

func runCfg(streamer *fakeStreamer, maxTurns int) RunConfig {
	return RunConfig{
		Model:    "fake",
		System:   "system",
		Tools:    []Tool{readTool(), terminalTool(), verdictTool()},
		Terminal: "submit_findings",
		MaxTurns: maxTurns,
		Timeout:  time.Second,
	}
}

func TestTerminalCallEndsRun(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{toolEvents("submit_findings", `{"findings":[]}`)}}
	res, err := Run(context.Background(), streamer, runCfg(streamer, 5), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Raw) != `{"findings":[]}` {
		t.Fatalf("unexpected raw result %s", res.Raw)
	}
	if len(streamer.requests) != 1 {
		t.Fatalf("got %d requests", len(streamer.requests))
	}
}

func TestTextOnlyReminderThenFailure(t *testing.T) {
	textOnly := []llm.Event{{Kind: llm.EventTextDelta, Text: "hello"}, {Kind: llm.EventDone, StopReason: "stop"}}
	streamer := &fakeStreamer{responses: [][]llm.Event{textOnly, textOnly}}
	_, err := Run(context.Background(), streamer, runCfg(streamer, 5), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err == nil || !strings.Contains(err.Error(), "plain text twice") {
		t.Fatalf("unexpected error %v", err)
	}
	if len(streamer.requests) != 2 {
		t.Fatalf("got %d requests", len(streamer.requests))
	}
	last := streamer.requests[1].Messages[len(streamer.requests[1].Messages)-1]
	if last.Parts[0].Text != "Call submit_findings now to finish. Plain text replies are not read." {
		t.Fatalf("missing exact reminder: %#v", last.Parts[0].Text)
	}
}

func TestWrongTerminalGetsExactToolError(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{
		toolEvents("submit_verdicts", `{"verdicts":[]}`),
		toolEvents("submit_findings", `{"findings":[]}`),
	}}
	_, err := Run(context.Background(), streamer, runCfg(streamer, 5), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	messages := streamer.requests[1].Messages
	var found bool
	for _, m := range messages {
		for _, p := range m.Parts {
			if p.ToolResult != nil && strings.Contains(p.ToolResult.Content, "This task must finish with submit_findings; submit_verdicts is not available in this task.") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("wrong-terminal error not returned to model")
	}
}

func TestInvalidTerminalArgsAreReturnedAsToolError(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{
		toolEvents("submit_findings", `{}`),
		toolEvents("submit_findings", `{"findings":[]}`),
	}}
	_, err := Run(context.Background(), streamer, runCfg(streamer, 5), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	messages := streamer.requests[1].Messages
	var found bool
	for _, m := range messages {
		for _, p := range m.Parts {
			if p.ToolResult != nil && strings.Contains(p.ToolResult.Content, "invalid submit_findings arguments") && strings.Contains(p.ToolResult.Content, "$.findings is required") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("invalid terminal arguments error not returned to model")
	}
}

func TestTurnLimitAndNearLimitReminder(t *testing.T) {
	readCall := toolEvents("read_file", `{"path":"x"}`)
	streamer := &fakeStreamer{responses: [][]llm.Event{readCall, readCall, readCall}}
	cfg := runCfg(streamer, 2)
	_, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err == nil || !strings.Contains(err.Error(), "turn limit") {
		t.Fatalf("unexpected error %v", err)
	}
	count := 0
	for _, req := range streamer.requests {
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if p.Kind == llm.PartText && strings.HasPrefix(p.Text, "You are close to the limit for this task.") {
					count++
				}
			}
		}
	}
	if count != 1 {
		t.Fatalf("near-limit reminder count %d", count)
	}
}

func TestToolOutputCapUTF8Boundary(t *testing.T) {
	tool := testTool{name: "read_file", schema: `{"type":"object"}`, out: "ab界面"}
	part := executeOne(context.Background(), RunConfig{Tools: []Tool{tool}, ToolOutputCap: 4}, &llm.ToolUse{ID: "x", Name: "read_file", Args: json.RawMessage(`{}`)})
	if strings.Contains(part.ToolResult.Content, "�") || !strings.HasPrefix(part.ToolResult.Content, "ab") {
		t.Fatalf("bad truncation %q", part.ToolResult.Content)
	}
}
