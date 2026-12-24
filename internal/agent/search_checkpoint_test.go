package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type stubSearchTool struct {
	name     string
	readOnly bool
}

func (s stubSearchTool) Name() string        { return s.name }
func (s stubSearchTool) Description() string { return "stub search tool" }
func (s stubSearchTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
}
func (s stubSearchTool) ReadOnly() bool { return s.readOnly }
func (s stubSearchTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	return "ok", nil
}

type searchCheckpointStreamer struct {
	mu       sync.Mutex
	requests []llm.Request
	turns    func(turn int, req llm.Request) ([]llm.Event, error)
}

func (r *searchCheckpointStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	r.mu.Lock()
	turn := len(r.requests) + 1
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	events, err := r.turns(turn, req)
	return func(yield func(llm.Event, error) bool) {
		if err != nil {
			yield(llm.Event{}, err)
			return
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func toolCallEvents(id, name, args string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: id, Name: name}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: args}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
}

func finalTextEvents(text string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventTextDelta, Text: text},
		{Kind: llm.EventDone, StopReason: "end_turn"},
	}
}

func countTextOccurrences(msgs []llm.Message, needle string) int {
	count := 0
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Kind == llm.PartText && strings.Contains(p.Text, needle) {
				count++
			}
		}
	}
	return count
}

