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
	"testing/synctest"
	"time"
)

func collectEvents(t *testing.T, client *Client, req Request) []Event {
	t.Helper()
	var events []Event
	for ev, err := range client.Stream(context.Background(), req) {
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
	}
	return events
}

func TestChatToolIdentityCanArriveInSeparateDeltas(t *testing.T) {
	for _, end := range []string{"finish", "usage", "unconfirmed"} {
		t.Run(end, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":2,"type":"function"},{"index":0,"id":"x","function":{"arguments":"{"}},{"index":1,"function":{"name":"grep"}}]}}]}`)
				writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"y","function":{"arguments":"{}"}},{"index":0,"function":{"name":"read_file","arguments":"}"}}]}}]}`)
				writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"y","function":{"name":"grep"}}]}}]}`)
				if end == "finish" {
					writeSSE(w, `{"choices":[{"finish_reason":"tool_calls"}]}`)
				} else if end == "usage" {
					writeSSE(w, `{"usage":{"completion_tokens":12}}`)
				}
				writeSSE(w, "[DONE]")
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: server.URL, APIKey: "test-key"}, IdleTimeout: time.Second}
			if end == "unconfirmed" {
				// Valid arguments alone do not prove that the provider finished
				// emitting all the calls before the connection closed.
				var closed *StreamClosedError
				for ev, err := range client.Stream(t.Context(), Request{Model: "model"}) {
					if err != nil {
						if !errors.As(err, &closed) || !closed.Truncated {
							t.Fatal(err)
						}
						return
					}
					if ev.Kind == EventDone || ev.Kind == EventToolCallEnd {
						t.Fatalf("premature completion: %v", ev.Kind)
					}
				}
				t.Fatal("missing truncation error")
			}
			starts := map[int]ToolCallDelta{}
			args := map[int]string{}
			ends := map[int]int{}
			for _, ev := range collectEvents(t, client, Request{Model: "model"}) {
				call := ev.ToolCall
				switch ev.Kind {
				case EventToolCallStart:
					if call.Index != len(starts) {
						t.Fatalf("expected first-seen order, received call %d after %d starts", call.Index, len(starts))
					}
					if _, seen := starts[call.Index]; seen {
						t.Fatal("duplicate call start")
					}
					starts[call.Index] = *call
				case EventToolCallArgsDelta:
					if _, seen := starts[call.Index]; !seen {
						t.Fatal("argument before call start")
					}
					args[call.Index] += call.Args
				case EventToolCallEnd:
					ends[call.Index]++
				}
			}
			if len(starts) != 2 || starts[0].Name != "read_file" || starts[0].ID != "x" || starts[1].Name != "grep" || starts[1].ID != "y" ||
				args[0] != "{}" || args[1] != "{}" || ends[0] != 1 || ends[1] != 1 {
				t.Fatalf("lost or repeated tool fragments: %+v args=%v ends=%v", starts, args, ends)
			}
		})
	}
}

func TestOpenAIChatRequestAndStream(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing authorization")
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`)
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`)
		writeSSE(w, `{"choices":[{"finish_reason":"tool_calls"}]}`)
		writeSSE(w, `{"usage":{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":3}}}`)
		writeSSE(w, `[DONE]`)
	}))
	defer server.Close()
	client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIChat, BaseURL: server.URL, APIKey: "test-key"}, IdleTimeout: time.Second}
	req := Request{
		Model:  "model",
		System: "system",
		Effort: "low",
		Messages: []Message{
			{Role: "user", Parts: []Part{{Kind: PartText, Text: "L1"}, {Kind: PartText, Text: "L2"}, {Kind: PartText, Text: "L3"}}},
			{Role: "assistant", Parts: []Part{{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolOpenAIChat, Text: "remembered reasoning"}}, {Kind: PartToolUse, ToolUse: &ToolUse{ID: "call-old", Name: "read_file", Args: json.RawMessage(`{"path":"old"}`)}}}},
		},
		Tools: []ToolDef{{Name: "read_file", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}},
	}
	events := collectEvents(t, client, req)
	if body["stream"] != true {
		t.Fatal("stream was not true")
	}
	if body["reasoning_effort"] != "low" {
		t.Fatalf("missing reasoning_effort: %#v", body)
	}
	streamOptions := body["stream_options"].(map[string]any)
	if streamOptions["include_usage"] != true {
		t.Fatalf("missing include_usage: %#v", streamOptions)
	}
	messages := body["messages"].([]any)
	user := messages[1].(map[string]any)
	content := user["content"].([]any)
	if len(content) != 3 || content[0].(map[string]any)["type"] != "text" {
		t.Fatalf("user content is not a three-part text array: %#v", content)
	}
	assistant := messages[2].(map[string]any)
	if assistant["reasoning_content"] != "remembered reasoning" {
		t.Fatalf("reasoning was not round-tripped: %#v", assistant)
	}
	var args string
	var usage *Usage
	var done bool
	var ended bool
	for _, ev := range events {
		switch ev.Kind {
		case EventToolCallArgsDelta:
			args += ev.ToolCall.Args
		case EventToolCallEnd:
			ended = true
		case EventUsage:
			usage = ev.Usage
		case EventDone:
			done = true
		}
	}
	if args != `{"path":"x"}` || !ended || !done {
		t.Fatalf("bad tool stream args=%q ended=%v done=%v", args, ended, done)
	}
	if usage == nil || usage.UncachedInput != 60 || usage.CacheRead != 40 || usage.Output != 9 || usage.Reasoning != 3 {
		t.Fatalf("usage not normalized: %#v", usage)
	}
}

