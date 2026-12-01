package llm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenAIResponsesRequestAndStream(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","encrypted_content":"encrypted"}}`)
		writeSSE(w, `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`)
		writeSSE(w, `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_1","delta":"{\"path\":"}`)
		writeSSE(w, `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_1","delta":"\"x\"}"}`)
		writeSSE(w, `{"type":"response.function_call_arguments.done","output_index":1,"item_id":"fc_1","arguments":"{\"path\":\"x\"}"}`)
		writeSSE(w, `{"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":7,"input_tokens_details":{"cached_tokens":25},"output_tokens_details":{"reasoning_tokens":2}}}}`)
	}))
	defer server.Close()
	client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL, APIKey: "test-key"}, IdleTimeout: time.Second}
	req := Request{
		Model:    "model",
		System:   "system",
		Effort:   "medium",
		Messages: []Message{{Role: "user", Parts: []Part{{Kind: PartText, Text: "repo context"}, {Kind: PartText, Text: "change"}, {Kind: PartText, Text: "task"}}}},
		Tools:    []ToolDef{{Name: "read_file", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}},
	}
	events := collectEvents(t, client, req)
	if body["store"] != false {
		t.Fatalf("store was not false: %#v", body)
	}
	include := body["include"].([]any)
	if len(include) != 1 || include[0] != "reasoning.encrypted_content" {
		t.Fatalf("bad include: %#v", include)
	}
	if body["prompt_cache_key"] != PromptCacheKey("system", "repo context") {
		t.Fatalf("bad prompt cache key: %#v", body["prompt_cache_key"])
	}
	if body["reasoning"].(map[string]any)["effort"] != "medium" {
		t.Fatalf("missing responses reasoning effort: %#v", body)
	}
	input := body["input"].([]any)
	first := input[0].(map[string]any)
	content := first["content"].([]any)
	if len(content) != 3 || content[0].(map[string]any)["type"] != "input_text" {
		t.Fatalf("user input was not a three-part message: %#v", first)
	}
	var encrypted string
	var raw string
	var args string
	var usage *Usage
	var done bool
	for _, ev := range events {
		switch ev.Kind {
		case EventReasoningDelta:
			if ev.Reasoning != nil && ev.Reasoning.EncryptedContent != "" {
				encrypted = ev.Reasoning.EncryptedContent
				raw = string(ev.Reasoning.Raw)
			}
		case EventToolCallArgsDelta:
			args += ev.ToolCall.Args
		case EventUsage:
			usage = ev.Usage
		case EventDone:
			done = true
		}
	}
	if encrypted != "encrypted" || !strings.Contains(raw, "rs_1") {
		t.Fatalf("reasoning item was not preserved: encrypted=%q raw=%q", encrypted, raw)
	}
	if args != `{"path":"x"}` || !done {
		t.Fatalf("bad tool stream args=%q done=%v", args, done)
	}
	if usage == nil || usage.UncachedInput != 75 || usage.CacheRead != 25 || usage.Output != 7 || usage.Reasoning != 2 {
		t.Fatalf("usage not normalized: %#v", usage)
	}
}

func TestOpenAIResponsesReasoningRoundTripEncoding(t *testing.T) {
	raw := json.RawMessage(`{"id":"rs_1","type":"reasoning","encrypted_content":"encrypted"}`)
	input := openAIResponsesInput([]Message{{Role: "assistant", Parts: []Part{{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolOpenAIResponses, Raw: raw, EncryptedContent: "encrypted"}}}}})
	item := input[0].(map[string]any)
	if item["id"] != "rs_1" || item["encrypted_content"] != "encrypted" {
		t.Fatalf("reasoning item not passed back verbatim: %#v", item)
	}
}

func TestOpenAIResponsesIncomplete(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"response.incomplete","response":{"status":"incomplete"}}`)
	}))
	defer server.Close()
	client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: time.Second}
	events := collectEvents(t, client, Request{Model: "m", System: "s", Messages: []Message{TextMessage("user", "x")}})
	if len(events) == 0 || events[len(events)-1].Kind != EventDone || events[len(events)-1].StopReason != "incomplete" {
		t.Fatalf("bad incomplete events %#v", events)
	}
}
