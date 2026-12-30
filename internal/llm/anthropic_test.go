package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestAnthropicRequestAndStream(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("anthropic-version") == "" {
			t.Errorf("missing anthropic-version")
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"message_start","usage":{"input_tokens":11,"cache_read_input_tokens":40,"cache_creation_input_tokens":5}}`)
		writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`)
		writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think"}}`)
		writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`)
		writeSSE(w, `{"type":"content_block_stop","index":0}`)
		writeSSE(w, `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`)
		writeSSE(w, `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`)
		writeSSE(w, `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"x\"}"}}`)
		writeSSE(w, `{"type":"content_block_stop","index":1}`)
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":12}}`)
		writeSSE(w, `{"type":"message_stop"}`)
	}))
	defer server.Close()
	client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolAnthropic, BaseURL: server.URL, APIKey: "test-key"}, IdleTimeout: time.Second}
	req := Request{
		Model:  "model",
		System: "system",
		Effort: "high",
		Messages: []Message{{Role: "user", Parts: []Part{
			{Kind: PartText, Text: "L1", Cache: true},
			{Kind: PartText, Text: "L2", Cache: true},
			{Kind: PartText, Text: "L3"},
		}}},
		Tools: []ToolDef{{Name: "read_file", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}},
	}
	events := collectEvents(t, client, req)
	system := body["system"].([]any)
	systemBlock := system[0].(map[string]any)
	if systemBlock["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatalf("system cache breakpoint missing: %#v", systemBlock)
	}
	if body["thinking"].(map[string]any)["budget_tokens"].(float64) != 24576 {
		t.Fatalf("wrong thinking budget: %#v", body["thinking"])
	}
	if body["max_tokens"].(float64) != 25600 {
		t.Fatalf("high effort max_tokens was not raised above budget: %#v", body["max_tokens"])
	}
	messages := body["messages"].([]any)
	blocks := messages[0].(map[string]any)["content"].([]any)
	cacheCount := 0
	for _, block := range blocks {
		if block.(map[string]any)["cache_control"] != nil {
			cacheCount++
		}
	}
	if cacheCount != 3 {
		t.Fatalf("expected L1/L2/last breakpoints in first message, got %d: %#v", cacheCount, blocks)
	}
	var reasoning *ReasoningBlock
	var args string
	var inputUsage, outputUsage bool
	var done bool
	for _, ev := range events {
		switch ev.Kind {
		case EventReasoningDelta:
			if ev.Reasoning != nil && ev.Reasoning.Complete {
				reasoning = ev.Reasoning
			}
		case EventToolCallArgsDelta:
			args += ev.ToolCall.Args
		case EventUsage:
			if ev.Usage.UncachedInput == 11 && ev.Usage.CacheRead == 40 && ev.Usage.CacheWrite == 5 {
				inputUsage = true
			}
			if ev.Usage.Output == 12 {
				outputUsage = true
			}
		case EventDone:
			done = true
		}
	}
	if reasoning == nil || reasoning.Text != "think" || reasoning.Signature != "sig" {
		t.Fatalf("reasoning block not assembled: %#v", reasoning)
	}
	if args != `{"path":"x"}` || !done || !inputUsage || !outputUsage {
		t.Fatalf("bad stream args=%q done=%v input=%v output=%v", args, done, inputUsage, outputUsage)
	}
}

func TestAnthropicReasoningRoundTripEncoding(t *testing.T) {
	body := captureWireRequest(t, ProtocolAnthropic, Request{
		Model:  "claude-sonnet-4",
		Effort: "low",
		Messages: []Message{
			TextMessage("user", "hi"),
			{Role: "assistant", Parts: []Part{
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "thinking text", Signature: "signature"}},
				{Kind: PartText, Text: "answer"},
			}},
			TextMessage("user", "follow up"),
		},
	})
	messages := body["messages"].([]any)
	blocks := messages[1].(map[string]any)["content"].([]any)
	block := blocks[0].(map[string]any)
	if block["type"] != "thinking" || block["thinking"] != "thinking text" || block["signature"] != "signature" {
		t.Fatalf("thinking block not round-tripped: %#v", block)
	}
}