func writeSSE(w http.ResponseWriter, data string) {
	_, _ = w.Write([]byte("data: " + data + "\n\n"))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestChatStreamReportsGatewayErrorsBeforeDone(t *testing.T) {
	const key = "synthetic-provider-secret"
	for _, tc := range []struct {
		name, event, payload, code string
		retry                      bool
	}{
		{"overloaded", "", `{"error":{"type":"overloaded_error","code":503,"message":"` + key + ` busy"}}`, "503", true},
		{"bad request", "", `{"error":{"type":"invalid_request_error","code":"bad_request","message":"request rejected"}}`, "bad_request", false},
		{"explicit event", "error", `{"type":"server_error","code":"timeout","message":"timed out"}`, "timeout", true},
		{"string", "", `{"error":"` + key + ` unavailable"}`, "", false},
		{"non-json", "error", key, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"error":null,"choices":[{"delta":{"content":"partial"}}]}`)
				if tc.event != "" {
					fmt.Fprintf(w, "event: %s\n", tc.event)
				}
				writeSSE(w, tc.payload)
				writeSSE(w, "[DONE]")
			}))
			defer srv.Close()
			client := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: key}}
			var got error
			var content string
			for ev, err := range client.Stream(t.Context(), Request{Model: "model"}) {
				if err != nil {
					got = err
					continue
				}
				if ev.Kind == EventDone {
					t.Fatal("upstream error accepted as a completed answer")
				}
				content += ev.Text
			}
			var se *StreamError
			if !errors.As(got, &se) || content != "partial" || se.Code != tc.code || IsTransientError(got) != tc.retry {
				t.Fatalf("content=%q, error=%+v", content, got)
			}
			if strings.Contains(se.Error()+se.Type+se.Code, key) {
				t.Fatal("stream error leaked the provider key")
			}
		})
	}
}

func TestChatStreamErrorPreservesUsageAndRedactsKey(t *testing.T) {
	const key = "synthetic-provider-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"choices":[{"delta":{"reasoning_content":"partial"}}]}`)
		writeSSE(w, `{"error":{"type":"api_error","code":"api_error","message":"upstream error `+key+`"},"usage":{"completion_tokens":17}}`)
	}))
	defer srv.Close()
	client := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: key}}
	var failure *StreamError
	var usage Usage
	for ev, err := range client.Stream(t.Context(), Request{Model: "deepseek-v4.1-flash"}) {
		if err != nil {
			if !errors.As(err, &failure) || usage.Output != 17 {
				t.Fatalf("missing diagnostic or prior usage: %+v, %v", usage, err)
			}
			break
		}
		switch ev.Kind {
		case EventToolCallStart, EventToolCallArgsDelta, EventToolCallEnd, EventDone:
			t.Fatalf("premature event %v", ev.Kind)
		case EventUsage:
			usage.Add(*ev.Usage)
		}
	}
	if failure == nil || failure.Type != "api_error" || failure.Code != "api_error" || !failure.Retryable() || strings.Contains(failure.Error(), key) {
		t.Fatalf("wrong stream diagnostic: %+v", failure)
	}
}

func TestChatGatewayPromptCacheCounters(t *testing.T) {
	for _, tc := range []struct {
		name, counters string
		hit, miss      int
	}{
		{"native", `"prompt_cache_hit_tokens":768,"prompt_cache_miss_tokens":32`, 768, 32},
		{"total", `"prompt_tokens":800,"prompt_cache_hit_tokens":768`, 768, 32},
		{"both", `"prompt_tokens":800,"prompt_tokens_details":{"cached_tokens":750},"prompt_cache_hit_tokens":768,"prompt_cache_miss_tokens":32`, 750, 50},
		{"explicit zero", `"prompt_tokens":800,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":768`, 0, 800},
		{"impossible", `"prompt_tokens":800,"prompt_cache_hit_tokens":900`, 800, 0},
		{"negative", `"prompt_tokens":800,"prompt_cache_hit_tokens":-100`, 0, 800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeSSE(w, `{"usage":{`+tc.counters+`,"completion_tokens":20}}`)
				writeSSE(w, "[DONE]")
			}))
			defer srv.Close()
			client := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}}
			events := collectEvents(t, client, Request{Model: "model"})
			if len(events) != 2 || events[0].Usage == nil || *events[0].Usage != (Usage{CacheRead: tc.hit, UncachedInput: tc.miss, Output: 20}) {
				t.Fatalf("events = %+v", events)
			}
		})
	}
}

func TestOpenAIOutputTokenLimits(t *testing.T) {
	for _, tc := range []struct {
		key     string
		payload func(Request) map[string]any
	}{
		{"max_completion_tokens", func(req Request) map[string]any { return captureWireRequest(t, ProtocolOpenAIChat, req) }},
		{"max_output_tokens", func(req Request) map[string]any { return captureWireRequest(t, ProtocolOpenAIResponses, req) }},
	} {
		t.Run(tc.key, func(t *testing.T) {
			const limit = 256
			got := tc.payload(Request{Model: "gpt-4o", MaxTokens: limit})[tc.key]
			var gotInt int
			switch v := got.(type) {
			case int:
				gotInt = v
			case float64:
				gotInt = int(v)
			}
			if gotInt != limit {
				t.Errorf("%s = %v, want %d", tc.key, got, limit)
			}
			for _, unset := range []int{0, -1} {
				if got, ok := tc.payload(Request{Model: "gpt-4o", MaxTokens: unset})[tc.key]; ok {
					t.Errorf("%s = %v with MaxTokens %d, want omitted", tc.key, got, unset)
				}
			}
		})
	}
}

func TestUsageTotalExcludesReasoning(t *testing.T) {
	u := Usage{UncachedInput: 1, CacheRead: 2, CacheWrite: 4, Output: 8, Reasoning: 16}
	if u.Total() != 15 {
		t.Fatalf("total %d", u.Total())
	}
}

