package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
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
	payload := anthropicPayload(req)
	if got := countAnthropicBreakpoints(payload); got != 4 {
		t.Fatalf("expected 4 breakpoints (system + L2 + survey tail + rolling last), got %d", got)
	}
	// Ensure Survey tail assistant text block actually carries cache_control
	msgs := payload["messages"].([]any)
	assistantBlocks := msgs[1].(map[string]any)["content"].([]any)
	if _, has := assistantBlocks[0].(map[string]any)["cache_control"]; has {
		t.Fatalf("thinking block must not receive cache_control")
	}
	if _, has := assistantBlocks[1].(map[string]any)["cache_control"]; !has {
		t.Fatalf("expected survey tail assistant text block to have cache_control")
	}

	// Even if caller marks >2 explicit breakpoints, total must stay <= 4
	req.Messages[0].Parts[0].Cache = true
	req.Messages[0].Parts[2].Cache = true
	payload2 := anthropicPayload(req)
	if got := countAnthropicBreakpoints(payload2); got > 4 {
		t.Fatalf("expected at most 4 breakpoints even with extra Cache flags, got %d", got)
	}
}

func TestListMagpieModelsTTLCacheAndUnknownModelPenetration(t *testing.T) {
	ResetMagpieCache()
	origTTL := magpieCacheTTL
	magpieCacheTTL = 5 * time.Minute
	t.Cleanup(func() {
		magpieCacheTTL = origTTL
		ResetMagpieCache()
	})

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"data":[{"id":"model-a","tool_call":true,"context_window":128000,"native_endpoints":["/v1/responses"]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a","tool_call":true,"context_window":128000,"native_endpoints":["/v1/responses"]},{"id":"model-b","tool_call":true,"context_window":200000,"native_endpoints":["/v1/messages"]}]}`))
	}))
	defer srv.Close()

	cfg := store.Config{
		Providers: []store.ProviderConfig{{Name: "magpie", BaseURL: srv.URL}},
	}
	// First call populates cache
	r1, err := ClientForModel(context.Background(), cfg, "magpie/model-a")
	if err != nil || r1.ContextWindow != 128000 || r1.Protocol != ProtocolOpenAIResponses {
		t.Fatalf("unexpected first resolve: %+v, err=%v", r1, err)
	}
	// Second call hits cache without extra HTTP request
	r2, err := ClientForModel(context.Background(), cfg, "magpie/model-a")
	if err != nil || r2.ContextWindow != 128000 {
		t.Fatalf("unexpected second resolve: %+v, err=%v", r2, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 HTTP call (cached), got %d", got)
	}
	// Unknown model penetrates cache once and picks up newly added model-b
	r3, err := ClientForModel(context.Background(), cfg, "magpie/model-b")
	if err != nil || r3.ContextWindow != 200000 || r3.Protocol != ProtocolAnthropic {
		t.Fatalf("unexpected penetrated resolve: %+v, err=%v", r3, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 HTTP calls after cache miss penetration, got %d", got)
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
