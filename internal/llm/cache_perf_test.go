package llm

import (
	"encoding/json"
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