func TestOpenAIChatGenericPromptCacheKeyAndStickyHeaders(t *testing.T) {
	ResetRejectedFieldsForTest()
	t.Cleanup(ResetRejectedFieldsForTest)

	var gotHeader, gotXHeader string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("session_id")
		gotXHeader = r.Header.Get("X-Session-Id")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{Provider: Provider{Name: "p", Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
	req := Request{Model: "gateway/model", System: "sys", SessionID: "sticky-group-1", Messages: []Message{TextMessage("user", "hi")}}
	for _, err := range c.Stream(context.Background(), req) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if gotHeader != "sticky-group-1" {
		t.Fatalf("session_id header = %q, want sticky-group-1", gotHeader)
	}
	if gotXHeader != "sticky-group-1" {
		t.Fatalf("X-Session-Id header = %q, want sticky-group-1", gotXHeader)
	}
	if got := gotBody["prompt_cache_key"]; got != "sticky-group-1" {
		t.Fatalf("prompt_cache_key = %#v, want sticky-group-1", got)
	}

	// Generic model 400 rejection falls back and caches rejection across clients.
	var calls atomic.Int32
	rejectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if n == 1 {
			if body["prompt_cache_key"] != "sticky-group-1" {
				t.Errorf("first request missing prompt_cache_key: %#v", body)
			}
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"unknown parameter prompt_cache_key"}}`)
			return
		}
		if _, has := body["prompt_cache_key"]; has {
			t.Errorf("request %d resent rejected prompt_cache_key", n)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer rejectSrv.Close()

	c1 := &Client{Provider: Provider{Name: "strict", Protocol: ProtocolOpenAIChat, BaseURL: rejectSrv.URL}, HTTPClient: rejectSrv.Client()}
	c2 := &Client{Provider: Provider{Name: "strict", Protocol: ProtocolOpenAIChat, BaseURL: rejectSrv.URL + "/v1"}, HTTPClient: rejectSrv.Client()}
	collectEvents(t, c1, req)
	collectEvents(t, c2, req)
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3 (400 + fallback + cached follow-up)", calls.Load())
	}

	// Value/length error on prompt_cache_key retries once without poisoning rejectedFieldsCache.
	var valueCalls atomic.Int32
	valueErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := valueCalls.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if n == 1 {
			if body["prompt_cache_key"] != "sticky-group-1" {
				t.Errorf("request 1 missing prompt_cache_key: %#v", body)
			}
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"code":"invalid_value","param":"prompt_cache_key","message":"Invalid value for prompt_cache_key: maximum length is 64"}}`)
			return
		}
		if n == 2 {
			if _, has := body["prompt_cache_key"]; has {
				t.Errorf("request 2 retry unexpectedly sent prompt_cache_key")
			}
		} else if body["prompt_cache_key"] != "sticky-group-1" {
			t.Errorf("request %d lost prompt_cache_key after non-unsupported value error: %#v", n, body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer valueErrSrv.Close()

	vc := &Client{Provider: Provider{Name: "valerr", Protocol: ProtocolOpenAIChat, BaseURL: valueErrSrv.URL}, HTTPClient: valueErrSrv.Client()}
	collectEvents(t, vc, req)
	collectEvents(t, vc, req)
	if valueCalls.Load() != 3 {
		t.Fatalf("value error calls = %d, want 3 (400 + single retry + next request still sends key)", valueCalls.Load())
	}
}

func TestGrokChatCacheRouting(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		status      int
		body        string
	}{
		{"accepted", "vendor/grok-4.6", 0, ""},
		{"message", "grok-4.6", 400, `{"error":{"message":"unknown parameter prompt_cache_key"}}`},
		{"loc", "grok-4.6", 400, `{"detail":[{"loc":["body","prompt_cache_key"],"msg":"extra field"}]}`},
		{"param", "grok-4.6", 422, `{"error":{"param":"prompt_cache_key","message":"unsupported field"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if got := r.Header.Get("session_id"); got != "review-id" {
					t.Errorf("session header = %q", got)
				}
				if got := r.Header.Get("X-Session-Id"); got != "review-id" {
					t.Errorf("X-Session-Id header = %q", got)
				}
				if tc.status == 0 || n == 1 {
					if got := body["prompt_cache_key"]; got != "review-id" {
						t.Errorf("cache key = %v", got)
					}
				} else if _, ok := body["prompt_cache_key"]; ok {
					t.Error("retried rejected field")
				}
				if tc.status != 0 && n == 1 {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()
			c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
			req := Request{Model: tc.model, SessionID: "review-id", Messages: []Message{TextMessage("user", "shared")}}
			collectEvents(t, c, req)
			req.Messages = append(req.Messages, TextMessage("assistant", "response"), TextMessage("user", "follow up"))
			collectEvents(t, c, req)
			want := int32(2)
			if tc.status != 0 {
				want++
			}
			if calls.Load() != want {
				t.Fatalf("requests = %d, want %d", calls.Load(), want)
			}
		})
	}
}

func TestFlashChatCacheRouting(t *testing.T) {
	ResetRejectedFieldsForTest()
	t.Cleanup(ResetRejectedFieldsForTest)

	for _, tc := range []struct {
		name, provider, model, sibling string
		status                         int
		body                           string
	}{
		{"flash accepted", "external", "gateway/vendor/deepseek-v4.1-flash", "deepseek-v4.1-flash", 0, ""},
		{"flash 400 rejected persists across clients", "external", "vendor/deepseek-v4.1-flash", "grok-4.6", 400, `{"error":{"message":"unknown parameter prompt_cache_key"}}`},
		{"flash 422 rejected isolated per model", "external", "alt/deepseek-v4.1-flash", "grok-4.6", 422, `{"error":{"param":"prompt_cache_key","message":"unsupported field"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if got := r.Header.Get("session_id"); got != "review-session-42" {
					t.Errorf("request %d session_id = %q", n, got)
				}
				if got := r.Header.Get("X-Session-Id"); got != "review-session-42" {
					t.Errorf("request %d X-Session-Id = %q", n, got)
				}
				model, _ := body["model"].(string)
				if tc.status == 0 || model != tc.model || n == 1 {
					if got := body["prompt_cache_key"]; got != "review-session-42" {
						t.Errorf("request %d (%s) prompt_cache_key = %v, want review-session-42", n, model, got)
					}
				} else if _, ok := body["prompt_cache_key"]; ok {
					t.Errorf("request %d (%s) resent rejected prompt_cache_key", n, model)
				}
				if tc.status != 0 && model == tc.model && n == 1 {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			newClient := func(baseURL string) *Client {
				return &Client{
					Provider:   Provider{Name: tc.provider, Protocol: ProtocolOpenAIChat, BaseURL: baseURL},
					HTTPClient: srv.Client(),
				}
			}
			req := Request{Model: tc.model, SessionID: "review-session-42", Messages: []Message{TextMessage("user", "shared")}}
			collectEvents(t, newClient(srv.URL), req)
			// Second Client instance (as produced by ClientForModel, including /v1 suffix)
			// must reuse the process-level rejection entry without paying another 400.
			collectEvents(t, newClient(srv.URL+"/v1"), req)

			// Sibling model on the same endpoint must not be poisoned by the rejection.
			siblingReq := req
			siblingReq.Model = tc.sibling
			collectEvents(t, newClient(srv.URL), siblingReq)

			want := int32(3)
			if tc.status != 0 {
				want = 4
			}
			if got := calls.Load(); got != want {
				t.Fatalf("requests = %d, want %d", got, want)
			}
		})
	}
}

func TestUsageReasoningShare(t *testing.T) {
	u := Usage{UncachedInput: 50, CacheRead: 30, Output: 120, Reasoning: 100}
	if got := u.ReasoningShare(); got != 0.5 {
		t.Fatalf("ReasoningShare = %v, want 0.5", got)
	}
	if got := (Usage{}).ReasoningShare(); got != 0 {
		t.Fatalf("empty ReasoningShare = %v, want 0", got)
	}
}

func TestGrokChatCacheRejectionFailure(t *testing.T) {
	for _, tc := range []struct {
		name, param string
		want        int32
	}{
		{"unrelated", "model", 1},
		{"retry fails", "prompt_cache_key", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if _, has := body["prompt_cache_key"]; has != (n == 1 || n > tc.want) {
					t.Errorf("request %d cache key present = %v", n, has)
				}
				if n > tc.want {
					fmt.Fprint(w, "data: [DONE]\n\n")
					return
				}
				w.WriteHeader(400)
				fmt.Fprintf(w, `{"error":{"param":%q,"message":"invalid field","input":{"prompt_cache_key":"private-payload"}}}`, tc.param)
			}))
			defer srv.Close()
			c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
			req := Request{Model: "grok-4.6", SessionID: "review-id", Messages: []Message{TextMessage("user", "shared")}}
			var got error
			for _, err := range c.Stream(t.Context(), req) {
				if err != nil {
					got = err
				}
			}
			var e *HTTPError
			if !errors.As(got, &e) || e.StatusCode != 400 || strings.Contains(e.Body+got.Error(), "private-payload") {
				t.Fatal("expected sanitized HTTP 400")
			}
			if calls.Load() != tc.want {
				t.Fatalf("requests = %d, want %d", calls.Load(), tc.want)
			}
			collectEvents(t, c, req)
			if calls.Load() != tc.want+1 {
				t.Fatal("unexpected follow-up retry")
			}
		})
	}
}