func TestSearchCheckpointDisabledByDefault(t *testing.T) {
	streamer := &searchCheckpointStreamer{
		turns: func(turn int, req llm.Request) ([]llm.Event, error) {
			if turn <= 6 {
				return toolCallEvents(fmt.Sprintf("c%d", turn), "grep", `{"path":"a.go"}`), nil
			}
			return finalTextEvents(`{"findings":[]}`), nil
		},
	}
	res, err := Run(context.Background(), streamer, RunConfig{
		Model:    "fake",
		System:   "L0 system",
		Tools:    []Tool{stubSearchTool{name: "grep", readOnly: true}},
		MaxTurns: 12,
	}, []llm.Part{
		{Kind: llm.PartText, Text: "L1 repo", Cache: true},
		{Kind: llm.PartText, Text: "L2 diff", Cache: true},
		{Kind: llm.PartText, Text: "task"},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.SearchCheckpointFired {
		t.Fatal("search checkpoint must be disabled by default")
	}
	if n := countTextOccurrences(res.Messages, DefaultSearchCheckpointPrompt); n != 0 {
		t.Fatalf("expected 0 checkpoint prompts, got %d", n)
	}
}

func TestSearchCheckpointFiresOnceAtThresholdAndPreservesPrefix(t *testing.T) {
	initial := []llm.Part{
		{Kind: llm.PartText, Text: "L1 repo rules", Cache: true},
		{Kind: llm.PartText, Text: "L2 change diff", Cache: true},
		{Kind: llm.PartText, Text: "L3 task"},
	}
	streamer := &searchCheckpointStreamer{
		turns: func(turn int, req llm.Request) ([]llm.Event, error) {
			if turn <= 5 {
				return toolCallEvents(fmt.Sprintf("c%d", turn), "read_file", fmt.Sprintf(`{"path":"f%d.go"}`, turn)), nil
			}
			return finalTextEvents(`{"findings":[]}`), nil
		},
	}
	res, err := Run(context.Background(), streamer, RunConfig{
		Model:                 "fake",
		System:                "L0 system",
		Tools:                 []Tool{stubSearchTool{name: "read_file", readOnly: true}},
		MaxTurns:              12,
		SearchCheckpointAfter: 3,
	}, initial)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Stats.SearchCheckpointFired {
		t.Fatal("expected SearchCheckpointFired=true")
	}
	if len(streamer.requests) != 6 {
		t.Fatalf("expected 6 requests, got %d", len(streamer.requests))
	}
	// Requests 1..3 (before 3rd tool round finishes) must NOT contain the checkpoint.
	for i := 0; i < 3; i++ {
		if n := countTextOccurrences(streamer.requests[i].Messages, DefaultSearchCheckpointPrompt); n != 0 {
			t.Fatalf("request %d unexpectedly had checkpoint (%d)", i+1, n)
		}
	}
	// Requests 4..6 must contain the checkpoint exactly ONCE.
	for i := 3; i < 6; i++ {
		if n := countTextOccurrences(streamer.requests[i].Messages, DefaultSearchCheckpointPrompt); n != 1 {
			t.Fatalf("request %d expected 1 checkpoint, got %d", i+1, n)
		}
		// Initial L1/L2/L3 message must remain byte-identical.
		msg0 := streamer.requests[i].Messages[0]
		if len(msg0.Parts) != 3 || msg0.Parts[0].Text != "L1 repo rules" || msg0.Parts[1].Text != "L2 change diff" || msg0.Parts[2].Text != "L3 task" {
			t.Fatalf("request %d mutated initial L1-L3 message: %+v", i+1, msg0)
		}
		if streamer.requests[i].System != "L0 system" {
			t.Fatalf("request %d mutated L0 system prompt", i+1)
		}
	}
}

func TestSearchCheckpointIgnoresNonReadOnlyRounds(t *testing.T) {
	streamer := &searchCheckpointStreamer{
		turns: func(turn int, req llm.Request) ([]llm.Event, error) {
			switch turn {
			case 1, 2:
				return toolCallEvents(fmt.Sprintf("w%d", turn), "write_note", `{}`), nil
			case 3:
				return toolCallEvents("r1", "grep", `{}`), nil
			default:
				return finalTextEvents(`{"findings":[]}`), nil
			}
		},
	}
	res, err := Run(context.Background(), streamer, RunConfig{
		Model: "fake",
		Tools: []Tool{
			stubSearchTool{name: "write_note", readOnly: false},
			stubSearchTool{name: "grep", readOnly: true},
		},
		MaxTurns:              10,
		SearchCheckpointAfter: 2,
	}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.SearchCheckpointFired {
		t.Fatal("non-read-only tool rounds must not trigger search checkpoint")
	}
}

func TestSearchCheckpointResumePreservesState(t *testing.T) {
	var saved TurnCheckpoint
	firstStreamer := &searchCheckpointStreamer{
		turns: func(turn int, req llm.Request) ([]llm.Event, error) {
			if turn <= 2 {
				return toolCallEvents(fmt.Sprintf("c%d", turn), "grep", `{}`), nil
			}
			return nil, errors.New("simulated non-retryable interrupt")
		},
	}
	_, _ = Run(context.Background(), firstStreamer, RunConfig{
		Model:                 "fake",
		Tools:                 []Tool{stubSearchTool{name: "grep", readOnly: true}},
		MaxTurns:              10,
		SearchCheckpointAfter: 3,
		OnCheckpoint: func(cp TurnCheckpoint) {
			saved = cp
		},
	}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if saved.SearchCheckpointRounds != 2 || saved.SearchCheckpointFired {
		t.Fatalf("expected 2 saved rounds and unfired checkpoint, got rounds=%d fired=%v", saved.SearchCheckpointRounds, saved.SearchCheckpointFired)
	}

	// Resume at turn 3: one more read-only round should trigger the checkpoint once.
	secondStreamer := &searchCheckpointStreamer{
		turns: func(turn int, req llm.Request) ([]llm.Event, error) {
			if turn == 1 {
				return toolCallEvents("c3", "grep", `{}`), nil
			}
			if turn == 2 {
				return toolCallEvents("c4", "grep", `{}`), nil
			}
			return finalTextEvents(`{"findings":[]}`), nil
		},
	}
	res, err := Run(context.Background(), secondStreamer, RunConfig{
		Model:                 "fake",
		Tools:                 []Tool{stubSearchTool{name: "grep", readOnly: true}},
		MaxTurns:              10,
		SearchCheckpointAfter: 3,
		Resume:                &saved,
	}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("resumed Run failed: %v", err)
	}
	if !res.Stats.SearchCheckpointFired {
		t.Fatal("expected checkpoint to fire on resumed 3rd search round")
	}
	if n := countTextOccurrences(res.Messages, DefaultSearchCheckpointPrompt); n != 1 {
		t.Fatalf("expected exactly 1 checkpoint prompt after resume, got %d", n)
	}
}

func TestSearchCheckpointAnthropicWirePrefixAndRoleAlternation(t *testing.T) {
	writeSSE := func(w http.ResponseWriter, data string) {
		fmt.Fprintf(w, "data: %s\n\n", data)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}

	var mu sync.Mutex
	var payloads []map[string]any
	turn := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		turn++
		cur := turn
		payloads = append(payloads, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if cur <= 3 {
			writeSSE(w, `{"type":"message_start","usage":{"input_tokens":100}}`)
			writeSSE(w, fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call-%d","name":"grep"}}`, cur))
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.go\"}"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":0}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}`)
			writeSSE(w, `{"type":"message_stop"}`)
			return
		}
		writeSSE(w, `{"type":"message_start","usage":{"input_tokens":120}}`)
		writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"findings\":[]}"}}`)
		writeSSE(w, `{"type":"content_block_stop","index":0}`)
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}`)
		writeSSE(w, `{"type":"message_stop"}`)
	}))
	defer srv.Close()

	client := &llm.Client{
		Provider:    llm.Provider{Name: "test", Protocol: llm.ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"},
		IdleTimeout: 5 * time.Second,
	}
	res, err := Run(context.Background(), client, RunConfig{
		Model:                 "claude-sonnet-4",
		System:                "L0 review system prompt",
		Tools:                 []Tool{stubSearchTool{name: "grep", readOnly: true}},
		MaxTurns:              10,
		SearchCheckpointAfter: 2,
	}, []llm.Part{
		{Kind: llm.PartText, Text: "L1 repo rules", Cache: true},
		{Kind: llm.PartText, Text: "L2 diff body", Cache: true},
		{Kind: llm.PartText, Text: "L3 task"},
	})
	if err != nil {
		t.Fatalf("Anthropic Run failed: %v", err)
	}
	if !res.Stats.SearchCheckpointFired {
		t.Fatal("expected SearchCheckpointFired=true")
	}
	if len(payloads) != 4 {
		t.Fatalf("expected 4 Anthropic requests, got %d", len(payloads))
	}

	prefixHash := func(payload map[string]any) [sha256.Size]byte {
		msgs := payload["messages"].([]any)
		raw, err := json.Marshal(map[string]any{
			"system":   payload["system"],
			"tools":    payload["tools"],
			"messages": msgs[:1],
		})
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(raw)
	}
	// Compare Turn 2 (before checkpoint) and Turn 3 (right after checkpoint) wire prefix.
	if prefixHash(payloads[1]) != prefixHash(payloads[2]) {
		t.Fatal("L0-L2 wire prefix changed after search checkpoint fired")
	}

	// Verify strict Anthropic role alternation and <= 4 cache breakpoints on Turn 3 and Turn 4.
	for _, idx := range []int{2, 3} {
		msgs := payloads[idx]["messages"].([]any)
		for i := 1; i < len(msgs); i++ {
			prev := msgs[i-1].(map[string]any)["role"]
			curr := msgs[i].(map[string]any)["role"]
			if prev == curr {
				t.Fatalf("request %d violated Anthropic role alternation at index %d: %v -> %v", idx+1, i, prev, curr)
			}
		}
		bp := 0
		if sys, ok := payloads[idx]["system"].([]any); ok {
			for _, s := range sys {
				if _, has := s.(map[string]any)["cache_control"]; has {
					bp++
				}
			}
		}
		for _, m := range msgs {
			for _, b := range m.(map[string]any)["content"].([]any) {
				if _, has := b.(map[string]any)["cache_control"]; has {
					bp++
				}
			}
		}
		if bp > 4 {
			t.Fatalf("request %d exceeded 4 Anthropic cache breakpoints: got %d", idx+1, bp)
		}
	}
}

func TestSearchCheckpointCountsReadFilesBatchTool(t *testing.T) {
	// read_files intentionally does not return ReadOnly()=true for scheduler
	// concurrency, yet it is a read-only search tool and must count toward the threshold.
	streamer := &searchCheckpointStreamer{
		turns: func(turn int, req llm.Request) ([]llm.Event, error) {
			if turn <= 2 {
				return toolCallEvents(fmt.Sprintf("rf%d", turn), "read_files", `{}`), nil
			}
			return finalTextEvents(`{"findings":[]}`), nil
		},
	}
	res, err := Run(context.Background(), streamer, RunConfig{
		Model:                 "fake",
		Tools:                 []Tool{stubSearchTool{name: "read_files", readOnly: false}},
		MaxTurns:              8,
		SearchCheckpointAfter: 2,
	}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Stats.SearchCheckpointFired {
		t.Fatal("expected read_files rounds to trigger search checkpoint")
	}
	if n := countTextOccurrences(res.Messages, DefaultSearchCheckpointPrompt); n != 1 {
		t.Fatalf("expected 1 checkpoint prompt, got %d", n)
	}
}

type largeSearchTool struct{ out string }

func (l largeSearchTool) Name() string        { return "read_file" }
func (l largeSearchTool) Description() string { return "read file" }
func (l largeSearchTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
}
func (l largeSearchTool) ReadOnly() bool { return true }
func (l largeSearchTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	return l.out, nil
}

func TestSearchCheckpointSurvivesSameTurnAsyncCompaction(t *testing.T) {
	var mu sync.Mutex
	mainTurn := 0
	var mainReqs []llm.Request

	streamer := &searchCheckpointStreamer{
		turns: func(turn int, req llm.Request) ([]llm.Event, error) {
			if strings.Contains(req.System, "compaction assistant") {
				return []llm.Event{
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventTextDelta, Text: "### Completed\n- Inspected early files"},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			}
			mu.Lock()
			mainTurn++
			cur := mainTurn
			mainReqs = append(mainReqs, req)
			mu.Unlock()

			switch cur {
			case 1, 2:
				return append([]llm.Event{
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 300, Output: 10}},
				}, toolCallEvents(fmt.Sprintf("c%d", cur), "read_file", fmt.Sprintf(`{"path":"f%d.go"}`, cur))...), nil
			case 3:
				// Hit 65% (>= 60% soft threshold) on the exact turn SearchCheckpointAfter=3 fires!
				return append([]llm.Event{
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 650, Output: 10}},
				}, toolCallEvents("c3", "read_file", `{"path":"f3.go"}`)...), nil
			case 4:
				// Give background async compaction a moment to finish before turn 5 applies it.
				time.Sleep(50 * time.Millisecond)
				return append([]llm.Event{
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 500, Output: 10}},
				}, toolCallEvents("c4", "read_file", `{"path":"f4.go"}`)...), nil
			default:
				return finalTextEvents(`{"findings":[]}`), nil
			}
		},
	}

	res, err := Run(context.Background(), streamer, RunConfig{
		Model:                 "fake",
		System:                "L0 system",
		Tools:                 []Tool{largeSearchTool{out: strings.Repeat("source line for async compaction\n", 40)}},
		MaxTurns:              10,
		ContextWindow:         1000,
		SearchCheckpointAfter: 3,
	}, []llm.Part{
		{Kind: llm.PartText, Text: "L1 repo", Cache: true},
		{Kind: llm.PartText, Text: "L2 diff", Cache: true},
		{Kind: llm.PartText, Text: "L3 task"},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Stats.SearchCheckpointFired {
		t.Fatal("expected SearchCheckpointFired=true")
	}
	if res.Stats.Compactions < 1 {
		t.Fatalf("expected async compaction to apply, got Compactions=%d", res.Stats.Compactions)
	}
	if n := countTextOccurrences(res.Messages, DefaultSearchCheckpointPrompt); n != 1 {
		t.Fatalf("search checkpoint nudge was dropped by async compaction merge (count=%d)", n)
	}
}

func TestLimitReminderUsesPostCompactionTokens(t *testing.T) {
	// Sync compaction on turn 3 consumes 200 extra tokens, pushing cumulative
	// usage from 850 (85% of MaxTokens=1000) to 1050 (>= 90%), so the limit
	// reminder must fire after compaction instead of being missed using pre-compaction usage.
	var mu sync.Mutex
	mainTurn := 0
	streamer := &searchCheckpointStreamer{
		turns: func(turn int, req llm.Request) ([]llm.Event, error) {
			if strings.Contains(req.System, "compaction assistant") {
				return []llm.Event{
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 150, Output: 50}},
					{Kind: llm.EventTextDelta, Text: "### Completed\n- Compacted"},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			}
			mu.Lock()
			mainTurn++
			cur := mainTurn
			mu.Unlock()
			switch cur {
			case 1, 2:
				return append([]llm.Event{
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 80, Output: 20}},
				}, toolCallEvents(fmt.Sprintf("c%d", cur), "read_file", fmt.Sprintf(`{"path":"f%d.go"}`, cur))...), nil
			case 3:
				// Cumulative before compaction = 100+100+850 = 1050 (< 0.9*1200 = 1080).
				// Prompt tokens = 820 >= 80% of ContextWindow=1000 triggers sync compaction (+200 tokens -> 1250 >= 1080).
				return append([]llm.Event{
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 820, Output: 30}},
				}, toolCallEvents("c3", "read_file", `{"path":"f3.go"}`)...), nil
			default:
				return finalTextEvents(`{"findings":[]}`), nil
			}
		},
	}
	res, err := Run(context.Background(), streamer, RunConfig{
		Model:         "fake",
		System:        "L0 system",
		Tools:         []Tool{largeSearchTool{out: strings.Repeat("source line for token budget test\n", 40)}},
		MaxTurns:      10,
		MaxTokens:     1200,
		ContextWindow: 1000,
	}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonTokens {
		t.Fatalf("expected post-compaction token limit reminder (StopReasonTokens), got fired=%v reason=%q", res.Stats.LimitReminderFired, res.Stats.StopReason)
	}
}
