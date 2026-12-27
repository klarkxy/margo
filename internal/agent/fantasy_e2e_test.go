package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func writeTestSSE(w http.ResponseWriter, data string) {
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestFantasyMultiTurnToolsAndReasoningRoundTrip(t *testing.T) {
	t.Run("openai chat multi-turn tools with DeepSeek reasoning_content and usage", func(t *testing.T) {
		var reqCount atomic.Int32
		var secondReq map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode req %d: %v", n, err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				// Interleaved tool fragments + DeepSeek reasoning_content + native cache counters.
				writeTestSSE(w, `{"choices":[{"delta":{"reasoning_content":"check both files"}}]}`)
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"key\":"}},{"index":1,"id":"c2","type":"function","function":{"name":"lookup","arguments":"{\"key\":\"b\"}"}}]}}]}`)
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a\"}"}}]}}]}`)
				writeTestSSE(w, `{"choices":[{"finish_reason":"tool_calls"}]}`)
				writeTestSSE(w, `{"usage":{"prompt_tokens":200,"completion_tokens":30,"prompt_cache_hit_tokens":150,"prompt_cache_miss_tokens":50,"completion_tokens_details":{"reasoning_tokens":12}}}`)
				writeTestSSE(w, `[DONE]`)
				return
			}
			secondReq = body
			writeTestSSE(w, `{"choices":[{"delta":{"reasoning_content":"ready to answer"}}]}`)
			writeTestSSE(w, `{"choices":[{"delta":{"content":"final chat answer"},"finish_reason":"stop"}]}`)
			writeTestSSE(w, `{"usage":{"prompt_tokens":260,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":200},"completion_tokens_details":{"reasoning_tokens":5}}}`)
			writeTestSSE(w, `[DONE]`)
		}))
		defer srv.Close()

		var toolRuns atomic.Int32
		seenKeys := map[string]int{}
		lookup := callbackTool{
			name:   "lookup",
			schema: `{"type":"object","required":["key"],"properties":{"key":{"type":"string"}}}`,
			fn: func(_ context.Context, args json.RawMessage) (string, error) {
				var p struct{ Key string }
				if err := json.Unmarshal(args, &p); err != nil {
					return "", err
				}
				toolRuns.Add(1)
				seenKeys[p.Key]++
				return "val:" + p.Key, nil
			},
		}
		var saved TurnCheckpoint
		client := &llm.Client{
			Provider:    llm.Provider{Name: "test", Protocol: llm.ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"},
			HTTPClient:  srv.Client(),
			IdleTimeout: 5 * time.Second,
		}
		res, err := Run(t.Context(), client, RunConfig{
			Model:        "deepseek-reasoner",
			System:       "system L0",
			Tools:        []Tool{lookup},
			MaxTurns:     5,
			OnCheckpoint: func(cp TurnCheckpoint) { saved = cp },
		}, []llm.Part{{Kind: llm.PartText, Text: "L1"}, {Kind: llm.PartText, Text: "L2"}, {Kind: llm.PartText, Text: "L3"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Text != "final chat answer" || toolRuns.Load() != 2 || seenKeys["a"] != 1 || seenKeys["b"] != 1 {
			t.Fatalf("text=%q runs=%d keys=%v", res.Text, toolRuns.Load(), seenKeys)
		}
		wantUsage := llm.Usage{UncachedInput: 110, CacheRead: 350, Output: 50, Reasoning: 17}
		if res.Usage != wantUsage {
			t.Fatalf("usage = %+v, want %+v", res.Usage, wantUsage)
		}
		if saved.CompletedTurns != 1 {
			t.Fatalf("checkpoint completed turns = %d, want 1", saved.CompletedTurns)
		}
		msgs := secondReq["messages"].([]any)
		assistant := msgs[2].(map[string]any)
		if assistant["reasoning_content"] != "check both files" {
			t.Fatalf("turn 2 did not round-trip DeepSeek reasoning_content: %#v", assistant)
		}
	})

	t.Run("anthropic multi-turn tools with thinking signature, redacted_thinking and cache usage", func(t *testing.T) {
		var reqCount atomic.Int32
		var secondReq map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode req %d: %v", n, err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				writeTestSSE(w, `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":40,"cache_read_input_tokens":160,"cache_creation_input_tokens":20}}}`)
				writeTestSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step one"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-1"}}`)
				writeTestSSE(w, `{"type":"content_block_stop","index":0}`)
				writeTestSSE(w, `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"opaque-1"}}`)
				writeTestSSE(w, `{"type":"content_block_stop","index":1}`)
				writeTestSSE(w, `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"key\":\"x\"}"}}`)
				writeTestSSE(w, `{"type":"content_block_stop","index":2}`)
				writeTestSSE(w, `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":25,"output_tokens_details":{"thinking_tokens":10}}}`)
				writeTestSSE(w, `{"type":"message_stop"}`)
				return
			}
			secondReq = body
			writeTestSSE(w, `{"type":"message_start","message":{"id":"msg_2","usage":{"input_tokens":10,"cache_read_input_tokens":220,"cache_creation_input_tokens":5}}}`)
			writeTestSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"final anthropic answer"}}`)
			writeTestSSE(w, `{"type":"content_block_stop","index":0}`)
			writeTestSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`)
			writeTestSSE(w, `{"type":"message_stop"}`)
		}))
		defer srv.Close()

		var toolRuns atomic.Int32
		lookup := callbackTool{
			name:   "lookup",
			schema: `{"type":"object","required":["key"],"properties":{"key":{"type":"string"}}}`,
			fn: func(_ context.Context, args json.RawMessage) (string, error) {
				toolRuns.Add(1)
				return "found:" + string(args), nil
			},
		}
		client := &llm.Client{
			Provider:    llm.Provider{Name: "test", Protocol: llm.ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"},
			HTTPClient:  srv.Client(),
			IdleTimeout: 5 * time.Second,
		}
		res, err := Run(t.Context(), client, RunConfig{
			Model:    "claude-sonnet-4",
			System:   "system L0",
			Effort:   "low",
			Tools:    []Tool{lookup},
			MaxTurns: 5,
		}, []llm.Part{{Kind: llm.PartText, Text: "L1", Cache: true}, {Kind: llm.PartText, Text: "L2", Cache: true}, {Kind: llm.PartText, Text: "L3"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Text != "final anthropic answer" || toolRuns.Load() != 1 {
			t.Fatalf("text=%q runs=%d", res.Text, toolRuns.Load())
		}
		wantUsage := llm.Usage{UncachedInput: 50, CacheRead: 380, CacheWrite: 25, Output: 40, Reasoning: 10}
		if res.Usage != wantUsage {
			t.Fatalf("usage = %+v, want %+v", res.Usage, wantUsage)
		}
		msgs := secondReq["messages"].([]any)
		assistantBlocks := msgs[1].(map[string]any)["content"].([]any)
		if len(assistantBlocks) < 3 {
			t.Fatalf("turn 2 assistant blocks = %#v, want thinking + redacted_thinking + tool_use", assistantBlocks)
		}
		b0 := assistantBlocks[0].(map[string]any)
		b1 := assistantBlocks[1].(map[string]any)
		if b0["type"] != "thinking" || b0["thinking"] != "step one" || b0["signature"] != "sig-1" {
			t.Fatalf("turn 2 thinking block not round-tripped: %#v", b0)
		}
		if b1["type"] != "redacted_thinking" || b1["data"] != "opaque-1" {
			t.Fatalf("turn 2 redacted_thinking block not round-tripped: %#v", b1)
		}
	})
}

func TestFantasyAbnormalStreamsExecuteZeroToolCalls(t *testing.T) {
	origBase, origRate := retryBaseDelay, retryRateLimitBaseDelay
	retryBaseDelay, retryRateLimitBaseDelay = time.Millisecond, time.Millisecond
	t.Cleanup(func() {
		retryBaseDelay, retryRateLimitBaseDelay = origBase, origRate
	})

	wantTruncatedDrop := func(err error) bool {
		var closed *llm.StreamClosedError
		var breaker *llm.StreamBreakerError
		return !errors.Is(err, ErrTurnLimit) && errors.As(err, &closed) && closed.Truncated && errors.As(err, &breaker)
	}

	cases := []struct {
		name     string
		protocol string
		handler  func(w http.ResponseWriter, r *http.Request, cancel context.CancelFunc)
		wantErr  func(error) bool
	}{
		{
			name:     "chat valid JSON missing terminal",
			protocol: llm.ProtocolOpenAIChat,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"side_effect","arguments":"{\"ok\":true}"}}]}}]}`)
				writeTestSSE(w, `[DONE]`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "chat missing DONE after finish_reason tool_calls",
			protocol: llm.ProtocolOpenAIChat,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"side_effect","arguments":"{\"ok\":true}"}}]}}]}`)
				writeTestSSE(w, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "chat truncated tool args at length",
			protocol: llm.ProtocolOpenAIChat,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"side_effect","arguments":"{\"ok\":"}}]}}]}`)
				writeTestSSE(w, `{"choices":[{"finish_reason":"length"}]}`)
				writeTestSSE(w, `[DONE]`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "chat valid JSON tool call at length",
			protocol: llm.ProtocolOpenAIChat,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"side_effect","arguments":"{\"ok\":true}"}}]}}]}`)
				writeTestSSE(w, `{"choices":[{"finish_reason":"length"}]}`)
				writeTestSSE(w, `[DONE]`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "chat multi-tool batch with malformed JSON",
			protocol: llm.ProtocolOpenAIChat,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"side_effect","arguments":"{\"ok\":true}"}}]}}]}`)
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","type":"function","function":{"name":"side_effect","arguments":"{\"ok\":"}}]}}]}`)
				writeTestSSE(w, `{"choices":[{"finish_reason":"tool_calls"}]}`)
				writeTestSSE(w, `[DONE]`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "chat empty tool args after usage without finish_reason",
			protocol: llm.ProtocolOpenAIChat,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"usage":{"prompt_tokens":50,"completion_tokens":4}}`)
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"side_effect","arguments":""}}]}}]}`)
				writeTestSSE(w, `[DONE]`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "chat rate limit 429",
			protocol: llm.ProtocolOpenAIChat,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":{"type":"rate_limit_error","message":"too many requests"}}`)
			},
			wantErr: func(err error) bool {
				var he *llm.HTTPError
				return errors.As(err, &he) && he.StatusCode == http.StatusTooManyRequests
			},
		},
		{
			name:     "chat canceled mid-tool",
			protocol: llm.ProtocolOpenAIChat,
			handler: func(w http.ResponseWriter, r *http.Request, cancel context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"side_effect","arguments":"{\"ok\":true}"}}]}}]}`)
				cancel()
				<-r.Context().Done()
			},
			wantErr: func(err error) bool { return errors.Is(err, context.Canceled) },
		},
		{
			name:     "anthropic valid JSON missing terminal",
			protocol: llm.ProtocolAnthropic,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"ok\":true}"}}`)
				writeTestSSE(w, `{"type":"content_block_stop","index":0}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "anthropic missing content_block_stop",
			protocol: llm.ProtocolAnthropic,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"ok\":true}"}}`)
				writeTestSSE(w, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
				writeTestSSE(w, `{"type":"message_stop"}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "anthropic truncated tool args at max_tokens",
			protocol: llm.ProtocolAnthropic,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"ok\":"}}`)
				writeTestSSE(w, `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":9}}`)
				writeTestSSE(w, `{"type":"message_stop"}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "anthropic closed valid JSON tool call at max_tokens",
			protocol: llm.ProtocolAnthropic,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"ok\":true}"}}`)
				writeTestSSE(w, `{"type":"content_block_stop","index":0}`)
				writeTestSSE(w, `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":9}}`)
				writeTestSSE(w, `{"type":"message_stop"}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "anthropic multi-tool batch with malformed JSON",
			protocol: llm.ProtocolAnthropic,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"ok\":true}"}}`)
				writeTestSSE(w, `{"type":"content_block_stop","index":0}`)
				writeTestSSE(w, `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_2","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"ok\":"}}`)
				writeTestSSE(w, `{"type":"content_block_stop","index":1}`)
				writeTestSSE(w, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
				writeTestSSE(w, `{"type":"message_stop"}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "anthropic rate limit 429",
			protocol: llm.ProtocolAnthropic,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`)
			},
			wantErr: func(err error) bool {
				var he *llm.HTTPError
				return errors.As(err, &he) && he.StatusCode == http.StatusTooManyRequests
			},
		},
		{
			name:     "anthropic canceled mid-tool",
			protocol: llm.ProtocolAnthropic,
			handler: func(w http.ResponseWriter, r *http.Request, cancel context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"ok\":true}"}}`)
				cancel()
				<-r.Context().Done()
			},
			wantErr: func(err error) bool { return errors.Is(err, context.Canceled) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tc.handler(w, r, cancel)
			}))
			defer srv.Close()

			var executions atomic.Int32
			tool := callbackTool{
				name:   "side_effect",
				schema: `{"type":"object","properties":{"ok":{"type":"boolean"}}}`,
				fn: func(_ context.Context, _ json.RawMessage) (string, error) {
					executions.Add(1)
					return "executed", nil
				},
			}
			client := &llm.Client{
				Provider:    llm.Provider{Name: "test", Protocol: tc.protocol, BaseURL: srv.URL, APIKey: "k"},
				HTTPClient:  srv.Client(),
				IdleTimeout: 2 * time.Second,
			}
			res, err := Run(ctx, client, RunConfig{
				Model:                     "model",
				System:                    "sys",
				Tools:                     []Tool{tool},
				MaxTurns:                  3,
				MaxConsecutiveStreamDrops: 1,
			}, []llm.Part{{Kind: llm.PartText, Text: strings.Repeat("x", 10)}})
			if !tc.wantErr(err) {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Stats.Turns > 1 {
				t.Fatalf("abnormal stream progressed past turn 1: turns=%d", res.Stats.Turns)
			}
			if got := executions.Load(); got != 0 {
				t.Fatalf("abnormal stream executed tool %d times, want 0", got)
			}
		})
	}
}