func TestAnthropicEmptyEffortOmitsHistoricalThinkingBlocks(t *testing.T) {
	body := captureWireRequest(t, ProtocolAnthropic, Request{
		Model:  "claude-sonnet-4",
		System: "sys",
		Effort: "",
		Messages: []Message{
			TextMessage("user", "hi"),
			{Role: "assistant", Parts: []Part{
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "prior thought", Signature: "sig1"}},
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Raw: json.RawMessage(`{"type":"redacted_thinking","data":"opaque"}`)}},
				{Kind: PartText, Text: "answer"},
			}},
			TextMessage("user", "follow up"),
		},
	})
	if _, hasThinking := body["thinking"]; hasThinking {
		t.Fatalf("empty effort must omit top-level thinking: %#v", body["thinking"])
	}
	messages := body["messages"].([]any)
	blocks := messages[1].(map[string]any)["content"].([]any)
	if len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "text" || blocks[0].(map[string]any)["text"] != "answer" {
		t.Fatalf("empty effort must omit historical thinking blocks, got %#v", blocks)
	}
}

func TestAnthropicEmptyEffortPreservesThinkingDuringPendingToolExchange(t *testing.T) {
	req := Request{
		Model:  "claude-sonnet-4",
		System: "sys",
		Effort: "",
		Tools:  []ToolDef{{Name: "read_file", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}},
		Messages: []Message{
			TextMessage("user", "survey"),
			{Role: "assistant", Parts: []Part{
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "prior completed thought", Signature: "sig-survey"}},
				{Kind: PartText, Text: "survey summary"},
			}},
			TextMessage("user", "inspect file"),
			{Role: "assistant", Parts: []Part{
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "tool plan", Signature: "sig-tool"}},
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Raw: json.RawMessage(`{"type":"redacted_thinking","data":"opaque-tool"}`)}},
				{Kind: PartToolUse, ToolUse: &ToolUse{ID: "toolu_1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
			}},
			{Role: "user", Parts: []Part{
				{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "toolu_1", Content: "file body"}},
			}},
		},
	}

	body := captureWireRequest(t, ProtocolAnthropic, req)
	if _, hasThinking := body["thinking"]; hasThinking {
		t.Fatalf("empty effort must still omit top-level thinking: %#v", body["thinking"])
	}
	msgs := body["messages"].([]any)
	// Earlier completed assistant turn stays free of thinking blocks (preserving frozen prefix bytes).
	completedBlocks := msgs[1].(map[string]any)["content"].([]any)
	if len(completedBlocks) != 1 || completedBlocks[0].(map[string]any)["type"] != "text" {
		t.Fatalf("earlier completed turn should omit thinking under empty effort, got %#v", completedBlocks)
	}
	// Active pending tool exchange preserves signed thinking and redacted_thinking blocks.
	asstBlocks := msgs[3].(map[string]any)["content"].([]any)
	if len(asstBlocks) != 3 || asstBlocks[0].(map[string]any)["type"] != "thinking" || asstBlocks[1].(map[string]any)["type"] != "redacted_thinking" || asstBlocks[2].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("pending tool exchange must preserve signed thinking blocks, got %#v", asstBlocks)
	}

	// If the model rejected thinking, omit thinking blocks even during a tool exchange.
	ResetRejectedFieldsForTest()
	t.Cleanup(ResetRejectedFieldsForTest)
	var rejectedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&rejectedBody)
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
		writeSSE(w, `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	c := &Client{Provider: Provider{Name: "nothink", Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
	c.markFieldRejected(ProtocolAnthropic, "thinking", req.Model)
	collectEvents(t, c, req)
	rejMsgs := rejectedBody["messages"].([]any)
	rejBlocks := rejMsgs[3].(map[string]any)["content"].([]any)
	if len(rejBlocks) != 1 || rejBlocks[0].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("thinking-rejected model must omit thinking blocks even in tool exchange, got %#v", rejBlocks)
	}
}

func TestAnthropicRedactedThinkingAndEmptyMessages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"opaque"}}`)
		writeSSE(w, `{"type":"content_block_stop","index":0}`)
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
		writeSSE(w, `{"type":"message_stop"}`)
	}))
	defer server.Close()
	client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolAnthropic, BaseURL: server.URL}, IdleTimeout: time.Second}
	events := collectEvents(t, client, Request{Model: "m", System: "s", Messages: []Message{TextMessage("user", "x")}})
	var raw string
	for _, ev := range events {
		if ev.Reasoning != nil {
			raw = string(ev.Reasoning.Raw)
		}
	}
	if raw != `{"type":"redacted_thinking","data":"opaque"}` {
		t.Fatalf("redacted raw %q", raw)
	}
	body := captureWireRequest(t, ProtocolAnthropic, Request{
		Model: "claude-sonnet-4",
		Messages: []Message{
			{Role: "assistant", Parts: []Part{{Kind: PartText, Text: ""}}},
			{Role: "user", Parts: []Part{{Kind: PartText, Text: "x"}}},
		},
	})
	messages := body["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("empty message was not omitted: %#v", messages)
	}
}

