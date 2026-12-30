package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func countAnthropicBreakpoints(payload map[string]any) int {
	n := 0
	if sys, ok := payload["system"].([]any); ok {
		for _, item := range sys {
			if m, ok := item.(map[string]any); ok {
				if _, has := m["cache_control"]; has {
					n++
				}
			}
		}
	}
	if msgs, ok := payload["messages"].([]any); ok {
		for _, msg := range msgs {
			m, ok := msg.(map[string]any)
			if !ok {
				continue
			}
			blocks, _ := m["content"].([]any)
			for _, blk := range blocks {
				if bm, ok := blk.(map[string]any); ok {
					if _, has := bm["cache_control"]; has {
						n++
					}
				}
			}
		}
	}
	return n
}

func TestAnthropicCacheBreakpointBudgetWithSurveyHistory(t *testing.T) {
	req := Request{
		Model:  "claude-sonnet-4",
		System: "system prompt",
		Effort: "low",
		Tools: []ToolDef{{
			Name:        "read_file",
			Description: "read a file",
			Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		Messages: []Message{
			{Role: "user", Parts: []Part{
				{Kind: PartText, Text: "L1 repo rules"},
				{Kind: PartText, Text: "L2 change diff", Cache: true},
				{Kind: PartText, Text: "survey task"},
			}},
			{Role: "assistant", Parts: []Part{
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "thinking", Signature: "sig"}},
				{Kind: PartText, Text: "survey summary", Cache: true},
			}},
			{Role: "user", Parts: []Part{
				{Kind: PartText, Text: "direction reviewer task"},
			}},
		},
	}
	payload := captureWireRequest(t, ProtocolAnthropic, req)
	if got := countAnthropicBreakpoints(payload); got != 4 {
		t.Fatalf("expected 4 breakpoints (system + L2 + survey tail + rolling last), got %d", got)
	}
	msgs := payload["messages"].([]any)
	assistantBlocks := msgs[1].(map[string]any)["content"].([]any)
	if _, has := assistantBlocks[0].(map[string]any)["cache_control"]; has {
		t.Fatalf("thinking block must not receive cache_control")
	}
	if _, has := assistantBlocks[1].(map[string]any)["cache_control"]; !has {
		t.Fatalf("expected survey tail assistant text block to have cache_control")
	}

	req.Messages[0].Parts[0].Cache = true
	req.Messages[0].Parts[2].Cache = true
	payload2 := captureWireRequest(t, ProtocolAnthropic, req)
	if got := countAnthropicBreakpoints(payload2); got > 4 {
		t.Fatalf("expected at most 4 breakpoints even with extra Cache flags, got %d", got)
	}
}

func TestAnthropicWideParallelToolTurnPreservesLookbackBreakpoint(t *testing.T) {
	// 12 parallel tool calls produce 1 thinking + 12 tool_use + 12 tool_result
	// = 25 content blocks (> Anthropic's 20-block cache lookback limit).
	const parallelTools = 12
	assistantParts := make([]Part, 0, 1+parallelTools)
	assistantParts = append(assistantParts, Part{
		Kind:      PartReasoning,
		Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "parallel plan", Signature: "sig-p"},
	})
	toolResults := make([]Part, 0, parallelTools)
	for i := range parallelTools {
		id := fmt.Sprintf("toolu_%02d", i)
		assistantParts = append(assistantParts, Part{
			Kind:    PartToolUse,
			ToolUse: &ToolUse{ID: id, Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)},
		})
		toolResults = append(toolResults, Part{
			Kind:       PartToolResult,
			ToolResult: &ToolResult{ToolUseID: id, Content: "content"},
		})
	}

	req := Request{
		Model:  "claude-sonnet-4",
		System: "system prompt",
		Effort: "low",
		Tools: []ToolDef{{
			Name:        "read_file",
			Description: "read a file",
			Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		Messages: []Message{
			{Role: "user", Parts: []Part{
				{Kind: PartText, Text: "L1 repo rules"},
				{Kind: PartText, Text: "L2 change diff", Cache: true},
				{Kind: PartText, Text: "survey task"},
			}},
			{Role: "assistant", Parts: []Part{
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "survey think", Signature: "sig-s"}},
				{Kind: PartText, Text: "survey summary", Cache: true},
			}},
			{Role: "user", Parts: []Part{
				{Kind: PartText, Text: "direction reviewer task"},
			}},
			{Role: "assistant", Parts: assistantParts},
			{Role: "user", Parts: toolResults},
		},
	}

	payload := captureWireRequest(t, ProtocolAnthropic, req)
	if got := countAnthropicBreakpoints(payload); got != 4 {
		t.Fatalf("wide parallel turn breakpoints = %d, want 4", got)
	}
	msgs := payload["messages"].([]any)
	// msgs[1] is Survey assistant summary (most recent explicit breakpoint).
	surveyBlocks := msgs[1].(map[string]any)["content"].([]any)
	if _, has := surveyBlocks[1].(map[string]any)["cache_control"]; !has {
		t.Fatalf("expected Survey summary explicit breakpoint preserved: %#v", surveyBlocks)
	}
	// msgs[2] is Direction task (previous turn's cached tail, >20 blocks behind lastCacheable).
	prevTurnBlocks := msgs[2].(map[string]any)["content"].([]any)
	if _, has := prevTurnBlocks[0].(map[string]any)["cache_control"]; !has {
		t.Fatalf("expected previous turn tail to retain lookback breakpoint: %#v", prevTurnBlocks)
	}
	// msgs[4] last tool_result is the rolling breakpoint.
	lastTurnBlocks := msgs[4].(map[string]any)["content"].([]any)
	if _, has := lastTurnBlocks[len(lastTurnBlocks)-1].(map[string]any)["cache_control"]; !has {
		t.Fatalf("expected trailing tool_result to have rolling breakpoint")
	}

	// Narrow turn (<=20 blocks) must NOT spend an extra bridge slot, keeping L2 + Survey + rolling.
	reqNarrow := req
	reqNarrow.Messages = append([]Message(nil), req.Messages[:3]...)
	reqNarrow.Messages = append(reqNarrow.Messages,
		Message{Role: "assistant", Parts: assistantParts[:3]}, // 1 thinking + 2 tool_use
		Message{Role: "user", Parts: toolResults[:2]},         // 2 tool_result (total dist = 5 <= 20)
	)
	narrowPayload := captureWireRequest(t, ProtocolAnthropic, reqNarrow)
	if got := countAnthropicBreakpoints(narrowPayload); got != 4 {
		t.Fatalf("narrow turn breakpoints = %d, want 4", got)
	}
	narrowMsgs := narrowPayload["messages"].([]any)
	if _, has := narrowMsgs[0].(map[string]any)["content"].([]any)[1].(map[string]any)["cache_control"]; !has {
		t.Fatalf("narrow turn should keep L2 explicit breakpoint")
	}
	if _, has := narrowMsgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)["cache_control"]; has {
		t.Fatalf("narrow turn should not add redundant lookback bridge breakpoint")
	}
}

func TestSharedHTTPTransportIdleConns(t *testing.T) {
	c := &Client{}
	tr, ok := c.httpClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", c.httpClient().Transport)
	}
	if tr.MaxIdleConnsPerHost < 32 {
		t.Fatalf("expected MaxIdleConnsPerHost >= 32, got %d", tr.MaxIdleConnsPerHost)
	}
}
