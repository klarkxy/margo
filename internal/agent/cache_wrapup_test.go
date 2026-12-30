package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
)

func TestWrapUpPreservesCacheAndBoundsLatestResult(t *testing.T) {
	big := strings.Repeat("first cached tool output\n", 200)
	newer := strings.Repeat("第二条工具结果\n", 200)
	first := toolEvents("earlier", `{}`)
	next := toolEvents("later", `{}`)
	addUsage := func(events []llm.Event, tokens int) []llm.Event {
		return append([]llm.Event{{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: tokens}}}, events...)
	}
	stream := &fakeStreamer{responses: [][]llm.Event{addUsage(first, 1000), addUsage(next, 8800), textEvents("ok", "stop")}}
	cfg := RunConfig{
		Model: "test-model", CheckpointModel: "provider/test-model",
		Effort: "medium", ContextWindow: 11000, MaxTurns: 8,
		Tools: []Tool{testTool{name: "earlier", schema: `{"type":"object"}`, out: big}, testTool{name: "later", schema: `{"type":"object"}`, out: newer}},
	}
	res, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
	if err != nil || res.Stats.StopReason != StopReasonContextWindow || len(stream.requests) != 3 {
		t.Fatalf("stats=%+v requests=%d err=%v", res.Stats, len(stream.requests), err)
	}
	last := stream.requests[2]
	if last.Effort != "" || last.ToolChoice != llm.ToolChoiceNone || last.MaxTokens != wrapUpMaxTokens(cfg.ContextWindow) {
		t.Fatalf("wrap-up effort=%s choice=%s max=%d", last.Effort, last.ToolChoice, last.MaxTokens)
	}
	if got := last.Messages[2].Parts[0].ToolResult.Content; got != big {
		t.Fatal("rewrote cached first response")
	}
	trimmed := last.Messages[4].Parts[0].ToolResult.Content
	if !strings.HasSuffix(trimmed, trimmedToolResultNotice) || !utf8.ValidString(trimmed) || len(trimmed) <= 256+len(trimmedToolResultNotice) {
		t.Fatalf("bad preview of current result (%d bytes)", len(trimmed))
	}
	if got := 8800 + EstimateMessagesTokens(last.Messages[3:]); got > maxInputBudget(cfg.ContextWindow) {
		t.Fatalf("estimated prompt %d exceeds %d", got, maxInputBudget(cfg.ContextWindow))
	}
}

func TestWrapUpKeepsSmallUsefulPreviews(t *testing.T) {
	for _, text := range []string{strings.Repeat("abc", 250), strings.Repeat("文本", 120), strings.Repeat("a字", 100)} {
		want := 12
		needed := EstimateTextTokens(text) - EstimateTextTokens(trimmedToolResultNotice) - want
		msgs := []llm.Message{{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{Content: text}}}}}
		saved := trimToolResultsForWrapUp(msgs, 0, needed)
		value := msgs[0].Parts[0].ToolResult.Content
		preview, ok := strings.CutSuffix(value, trimmedToolResultNotice)
		if saved < needed || !ok || !utf8.ValidString(preview) || !strings.HasPrefix(text, preview) || EstimateTextTokens(preview) != want {
			t.Fatalf("saved %d, need %d, preview %q", saved, needed, value)
		}
	}
}

