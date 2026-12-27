package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestEstimatePromptTokensASCIIAndCJK(t *testing.T) {
	if got := EstimateTextTokens(""); got != 0 {
		t.Fatalf("empty tokens = %d, want 0", got)
	}
	ascii := EstimateTextTokens("12345678") // 8 bytes -> 2 tokens
	if ascii != 2 {
		t.Fatalf("ascii tokens = %d, want 2", ascii)
	}
	cjk := EstimateTextTokens("中文测试") // 4 CJK runes -> 4 tokens
	if cjk != 4 {
		t.Fatalf("cjk tokens = %d, want 4", cjk)
	}
	prompt := EstimatePromptTokens("system prompt", []llm.ToolDef{{Name: "read_file", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}}, []llm.Message{
		llm.TextMessage("user", "hello world"),
	})
	if prompt <= 20 {
		t.Fatalf("expected positive prompt token estimate > 20, got %d", prompt)
	}
}

func TestWindowSafetyFuseFallbackWhenUsageOmitted(t *testing.T) {
	largeOut := strings.Repeat("func exampleLine() { return 42 }\n", 80) // ~2640 bytes -> ~660 tokens
	tool := testTool{name: "read_file", schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`, out: largeOut}

	// Upstream omits EventUsage completely (lastPromptTokens == 0).
	noUsageToolTurn := []llm.Event{
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "call-1", Name: "read_file"}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
	noUsageFinal := []llm.Event{
		{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
		{Kind: llm.EventDone, StopReason: "end_turn"},
	}

	streamer := &fakeStreamer{responses: [][]llm.Event{noUsageToolTurn, noUsageFinal}}
	cfg := RunConfig{
		Model:         "fake",
		System:        strings.Repeat("system ", 40),
		Tools:         []Tool{tool},
		MaxTurns:      10,
		ContextWindow: 600,
	}
	res, err := Run(context.Background(), streamer, cfg, []llm.Part{
		{Kind: llm.PartText, Text: "L1 repo", Cache: true},
		{Kind: llm.PartText, Text: "L2 diff", Cache: true},
		{Kind: llm.PartText, Text: "task"},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonContextWindow {
		t.Fatalf("expected safety fuse to fire with StopReasonContextWindow, got %+v", res.Stats)
	}
	if len(streamer.requests) != 2 {
		t.Fatalf("expected 2 turns, got %d", len(streamer.requests))
	}
	// Turn 2 must set ToolChoiceNone and attach reminder inline on the tool_result RoleUser message
	// (no consecutive RoleUser messages, preserving KV cache and Anthropic role alternation).
	req2 := streamer.requests[1]
	if req2.ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("turn 2 ToolChoice = %q, want %q", req2.ToolChoice, llm.ToolChoiceNone)
	}
	for i := 1; i < len(req2.Messages); i++ {
		if req2.Messages[i-1].Role == req2.Messages[i].Role {
			t.Fatalf("duplicate consecutive role %q at message index %d", req2.Messages[i].Role, i)
		}
	}
	lastMsg := req2.Messages[len(req2.Messages)-1]
	if lastMsg.Role != "user" || len(lastMsg.Parts) != 2 {
		t.Fatalf("expected inline tool_result + text reminder on last user message, got role=%q parts=%d", lastMsg.Role, len(lastMsg.Parts))
	}
	if lastMsg.Parts[0].Kind != llm.PartToolResult || lastMsg.Parts[1].Kind != llm.PartText || !strings.Contains(lastMsg.Parts[1].Text, "close to the limit") {
		t.Fatalf("unexpected parts on last user message: %+v", lastMsg.Parts)
	}
}

func TestPeerWrapUpSignalInlinesSoftReminderOnce(t *testing.T) {
	sig := make(chan WrapUpHint, 1)
	sig <- WrapUpHint{Cause: "peer_sibling", Text: "Peer reviewers finished. Please wrap up soon."}

	streamer := &fakeStreamer{responses: [][]llm.Event{
		toolEvents("read_file", `{"path":"a.go"}`),
		toolEvents("read_file", `{"path":"b.go"}`),
		textEvents("done", "stop"),
	}}
	cfg := runCfg()
	cfg.MaxTurns = 10
	cfg.WrapUpSignal = sig

	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	// Soft peer wrap-up must NOT mark the agent as limit-truncated.
	if res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonNone {
		t.Fatalf("soft wrap-up must not set LimitReminderFired/StopReason, got %+v", res.Stats)
	}
	if len(streamer.requests) != 3 {
		t.Fatalf("expected 3 turns, got %d", len(streamer.requests))
	}
	// Turn 2 request must have the wrap-up attached inline to the tool_result user message,
	// without forcing ToolChoiceNone.
	req2 := streamer.requests[1]
	if req2.ToolChoice != "" {
		t.Fatalf("soft wrap-up should not force ToolChoiceNone, got %q", req2.ToolChoice)
	}
	lastMsg := req2.Messages[len(req2.Messages)-1]
	if lastMsg.Role != "user" || len(lastMsg.Parts) != 2 || lastMsg.Parts[0].Kind != llm.PartToolResult || lastMsg.Parts[1].Kind != llm.PartText {
		t.Fatalf("expected inline tool_result + soft wrap-up text, got %+v", lastMsg)
	}
	if !strings.Contains(lastMsg.Parts[1].Text, "Peer reviewers finished") {
		t.Fatalf("unexpected wrap-up text: %q", lastMsg.Parts[1].Text)
	}
}

func TestAppendInlineReminderPreservesFrozenPrefix(t *testing.T) {
	msgs := []llm.Message{
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "L1+L2", Cache: true}}},
	}
	frozenEnd := frozenPrefixLen(0, 1, msgs)
	if !appendInlineReminder(&msgs, frozenEnd, "nudge") {
		t.Fatal("expected reminder applied")
	}
	if len(msgs[0].Parts) != 1 || msgs[0].Parts[0].Text != "L1+L2" {
		t.Fatalf("frozen prefix mutated: %+v", msgs[0])
	}
	if len(msgs) != 3 || msgs[1].Role != "assistant" || msgs[2].Role != "user" {
		t.Fatalf("expected assistant bridge + user reminder, got %+v", msgs)
	}
}

func TestWindowSafetyFuseCountsNewToolOutputDeltaWithUsage(t *testing.T) {
	largeOut := strings.Repeat("func deltaOutputLine() { return 99 }\n", 80) // ~2960 bytes -> ~740 tokens
	tool := testTool{name: "read_file", schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`, out: largeOut}

	// Turn 1 reports prompt usage of 300 tokens (well below 90% of 1000),
	// but the tool output returned in turn 1 adds ~740 tokens -> next prompt > 1000.
	usageToolTurn := []llm.Event{
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 300, Output: 20}},
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "call-1", Name: "read_file"}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
	finalTurn := []llm.Event{
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 950, Output: 20}},
		{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
		{Kind: llm.EventDone, StopReason: "end_turn"},
	}

	streamer := &fakeStreamer{responses: [][]llm.Event{usageToolTurn, finalTurn}}
	cfg := RunConfig{
		Model:         "fake",
		System:        "sys",
		Tools:         []Tool{tool},
		MaxTurns:      10,
		ContextWindow: 1000,
	}
	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonContextWindow {
		t.Fatalf("expected safety fuse to fire using reported usage + new tool output delta, got %+v", res.Stats)
	}
	if len(streamer.requests) != 2 || streamer.requests[1].ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("expected turn 2 with ToolChoiceNone, got %d requests", len(streamer.requests))
	}
	// Oversized tool output must be trimmed before the wrap-up request so the
	// final prompt stays inside the window budget while preserving tool_call_id pairing.
	req2Last := streamer.requests[1].Messages[len(streamer.requests[1].Messages)-1]
	if req2Last.Role != "user" || len(req2Last.Parts) < 2 || req2Last.Parts[0].ToolResult == nil {
		t.Fatalf("expected tool_result + reminder on turn 2, got %+v", req2Last)
	}
	if !strings.Contains(req2Last.Parts[0].ToolResult.Content, trimmedToolResultNotice) {
		t.Fatalf("expected oversized tool result to be trimmed for wrap-up, got len=%d", len(req2Last.Parts[0].ToolResult.Content))
	}
	if streamer.requests[1].MaxTokens <= 0 || streamer.requests[1].Effort != "" {
		t.Fatalf("expected bounded wrap-up MaxTokens and cleared Effort, got MaxTokens=%d Effort=%q", streamer.requests[1].MaxTokens, streamer.requests[1].Effort)
	}
	// Verify all window sizes (small and standard) keep input budget + wrap-up output strictly below hard window.
	for _, win := range []int{600, 1000, 4096, 8192, 16_384, 32_000, 64_000, 128_000, 200_000} {
		if maxInputBudget(win)+wrapUpMaxTokens(win) >= win {
			t.Fatalf("window=%d: maxInputBudget(%d) + wrapUpMaxTokens(%d) >= window", win, maxInputBudget(win), wrapUpMaxTokens(win))
		}
	}
	for _, win := range []int{128_000, 200_000} {
		if maxInputBudget(win)+maxOutputTokenReserve >= win {
			t.Fatalf("window=%d: maxInputBudget(%d) + maxOutputTokenReserve(%d) >= window", win, maxInputBudget(win), maxOutputTokenReserve)
		}
	}
}

