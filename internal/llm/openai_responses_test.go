package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

func TestResponsesToolArgumentSnapshots(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`)
		writeSSE(w, `{"type":"response.output_item.added","output_index":3,"item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"grep"}}`)
		writeSSE(w, `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_1","delta":"{\"path\":"}`)
		writeSSE(w, `{"type":"response.output_item.done","output_index":3,"item":{"id":"fc_2","type":"function_call","arguments":"{\"pattern\":\"y\"}"}}`)
		writeSSE(w, `{"type":"response.function_call_arguments.done","output_index":1,"item_id":"fc_1","arguments":"{\"path\":\"x\"}"}`)
		writeSSE(w, `{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","arguments":"{\"path\":\"x\"}"}}`)
		writeSSE(w, `{"type":"response.completed"}`)
	}))
	defer server.Close()
	client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL, APIKey: "test-key"}}
	req := Request{Model: "model"}
	var ends []*ToolCallDelta
	for _, ev := range collectEvents(t, client, req) {
		if ev.Kind == EventToolCallEnd {
			ends = append(ends, ev.ToolCall)
		}
	}
	if len(ends) != 2 || ends[0].Index != 3 || ends[0].Args != `{"pattern":"y"}` || ends[1].Index != 1 || ends[1].Args != `{"path":"x"}` {
		t.Fatalf("unexpected completed calls: %+v", ends)
	}
	got, err := completeOnce(t.Context(), client, req)
	if err != nil || got.ToolArgs["grep"] != `{"pattern":"y"}` || got.ToolArgs["read_file"] != `{"path":"x"}` {
		t.Fatalf("probe arguments %+v, %v", got, err)
	}
}

func TestResponsesOrdersToolFragmentsByItem(t *testing.T) {
	const startA = `{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"a","call_id":"callA","name":"first"}}`
	const startB = `{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"b","call_id":"callB","name":"second"}}`
	const deltaA = `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"a","delta":"{}"}`
	const deltaB = `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"b","delta":"[]"}`
	const doneA = `{"type":"response.function_call_arguments.done","output_index":1,"item_id":"a","arguments":"{}"}`
	const lateA = `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"a","arguments":"{}"}}`
	const anonymous = `{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}`
	for _, tc := range []struct {
		name   string
		frames []string
		events string
		fail   bool
	}{
		{"before start", []string{deltaA, startA, doneA}, "start:callA args:{} end", false},
		{"wrong start", []string{deltaA, startB}, "", true},
		{"mixed pending", []string{deltaA, deltaB}, "", true},
		{"missing start", []string{deltaA}, "", true},
		{"overlapping calls", []string{startA, startB}, "start:callA", true},
		{"duplicate start", []string{startA, startA, deltaA, doneA}, "start:callA args:{} end", false},
		{"late fragments", []string{startA, doneA, deltaA, anonymous, lateA}, "start:callA end", false},
		{"reused index", []string{startA, doneA, startB, deltaA, lateA, deltaB}, "start:callA end start:callB args:[]", false},
		{"early reuse", []string{startA, doneA, deltaB, startB}, "start:callA end start:callB args:[]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, frame := range tc.frames {
					writeSSE(w, frame)
				}
				writeSSE(w, `{"type":"response.completed"}`)
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}}
			var events []string
			var streamErr error
			for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
				if err != nil {
					streamErr = err
					break
				}
				switch ev.Kind {
				case EventToolCallStart:
					events = append(events, "start:"+ev.ToolCall.ID)
				case EventToolCallArgsDelta:
					events = append(events, "args:"+ev.ToolCall.Args)
				case EventToolCallEnd:
					events = append(events, "end")
				}
			}
			if got := strings.Join(events, " "); got != tc.events || (streamErr != nil) != tc.fail {
				t.Fatalf("got %q, %v; want %q fail=%v", got, streamErr, tc.events, tc.fail)
			}
		})
	}
}