func TestAnthropicRedactedThinkingRoundTrip(t *testing.T) {
	raw := json.RawMessage(`{"type":"redacted_thinking","data":"opaque"}`)
	body := captureWireRequest(t, ProtocolAnthropic, Request{
		Model:  "claude-sonnet-4",
		Effort: "low",
		Messages: []Message{{
			Role: "assistant",
			Parts: []Part{
				{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Raw: raw}},
				{Kind: PartText, Text: "answer"},
			},
		}},
	})
	messages := body["messages"].([]any)
	blocks := messages[0].(map[string]any)["content"].([]any)
	if blocks[0].(map[string]any)["type"] != "redacted_thinking" || blocks[0].(map[string]any)["data"] != "opaque" {
		t.Fatalf("redacted block not round-tripped: %#v", blocks[0])
	}
}

func TestAnthropicStreamErrorTypedRetryability(t *testing.T) {
	cases := []struct {
		name      string
		payload   string
		retryable bool
	}{
		{
			name:      "rate_limit_error",
			payload:   `{"type":"error","error":{"type":"rate_limit_error","message":"Too many requests; rate limit exceeded"}}`,
			retryable: true,
		},
		{
			name:      "overloaded_error",
			payload:   `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			retryable: true,
		},
		{
			name:      "invalid_request_error",
			payload:   `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`,
			retryable: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, tc.payload)
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolAnthropic, BaseURL: server.URL}, IdleTimeout: time.Second}
			var gotErr error
			for _, err := range client.Stream(t.Context(), Request{Model: "m", System: "s", Messages: []Message{TextMessage("user", "x")}}) {
				if err != nil {
					gotErr = err
				}
			}
			var streamErr *StreamError
			if !errors.As(gotErr, &streamErr) {
				t.Fatalf("expected *StreamError, got %T (%v)", gotErr, gotErr)
			}
			if streamErr.Retryable() != tc.retryable {
				t.Fatalf("Retryable() = %v, want %v (err=%q)", streamErr.Retryable(), tc.retryable, streamErr.Error())
			}
			if IsFailoverEligibleError(gotErr) != tc.retryable {
				t.Fatalf("IsFailoverEligibleError = %v, want %v", IsFailoverEligibleError(gotErr), tc.retryable)
			}
			if !strings.HasPrefix(streamErr.Error(), "anthropic stream error: ") {
				t.Fatalf("unexpected error text: %q", streamErr.Error())
			}
		})
	}
}

func TestAnthropicThinkingRejectionFallbackAndCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"message_thinking", 400, `{"type":"error","error":{"type":"invalid_request_error","message":"thinking is not supported by this model"}}`},
		{"param_thinking", 422, `{"error":{"param":"thinking","message":"unsupported field"}}`},
		{"message_budget_tokens", 400, `{"error":{"message":"budget_tokens is not supported by this model"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				model, _ := body["model"].(string)
				hasHistoryThinking := func() bool {
					msgs, _ := body["messages"].([]any)
					for _, m := range msgs {
						mm, _ := m.(map[string]any)
						blocks, _ := mm["content"].([]any)
						for _, blk := range blocks {
							bm, _ := blk.(map[string]any)
							if bm["type"] == "thinking" || bm["type"] == "redacted_thinking" {
								return true
							}
						}
					}
					return false
				}
				if model == "claude-3-5-sonnet" && n == 1 {
					if _, has := body["thinking"]; !has {
						t.Errorf("first request missing thinking block")
					}
					if !hasHistoryThinking() {
						t.Errorf("first request unexpectedly stripped thinking history")
					}
					if body["max_tokens"].(float64) != 25600 {
						t.Errorf("first high-effort request max_tokens = %v, want 25600", body["max_tokens"])
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				if model == "claude-3-5-sonnet" {
					if _, has := body["thinking"]; has {
						t.Errorf("request %d unexpectedly sent thinking after rejection", n)
					}
					if hasHistoryThinking() {
						t.Errorf("request %d did not strip prior thinking/redacted_thinking blocks from assistant history", n)
					}
					if body["max_tokens"].(float64) != 16384 {
						t.Errorf("fallback max_tokens = %v, want default 16384 (not thinking-bumped 25600)", body["max_tokens"])
					}
				} else if model == "claude-sonnet-4" {
					if _, has := body["thinking"]; !has {
						t.Errorf("claude-sonnet-4 lost thinking after claude-3-5-sonnet rejection")
					}
					if !hasHistoryThinking() {
						t.Errorf("claude-sonnet-4 lost assistant thinking history")
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
				writeSSE(w, `{"type":"message_stop"}`)
			}))
			defer srv.Close()
			c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL}, HTTPClient: srv.Client()}
			history := []Message{
				TextMessage("user", "hi"),
				{Role: "assistant", Parts: []Part{
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "prior thought", Signature: "sig1"}},
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Raw: json.RawMessage(`{"type":"redacted_thinking","data":"opaque"}`)}},
					{Kind: PartText, Text: "prior answer"},
				}},
				TextMessage("user", "follow up"),
			}
			req := Request{Model: "claude-3-5-sonnet", System: "s", Effort: "high", Messages: history}
			collectEvents(t, c, req)
			collectEvents(t, c, req)
			// Distinct model on the same client still receives thinking and history blocks.
			other := req
			other.Model = "claude-sonnet-4"
			collectEvents(t, c, other)
			if calls.Load() != 4 {
				t.Fatalf("calls = %d, want 4 (400 + fallback + cached follow-up + claude-sonnet-4)", calls.Load())
			}
		})
	}
}

