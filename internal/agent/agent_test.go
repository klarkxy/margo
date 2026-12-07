package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
)

type fakeStreamer struct {
	responses [][]llm.Event
	errs      []error
	delays    []time.Duration
	requests  []llm.Request
}

func (f *fakeStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	idx := len(f.requests)
	f.requests = append(f.requests, req)
	if idx >= len(f.responses) {
		idx = len(f.responses) - 1
	}
	events := f.responses[idx]
	var streamErr error
	if idx < len(f.errs) {
		streamErr = f.errs[idx]
	}
	var delay time.Duration
	if idx < len(f.delays) {
		delay = f.delays[idx]
	}
	return func(yield func(llm.Event, error) bool) {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				yield(llm.Event{}, ctx.Err())
				return
			case <-timer.C:
			}
		}
		if streamErr != nil {
			yield(llm.Event{}, streamErr)
			return
		}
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

func readTool() Tool {
	return testTool{name: "read_file", schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`, out: "file text"}
}

func textEvents(text, stop string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventTextDelta, Text: text},
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 2}},
		{Kind: llm.EventDone, StopReason: stop},
	}
}

func toolEvents(name, args string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "call-1", Name: name}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: args}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 2}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
}

func runCfg() RunConfig {
	return RunConfig{
		Model:    "fake",
		System:   "system",
		Tools:    []Tool{readTool()},
		MaxTurns: 5,
	}
}

func lastUserText(t *testing.T, req llm.Request) string {
	t.Helper()
	last := req.Messages[len(req.Messages)-1]
	if last.Role != "user" {
		t.Fatalf("last message role %q", last.Role)
	}
	var text strings.Builder
	for _, part := range last.Parts {
		if part.Kind == llm.PartText {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

func TestFreeTextFinish(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{textEvents("survey text", "stop")}}
	res, err := Run(context.Background(), streamer, runCfg(), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "survey text" || len(res.Raw) != 0 {
		t.Fatalf("text=%q raw=%s", res.Text, res.Raw)
	}
}

func TestFinishSuccess(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{textEvents(`{"findings":[]}`, "stop")}}
	cfg := runCfg()
	cfg.Finish = func(text string) (json.RawMessage, error) {
		return json.RawMessage(text), nil
	}
	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Raw) != `{"findings":[]}` {
		t.Fatalf("raw %s", res.Raw)
	}
}

func TestParseErrorThenSuccess(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{textEvents("not json", "stop"), textEvents(`{"findings":[]}`, "stop")}}
	cfg := runCfg()
	cfg.Finish = func(text string) (json.RawMessage, error) {
		if text == "not json" {
			return nil, errors.New("bad json")
		}
		return json.RawMessage(text), nil
	}
	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stats.FormatRetries != 1 {
		t.Fatalf("format retries %d", res.Stats.FormatRetries)
	}
	got := lastUserText(t, streamer.requests[1])
	want := "Your final reply could not be used: bad json. Reply again with only the JSON, in the format your task asks for."
	if got != want {
		t.Fatalf("feedback %q want %q", got, want)
	}
}

func TestThreeBadRepliesFail(t *testing.T) {
	bad := textEvents("bad", "stop")
	streamer := &fakeStreamer{responses: [][]llm.Event{bad, bad, bad}}
	cfg := runCfg()
	cfg.Finish = func(text string) (json.RawMessage, error) { return nil, errors.New("bad json") }
	_, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err == nil || !strings.Contains(err.Error(), "final reply unusable after 2 retries: bad json") {
		t.Fatalf("unexpected error %v", err)
	}
	if len(streamer.requests) != 3 {
		t.Fatalf("requests %d", len(streamer.requests))
	}
}

func TestTruncatedReplyGetsTruncatedFeedback(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{textEvents(`{"findings"`, "length"), textEvents(`{"findings":[]}`, "stop")}}
	finishCalls := 0
	cfg := runCfg()
	cfg.Finish = func(text string) (json.RawMessage, error) {
		finishCalls++
		return json.RawMessage(text), nil
	}
	_, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if finishCalls != 1 {
		t.Fatalf("finish calls %d", finishCalls)
	}
	got := lastUserText(t, streamer.requests[1])
	if got != "Your final reply was cut off at the output length limit. Reply again with the complete JSON, and keep the text fields short so it fits." {
		t.Fatalf("feedback %q", got)
	}
}

func TestTruncatedFreeTextReplyGetsTextFeedback(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{textEvents("survey cut", "max_tokens"), textEvents("short survey", "stop")}}
	_, err := Run(context.Background(), streamer, runCfg(), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	got := lastUserText(t, streamer.requests[1])
	if got != "Your final reply was cut off at the output length limit. Reply again with the complete text, written more briefly so it fits." {
		t.Fatalf("feedback %q", got)
	}
}

func TestEmptyReplyGetsEmptyFeedback(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{textEvents("   ", "stop"), textEvents("done", "stop")}}
	_, err := Run(context.Background(), streamer, runCfg(), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	got := lastUserText(t, streamer.requests[1])
	if got != "Your reply was empty. Give your final reply as your task describes." {
		t.Fatalf("feedback %q", got)
	}
}

func TestToolCallTurnsStillLoop(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{toolEvents("read_file", `{"path":"x"}`), textEvents("done", "stop")}}
	res, err := Run(context.Background(), streamer, runCfg(), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stats.ToolCalls["read_file"] != 1 || res.Text != "done" {
		t.Fatalf("stats %#v text %q", res.Stats, res.Text)
	}
}

func TestTurnLimitAndNearLimitReminder(t *testing.T) {
	readCall := toolEvents("read_file", `{"path":"x"}`)
	streamer := &fakeStreamer{responses: [][]llm.Event{readCall, readCall, readCall}}
	cfg := runCfg()
	cfg.MaxTurns = 2
	_, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err == nil || !strings.Contains(err.Error(), "agent reached turn limit without a final reply") {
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

func TestTimeReminderFiresBeforeTimeout(t *testing.T) {
	streamer := &fakeStreamer{
		responses: [][]llm.Event{toolEvents("read_file", `{"path":"x"}`), textEvents("done", "stop")},
		delays:    []time.Duration{400 * time.Millisecond},
	}
	cfg := runCfg()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := Run(ctx, streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stats.LimitReminderFired {
		t.Fatal("time-based limit reminder did not fire")
	}
	got := lastUserText(t, streamer.requests[1])
	if !strings.Contains(got, "give your final reply now") {
		t.Fatalf("reminder %q", got)
	}
}

func TestNoTimeReminderWhenFarFromTimeout(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{toolEvents("read_file", `{"path":"x"}`), textEvents("done", "stop")}}
	cfg := runCfg()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stats.LimitReminderFired {
		t.Fatal("limit reminder fired far from timeout")
	}
}

func TestNoTimeReminderWithoutDeadline(t *testing.T) {
	streamer := &fakeStreamer{
		responses: [][]llm.Event{toolEvents("read_file", `{"path":"x"}`), textEvents("done", "stop")},
		delays:    []time.Duration{20 * time.Millisecond},
	}
	res, err := Run(context.Background(), streamer, runCfg(), []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stats.LimitReminderFired {
		t.Fatal("limit reminder fired without a context deadline")
	}
}

func TestIdleStreamErrorIsRetried(t *testing.T) {
	streamer := &fakeStreamer{
		responses: [][]llm.Event{nil, textEvents("done", "stop")},
		errs:      []error{&llm.StreamIdleError{Idle: 50 * time.Millisecond}},
	}
	cfg := runCfg()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Run(ctx, streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(streamer.requests) != 2 {
		t.Fatalf("got %d requests", len(streamer.requests))
	}
}

func TestToolOutputCapUTF8Boundary(t *testing.T) {
	tool := testTool{name: "read_file", schema: `{"type":"object"}`, out: "ab界面"}
	part := executeOne(context.Background(), RunConfig{Tools: []Tool{tool}, ToolOutputCap: 4}, &llm.ToolUse{ID: "x", Name: "read_file", Args: json.RawMessage(`{}`)})
	if strings.Contains(part.ToolResult.Content, "�") || !strings.HasPrefix(part.ToolResult.Content, "ab") {
		t.Fatalf("bad truncation %q", part.ToolResult.Content)
	}
}

type slowTool struct{ Tool }

func (slowTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	time.Sleep(5 * time.Millisecond)
	return "ok", nil
}

func TestToolTimeRecordedIntoContextJob(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{
		toolEvents("read_file", `{"path":"a.go"}`),
		textEvents("done", "stop"),
	}}
	j := &perf.Job{}
	ctx := perf.WithJob(context.Background(), j)
	cfg := runCfg()
	cfg.Tools = []Tool{slowTool{readTool()}}
	if _, err := Run(ctx, streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}}); err != nil {
		t.Fatal(err)
	}
	s := j.Summary()
	if s.ToolCalls != 1 {
		t.Fatalf("tool calls = %d, want 1", s.ToolCalls)
	}
	if s.ToolTime <= 0 {
		t.Fatalf("tool time = %v, want positive", s.ToolTime)
	}
}
