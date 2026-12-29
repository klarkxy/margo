package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
		var mu sync.Mutex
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
			mu.Lock()
			secondReq = body
			mu.Unlock()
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
		mu.Lock()
		gotSecond := secondReq
		mu.Unlock()
		msgs := gotSecond["messages"].([]any)
		assistant := msgs[2].(map[string]any)
		if assistant["reasoning_content"] != "check both files" {
			t.Fatalf("turn 2 did not round-trip DeepSeek reasoning_content: %#v", assistant)
		}
	})

	t.Run("anthropic multi-turn tools with thinking signature, redacted_thinking and cache usage", func(t *testing.T) {
		var reqCount atomic.Int32
		var mu sync.Mutex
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
			mu.Lock()
			secondReq = body
			mu.Unlock()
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
		mu.Lock()
		gotSecond := secondReq
		mu.Unlock()
		msgs := gotSecond["messages"].([]any)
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

	t.Run("openai responses multi-turn interleaved tools with stateless encrypted_content, phase, restart recovery, and usage", func(t *testing.T) {
		var reqCount atomic.Int32
		var mu sync.Mutex
		var bodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode req %d: %v", n, err)
			}
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				// Reasoning arrives only in response.completed with no summary; commentary phase arrives in output_item.done;
				// two tools interleave across output_index 2 and 3.
				writeTestSSE(w, `{"type":"response.output_text.delta","output_index":1,"item_id":"msg_1","delta":"checking both"}`)
				writeTestSSE(w, `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","phase":"commentary","content":[{"type":"output_text","text":"checking both"}]}}`)
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"lookup"}}`)
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":3,"item":{"id":"fc_b","type":"function_call","call_id":"call_b","name":"lookup"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.delta","output_index":3,"item_id":"fc_b","delta":"{\"key\":\"b\"}"}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_a","delta":"{\"key\":"}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_a","delta":"\"a\"}"}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.done","output_index":2,"item_id":"fc_a","arguments":"{\"key\":\"a\"}"}`)
				writeTestSSE(w, `{"type":"response.output_item.done","output_index":3,"item":{"id":"fc_b","type":"function_call","arguments":"{\"key\":\"b\"}"}}`)
				writeTestSSE(w, `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"id":"rs_1","type":"reasoning","encrypted_content":"enc_turn1"},{"id":"msg_1","type":"message","phase":"commentary","content":[{"type":"output_text","text":"checking both"}]},{"id":"fc_a","type":"function_call","call_id":"call_a","name":"lookup","arguments":"{\"key\":\"a\"}"},{"id":"fc_b","type":"function_call","call_id":"call_b","name":"lookup","arguments":"{\"key\":\"b\"}"}],"usage":{"input_tokens":300,"input_tokens_details":{"cached_tokens":200},"output_tokens":40,"output_tokens_details":{"reasoning_tokens":15}}}}`)
				writeTestSSE(w, `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":300,"input_tokens_details":{"cached_tokens":200},"output_tokens":40,"output_tokens_details":{"reasoning_tokens":15}}}}`)
				return
			}
			writeTestSSE(w, `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_2","type":"reasoning","encrypted_content":"enc_turn2"}}`)
			writeTestSSE(w, `{"type":"response.output_text.delta","output_index":1,"item_id":"msg_2","delta":"final responses answer"}`)
			writeTestSSE(w, `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","phase":"final_answer","content":[{"type":"output_text","text":"final responses answer"}]}}`)
			writeTestSSE(w, `{"type":"response.completed","response":{"id":"resp_2","status":"completed","usage":{"input_tokens":400,"input_tokens_details":{"cached_tokens":320},"output_tokens":25,"output_tokens_details":{"reasoning_tokens":6}}}}`)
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
			Provider:    llm.Provider{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"},
			HTTPClient:  srv.Client(),
			IdleTimeout: 5 * time.Second,
		}
		res, err := Run(t.Context(), client, RunConfig{
			Model:        "codex/gpt-6.3-astra",
			System:       "system L0",
			Effort:       "medium",
			Tools:        []Tool{lookup},
			MaxTurns:     5,
			OnCheckpoint: func(cp TurnCheckpoint) { saved = cp },
		}, []llm.Part{{Kind: llm.PartText, Text: "L1"}, {Kind: llm.PartText, Text: "L2", Cache: true}, {Kind: llm.PartText, Text: "L3"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Text != "final responses answer" || toolRuns.Load() != 2 || seenKeys["a"] != 1 || seenKeys["b"] != 1 {
			t.Fatalf("text=%q runs=%d keys=%v", res.Text, toolRuns.Load(), seenKeys)
		}
		wantUsage := llm.Usage{UncachedInput: 180, CacheRead: 520, Output: 65, Reasoning: 21}
		if res.Usage != wantUsage {
			t.Fatalf("usage = %+v, want %+v", res.Usage, wantUsage)
		}
		if saved.CompletedTurns != 1 {
			t.Fatalf("checkpoint completed turns = %d, want 1", saved.CompletedTurns)
		}
		mu.Lock()
		gotBodies := append([]map[string]any(nil), bodies...)
		mu.Unlock()
		if len(gotBodies) != 2 {
			t.Fatalf("captured %d requests, want 2", len(gotBodies))
		}
		turn2 := gotBodies[1]
		if turn2["store"] != false {
			t.Fatalf("turn 2 store = %#v, want false", turn2["store"])
		}
		input := turn2["input"].([]any)
		// Astra split: input[0]=(L1,L2), input[1]=(L3), input[2]=reasoning(rs_1), input[3]=commentary msg, input[4..5]=function_calls, input[6..7]=function_call_outputs
		var foundReasIdx, foundFCIdx, foundMsgIdx int
		foundReasIdx, foundFCIdx, foundMsgIdx = -1, -1, -1
		for i, item := range input {
			m := item.(map[string]any)
			if m["type"] == "reasoning" && m["id"] == "rs_1" && m["encrypted_content"] == "enc_turn1" {
				foundReasIdx = i
			}
			if m["type"] == "function_call" && foundFCIdx == -1 {
				foundFCIdx = i
			}
			if m["role"] == "assistant" && m["phase"] == "commentary" {
				foundMsgIdx = i
			}
		}
		if foundReasIdx < 0 || foundMsgIdx < 0 || foundFCIdx < 0 || foundReasIdx >= foundMsgIdx || foundMsgIdx >= foundFCIdx {
			t.Fatalf("turn 2 input missing ordered reasoning -> commentary -> tools (reas=%d msg=%d fc=%d): %#v", foundReasIdx, foundMsgIdx, foundFCIdx, input)
		}

		// Verify checkpoint JSON restart recovery + cross-model isolation.
		cpBytes, err := json.Marshal(saved)
		if err != nil {
			t.Fatalf("marshal checkpoint: %v", err)
		}
		var restored TurnCheckpoint
		if err := json.Unmarshal(cpBytes, &restored); err != nil {
			t.Fatalf("unmarshal checkpoint: %v", err)
		}
		var resumeMu sync.Mutex
		var resumeBodies []map[string]any
		resumeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode resume req: %v", err)
			}
			resumeMu.Lock()
			resumeBodies = append(resumeBodies, body)
			resumeMu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			writeTestSSE(w, `{"type":"response.output_text.delta","delta":"resumed"}`)
			writeTestSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer resumeSrv.Close()
		resumeClient := &llm.Client{
			Provider:    llm.Provider{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: resumeSrv.URL, APIKey: "k"},
			HTTPClient:  resumeSrv.Client(),
			IdleTimeout: 5 * time.Second,
		}
		// Same model resumes with inline encrypted_content preserved.
		for _, err := range resumeClient.Stream(t.Context(), llm.Request{Model: "codex/gpt-6.3-astra", System: "system L0", Messages: restored.Messages}) {
			if err != nil {
				t.Fatalf("same-model resume stream failed: %v", err)
			}
		}
		// Switched model drops incompatible encrypted_content.
		for _, err := range resumeClient.Stream(t.Context(), llm.Request{Model: "o3", System: "system L0", Messages: restored.Messages}) {
			if err != nil {
				t.Fatalf("cross-model resume stream failed: %v", err)
			}
		}
		hasEncrypted := func(body map[string]any) bool {
			for _, item := range body["input"].([]any) {
				if m, ok := item.(map[string]any); ok && m["type"] == "reasoning" && m["encrypted_content"] == "enc_turn1" {
					return true
				}
			}
			return false
		}
		resumeMu.Lock()
		gotResumeBodies := append([]map[string]any(nil), resumeBodies...)
		resumeMu.Unlock()
		if !hasEncrypted(gotResumeBodies[0]) {
			t.Fatalf("same-model checkpoint recovery dropped encrypted_content: %#v", gotResumeBodies[0]["input"])
		}
		if hasEncrypted(gotResumeBodies[1]) {
			t.Fatalf("cross-model switch leaked incompatible encrypted_content: %#v", gotResumeBodies[1]["input"])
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
		{
			name:     "responses valid JSON missing terminal",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"ok\":true}"}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "responses truncated tool args at incomplete",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"{\"ok\":"}`)
				writeTestSSE(w, `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":20,"output_tokens":5}}}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "responses valid JSON tool call at incomplete",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"ok\":true}"}`)
				writeTestSSE(w, `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "responses completed with incomplete status and valid JSON tool call",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"ok\":true}"}`)
				writeTestSSE(w, `{"type":"response.completed","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "responses function_call item status incomplete",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect","status":"incomplete","arguments":"{\"ok\":true}"}}`)
				writeTestSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "responses cancelled mid-tool",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"ok\":true}"}`)
				writeTestSSE(w, `{"type":"response.cancelled","response":{"status":"cancelled"}}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "responses truncated tool args at completed",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"{\"ok\":"}`)
				writeTestSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
			},
			wantErr: wantTruncatedDrop,
		},
		{
			name:     "responses failed mid-tool",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"ok\":true}"}`)
				writeTestSSE(w, `{"type":"response.failed","response":{"error":{"type":"invalid_request_error","code":"invalid_request_error","message":"failed"}}}`)
			},
			wantErr: func(err error) bool {
				var se *llm.StreamError
				return errors.As(err, &se)
			},
		},
		{
			name:     "responses mismatched tool item",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, _ context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_other","delta":"{\"ok\":true}"}`)
				writeTestSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
			},
			wantErr: func(err error) bool {
				var pe *llm.StreamProtocolError
				return errors.As(err, &pe)
			},
		},
		{
			name:     "responses rate limit 429",
			protocol: llm.ProtocolOpenAIResponses,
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
			name:     "responses canceled mid-tool",
			protocol: llm.ProtocolOpenAIResponses,
			handler: func(w http.ResponseWriter, r *http.Request, cancel context.CancelFunc) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeTestSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"side_effect"}}`)
				writeTestSSE(w, `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"ok\":true}"}`)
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