func TestWrapUpTrimsPreviousReadOnlyWhenNewOutputIsInsufficient(t *testing.T) {
	first := toolEvents("earlier", `{}`)
	next := toolEvents("later", `{}`)
	next[0].ToolCall.ID = "call-2"
	next[3].Usage.UncachedInput = 9_620
	stream := &fakeStreamer{responses: [][]llm.Event{first, next, textEvents("ok", "stop")}}
	cfg := RunConfig{
		Model: "fake", ContextWindow: 11000, MaxTurns: 8,
		Tools: []Tool{testTool{name: "earlier", schema: `{"type":"object"}`, out: strings.Repeat("x", 4000)}, testTool{name: "later", schema: `{"type":"object"}`, out: "ok"}},
	}
	_, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
	if err != nil || len(stream.requests) != 3 {
		t.Fatalf("requests=%d err=%v", len(stream.requests), err)
	}
	before, after := stream.requests[1], stream.requests[2]
	old := before.Messages[2].Parts[0].ToolResult.Content
	trimmed := after.Messages[2].Parts[0].ToolResult
	if len(old) != 4000 || trimmed.ToolUseID != "call-1" || !strings.HasSuffix(trimmed.Content, trimmedToolResultNotice) || after.Messages[4].Parts[0].ToolResult.ToolUseID != "call-2" {
		t.Fatal("lost a tool pair or overwrote the previous request")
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

type effortScopedStreamer struct {
	*fakeStreamer
	scoped bool
}

func (s effortScopedStreamer) EffortScopedCache(string) bool { return s.scoped }

func TestEffortScopedWrapUpPreservesEffortAndCachePrefix(t *testing.T) {
	big := strings.Repeat("first cached tool output\n", 200)
	newer := strings.Repeat("second tool result\n", 200)
	first := toolEvents("earlier", `{}`)
	next := toolEvents("later", `{}`)
	addUsage := func(events []llm.Event, tokens int) []llm.Event {
		return append([]llm.Event{{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: tokens}}}, events...)
	}
	base := &fakeStreamer{responses: [][]llm.Event{addUsage(first, 1000), addUsage(next, 8800), textEvents("ok", "stop")}}
	stream := effortScopedStreamer{fakeStreamer: base, scoped: true}
	cfg := RunConfig{
		Model: "gpt-5", CheckpointModel: "provider/gpt-5",
		Effort: "medium", ContextWindow: 11000, MaxTurns: 8,
		Tools: []Tool{testTool{name: "earlier", schema: `{"type":"object"}`, out: big}, testTool{name: "later", schema: `{"type":"object"}`, out: newer}},
	}
	res, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
	if err != nil || res.Stats.StopReason != StopReasonContextWindow || len(base.requests) != 3 {
		t.Fatalf("stats=%+v requests=%d err=%v", res.Stats, len(base.requests), err)
	}
	last := base.requests[2]
	if last.Effort != "medium" || last.ToolChoice != llm.ToolChoiceNone || last.MaxTokens != wrapUpMaxTokens(cfg.ContextWindow) {
		t.Fatalf("effort-scoped wrap-up changed effort=%q choice=%q max=%d", last.Effort, last.ToolChoice, last.MaxTokens)
	}
	if got := last.Messages[2].Parts[0].ToolResult.Content; got != big {
		t.Fatal("rewrote cached first response")
	}
}

func TestEffortScopedStreamDropRetryPreservesEffortAndAvoidsDegradedLatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var saved []TurnCheckpoint
		base := &fakeStreamer{responses: [][]llm.Event{
			{{Kind: llm.EventDone, StopReason: "stop"}}, // empty drop on turn 1
			toolEvents("read_file", `{"path":"a.go"}`),  // retry succeeds
			textEvents("done", "stop"),                  // turn 2 must still keep "high"
		}}
		stream := effortScopedStreamer{fakeStreamer: base, scoped: true}
		cfg := runCfg()
		cfg.Model = "claude-sonnet-4-5"
		cfg.Effort = "high"
		cfg.OnCheckpoint = func(cp TurnCheckpoint) { saved = append(saved, cp) }
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
		if err != nil || res.Text != "done" || res.Stats.StreamDrops != 1 || len(base.requests) != 3 {
			t.Fatalf("requests=%d stats=%+v err=%v", len(base.requests), res.Stats, err)
		}
		for i, req := range base.requests {
			if req.Effort != "high" {
				t.Fatalf("req[%d].Effort = %q, want high", i, req.Effort)
			}
		}
		if len(saved) == 0 || saved[len(saved)-1].DegradedEffortCap != "" {
			t.Fatalf("expected empty DegradedEffortCap on effort-scoped checkpoint, got %+v", saved)
		}

		// Legacy checkpoint with DegradedEffortCap="low" must not downgrade an effort-scoped endpoint.
		resumeBase := &fakeStreamer{responses: [][]llm.Event{textEvents("resumed", "stop")}}
		resumeStream := effortScopedStreamer{fakeStreamer: resumeBase, scoped: true}
		cp := saved[len(saved)-1]
		cp.DegradedEffortCap = "low"
		cfg.OnCheckpoint = nil
		cfg.Resume = &cp
		res, err = Run(t.Context(), resumeStream, cfg, []llm.Part{{Text: "review"}})
		if err != nil || res.Text != "resumed" || len(resumeBase.requests) != 1 || resumeBase.requests[0].Effort != "high" {
			t.Fatalf("resumed effort-scoped run downgraded effort: reqs=%+v err=%v", resumeBase.requests, err)
		}
	})
}