func TestOpenAIChatInlinesTrailingTextIntoLastToolResult(t *testing.T) {
	req := Request{
		Model:  "deepseek-reasoner",
		System: "sys",
		Messages: []Message{
			{
				Role: "user",
				Parts: []Part{
					{Kind: PartText, Text: "L1"},
					{Kind: PartText, Text: "L2"},
				},
			},
			{
				Role: "assistant",
				Parts: []Part{
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolOpenAIChat, Text: "step 1 reasoning"}},
					{Kind: PartToolUse, ToolUse: &ToolUse{ID: "call-1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
					{Kind: PartToolUse, ToolUse: &ToolUse{ID: "call-2", Name: "grep", Args: json.RawMessage(`{"pattern":"foo"}`)}},
				},
			},
			{
				Role: "user",
				Parts: []Part{
					{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "call-1", Content: "file a content"}},
					{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "call-2", Content: "grep result"}},
					{Kind: PartText, Text: ""},
					{Kind: PartText, Text: "[reminder 1]"},
					{Kind: PartText, Text: "[reminder 2]"},
				},
			},
			{
				Role: "assistant",
				Parts: []Part{
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolOpenAIChat, Text: "step 2 reasoning"}},
					{Kind: PartToolUse, ToolUse: &ToolUse{ID: "call-3", Name: "read_file", Args: json.RawMessage(`{"path":"b.go"}`)}},
				},
			},
			{
				Role: "user",
				Parts: []Part{
					{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "call-3", Content: ""}},
					{Kind: PartText, Text: "[wrap up now]"},
				},
			},
		},
	}

	msgs := captureWireRequest(t, ProtocolOpenAIChat, req)["messages"].([]any)
	// Expected roles: system, user (initial L1+L2), assistant, tool(call-1), tool(call-2+reminders), assistant, tool(call-3+wrapup)
	wantRoles := []string{"system", "user", "assistant", "tool", "tool", "assistant", "tool"}
	if len(msgs) != len(wantRoles) {
		t.Fatalf("message count = %d, want %d: %#v", len(msgs), len(wantRoles), msgs)
	}
	for i, wantRole := range wantRoles {
		m := msgs[i].(map[string]any)
		if got := m["role"]; got != wantRole {
			t.Fatalf("msg[%d] role = %v, want %q (all=%#v)", i, got, wantRole, msgs)
		}
	}

	// Pure-text initial user message stays untouched as text array.
	initUser := msgs[1].(map[string]any)
	initParts := initUser["content"].([]any)
	if len(initParts) != 2 {
		t.Fatalf("initial user parts = %#v, want 2", initParts)
	}

	// Both assistant turns keep reasoning_content.
	if got := msgs[2].(map[string]any)["reasoning_content"]; got != "step 1 reasoning" {
		t.Fatalf("assistant 1 reasoning_content = %v", got)
	}
	if got := msgs[5].(map[string]any)["reasoning_content"]; got != "step 2 reasoning" {
		t.Fatalf("assistant 2 reasoning_content = %v", got)
	}

	// First tool result stays untouched; second tool result gets trailing reminders separated by \n\n.
	if got := msgs[3].(map[string]any)["content"]; got != "file a content" {
		t.Fatalf("tool 1 content = %q", got)
	}
	wantTool2 := "grep result\n\n[reminder 1]\n\n[reminder 2]"
	if got := msgs[4].(map[string]any)["content"]; got != wantTool2 {
		t.Fatalf("tool 2 content = %q, want %q", got, wantTool2)
	}

	// Empty tool result content gets reminder directly without leading \n\n.
	if got := msgs[6].(map[string]any)["content"]; got != "[wrap up now]" {
		t.Fatalf("tool 3 content = %q, want %q", got, "[wrap up now]")
	}

	// Anthropic protocol keeps mixed tool_result + text blocks inside user message untouched.
	anth := captureWireRequest(t, ProtocolAnthropic, req)
	anthMsgs := anth["messages"].([]any)
	mixedAnth := anthMsgs[2].(map[string]any)
	if mixedAnth["role"] != "user" {
		t.Fatalf("anthropic mixed role = %v, want user", mixedAnth["role"])
	}
	blocks := mixedAnth["content"].([]any)
	if len(blocks) != 4 {
		t.Fatalf("anthropic mixed blocks = %d, want 4: %#v", len(blocks), blocks)
	}

	// Leading + trailing PartText in a mixed message also stays inlined into last tool message.
	mixedLead := captureWireRequest(t, ProtocolOpenAIChat, Request{
		Model:  "deepseek-reasoner",
		System: "sys",
		Messages: []Message{
			{
				Role: "user",
				Parts: []Part{
					{Kind: PartText, Text: "[before]"},
					{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "c1", Content: "out"}},
					{Kind: PartText, Text: "[after]"},
				},
			},
		},
	})["messages"].([]any)
	if len(mixedLead) != 2 {
		t.Fatalf("mixedLead count = %d, want 2: %#v", len(mixedLead), mixedLead)
	}
	toolMsg := mixedLead[1].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["content"] != "out\n\n[before]\n\n[after]" {
		t.Fatalf("mixedLead tool msg = %#v", toolMsg)
	}
}

