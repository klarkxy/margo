package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAnthropicMessageStartNestedAndFlatUsage(t *testing.T) {
	tests := []struct {
		name   string
		events []string
		want   Usage
	}{
		{
			name: "multiple cumulative snapshots include output and reasoning",
			events: []string{
				`{"type":"message_start","message":{"usage":{"input_tokens":15,"output_tokens":1}}}`,
				`{"type":"message_delta","usage":{"output_tokens":20,"output_tokens_details":{"thinking_tokens":3}}}`,
				`{"type":"message_delta","usage":{"output_tokens":20,"output_tokens_details":{"thinking_tokens":3}}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":25,"output_tokens_details":{"thinking_tokens":4}}}`,
				`{"type":"message_stop"}`,
			},
			want: Usage{UncachedInput: 15, Output: 25, Reasoning: 4},
		},
		{
			name: "standard nested message.usage",
			events: []string{
				`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":120,"cache_read_input_tokens":800,"cache_creation_input_tokens":50}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":30}}`,
				`{"type":"message_stop"}`,
			},
			want: Usage{UncachedInput: 120, CacheRead: 800, CacheWrite: 50, Output: 30},
		},
		{
			name: "nested message.usage not double counted by message_delta",
			events: []string{
				`{"type":"message_start","message":{"id":"msg_2","usage":{"input_tokens":100,"cache_read_input_tokens":400,"cache_creation_input_tokens":20}}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":100,"cache_read_input_tokens":400,"output_tokens":15}}`,
				`{"type":"message_stop"}`,
			},
			want: Usage{UncachedInput: 100, CacheRead: 400, CacheWrite: 20, Output: 15},
		},
		{
			name: "gateway flat top-level usage",
			events: []string{
				`{"type":"message_start","usage":{"input_tokens":45,"cache_read_input_tokens":200,"cache_creation_input_tokens":10}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":25}}`,
				`{"type":"message_stop"}`,
			},
			want: Usage{UncachedInput: 45, CacheRead: 200, CacheWrite: 10, Output: 25},
		},
		{
			name: "merges partial top-level and nested message.usage without dropping cache tokens",
			events: []string{
				`{"type":"message_start","usage":{"input_tokens":120,"output_tokens":1},"message":{"usage":{"input_tokens":120,"cache_read_input_tokens":800,"cache_creation_input_tokens":50}}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
				`{"type":"message_stop"}`,
			},
			want: Usage{UncachedInput: 120, CacheRead: 800, CacheWrite: 50, Output: 20},
		},
		{
			name: "emits cumulative positive delta when message_delta reports larger input and cache counts",
			events: []string{
				`{"type":"message_start","message":{"id":"msg_3","usage":{"input_tokens":100,"cache_read_input_tokens":400,"cache_creation_input_tokens":20}}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":180,"cache_read_input_tokens":450,"output_tokens":15}}`,
				`{"type":"message_stop"}`,
			},
			want: Usage{UncachedInput: 180, CacheRead: 450, CacheWrite: 20, Output: 15},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, ev := range tc.events {
					writeSSE(w, ev)
				}
			}))
			defer srv.Close()

			c := &Client{
				Provider:    Provider{Name: "anthropic", Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"},
				IdleTimeout: time.Second,
			}
			var got Usage
			for ev, err := range c.Stream(context.Background(), Request{Model: "claude-sonnet-4-5", Messages: []Message{TextMessage("user", "hi")}}) {
				if err != nil {
					t.Fatalf("unexpected stream error: %v", err)
				}
				if ev.Kind == EventUsage && ev.Usage != nil {
					got.Add(*ev.Usage)
				}
			}
			if got != tc.want {
				t.Fatalf("usage = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestChatUsageMergesPartialCountersBeforeNormalization(t *testing.T) {
	const hit = `"prompt_cache_hit_tokens":80`
	const miss = `"prompt_cache_miss_tokens":20`
	const total = `"prompt_tokens":100`
	const corrected = `"prompt_tokens_details":{"cached_tokens":60}`
	const zero = `"prompt_tokens_details":{"cached_tokens":0}`
	for _, tc := range []struct {
		name             string
		records          []string
		cached, uncached int
	}{
		{"native split", []string{hit, miss, hit}, 80, 20},
		{"infer from miss", []string{total, miss}, 80, 20},
		{"native total survives reclassification", []string{hit, miss, zero}, 0, 100},
		{"native total with detail", []string{hit, miss, corrected}, 60, 40},
		{"reverse split", []string{miss, hit, miss}, 80, 20},
		{"detail replaces native", []string{total, hit, corrected, hit}, 60, 40},
		{"explicit zero", []string{hit, zero, total, hit}, 0, 100},
		{"detail wins before total", []string{corrected, hit, miss, total}, 60, 40},
		{"late total caps provisional hit", []string{`"prompt_cache_hit_tokens":110`, total}, 100, 0},
		{"late detail correction", []string{total, corrected, zero}, 0, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, record := range tc.records {
					writeSSE(w, `{"usage":{`+record+`}}`)
				}
				writeSSE(w, "[DONE]")
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: server.URL}}
			var got Usage
			for _, ev := range collectEvents(t, client, Request{Model: "m"}) {
				if ev.Kind == EventUsage {
					got.Add(*ev.Usage)
					if got.UncachedInput < 0 || got.CacheRead < 0 {
						t.Fatalf("negative intermediate total: %+v", got)
					}
				}
			}
			if got.CacheRead != tc.cached || got.UncachedInput != tc.uncached {
				t.Fatalf("got %+v, want cached=%d uncached=%d", got, tc.cached, tc.uncached)
			}
		})
	}
}

func TestChatUsageCountsEachRequestOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w, `{"choices":[{"delta":{"content":"ok"}}],"usage":{"prompt_tokens":50,"completion_tokens":2}}`)
		writeSSE(w, `{"usage":{"prompt_tokens":50,"prompt_cache_hit_tokens":40,"completion_tokens":6}}`)
		writeSSE(w, `{"usage":{"prompt_tokens":50,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens":6}}`)
		writeSSE(w, `{"usage":{"completion_tokens":8,"completion_tokens_details":{"reasoning_tokens":3}}}`)
		writeSSE(w, `{"usage":{"prompt_tokens":50,"completion_tokens":8}}`)
		writeSSE(w, "[DONE]")
	}))
	defer server.Close()
	client := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: server.URL}}
	for range 2 {
		var got Usage
		for _, ev := range collectEvents(t, client, Request{Model: "m"}) {
			if ev.Kind == EventUsage {
				got.Add(*ev.Usage)
				if got.UncachedInput < 0 || got.UncachedInput+got.CacheRead != 50 {
					t.Fatalf("invalid intermediate totals: %+v", got)
				}
			}
		}
		if want := (Usage{UncachedInput: 10, CacheRead: 40, Output: 8, Reasoning: 3}); got != want {
			t.Fatalf("usage=%+v, want %+v", got, want)
		}
	}
}

func TestFailedStreamReportsUsageBeforeError(t *testing.T) {
	for _, tc := range []struct {
		protocol string
		prelude  string
		payload  string
		status   int
		quota    bool
	}{
		{ProtocolOpenAIChat, "data: {\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":1}}\n\nevent: error\n", `{"error":{"type":"rate_limit_error","code":"insufficient_quota"},"usage":{"prompt_tokens":50,"prompt_cache_hit_tokens":40,"completion_tokens":6}}`, 429, true},
		{ProtocolOpenAIResponses, "", `{"type":"response.failed","response":{"error":{"code":"invalid_api_key"},"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":40},"output_tokens":6}}}`, 401, false},
		{ProtocolAnthropic, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":40,\"output_tokens\":1}}}\n\n", `{"type":"error","error":{"type":"authentication_error","message":"invalid key"},"usage":{"input_tokens":10,"output_tokens":6}}`, 401, false},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tc.prelude))
				writeSSE(w, tc.payload)
				writeSSE(w, "[DONE]")
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Name: "test", Protocol: tc.protocol, BaseURL: server.URL}, IdleTimeout: time.Second}
			var got Usage
			var fail error
			for ev, err := range client.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "x")}}) {
				if fail != nil {
					t.Fatal("stream continued after error")
				}
				if err != nil {
					fail = err
					continue
				}
				if ev.Kind != EventUsage || ev.Usage == nil {
					t.Fatalf("unexpected event %+v", ev)
				}
				got.Add(*ev.Usage)
			}
			if want := (Usage{UncachedInput: 10, CacheRead: 40, Output: 6}); got != want {
				t.Fatalf("usage=%+v, want %+v", got, want)
			}
			var status *HTTPError
			if !errors.As(fail, &status) || status.StatusCode != tc.status || status.IsQuotaExhausted() != tc.quota || !IsFailoverEligibleError(fail) || IsTransientError(fail) {
				t.Fatalf("signal=%v, status=%+v", fail, status)
			}
		})
	}
}

func TestOpenAIResponsesIncompletePreservesUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"response.output_text.delta","delta":"partial"}`)
		writeSSE(w, `{"type":"response.incomplete","response":{"usage":{"input_tokens":500,"input_tokens_details":{"cached_tokens":300},"output_tokens":128,"output_tokens_details":{"reasoning_tokens":64}}}}`)
	}))
	defer srv.Close()

	c := &Client{
		Provider:    Provider{Name: "openai", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"},
		IdleTimeout: time.Second,
	}
	var got Usage
	var stopReason string
	for ev, err := range c.Stream(context.Background(), Request{Model: "gpt-5", Messages: []Message{TextMessage("user", "hi")}}) {
		if err != nil {
			t.Fatalf("unexpected stream error: %v", err)
		}
		if ev.Kind == EventUsage && ev.Usage != nil {
			got.Add(*ev.Usage)
		}
		if ev.Kind == EventDone {
			stopReason = ev.StopReason
		}
	}
	want := Usage{UncachedInput: 200, CacheRead: 300, Output: 128, Reasoning: 64}
	if stopReason != "incomplete" {
		t.Fatalf("stopReason = %q, want incomplete", stopReason)
	}
	if got != want {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
}
