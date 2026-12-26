package agent

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
)

func TestAstraWrapUpPreservesCacheAndBoundsLatestResult(t *testing.T) {
	big := strings.Repeat("first cached tool output\n", 200)
	newer := strings.Repeat("第二条工具结果\n", 200)
	first := toolEvents("earlier", `{}`)
	next := toolEvents("later", `{}`)
	addUsage := func(events []llm.Event, tokens int) []llm.Event {
		return append([]llm.Event{{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: tokens}}}, events...)
	}
	stream := &fakeStreamer{responses: [][]llm.Event{addUsage(first, 1000), addUsage(next, 8800), textEvents("ok", "stop")}}
	cfg := RunConfig{
		Model: "codex/gpt-6.3-astra", CheckpointModel: "magpie/codex/gpt-6.3-astra",
		Effort: "medium", ContextWindow: 11000, MaxTurns: 8,
		Tools: []Tool{testTool{name: "earlier", schema: `{"type":"object"}`, out: big}, testTool{name: "later", schema: `{"type":"object"}`, out: newer}},
	}
	res, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
	if err != nil || res.Stats.StopReason != StopReasonContextWindow || len(stream.requests) != 3 {
		t.Fatalf("stats=%+v requests=%d err=%v", res.Stats, len(stream.requests), err)
	}
	last := stream.requests[2]
	if last.Effort != "medium" || last.ToolChoice != llm.ToolChoiceNone || last.MaxTokens != wrapUpMaxTokens(cfg.ContextWindow) {
		t.Fatalf("wrap-up effort=%s choice=%s max=%d", last.Effort, last.ToolChoice, last.MaxTokens)
	}
	if got := last.Messages[2].Parts[0].ToolResult.Content; got != big {
		t.Fatal("rewrote cached first response")
	}
	trimmed := last.Messages[4].Parts[0].ToolResult.Content
	if !strings.HasSuffix(trimmed, trimmedToolResultNotice) || !utf8.ValidString(trimmed) || len(trimmed) <= trimmedToolResultPreviewMax+len(trimmedToolResultNotice) {
		t.Fatalf("bad preview of current result (%d bytes)", len(trimmed))
	}
	if got := 8800 + EstimateMessagesTokens(last.Messages[3:]); got > maxInputBudget(cfg.ContextWindow) {
		t.Fatalf("estimated prompt %d exceeds %d", got, maxInputBudget(cfg.ContextWindow))
	}
}

func TestTrimLatestResultsLeavesFrozenHistoryAndPairingIntact(t *testing.T) {
	part := func(id string, n int) llm.Part {
		return llm.Part{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: id, Content: strings.Repeat("x", n)}}
	}
	msgs := []llm.Message{
		{Role: "user", Parts: []llm.Part{part("frozen", 5200)}},
		{Role: "user", Parts: []llm.Part{part("older", 4800)}},
		{Role: "user", Parts: []llm.Part{part("new", 1300)}},
	}
	original := msgs[2].Parts
	if got := trimToolResultsForWrapUp(msgs, 1, 120); got < 120 {
		t.Fatalf("only reclaimed %d", got)
	}
	if len(msgs[0].Parts[0].ToolResult.Content) != 5200 || len(msgs[1].Parts[0].ToolResult.Content) != 4800 || msgs[2].Parts[0].ToolResult.ToolUseID != "new" || len(original[0].ToolResult.Content) != 1300 {
		t.Fatal("cached history, call ID or shared part changed")
	}
	if got := trimToolResultsForWrapUp(msgs, 1, 1200); got < 1200 || len(msgs[0].Parts[0].ToolResult.Content) != 5200 {
		t.Fatalf("fallback saved %d", got)
	}
}