func TestAnthropicCombinationErrorDoesNotPoisonThinkingCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"tool_choice_conflict", `{"type":"error","error":{"type":"invalid_request_error","message":"thinking may not be enabled when tool_choice is set to none"}}`},
		{"budget_exceeds_max_tokens", `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens must be greater than thinking.budget_tokens"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if n == 1 {
					w.WriteHeader(400)
					fmt.Fprint(w, tc.body)
					return
				}
				if _, has := body["thinking"]; !has {
					t.Errorf("follow-up request lost thinking after %s error", tc.name)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
				writeSSE(w, `{"type":"message_stop"}`)
			}))
			defer srv.Close()

			c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL}, HTTPClient: srv.Client()}
			var gotErr error
			for _, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", System: "s", Effort: "low", ToolChoice: ToolChoiceNone, Messages: []Message{TextMessage("user", "hi")}}) {
				if err != nil {
					gotErr = err
				}
			}
			if gotErr == nil {
				t.Fatal("expected HTTP 400 without silent fallback retry")
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
			collectEvents(t, c, Request{Model: "claude-sonnet-4", System: "s", Effort: "low", Messages: []Message{TextMessage("user", "hi")}})
			if calls.Load() != 2 {
				t.Fatalf("total calls = %d, want 2", calls.Load())
			}
		})
	}
}

func TestEffectiveMaxTokensFollowsThinkingAndRejection(t *testing.T) {
	client := &Client{Provider: Provider{Protocol: ProtocolAnthropic}}
	for _, tc := range []struct {
		effort string
		limit  int
	}{
		{"low", 2048}, {"medium", 8193}, {"high", 4096}, {"high", 26000}, {"", 3000},
	} {
		req := Request{Model: "fake", Effort: tc.effort, MaxTokens: tc.limit, Messages: []Message{TextMessage("user", "hi")}}
		got := client.EffectiveMaxTokens(req.Model, req.Effort, req.MaxTokens)
		if want := int(captureWireRequest(t, ProtocolAnthropic, req)["max_tokens"].(float64)); got != want {
			t.Errorf("effort=%s limit=%d reserve=%d payload=%d", tc.effort, tc.limit, got, want)
		}
	}
	client.markFieldRejected(ProtocolAnthropic, "thinking", "fake")
	if got := client.EffectiveMaxTokens("fake", "high", 3072); got != 3072 {
		t.Fatalf("rejected thinking inflated reservation to %d", got)
	}
	client.Provider.Protocol = ProtocolOpenAIChat
	if got := client.EffectiveMaxTokens("other", "high", 3072); got != 3072 {
		t.Fatalf("chat reservation=%d", got)
	}
}

func TestAnthropicCustomPrefixZeroRetriesAndConcurrentIsolation(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "ambient-anthropic-secret")
	t.Setenv("ANTHROPIC_BASE_URL", "https://ambient.invalid")

	t.Run("custom prefix and /v1 appended once", func(t *testing.T) {
		for _, tc := range []struct {
			baseSuffix string
			wantPath   string
		}{
			{"", "/v1/messages"},
			{"/v1", "/v1/messages"},
			{"/v1/", "/v1/messages"},
			{"/custom/api", "/custom/api/v1/messages"},
			{"/custom/api/v1", "/custom/api/v1/messages"},
			{"/custom/api/v1/", "/custom/api/v1/messages"},
		} {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
				writeSSE(w, `{"type":"message_stop"}`)
			}))
			c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL + tc.baseSuffix, APIKey: "k"}, HTTPClient: srv.Client()}
			collectEvents(t, c, Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}})
			srv.Close()
			if gotPath != tc.wantPath {
				t.Errorf("baseSuffix=%q path=%q, want %q", tc.baseSuffix, gotPath, tc.wantPath)
			}
		}
	})

	t.Run("zero hidden SDK retries on 429 and 500", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(status)
				fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
			}))
			c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
			var gotErr error
			for _, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
				if err != nil {
					gotErr = err
				}
			}
			srv.Close()
			var httpErr *HTTPError
			if !errors.As(gotErr, &httpErr) || httpErr.StatusCode != status {
				t.Fatalf("status=%d err=%v", status, gotErr)
			}
			if hits.Load() != 1 {
				t.Fatalf("status=%d received %d requests, want 1 (no hidden SDK retries)", status, hits.Load())
			}
		}
	})

	t.Run("concurrent clients isolate URL and credentials", func(t *testing.T) {
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("x-api-key") != "ant-key-a" || r.Header.Get("anthropic-version") != "2023-06-01" {
				t.Errorf("srvA wrong headers: x-api-key=%q version=%q", r.Header.Get("x-api-key"), r.Header.Get("anthropic-version"))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"A"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":0}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, `{"type":"message_stop"}`)
		}))
		defer srvA.Close()
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("x-api-key") != "" || r.Header.Get("Authorization") != "" {
				t.Errorf("srvB keyless client leaked credentials: x-api-key=%q auth=%q", r.Header.Get("x-api-key"), r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"B"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":0}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, `{"type":"message_stop"}`)
		}))
		defer srvB.Close()

		cA := &Client{Provider: Provider{Name: "a", Protocol: ProtocolAnthropic, BaseURL: srvA.URL, APIKey: "ant-key-a"}, HTTPClient: srvA.Client()}
		cB := &Client{Provider: Provider{Name: "b", Protocol: ProtocolAnthropic, BaseURL: srvB.URL}, HTTPClient: srvB.Client()}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				gotA, err := completeOnce(t.Context(), cA, Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}})
				if err != nil || gotA.Text != "A" {
					t.Errorf("cA got %+v, %v", gotA, err)
				}
			})
			wg.Go(func() {
				gotB, err := completeOnce(t.Context(), cB, Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}})
				if err != nil || gotB.Text != "B" {
					t.Errorf("cB got %+v, %v", gotB, err)
				}
			})
		}
		wg.Wait()
	})
}

func TestAnthropicToolSchemaRequiredAndByteIdenticalPrefix(t *testing.T) {
	tools := []ToolDef{{
		Name:        "read_file",
		Description: "read a file",
		Schema:      json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`),
	}}
	req1 := Request{
		Model:  "claude-sonnet-4",
		System: "L0 system prompt",
		Tools:  tools,
		Messages: []Message{{Role: "user", Parts: []Part{
			{Kind: PartText, Text: "L1 repo context", Cache: true},
			{Kind: PartText, Text: "L2 change diff", Cache: true},
			{Kind: PartText, Text: "L3 role A task"},
		}}},
	}
	req2 := req1
	req2.Messages = []Message{{Role: "user", Parts: []Part{
		{Kind: PartText, Text: "L1 repo context", Cache: true},
		{Kind: PartText, Text: "L2 change diff", Cache: true},
		{Kind: PartText, Text: "L3 role B task"},
	}}}
	b1 := captureWireRequest(t, ProtocolAnthropic, req1)
	b2 := captureWireRequest(t, ProtocolAnthropic, req2)

	// Tool schema preserves required fields.
	toolObj := b1["tools"].([]any)[0].(map[string]any)
	schema := toolObj["input_schema"].(map[string]any)
	reqFields, _ := schema["required"].([]any)
	if len(reqFields) != 1 || reqFields[0] != "path" {
		t.Fatalf("anthropic tool input_schema lost required: %#v", schema)
	}

	// L0 (tools + system) and L1/L2 prefix blocks remain byte-identical across roles.
	mustJSON := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if mustJSON(b1["tools"]) != mustJSON(b2["tools"]) || mustJSON(b1["system"]) != mustJSON(b2["system"]) {
		t.Fatalf("L0 tools/system drifted between roles")
	}
	m1 := b1["messages"].([]any)[0].(map[string]any)["content"].([]any)
	m2 := b2["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if mustJSON(m1[:2]) != mustJSON(m2[:2]) {
		t.Fatalf("L1/L2 prefix blocks drifted: %s vs %s", mustJSON(m1[:2]), mustJSON(m2[:2]))
	}
}

