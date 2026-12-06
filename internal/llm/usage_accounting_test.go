package llm

import (
	"context"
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