func TestOpenAIChatReasoningEffortRejectionFallbackAndCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"message", 400, `{"error":{"message":"unknown parameter reasoning_effort"}}`},
		{"param", 422, `{"error":{"param":"reasoning_effort","message":"unsupported field"}}`},
		{"loc", 400, `{"detail":[{"loc":["body","reasoning_effort"],"msg":"extra field"}]}`},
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
					if body["reasoning_effort"] != "low" {
						t.Errorf("first request reasoning_effort = %v, want low", body["reasoning_effort"])
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				if _, has := body["reasoning_effort"]; has {
					t.Errorf("request %d unexpectedly sent reasoning_effort after rejection", n)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()
			c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
			req := Request{Model: "compat-model", Effort: "low", Messages: []Message{TextMessage("user", "hi")}}
			collectEvents(t, c, req)
			collectEvents(t, c, req)
			if calls.Load() != 3 {
				t.Fatalf("calls = %d, want 3 (initial 400 + fallback retry + cached follow-up)", calls.Load())
			}
		})
	}
}

func TestOpenAIChatInvalidEffortValueDoesNotPoisonCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if n == 1 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"code":"invalid_value","param":"reasoning_effort","message":"Invalid value for 'reasoning_effort': 'xhigh' is not supported. Supported values are: 'low', 'medium', 'high'."}}`)
			return
		}
		if body["reasoning_effort"] != "medium" {
			t.Errorf("follow-up request reasoning_effort = %v, want medium (cache was poisoned)", body["reasoning_effort"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
	var gotErr error
	for _, err := range c.Stream(context.Background(), Request{Model: "m1", Effort: "xhigh", Messages: []Message{TextMessage("user", "hi")}}) {
		if err != nil {
			gotErr = err
		}
	}
	if gotErr == nil {
		t.Fatal("expected HTTP 400 for invalid effort value without silent retry")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls after invalid_value = %d, want 1 (no fallback retry)", calls.Load())
	}
	collectEvents(t, c, Request{Model: "m1", Effort: "medium", Messages: []Message{TextMessage("user", "hi")}})
	if calls.Load() != 2 {
		t.Fatalf("total calls = %d, want 2", calls.Load())
	}
}

func TestOpenAIChatTruncatedMidReasoningAndMidToolCallDetection(t *testing.T) {
	t.Run("mid-reasoning DONE without finish_reason or usage yields Truncated StreamClosedError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"reasoning_content":"Let me check fields | private_attributes"}}],"model":"deepseek-v4.1-flash"}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
		var gotErr error
		for _, err := range c.Stream(context.Background(), Request{Model: "m1", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
			}
		}
		var closedErr *StreamClosedError
		if !errors.As(gotErr, &closedErr) || !closedErr.Truncated {
			t.Fatalf("err = %v, want Truncated *StreamClosedError", gotErr)
		}
	})

	t.Run("mid-tool-call DONE without finish_reason or usage yields Truncated StreamClosedError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a"}}]}}],"model":"deepseek-v4.1-flash"}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
		var gotErr error
		for _, err := range c.Stream(context.Background(), Request{Model: "m1", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
			}
		}
		var closedErr *StreamClosedError
		if !errors.As(gotErr, &closedErr) || !closedErr.Truncated {
			t.Fatalf("err = %v, want Truncated *StreamClosedError", gotErr)
		}
	})

	t.Run("content DONE without finish_reason still succeeds", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"content":"hello"}}]}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
		events := collectEvents(t, c, Request{Model: "m1", Messages: []Message{TextMessage("user", "hi")}})
		if len(events) < 2 || events[len(events)-1].Kind != EventDone {
			t.Fatalf("unexpected events: %#v", events)
		}
	})

	t.Run("reasoning with explicit finish_reason and usage succeeds", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"reasoning_content":"done thinking"},"finish_reason":"length"}]}`)
			writeSSE(w, `{"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
		events := collectEvents(t, c, Request{Model: "m1", Messages: []Message{TextMessage("user", "hi")}})
		if len(events) == 0 || events[len(events)-1].Kind != EventDone || events[len(events)-1].StopReason != "length" {
			t.Fatalf("unexpected events: %#v", events)
		}
	})

	t.Run("reasoning with explicit finish_reason without usage succeeds", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"reasoning_content":"done thinking"},"finish_reason":"length"}]}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL}, HTTPClient: srv.Client()}
		events := collectEvents(t, c, Request{Model: "m1", Messages: []Message{TextMessage("user", "hi")}})
		if len(events) == 0 || events[len(events)-1].Kind != EventDone || events[len(events)-1].StopReason != "length" {
			t.Fatalf("unexpected events: %#v", events)
		}
	})
}

func TestOpenAIChatCustomPrefixZeroRetriesAndConcurrentIsolation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "ambient-leaked-key")
	t.Setenv("OPENAI_BASE_URL", "https://ambient.invalid/v1")

	t.Run("custom prefix and /v1 appended once", func(t *testing.T) {
		for _, tc := range []struct {
			baseSuffix string
			wantPath   string
		}{
			{"", "/v1/chat/completions"},
			{"/v1", "/v1/chat/completions"},
			{"/v1/", "/v1/chat/completions"},
			{"/custom/api", "/custom/api/v1/chat/completions"},
			{"/custom/api/v1", "/custom/api/v1/chat/completions"},
			{"/custom/api/v1/", "/custom/api/v1/chat/completions"},
		} {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
				writeSSE(w, `[DONE]`)
			}))
			c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL + tc.baseSuffix, APIKey: "k"}, HTTPClient: srv.Client()}
			collectEvents(t, c, Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}})
			srv.Close()
			if gotPath != tc.wantPath {
				t.Errorf("baseSuffix=%q path=%q, want %q", tc.baseSuffix, gotPath, tc.wantPath)
			}
		}
	})

	t.Run("zero hidden SDK retries on 500 and 429", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(status)
				fmt.Fprint(w, `{"error":{"message":"transient"}}`)
			}))
			c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
			var gotErr error
			for _, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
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
			if r.Header.Get("Authorization") != "Bearer secret-a" || r.Header.Get("X-Session-Id") != "sess-a" {
				t.Errorf("srvA wrong headers: auth=%q sess=%q", r.Header.Get("Authorization"), r.Header.Get("X-Session-Id"))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"content":"A"},"finish_reason":"stop"}]}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srvA.Close()
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" || r.Header.Get("X-Session-Id") != "sess-b" {
				t.Errorf("srvB wrong headers: auth=%q sess=%q", r.Header.Get("Authorization"), r.Header.Get("X-Session-Id"))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"content":"B"},"finish_reason":"stop"}]}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srvB.Close()

		cA := &Client{Provider: Provider{Name: "a", Protocol: ProtocolOpenAIChat, BaseURL: srvA.URL, APIKey: "secret-a"}, HTTPClient: srvA.Client()}
		cB := &Client{Provider: Provider{Name: "b", Protocol: ProtocolOpenAIChat, BaseURL: srvB.URL}, HTTPClient: srvB.Client()}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				gotA, err := completeOnce(t.Context(), cA, Request{Model: "m", SessionID: "sess-a", Messages: []Message{TextMessage("user", "hi")}})
				if err != nil || gotA.Text != "A" {
					t.Errorf("cA got %+v, %v", gotA, err)
				}
			})
			wg.Go(func() {
				gotB, err := completeOnce(t.Context(), cB, Request{Model: "m", SessionID: "sess-b", Messages: []Message{TextMessage("user", "hi")}})
				if err != nil || gotB.Text != "B" {
					t.Errorf("cB got %+v, %v", gotB, err)
				}
			})
		}
		wg.Wait()
	})
}

func TestOpenAIChatToolExecutionGatingOnAbnormalStreams(t *testing.T) {
	t.Run("truncated tool call at length executes zero calls", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a"}}]}}]} `)
			writeSSE(w, `{"choices":[{"finish_reason":"length"}]}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var closedErr *StreamClosedError
		var done bool
		for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				if !errors.As(err, &closedErr) || !closedErr.Truncated {
					t.Fatalf("err = %v, want truncated StreamClosedError", err)
				}
				break
			}
			if ev.Kind == EventToolCallEnd || ev.Kind == EventDone {
				done = true
			}
		}
		if done || closedErr == nil {
			t.Fatalf("truncated tool call completed unexpectedly: done=%v err=%v", done, closedErr)
		}
	})

	t.Run("canceled stream yields context.Canceled with zero completed calls", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}]}}]}`)
			cancel()
			<-r.Context().Done()
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var gotErr error
		for ev, err := range c.Stream(ctx, Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev.Kind == EventToolCallEnd || ev.Kind == EventDone {
				t.Fatalf("canceled stream emitted terminal event %v", ev.Kind)
			}
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", gotErr)
		}
	})

	t.Run("missing finish_reason after prior usage rejects empty or invalid tool args", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args string
		}{
			{"empty args", `""`},
			{"truncated json", `"{\"path\":\"a"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, `{"usage":{"prompt_tokens":100,"completion_tokens":5}}`)
					writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":`+tc.args+`}}]}}]}`)
					writeSSE(w, `[DONE]`)
				}))
				defer srv.Close()
				c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
				var closedErr *StreamClosedError
				var sawEnd, sawDone bool
				for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
					if err != nil {
						if !errors.As(err, &closedErr) || !closedErr.Truncated {
							t.Fatalf("err = %v, want truncated StreamClosedError", err)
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
		}
	})

	t.Run("abnormal finish with valid-JSON tool call rejects completion", func(t *testing.T) {
		for _, reason := range []string{"length", "content_filter", "insufficient_system_resource"} {
			t.Run(reason, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}]}}]}`)
					writeSSE(w, `{"choices":[{"finish_reason":"`+reason+`"}]}`)
					writeSSE(w, `[DONE]`)
				}))
				defer srv.Close()
				c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
				var closedErr *StreamClosedError
				var sawEnd, sawDone bool
				for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
					if err != nil {
						if !errors.As(err, &closedErr) || !closedErr.Truncated {
							t.Fatalf("reason=%s err = %v, want truncated StreamClosedError", reason, err)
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
					t.Fatalf("reason=%s sawEnd=%v sawDone=%v err=%v", reason, sawEnd, sawDone, closedErr)
				}
			})
		}
	})

	t.Run("usage-only chunk before idle timeout still reports billed usage", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r, w := io.Pipe()
			defer w.Close()
			go func() {
				_, _ = io.WriteString(w, "data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":5}}\n\n")
			}()
			c := timeoutTestClient(ProtocolOpenAIChat, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       r,
				}, nil
			})
			var usage Usage
			var idleErr *StreamIdleError
			for ev, err := range c.Stream(t.Context(), Request{Model: "m", IdleTimeout: time.Second, Messages: []Message{TextMessage("user", "hi")}}) {
				if err != nil {
					if !errors.As(err, &idleErr) {
						t.Fatalf("err = %v, want StreamIdleError", err)
					}
					break
				}
				if ev.Kind == EventUsage && ev.Usage != nil {
					usage.Add(*ev.Usage)
				}
			}
			want := Usage{UncachedInput: 100, Output: 5}
			if idleErr == nil || usage != want {
				t.Fatalf("idleErr=%v usage=%+v, want %+v", idleErr, usage, want)
			}
		})
	})

	t.Run("early break on length-terminated stream does not panic", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for range 12 {
				writeSSE(w, `{"choices":[{"delta":{"content":"a"}}]}`)
			}
			writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"length"}]}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		seen := 0
		for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ev.Kind == EventTextDelta {
				seen++
				// Yield briefly so producer fills the buffered channel and hits warnings/finish.
				time.Sleep(15 * time.Millisecond)
				break
			}
		}
		if seen != 1 {
			t.Fatalf("seen = %d, want 1", seen)
		}
	})

	t.Run("missing DONE after finish_reason tool_calls rejects completion", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`)
			writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":30,"completion_tokens":7}}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var closedErr *StreamClosedError
		var sawEnd, sawDone bool
		var usage Usage
		for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				if !errors.As(err, &closedErr) || !closedErr.Truncated {
					t.Fatalf("err = %v, want truncated StreamClosedError", err)
				}
				break
			}
			switch ev.Kind {
			case EventToolCallEnd:
				sawEnd = true
			case EventDone:
				sawDone = true
			case EventUsage:
				if ev.Usage != nil {
					usage.Add(*ev.Usage)
				}
			}
		}
		if sawEnd || sawDone || closedErr == nil {
			t.Fatalf("sawEnd=%v sawDone=%v err=%v", sawEnd, sawDone, closedErr)
		}
		if usage != (Usage{UncachedInput: 30, Output: 7}) {
			t.Fatalf("usage = %+v, want billed usage preserved before truncation error", usage)
		}
	})

	t.Run("abnormal finish preserves trailing usage chunk before rejecting tool turn", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}]}}]}`)
			writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"length"}]}`)
			writeSSE(w, `{"choices":[],"usage":{"prompt_tokens":80,"completion_tokens":14}}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var closedErr *StreamClosedError
		var sawDone bool
		var usage Usage
		for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				if !errors.As(err, &closedErr) || !closedErr.Truncated {
					t.Fatalf("err = %v, want truncated StreamClosedError", err)
				}
				break
			}
			if ev.Kind == EventDone {
				sawDone = true
			}
			if ev.Kind == EventUsage && ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
		}
		if sawDone || closedErr == nil || usage != (Usage{UncachedInput: 80, Output: 14}) {
			t.Fatalf("sawDone=%v err=%v usage=%+v", sawDone, closedErr, usage)
		}
	})

	t.Run("multi-tool batch rejects entire turn when any call has invalid JSON", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`)
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`)
			writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var closedErr *StreamClosedError
		var sawEnd, sawDone bool
		for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				if !errors.As(err, &closedErr) || !closedErr.Truncated {
					t.Fatalf("err = %v, want truncated StreamClosedError", err)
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

	t.Run("strict JSON field type validation rejects malformed chat chunks", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			frames []string
		}{
			{"numeric content", []string{`{"choices":[{"delta":{"content":42},"finish_reason":"stop"}]}`, `[DONE]`}},
			{"boolean tool index", []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"key\":"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":false,"function":{"arguments":"\"x\"}"}}]}}]}`,
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`[DONE]`,
			}},
			{"negative tool index", []string{`{"choices":[{"delta":{"tool_calls":[{"index":-1,"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}`, `[DONE]`}},
			{"string cache hit tokens", []string{
				`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
				`{"usage":{"prompt_tokens":100,"prompt_cache_hit_tokens":"80","completion_tokens":5}}`,
				`[DONE]`,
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
				c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
				var protoErr *StreamProtocolError
				var sawDone bool
				for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
					if err != nil {
						if !errors.As(err, &protoErr) {
							t.Fatalf("err = %T (%v), want StreamProtocolError", err, err)
						}
						break
					}
					if ev.Kind == EventDone {
						sawDone = true
					}
				}
				if sawDone || protoErr == nil {
					t.Fatalf("sawDone=%v err=%v", sawDone, protoErr)
				}
			})
		}
	})

	t.Run("cancel with buffered usage and cache correction never drops tokens or goes negative", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r, w := io.Pipe()
		defer w.Close()
		secondSent := make(chan struct{})
		go func() {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"second\"}}],\"usage\":{\"prompt_tokens\":100}}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"prompt_tokens_details\":{\"cached_tokens\":80}}}\n\n")
			close(secondSent)
		}()
		c := timeoutTestClient(ProtocolOpenAIChat, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       r,
			}, nil
		})
		var usage Usage
		var gotErr error
		for ev, err := range c.Stream(ctx, Request{Model: "m", IdleTimeout: 2 * time.Second, Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev.Kind == EventUsage && ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
			if ev.Kind == EventTextDelta && ev.Text == "first" {
				<-secondSent
				time.Sleep(15 * time.Millisecond)
				cancel()
			}
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", gotErr)
		}
		if usage.UncachedInput < 0 || usage.UncachedInput+usage.CacheRead != 100 {
			t.Fatalf("usage = %+v, want non-negative UncachedInput summing to 100", usage)
		}
	})
}

func TestOpenAIChatPreservesEmptyReasoningContentAndSkipsNonReasoning(t *testing.T) {
	body := captureWireRequest(t, ProtocolOpenAIChat, Request{
		Model:  "gateway/reasoning-model",
		System: "sys",
		Messages: []Message{
			TextMessage("user", "start"),
			{
				Role: "assistant",
				Parts: []Part{
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolOpenAIChat, Text: ""}},
					{Kind: PartToolUse, ToolUse: &ToolUse{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
				},
			},
			{
				Role:  "user",
				Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "c1", Content: "body"}}},
			},
			{
				Role: "assistant",
				Parts: []Part{
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "foreign", Signature: "sig"}},
					{Kind: PartText, Text: "plain reply"},
				},
			},
			TextMessage("user", "next"),
		},
	})
	msgs := body["messages"].([]any)
	emptyReasonAsst := msgs[2].(map[string]any)
	val, has := emptyReasonAsst["reasoning_content"]
	if !has || val != "" {
		t.Fatalf("assistant with empty chat reasoning_content = (%#v, %v), want (\"\", true)", val, has)
	}
	plainAsst := msgs[4].(map[string]any)
	if _, has := plainAsst["reasoning_content"]; has {
		t.Fatalf("non-chat reasoning leaked reasoning_content: %#v", plainAsst)
	}

	t.Run("streaming round-trip preserves empty reasoning_content and ignores null or absent", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			firstFrame  string
			wantPresent bool
		}{
			{"explicit empty string", `{"choices":[{"delta":{"reasoning_content":""}}]}`, true},
			{"null field", `{"choices":[{"delta":{"reasoning_content":null}}]}`, false},
			{"absent field", `{"choices":[{"delta":{}}]}`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var turn atomic.Int32
				var turn2Body map[string]any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := turn.Add(1)
					var reqBody map[string]any
					_ = json.NewDecoder(r.Body).Decode(&reqBody)
					w.Header().Set("Content-Type", "text/event-stream")
					if n == 1 {
						writeSSE(w, tc.firstFrame)
						writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`)
						writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
						writeSSE(w, `[DONE]`)
						return
					}
					turn2Body = reqBody
					writeSSE(w, `{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`)
					writeSSE(w, `[DONE]`)
				}))
				defer srv.Close()

				c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
				events := collectEvents(t, c, Request{
					Model:    "gateway/reasoning-model",
					System:   "sys",
					Messages: []Message{TextMessage("user", "go")},
				})
				asst := Message{Role: "assistant"}
				var hasReasEvent bool
				for _, ev := range events {
					switch ev.Kind {
					case EventReasoningDelta:
						if ev.Reasoning != nil {
							hasReasEvent = true
							asst.Parts = append(asst.Parts, Part{Kind: PartReasoning, Reasoning: ev.Reasoning})
						}
					case EventToolCallStart:
						asst.Parts = append(asst.Parts, Part{Kind: PartToolUse, ToolUse: &ToolUse{ID: ev.ToolCall.ID, Name: ev.ToolCall.Name, Args: json.RawMessage(`{"path":"a.go"}`)}})
					}
				}
				if hasReasEvent != tc.wantPresent {
					t.Fatalf("hasReasEvent = %v, want %v", hasReasEvent, tc.wantPresent)
				}
				collectEvents(t, c, Request{
					Model:  "gateway/reasoning-model",
					System: "sys",
					Messages: []Message{
						TextMessage("user", "go"),
						asst,
						{Role: "user", Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "c1", Content: "ok"}}}},
					},
				})
				msgs := turn2Body["messages"].([]any)
				replayed := msgs[2].(map[string]any)
				val, has := replayed["reasoning_content"]
				if has != tc.wantPresent || (tc.wantPresent && val != "") {
					t.Fatalf("replayed reasoning_content = (%#v, %v), want present=%v", val, has, tc.wantPresent)
				}
			})
		}
	})
}