func TestWindowSafetyFuseBoundsMaxTokensWhenTimeNearWinsStopReason(t *testing.T) {
	medOut := strings.Repeat("x", 280) // 70 tokens (< 78-token preview, must fall back to omitted placeholder)
	tool := testTool{name: "read_file", schema: `{"type":"object"}`, out: medOut}

	usageToolTurn := []llm.Event{
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 27_900, Output: 50}},
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "call-1", Name: "read_file"}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{}`}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 1, ID: "call-2", Name: "read_file"}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 1, Args: `{}`}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 1}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
	finalTurn := []llm.Event{
		{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
		{Kind: llm.EventDone, StopReason: "end_turn"},
	}

	streamer := &fakeStreamer{responses: [][]llm.Event{usageToolTurn, finalTurn}}
	cfg := RunConfig{
		Model:         "fake",
		System:        "sys",
		Tools:         []Tool{tool},
		MaxTurns:      10,
		ContextWindow: 32_000,
		Effort:        "high",
		RemainingTime: func() (time.Duration, time.Duration, bool) {
			return 5 * time.Second, time.Minute, true
		},
	}
	res, err := Run(context.Background(), streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.StopReason != StopReasonDeadline {
		t.Fatalf("StopReason = %q, want %q", res.Stats.StopReason, StopReasonDeadline)
	}
	if len(streamer.requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(streamer.requests))
	}
	req2 := streamer.requests[1]
	wantMax := wrapUpMaxTokens(32_000)
	if req2.MaxTokens != wantMax || req2.Effort != "" || req2.ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("turn 2 wrap-up constraints not applied when timeNear won: MaxTokens=%d (want %d) Effort=%q ToolChoice=%q",
			req2.MaxTokens, wantMax, req2.Effort, req2.ToolChoice)
	}
	lastMsg := req2.Messages[len(req2.Messages)-1]
	trimmedCount := 0
	for _, p := range lastMsg.Parts {
		if p.Kind == llm.PartToolResult && p.ToolResult != nil && p.ToolResult.Content == trimmedToolResultOmitted {
			trimmedCount++
		}
	}
	if trimmedCount == 0 {
		t.Fatalf("expected medium 70-token tool results to fall back to %q, got %+v", trimmedToolResultOmitted, lastMsg.Parts)
	}
}

func TestWindowSafetyFuseCompactsManyTinyToolCallsBelowHardWindow(t *testing.T) {
	tinyOut := strings.Repeat("a", 64) // 16 tokens each (<= trimmedToolResultMinTokens)
	tool := testTool{name: "grep", schema: `{"type":"object"}`, out: tinyOut}

	const numCalls = 120
	events := []llm.Event{
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 500, Output: 50}},
	}
	for i := 0; i < numCalls; i++ {
		events = append(events,
			llm.Event{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: i, ID: "c" + strings.Repeat("0", 4) + string(rune('a'+i%26)), Name: "grep"}},
			llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: i, Args: `{}`}},
			llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: i}},
		)
	}
	events = append(events, llm.Event{Kind: llm.EventDone, StopReason: "tool_use"})
	finalTurn := []llm.Event{
		{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
		{Kind: llm.EventDone, StopReason: "end_turn"},
	}

	streamer := &fakeStreamer{responses: [][]llm.Event{events, finalTurn}}
	cfg := RunConfig{
		Model:         "fake",
		System:        "sys",
		Tools:         []Tool{tool},
		MaxTurns:      10,
		ContextWindow: 2000,
	}
	res, err := Run(context.Background(), streamer, cfg, []llm.Part{
		{Kind: llm.PartText, Text: "L1", Cache: true},
		{Kind: llm.PartText, Text: "task"},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Stats.LimitReminderFired || len(streamer.requests) != 2 {
		t.Fatalf("expected safety fuse wrap-up on turn 2, got stats=%+v reqs=%d", res.Stats, len(streamer.requests))
	}
	req2 := streamer.requests[1]
	est2 := EstimatePromptTokens(cfg.System, req2.Tools, req2.Messages)
	if est2+req2.MaxTokens >= cfg.ContextWindow {
		t.Fatalf("turn 2 prompt (%d) + MaxTokens (%d) = %d >= window (%d)", est2, req2.MaxTokens, est2+req2.MaxTokens, cfg.ContextWindow)
	}
	if req2.Messages[0].Parts[0].Text != "L1" {
		t.Fatalf("frozen prefix mutated: %+v", req2.Messages[0])
	}
	for i := 1; i < len(req2.Messages); i++ {
		if req2.Messages[i-1].Role == req2.Messages[i].Role {
			t.Fatalf("duplicate consecutive role %q at index %d", req2.Messages[i].Role, i)
		}
	}
}

func TestWindowSafetyFuseMultiTurnTailCompactionClampsLoggedSlice(t *testing.T) {
	tinyOut := strings.Repeat("a", 64) // 16 tokens each
	tool := testTool{name: "grep", schema: `{"type":"object"}`, out: tinyOut}

	singleCallTurn := func(id string, inTok int) []llm.Event {
		return []llm.Event{
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: inTok, Output: 10}},
			{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: id, Name: "grep"}},
			{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{}`}},
			{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
			{Kind: llm.EventDone, StopReason: "tool_use"},
		}
	}
	burstEvents := []llm.Event{
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 600, Output: 50}},
	}
	for i := 0; i < 100; i++ {
		burstEvents = append(burstEvents,
			llm.Event{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: i, ID: "b" + strings.Repeat("0", 3) + string(rune('a'+i%26)), Name: "grep"}},
			llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: i, Args: `{}`}},
			llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: i}},
		)
	}
	burstEvents = append(burstEvents, llm.Event{Kind: llm.EventDone, StopReason: "tool_use"})
	finalTurn := []llm.Event{
		{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
		{Kind: llm.EventDone, StopReason: "end_turn"},
	}

	streamer := &fakeStreamer{responses: [][]llm.Event{
		singleCallTurn("c1", 200),
		singleCallTurn("c2", 300),
		burstEvents,
		finalTurn,
	}}
	cfg := RunConfig{
		Model:         "fake",
		System:        "sys",
		Tools:         []Tool{tool},
		MaxTurns:      10,
		ContextWindow: 2000,
	}
	res, err := Run(context.Background(), streamer, cfg, []llm.Part{
		{Kind: llm.PartText, Text: "L1", Cache: true},
		{Kind: llm.PartText, Text: "task"},
	})
	if err != nil {
		t.Fatalf("multi-turn tail compaction Run failed: %v", err)
	}
	if len(streamer.requests) != 4 || !res.Stats.LimitReminderFired {
		t.Fatalf("expected 4 turns with LimitReminderFired, got reqs=%d stats=%+v", len(streamer.requests), res.Stats)
	}
	req4 := streamer.requests[3]
	if req4.ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("turn 4 ToolChoice = %q, want %q", req4.ToolChoice, llm.ToolChoiceNone)
	}
	est4 := EstimatePromptTokens(cfg.System, req4.Tools, req4.Messages)
	if est4+req4.MaxTokens >= cfg.ContextWindow {
		t.Fatalf("turn 4 prompt (%d) + MaxTokens (%d) = %d >= window (%d)", est4, req4.MaxTokens, est4+req4.MaxTokens, cfg.ContextWindow)
	}
}