func TestAnthropicToolExecutionGatingOnAbnormalStreams(t *testing.T) {
	t.Run("valid JSON missing terminal returns truncated error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.go\"}"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":0}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var gotErr error
		var sawDone bool
		for ev, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev.Kind == EventDone {
				sawDone = true
			}
		}
		var closedErr *StreamClosedError
		if sawDone || !errors.As(gotErr, &closedErr) || !closedErr.Truncated {
			t.Fatalf("sawDone=%v err=%v, want truncated StreamClosedError", sawDone, gotErr)
		}
	})

	t.Run("truncated tool call at max_tokens returns truncated error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a"}}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":10}}`)
			writeSSE(w, `{"type":"message_stop"}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var gotErr error
		var sawDone, sawEnd bool
		for ev, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev.Kind == EventDone {
				sawDone = true
			}
			if ev.Kind == EventToolCallEnd {
				sawEnd = true
			}
		}
		var closedErr *StreamClosedError
		if sawDone || sawEnd || !errors.As(gotErr, &closedErr) || !closedErr.Truncated {
			t.Fatalf("sawDone=%v sawEnd=%v err=%v, want truncated StreamClosedError", sawDone, sawEnd, gotErr)
		}
	})

	t.Run("canceled stream yields context.Canceled without EventDone", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
			cancel()
			<-r.Context().Done()
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var gotErr error
		for ev, err := range c.Stream(ctx, Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev.Kind == EventDone || ev.Kind == EventToolCallEnd {
				t.Fatalf("canceled stream emitted terminal event %v", ev.Kind)
			}
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", gotErr)
		}
	})

	t.Run("abnormal stop with closed or valid-JSON tool_use rejects completion", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			closeBlock bool
			stopReason string
		}{
			{"unclosed valid JSON max_tokens", false, "max_tokens"},
			{"closed valid JSON max_tokens", true, "max_tokens"},
			{"closed valid JSON refusal", true, "refusal"},
			{"closed valid JSON content_filtered", true, "content_filtered"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`)
					writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
					if tc.closeBlock {
						writeSSE(w, `{"type":"content_block_stop","index":0}`)
					}
					writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"`+tc.stopReason+`"},"usage":{"output_tokens":12}}`)
					writeSSE(w, `{"type":"message_stop"}`)
				}))
				defer srv.Close()
				c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
				var gotErr error
				var sawDone bool
				var usage Usage
				for ev, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
					if err != nil {
						gotErr = err
						break
					}
					if ev.Kind == EventUsage && ev.Usage != nil {
						usage.Add(*ev.Usage)
					}
					if ev.Kind == EventDone {
						sawDone = true
					}
				}
				var closedErr *StreamClosedError
				if sawDone || !errors.As(gotErr, &closedErr) || !closedErr.Truncated {
					t.Fatalf("sawDone=%v err=%v, want truncated StreamClosedError", sawDone, gotErr)
				}
				if usage.Output != 12 {
					t.Fatalf("usage = %+v, want Output=12 preserved before truncation error", usage)
				}
			})
		}
	})
}

func TestAnthropicMessageStopEndsStreamImmediately(t *testing.T) {
	t.Run("keep-alive open after message_stop does not hang until idle timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r, w := io.Pipe()
			defer w.Close()
			go func() {
				_, _ = io.WriteString(w,
					"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
						"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n"+
						"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
						"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"+
						"data: {\"type\":\"message_stop\"}\n\n")
				// Intentionally leave w open to simulate an HTTP proxy keeping the SSE stream open.
			}()
			c := timeoutTestClient(ProtocolAnthropic, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       r,
				}, nil
			})
			start := time.Now()
			var text strings.Builder
			var doneReason string
			for ev, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", IdleTimeout: 5 * time.Second, Messages: []Message{TextMessage("user", "hi")}}) {
				if err != nil {
					t.Fatalf("unexpected error after message_stop: %v", err)
				}
				switch ev.Kind {
				case EventTextDelta:
					text.WriteString(ev.Text)
				case EventDone:
					doneReason = ev.StopReason
				}
			}
			if text.String() != "done" || doneReason != "end_turn" {
				t.Fatalf("text=%q doneReason=%q, want done/end_turn", text.String(), doneReason)
			}
			if elapsed := time.Since(start); elapsed >= time.Second {
				t.Fatalf("stream waited %v after message_stop", elapsed)
			}
		})
	})

	t.Run("read error after message_stop does not fail completed turn", func(t *testing.T) {
		body := io.MultiReader(
			strings.NewReader(
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
					"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n"+
					"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
					"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"+
					"data: {\"type\":\"message_stop\"}\n\n",
			),
			iotest.ErrReader(io.ErrUnexpectedEOF),
		)
		c := timeoutTestClient(ProtocolAnthropic, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(body),
			}, nil
		})
		var text strings.Builder
		var doneReason string
		for ev, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				t.Fatalf("unexpected error after message_stop: %v", err)
			}
			switch ev.Kind {
			case EventTextDelta:
				text.WriteString(ev.Text)
			case EventDone:
				doneReason = ev.StopReason
			}
		}
		if text.String() != "ok" || doneReason != "end_turn" {
			t.Fatalf("text=%q doneReason=%q, want ok/end_turn", text.String(), doneReason)
		}
	})

	t.Run("keep-alive open after message_delta stop_reason completes without message_stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r, w := io.Pipe()
			defer w.Close()
			go func() {
				_, _ = io.WriteString(w,
					"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
						"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n"+
						"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
						"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\n\n")
			}()
			c := timeoutTestClient(ProtocolAnthropic, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       r,
				}, nil
			})
			start := time.Now()
			var text strings.Builder
			var doneReason string
			var usage Usage
			for ev, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", IdleTimeout: 5 * time.Second, Messages: []Message{TextMessage("user", "hi")}}) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				switch ev.Kind {
				case EventTextDelta:
					text.WriteString(ev.Text)
				case EventUsage:
					if ev.Usage != nil {
						usage.Add(*ev.Usage)
					}
				case EventDone:
					doneReason = ev.StopReason
				}
			}
			if text.String() != "done" || doneReason != "end_turn" || usage.Output != 7 {
				t.Fatalf("text=%q doneReason=%q usage=%+v", text.String(), doneReason, usage)
			}
			if elapsed := time.Since(start); elapsed >= time.Second {
				t.Fatalf("stream waited %v after stop_reason", elapsed)
			}
		})
	})
}

func TestAnthropicFantasyBoundaryHardening(t *testing.T) {
	t.Run("negative content block index returns StreamProtocolError without panicking", func(t *testing.T) {
		for _, frame := range []string{
			`{"type":"content_block_start","index":-1,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":-1,"delta":{"type":"text_delta","text":"hi"}}`,
			`{"type":"content_block_stop","index":-1}`,
		} {
			t.Run(frame, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":1}}}`)
					writeSSE(w, frame)
				}))
				defer srv.Close()
				c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
				var protoErr *StreamProtocolError
				for _, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
					if err != nil {
						if !errors.As(err, &protoErr) {
							t.Fatalf("err = %T (%v), want StreamProtocolError", err, err)
						}
						break
					}
				}
				if protoErr == nil {
					t.Fatalf("expected StreamProtocolError for %s", frame)
				}
			})
		}
	})

	t.Run("SSE error on keep-alive returns StreamError immediately and sanitizes bare error frames", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			payload    string
			wantStatus int
		}{
			{"nested error keep-alive", `{"type":"error","error":{"type":"authentication_error","message":"bad synthetic-secret-key"}}`, http.StatusUnauthorized},
			{"bare error frame without nested error object", `{"type":"error","detail":"synthetic-secret-key"}`, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, w := io.Pipe()
					defer w.Close()
					go func() {
						_, _ = io.WriteString(w, "event: error\ndata: "+tc.payload+"\n\n")
					}()
					c := &Client{
						Provider: Provider{Name: "a", Protocol: ProtocolAnthropic, BaseURL: "https://provider.invalid", APIKey: "synthetic-secret-key"},
						HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"text/event-stream"}},
								Body:       r,
								Request:    req,
							}, nil
						})},
						IdleTimeout: 5 * time.Second,
					}
					start := time.Now()
					var streamErr *StreamError
					for _, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", IdleTimeout: 5 * time.Second, Messages: []Message{TextMessage("user", "hi")}}) {
						if err != nil {
							if !errors.As(err, &streamErr) {
								t.Fatalf("err = %T (%v), want StreamError", err, err)
							}
							break
						}
					}
					if streamErr == nil {
						t.Fatal("expected StreamError")
					}
					if strings.Contains(streamErr.Error(), "synthetic-secret-key") {
						t.Fatalf("secret leaked in error: %q", streamErr.Error())
					}
					if tc.wantStatus != 0 {
						var httpErr *HTTPError
						if !errors.As(streamErr, &httpErr) || httpErr.StatusCode != tc.wantStatus {
							t.Fatalf("unwrapped HTTPError = %v, want status %d", httpErr, tc.wantStatus)
						}
					}
					if elapsed := time.Since(start); elapsed >= time.Second {
						t.Fatalf("waited %v on keep-alive error frame", elapsed)
					}
				})
			})
		}
	})

	t.Run("missing or duplicate tool_use ID returns StreamProtocolError", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			frames []string
		}{
			{"empty id", []string{
				`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"","name":"read_file"}}`,
			}},
			{"duplicate id across indices", []string{
				`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"dup","name":"read_file"}}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"dup","name":"read_file"}}`,
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, f := range tc.frames {
						writeSSE(w, f)
					}
				}))
				defer srv.Close()
				c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
				var protoErr *StreamProtocolError
				for _, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
					if err != nil {
						if !errors.As(err, &protoErr) {
							t.Fatalf("err = %T (%v), want StreamProtocolError", err, err)
						}
						break
					}
				}
				if protoErr == nil {
					t.Fatal("expected StreamProtocolError")
				}
			})
		}
	})

	t.Run("server_tool_use blocks are ignored and never dispatched locally", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search"}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"go\"}"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":0}`)
			writeSSE(w, `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
			writeSSE(w, `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"searched"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":1}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, `{"type":"message_stop"}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		events := collectEvents(t, c, Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}})
		var text strings.Builder
		for _, ev := range events {
			if ev.Kind == EventToolCallStart || ev.Kind == EventToolCallArgsDelta || ev.Kind == EventToolCallEnd {
				t.Fatalf("unexpected local tool event for server_tool_use: %+v", ev)
			}
			if ev.Kind == EventTextDelta {
				text.WriteString(ev.Text)
			}
		}
		if text.String() != "searched" {
			t.Fatalf("text = %q, want searched", text.String())
		}
	})

	t.Run("tool_use missing content_block_stop rejects completion", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.go\"}"}}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
			writeSSE(w, `{"type":"message_stop"}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var closedErr *StreamClosedError
		var sawEnd, sawDone bool
		for ev, err := range c.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				if !errors.As(err, &closedErr) || !closedErr.Truncated {
					t.Fatalf("err = %T (%v), want truncated StreamClosedError", err, err)
				}
				break
			}
			if ev.Kind == EventToolCallEnd {
				sawEnd = true
			}
			if ev.Kind == EventDone {
				sawDone = true
			}
		}
		if sawEnd || sawDone || closedErr == nil {
			t.Fatalf("sawEnd=%v sawDone=%v err=%v", sawEnd, sawDone, closedErr)
		}
	})

	t.Run("claude-mythos-preview suppresses auto-adaptive thinking when disabled or rejected", func(t *testing.T) {
		var seenBodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			seenBodies = append(seenBodies, body)
			if _, hasThinking := body["thinking"]; hasThinking {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"thinking is not supported by this model"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":0}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, `{"type":"message_stop"}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Name: "mythos", Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}

		// Effort empty: must never send thinking.
		collectEvents(t, c, Request{Model: "claude-mythos-preview", Messages: []Message{TextMessage("user", "no effort")}})
		if len(seenBodies) != 1 {
			t.Fatalf("no-effort attempts = %d, want 1", len(seenBodies))
		}
		if _, hasThinking := seenBodies[0]["thinking"]; hasThinking {
			t.Fatalf("no-effort request injected thinking: %#v", seenBodies[0]["thinking"])
		}

		// Effort low: first attempt sends thinking -> 400 -> retry strips thinking and caches rejection.
		seenBodies = nil
		collectEvents(t, c, Request{Model: "claude-mythos-preview", Effort: "low", MaxTokens: 8192, Messages: []Message{TextMessage("user", "with effort")}})
		if len(seenBodies) != 2 {
			t.Fatalf("fallback attempts = %d, want 2", len(seenBodies))
		}
		if _, hasThinking := seenBodies[1]["thinking"]; hasThinking {
			t.Fatalf("fallback request still contained thinking: %#v", seenBodies[1]["thinking"])
		}
	})

	t.Run("preserves additionalProperties false in tool input_schema", func(t *testing.T) {
		body := captureWireRequest(t, ProtocolAnthropic, Request{
			Model: "claude-sonnet-4",
			Tools: []ToolDef{{
				Name:        "read_discussion",
				Description: "Read discussion",
				Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["number"],"properties":{"number":{"type":"integer"}}}`),
			}},
			Messages: []Message{TextMessage("user", "hi")},
		})
		tools, ok := body["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Fatalf("tools = %#v", body["tools"])
		}
		schema := tools[0].(map[string]any)["input_schema"].(map[string]any)
		if ap, exists := schema["additionalProperties"]; !exists || ap != false {
			t.Fatalf("input_schema lost additionalProperties:false: %#v", schema)
		}
	})
}