func TestResponsesRejectsMismatchedToolItem(t *testing.T) {
	for _, kind := range []string{"delta", "done"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"a","type":"function_call","name":"read_file"}}`)
				writeSSE(w, fmt.Sprintf(`{"type":"response.function_call_arguments.%s","output_index":0,"item_id":"b","arguments":"{}","delta":"{}"}`, kind))
				writeSSE(w, `{"type":"response.completed"}`)
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL, APIKey: "test-key"}}
			if _, err := completeOnce(t.Context(), client, Request{Model: "model"}); err == nil || !strings.Contains(err.Error(), "mismatched function call") {
				t.Fatalf("mismatched tool event: %v", err)
			}
		})
	}
}

func TestOpenAIResponsesStreamErrorTypedRetryability(t *testing.T) {
	cases := []struct {
		name      string
		payload   string
		retryable bool
		wantCode  string
	}{
		{
			name:      "response failed server_error",
			payload:   `{"type":"response.failed","response":{"error":{"type":"server_error","code":"server_error","message":"the reply ended before it was complete"}}}`,
			retryable: true,
			wantCode:  "server_error",
		},
		{
			name:      "error event rate_limit_exceeded",
			payload:   `{"type":"error","error":{"type":"rate_limit_exceeded","code":"rate_limit_exceeded","message":"slow down"}}`,
			retryable: true,
			wantCode:  "rate_limit_exceeded",
		},
		{
			name:      "response failed invalid_request_error",
			payload:   `{"type":"response.failed","response":{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"too long"}}}`,
			retryable: false,
			wantCode:  "context_length_exceeded",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, tc.payload)
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: time.Second}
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
			if streamErr.Code != tc.wantCode {
				t.Fatalf("Code = %q, want %q", streamErr.Code, tc.wantCode)
			}
			if streamErr.Retryable() != tc.retryable {
				t.Fatalf("Retryable() = %v, want %v (err=%q)", streamErr.Retryable(), tc.retryable, streamErr.Error())
			}
			if IsFailoverEligibleError(gotErr) != tc.retryable {
				t.Fatalf("IsFailoverEligibleError = %v, want %v", IsFailoverEligibleError(gotErr), tc.retryable)
			}
			if !strings.HasPrefix(streamErr.Error(), "openai responses stream error: ") {
				t.Fatalf("unexpected error text: %q", streamErr.Error())
			}
		})
	}
}

func TestOpenAIResponsesReasoningRejectionFallbackAndCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"param_reasoning_effort", 400, `{"error":{"param":"reasoning.effort","message":"Unsupported parameter: 'reasoning.effort' is not supported with this model."}}`},
		{"param_reasoning", 400, `{"error":{"param":"reasoning","message":"Unsupported parameter: 'reasoning' is not supported with this model."}}`},
		{"loc", 422, `{"detail":[{"loc":["body","reasoning","effort"],"msg":"extra field"}]}`},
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
				if model == "gpt-4o" && n == 1 {
					if rObj, ok := body["reasoning"].(map[string]any); !ok || rObj["effort"] != "low" {
						t.Errorf("first gpt-4o request missing reasoning.effort=low: %#v", body["reasoning"])
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				if model == "gpt-4o" {
					if _, has := body["reasoning"]; has {
						t.Errorf("gpt-4o request %d unexpectedly sent reasoning after rejection", n)
					}
				} else if model == "o3" {
					if rObj, ok := body["reasoning"].(map[string]any); !ok || rObj["effort"] != "low" {
						t.Errorf("o3 request lost reasoning after gpt-4o rejection: %#v", body["reasoning"])
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
			}))
			defer srv.Close()
			c := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL}, HTTPClient: srv.Client()}
			req := Request{Model: "gpt-4o", System: "s", Effort: "low", Messages: []Message{TextMessage("user", "hi")}}
			collectEvents(t, c, req)
			collectEvents(t, c, req)
			// Distinct model on the same client still receives reasoning.effort.
			other := req
			other.Model = "o3"
			collectEvents(t, c, other)
			if calls.Load() != 4 {
				t.Fatalf("calls = %d, want 4 (400 + fallback + cached follow-up + o3)", calls.Load())
			}
		})
	}
}

func TestOpenAIResponsesInvalidValueAndIncludeErrorDoNotPoisonCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"invalid_value", `{"error":{"code":"invalid_value","param":"reasoning.effort","message":"Invalid value: 'xhigh' is not supported. Supported values are: 'low', 'medium', 'high'."}}`},
		{"encrypted_content", `{"error":{"param":"include","message":"include value reasoning.encrypted_content is not supported"}}`},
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
				if rObj, ok := body["reasoning"].(map[string]any); !ok || rObj["effort"] != "medium" {
					t.Errorf("follow-up reasoning = %#v, want effort=medium", body["reasoning"])
				}
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
			}))
			defer srv.Close()

			c := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL}, HTTPClient: srv.Client()}
			var gotErr error
			for _, err := range c.Stream(t.Context(), Request{Model: "o3", System: "s", Effort: "xhigh", Messages: []Message{TextMessage("user", "hi")}}) {
				if err != nil {
					gotErr = err
				}
			}
			if gotErr == nil {
				t.Fatal("expected HTTP 400 without fallback retry")
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
			collectEvents(t, c, Request{Model: "o3", System: "s", Effort: "medium", Messages: []Message{TextMessage("user", "hi")}})
			if calls.Load() != 2 {
				t.Fatalf("total calls = %d, want 2", calls.Load())
			}
		})
	}
}
