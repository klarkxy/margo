package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

const flashModel = "remote-magpie/group/deepseek-v4.1-flash"

func TestFlashChatAgentOutputBudget(t *testing.T) {
	// Exercise the real Chat encoder and SSE parser, including a billed
	// failure before any answer. The replay must still be able to use tools.
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = old })
	type request struct {
		Model      string
		Limit      int    `json:"max_tokens"`
		OtherLimit *int   `json:"max_completion_tokens"`
		Effort     string `json:"reasoning_effort"`
		Tools      []json.RawMessage
		Session    string
		Thinking   json.RawMessage `json:"thinking"`
		Messages   []json.RawMessage
		Choice     string `json:"tool_choice"`
	}
	var mu sync.Mutex
	var requests []request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		req.Session = r.Header.Get("session_id")
		requests = append(requests, req)
		w.Header().Set("Content-Type", "text/event-stream")
		switch len(requests) {
		case 1:
			fmt.Fprint(w, `data: {"error":{"type":"api_error","message":"an empty reply - cut at its length, the whole output spent on reasoning"},"usage":{"completion_tokens":2048,"completion_tokens_details":{"reasoning_tokens":2048}}}`+"\n\n")
		case 2:
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"noop","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":170000,"completion_tokens":8}}`+"\n\ndata: [DONE]\n\n")
		default:
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}],"usage":{"completion_tokens":2}}`+"\n\ndata: [DONE]\n\n")
		}
	}))
	defer server.Close()
	client := &llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat, BaseURL: server.URL}, HTTPClient: server.Client()}
	cfg := RunConfig{Model: flashModel, ContextWindow: 1 << 19, Effort: "low", System: "system", SessionID: "cache-id", Tools: []Tool{dummyTool{}}}
	res, err := Run(t.Context(), client, cfg, []llm.Part{{Text: "task"}})
	if err != nil || res.Text != "done" || res.Stats.ToolCalls["noop"] != 1 || res.Stats.FormatRetries != 0 || res.Stats.Turns != 2 ||
		res.Usage != (llm.Usage{UncachedInput: 170000, Output: 2058, Reasoning: 2048}) {
		t.Fatalf("stats=%+v usage=%+v err=%v", res.Stats, res.Usage, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 || len(requests[0].Messages) != 2 || len(requests[1].Messages) != 2 || len(requests[2].Messages) != 4 ||
		!reflect.DeepEqual(requests[0].Messages[0], requests[1].Messages[0]) {
		t.Fatal("unexpected request count or changed system message")
	}
	for i, req := range requests {
		if req.Session != "cache-id" || len(req.Tools) != 1 || !reflect.DeepEqual(req.Tools, requests[0].Tools) || req.Thinking != nil {
			t.Errorf("request %d changed session, tools or provider settings", i)
		}
		if strings.Contains(string(req.Messages[1]), "Output limit reached") != (i == 1) {
			t.Errorf("expected compact instruction only on the actual stream replay, request %d", i)
		}
		if req.Limit != maxOutputTokenReserve || req.OtherLimit != nil || req.Model != flashModel || req.Choice != "" || req.Effort != "low" {
			t.Errorf("request %d: limit=%d other=%v model=%s choice=%q effort=%q", i, req.Limit, req.OtherLimit, req.Model, req.Choice, req.Effort)
		}
	}
	if !reflect.DeepEqual(requests[0].Messages, requests[2].Messages[:2]) || len(res.Messages) != 4 {
		t.Fatal("replay leaked into later turns")
	}
}

type flashStreamer struct{ *fakeStreamer }

func (flashStreamer) NeedsBoundedOutput(model string) bool {
	return (&llm.Client{}).NeedsBoundedOutput(model)
}

func TestFlashLengthRetryKeepsEvidenceAndRejectsDrafts(t *testing.T) {
	for _, structured := range []bool{false, true} {
		t.Run(fmt.Sprint(structured), func(t *testing.T) {
			truncated := []llm.Event{
				{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{TextDelta: "discarded reasoning"}},
				{Kind: llm.EventTextDelta, Text: `{"draft":true}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 160000, Output: 2048, Reasoning: 1500}},
				{Kind: llm.EventDone, StopReason: "length"},
			}
			s := flashStreamer{&fakeStreamer{responses: [][]llm.Event{
				toolEvents("read_file", `{"path":"x"}`), truncated, truncated, textEvents(`{"ok":true}`, "stop"),
			}}}
			cfg := runCfg()
			cfg.Model, cfg.Effort, cfg.ContextWindow = flashModel, "low", 1<<19
			var cp TurnCheckpoint
			cfg.OnCheckpoint = func(c TurnCheckpoint) { cp = c }
			validated := 0
			if structured {
				cfg.Finish = func(text string) (json.RawMessage, error) {
					validated++
					if text != `{"ok":true}` {
						t.Fatal("validated truncated content")
					}
					return json.RawMessage(text), nil
				}
			}
			res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "repo", Cache: true}, {Text: "diff", Cache: true}, {Text: "task"}})
			if err != nil || res.Text != `{"ok":true}` || res.Stats.FormatRetries != 2 || res.Usage.Output != 4100 ||
				res.Stats.ToolCalls["read_file"] != 1 || len(s.requests) != 4 || structured && validated != 1 {
				t.Fatalf("stats=%+v usage=%+v validated=%d err=%v", res.Stats, res.Usage, validated, err)
			}
			if cp.FormatRetries != 2 || cp.PriorUsage.Output != 4098 || !reflect.DeepEqual(cp.Messages, s.requests[3].Messages) {
				t.Fatal("repair checkpoint did not preserve usage and history")
			}
			for _, req := range s.requests[2:] {
				if req.ToolChoice != llm.ToolChoiceNone || req.Effort != "low" || !reflect.DeepEqual(req.Messages[:3], s.requests[1].Messages) {
					t.Fatal("repair changed prefix, evidence, effort or tool policy")
				}
				for _, msg := range req.Messages[3:] {
					for _, part := range msg.Parts {
						if part.Reasoning != nil || strings.Contains(part.Text, `"draft"`) {
							t.Fatal("replayed the incomplete draft")
						}
					}
				}
			}
			first, second := lastUserText(t, s.requests[2]), lastUserText(t, s.requests[3])
			if !strings.Contains(first, "Output limit reached") || strings.Contains(second, "Output limit reached") ||
				strings.Contains(first, "complete JSON") != structured || !cp.FlashRecoveryUsed {
				t.Fatal("length repair was missing, repeated or requested the wrong format")
			}
		})
	}
}

func TestFlashOutputLimitScope(t *testing.T) {
	for _, tc := range []struct {
		protocol, model string
		want            int
	}{
		{"", "deepseek-v4.1-flash", maxOutputTokenReserve},
		{llm.ProtocolOpenAIChat, flashModel, maxOutputTokenReserve},
		{llm.ProtocolOpenAIChat, "deepseek-v4.1-flash/other", 0},
		{llm.ProtocolOpenAIChat, "deepseek-v4.1-flash-preview", 0},
		{llm.ProtocolOpenAIChat, "deepseek-v4.1-pro", 0},
		{llm.ProtocolOpenAIResponses, flashModel, 0},
		{llm.ProtocolAnthropic, flashModel, 0},
	} {
		client := &llm.Client{Provider: llm.Provider{Protocol: tc.protocol}}
		if got := defaultOutputLimit(client, 0, tc.model); got != tc.want {
			t.Errorf("%s %s: limit = %d, want %d", tc.protocol, tc.model, got, tc.want)
		}
	}
	for _, win := range []int{600, 32000, 64000, 128000, 1 << 19, 1 << 20} {
		got := defaultOutputLimit(&llm.Client{}, win, flashModel)
		if got <= 0 || got > maxOutputTokenReserve || got+maxInputBudget(win) >= win {
			t.Errorf("window=%d input=%d limit=%d", win, maxInputBudget(win), got)
		}
	}
}

func TestFlashRepairRespectsResumeAndLimits(t *testing.T) {
	truncated := textEvents("partial", "length")
	s := flashStreamer{&fakeStreamer{responses: [][]llm.Event{truncated}}}
	cfg := RunConfig{Model: flashModel, Effort: "high", MaxTurns: 5, MaxTokens: 100}
	var cp TurnCheckpoint
	cfg.OnCheckpoint = func(c TurnCheckpoint) { cp = c }
	res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "task"}})
	if err == nil || !strings.Contains(err.Error(), "cut off") || res.Text != "" || res.Raw != nil ||
		len(s.requests) != 3 || s.requests[0].MaxTokens != 100 || s.requests[1].MaxTokens != 88 || s.requests[2].MaxTokens != 76 {
		t.Fatalf("retries=%d usage=%+v err=%v", len(s.requests), res.Usage, err)
	}
	// The final invalid answer was billed too, but is not a completed turn.
	if cp.PriorUsage != res.Usage || cp.PriorBudgetOutput() != 6 || cp.CompletedTurns != 2 || !reflect.DeepEqual(cp.Messages, s.requests[2].Messages) {
		t.Fatalf("terminal validation changed the committed transcript or lost charges: %+v", cp)
	}
	cfg.Resume = &cp
	cfg.OnCheckpoint = nil
	s.requests = nil
	res, err = Run(t.Context(), s, cfg, nil)
	if err == nil || len(s.requests) != 1 || s.requests[0].MaxTokens != 64 || res.Stats.FormatRetries != 2 || res.Usage.Total() != 12 {
		t.Fatalf("resume reset the retry or token budget: requests=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
	}
	s.requests = nil
	cfg.MaxTokens = cp.PriorUsage.Total()
	res, err = Run(t.Context(), s, cfg, nil)
	if err == nil || res.Stats.StopReason != StopReasonTokens || len(s.requests) != 0 {
		t.Fatalf("exhausted resume: requests=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
	}
	// A hard reminder already in the checkpoint permits the existing
	// grace turn, but cannot restore the much larger provider default.
	cp.LimitReminderActive = true
	cfg.Effort = "none"
	s.responses = [][]llm.Event{textEvents("done", "stop")}
	res, err = Run(t.Context(), s, cfg, nil)
	if err != nil || len(s.requests) != 1 || s.requests[0].MaxTokens > cfg.MaxTokens || s.requests[0].MaxTokens <= 0 ||
		s.requests[0].Effort != "none" || s.requests[0].ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("grace turn: requests=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
	}
	s.requests = nil
	cfg.MaxTokens, cfg.Effort = 0, "high"
	cp.ContextFuseActive = true
	res, err = Run(t.Context(), s, cfg, nil)
	if err != nil || res.Text != "done" || len(s.requests) != 1 || s.requests[0].MaxTokens != wrapUpMaxTokens(cfg.ContextWindow) ||
		s.requests[0].Effort != "low" || s.requests[0].ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("context wrap-up: requests=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
	}
}