func TestEffortScopedTextCompletionRetryPreservesEffort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := &fakeStreamer{responses: [][]llm.Event{
			textEvents("cut", "stop"),
			{{Kind: llm.EventDone, StopReason: "stop"}},
			textEvents("complete", "stop"),
		}}
		stream := effortScopedStreamer{fakeStreamer: base, scoped: true}
		cfg := runCfg()
		cfg.Model, cfg.Effort = "gpt-5", "high"
		cfg.TextCompletion = &TextCompletion{Prompt: "Finish.", Incomplete: func(text string, _ llm.Usage) bool { return text == "cut" }}
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		if err != nil || len(base.requests) != 3 || res.Text != "complete" || res.Stats.StreamDrops != 1 {
			t.Fatalf("requests=%d stats=%+v err=%v", len(base.requests), res.Stats, err)
		}
		for i, req := range base.requests {
			if req.Effort != "high" {
				t.Fatalf("req[%d].Effort = %q, want high", i, req.Effort)
			}
		}
	})
}

type anthropicWireEffortStreamer struct {
	*fakeStreamer
}

func (anthropicWireEffortStreamer) EffortScopedCache(string) bool { return true }

func (anthropicWireEffortStreamer) EffectiveMaxTokens(model, effort string, limit int) int {
	client := llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolAnthropic}}
	return client.EffectiveMaxTokens(model, effort, limit)
}

func TestEffortScopedWrapUpAndFormatRepairClearEffortOnlyOnWireOverflow(t *testing.T) {
	t.Run("small window clears high effort on wrap-up when EffectiveMaxTokens overflows", func(t *testing.T) {
		first := toolEvents("earlier", `{}`)
		first[3].Usage = &llm.Usage{UncachedInput: 29_000}
		base := &fakeStreamer{responses: [][]llm.Event{first, textEvents("ok", "stop")}}
		stream := anthropicWireEffortStreamer{base}
		cfg := RunConfig{
			Model:         "claude-sonnet-4-5",
			Effort:        "high",
			ContextWindow: 32_768,
			MaxTurns:      8,
			Tools:         []Tool{testTool{name: "earlier", schema: `{"type":"object"}`, out: "small"}},
		}
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
		if err != nil || res.Stats.StopReason != StopReasonContextWindow || len(base.requests) != 2 {
			t.Fatalf("stats=%+v requests=%d err=%v", res.Stats, len(base.requests), err)
		}
		if base.requests[0].Effort != "high" {
			t.Fatalf("turn 1 effort = %q, want high", base.requests[0].Effort)
		}
		if base.requests[1].Effort != "" {
			t.Fatalf("small-window wrap-up effort = %q, want empty to avoid EffectiveMaxTokens overflow", base.requests[1].Effort)
		}
	})

	t.Run("large window keeps high effort on wrap-up when EffectiveMaxTokens fits", func(t *testing.T) {
		first := toolEvents("earlier", `{}`)
		first[3].Usage = &llm.Usage{UncachedInput: 173_500}
		base := &fakeStreamer{responses: [][]llm.Event{first, textEvents("ok", "stop")}}
		stream := anthropicWireEffortStreamer{base}
		cfg := RunConfig{
			Model:         "claude-sonnet-4-5",
			Effort:        "high",
			ContextWindow: 200_000,
			MaxTurns:      8,
			Tools:         []Tool{testTool{name: "earlier", schema: `{"type":"object"}`, out: "small"}},
		}
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
		if err != nil || res.Stats.StopReason != StopReasonContextWindow || len(base.requests) != 2 {
			t.Fatalf("stats=%+v requests=%d err=%v", res.Stats, len(base.requests), err)
		}
		if base.requests[1].Effort != "high" {
			t.Fatalf("large-window wrap-up effort = %q, want high", base.requests[1].Effort)
		}
	})

	t.Run("small window clears high effort on structured format repair when EffectiveMaxTokens overflows", func(t *testing.T) {
		bad := textEvents("not json", "stop")
		bad[1].Usage = &llm.Usage{UncachedInput: 10_000}
		base := &fakeStreamer{responses: [][]llm.Event{bad, textEvents(`{"ok":true}`, "stop")}}
		stream := anthropicWireEffortStreamer{base}
		cfg := RunConfig{
			Model:         "claude-sonnet-4-5",
			Effort:        "high",
			ContextWindow: 32_768,
			MaxTurns:      8,
			Finish: func(text string) (json.RawMessage, error) {
				if text == `{"ok":true}` {
					return json.RawMessage(text), nil
				}
				return nil, errors.New("invalid json")
			},
		}
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Text: "review"}})
		if err != nil || res.Stats.FormatRetries != 1 || len(base.requests) != 2 {
			t.Fatalf("stats=%+v requests=%d err=%v", res.Stats, len(base.requests), err)
		}
		if base.requests[1].Effort != "" {
			t.Fatalf("small-window format repair effort = %q, want empty", base.requests[1].Effort)
		}
	})
}