func TestChatUsageCompatCacheCounters(t *testing.T) {
	for _, tc := range []struct {
		name      string
		frames    []string
		wantUsage Usage
	}{
		{
			name:   "anthropic-style cache read and creation fields",
			frames: []string{`{"usage":{"prompt_tokens":1000,"cache_read_input_tokens":600,"cache_creation_input_tokens":150,"completion_tokens":25}}`},
			wantUsage: Usage{
				UncachedInput: 250,
				CacheRead:     600,
				CacheWrite:    150,
				Output:        25,
			},
		},
		{
			name:   "compat hit and miss without prompt_tokens avoids double-counting write",
			frames: []string{`{"usage":{"cache_read_input_tokens":600,"prompt_cache_miss_tokens":400,"cache_creation_input_tokens":150,"completion_tokens":10}}`},
			wantUsage: Usage{
				UncachedInput: 250,
				CacheRead:     600,
				CacheWrite:    150,
				Output:        10,
			},
		},
		{
			name: "miss and write only then later explicit prompt_tokens reconciles cleanly",
			frames: []string{
				`{"usage":{"prompt_cache_miss_tokens":400,"cache_creation_input_tokens":150,"completion_tokens":5}}`,
				`{"usage":{"prompt_tokens":1000,"cache_read_input_tokens":600,"cache_creation_input_tokens":150,"completion_tokens":10}}`,
			},
			wantUsage: Usage{
				UncachedInput: 250,
				CacheRead:     600,
				CacheWrite:    150,
				Output:        10,
			},
		},
		{
			name: "prompt_tokens_details cache_write_tokens across frames",
			frames: []string{
				`{"usage":{"prompt_tokens":500,"prompt_tokens_details":{"cached_tokens":300,"cache_write_tokens":50},"completion_tokens":5}}`,
				`{"usage":{"prompt_tokens":500,"prompt_tokens_details":{"cached_tokens":300,"cache_write_tokens":80},"completion_tokens":12}}`,
			},
			wantUsage: Usage{
				UncachedInput: 120,
				CacheRead:     300,
				CacheWrite:    80,
				Output:        12,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, f := range tc.frames {
					writeSSE(w, f)
				}
				writeSSE(w, "[DONE]")
			}))
			defer srv.Close()
			client := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}}
			var got Usage
			for _, ev := range collectEvents(t, client, Request{Model: "gateway/model"}) {
				if ev.Kind == EventUsage && ev.Usage != nil {
					got.Add(*ev.Usage)
				}
			}
			if got != tc.wantUsage {
				t.Fatalf("usage = %+v, want %+v", got, tc.wantUsage)
			}
		})
	}
}
