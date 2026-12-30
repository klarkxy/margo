package llm

import (
	"bytes"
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
	"time"

	"charm.land/fantasy"
)

func TestOpenAIResponsesRequestAndStream(t *testing.T) {
	var mu sync.Mutex
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Error(err)
		}
		mu.Lock()
		body = reqBody
		mu.Unlock()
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
	mu.Lock()
	gotBody := body
	mu.Unlock()
	if gotBody["store"] != false {
		t.Fatalf("store was not false: %#v", gotBody)
	}
	include := gotBody["include"].([]any)
	if len(include) != 1 || include[0] != "reasoning.encrypted_content" {
		t.Fatalf("bad include: %#v", include)
	}
	if gotBody["prompt_cache_key"] != PromptCacheKey("system", "repo context") {
		t.Fatalf("bad prompt cache key: %#v", gotBody["prompt_cache_key"])
	}
	if gotBody["reasoning"].(map[string]any)["effort"] != "medium" {
		t.Fatalf("missing responses reasoning effort: %#v", gotBody)
	}
	input := gotBody["input"].([]any)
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
	collectTurn := func(t *testing.T, client *Client, req Request) Message {
		t.Helper()
		msg := Message{Role: "assistant"}
		textByMsgID := map[string]int{}
		textByIdx := map[int]int{}
		namedTextParts := map[int]struct{}{}
		tools := map[int]*ToolUse{}
		reasoning := map[int]*ReasoningBlock{}
		for _, ev := range collectEvents(t, client, req) {
			switch ev.Kind {
			case EventTextDelta:
				applyMeta := func(partIdx int) {
					p := &msg.Parts[partIdx]
					if ev.Phase != "" && p.Phase == "" {
						p.Phase = ev.Phase
					}
					if ev.PhaseModel != "" && p.PhaseModel == "" {
						p.PhaseModel = ev.PhaseModel
					}
					if ev.PhaseProto != "" && p.PhaseProto == "" {
						p.PhaseProto = ev.PhaseProto
					}
					if ev.HasIndex && !p.HasIndex {
						p.Index = ev.Index
						p.HasIndex = true
						textByIdx[ev.Index] = partIdx
					} else if ev.Index > 0 && p.Index == 0 {
						p.Index = ev.Index
						p.HasIndex = true
						textByIdx[ev.Index] = partIdx
					}
				}
				if ev.Text == "" {
					if ev.Phase != "" || ev.HasIndex || ev.Index > 0 {
						target := -1
						if ev.MessageID != "" {
							if idx, ok := textByMsgID[ev.MessageID]; ok {
								target = idx
							}
						}
						if target < 0 && ev.HasIndex {
							if idx, ok := textByIdx[ev.Index]; ok {
								if _, named := namedTextParts[idx]; ev.MessageID == "" || !named {
									target = idx
								}
							}
						}
						if target < 0 {
							for i := len(msg.Parts) - 1; i >= 0; i-- {
								if msg.Parts[i].Kind == PartText {
									if _, named := namedTextParts[i]; ev.MessageID == "" || !named {
										target = i
										break
									}
								}
							}
						}
						if target >= 0 {
							if ev.MessageID != "" {
								if _, named := namedTextParts[target]; !named {
									textByMsgID[ev.MessageID] = target
									namedTextParts[target] = struct{}{}
								}
							}
							applyMeta(target)
						}
					}
					continue
				}
				target := -1
				if ev.MessageID != "" {
					if idx, ok := textByMsgID[ev.MessageID]; ok {
						target = idx
					} else if ev.HasIndex {
						if idx, ok := textByIdx[ev.Index]; ok {
							if _, named := namedTextParts[idx]; !named {
								target = idx
								textByMsgID[ev.MessageID] = idx
								namedTextParts[idx] = struct{}{}
							}
						}
					}
				} else if len(msg.Parts) > 0 && msg.Parts[len(msg.Parts)-1].Kind == PartText {
					last := &msg.Parts[len(msg.Parts)-1]
					if (!ev.HasIndex || !last.HasIndex || last.Index == ev.Index) && (ev.Phase == "" || last.Phase == "" || last.Phase == ev.Phase) {
						target = len(msg.Parts) - 1
					}
				}
				if target < 0 {
					target = len(msg.Parts)
					msg.Parts = append(msg.Parts, Part{
						Kind:       PartText,
						Index:      ev.Index,
						HasIndex:   ev.HasIndex || ev.Index > 0,
						Phase:      ev.Phase,
						PhaseModel: ev.PhaseModel,
						PhaseProto: ev.PhaseProto,
					})
					if ev.MessageID != "" {
						textByMsgID[ev.MessageID] = target
						namedTextParts[target] = struct{}{}
					}
					if ev.HasIndex || ev.Index > 0 {
						textByIdx[ev.Index] = target
					}
				} else {
					applyMeta(target)
				}
				msg.Parts[target].Text += ev.Text
			case EventReasoningDelta:
				r := ev.Reasoning
				if r == nil {
					continue
				}
				blk := reasoning[r.Index]
				if blk == nil {
					blk = &ReasoningBlock{Index: r.Index, Protocol: r.Protocol, Model: r.Model}
					reasoning[r.Index] = blk
					msg.Parts = append(msg.Parts, Part{Kind: PartReasoning, Reasoning: blk})
				}
				if r.Model != "" && blk.Model == "" {
					blk.Model = r.Model
				}
				if r.TextDelta != "" {
					blk.Text += r.TextDelta
				}
				if r.EncryptedContent != "" {
					blk.EncryptedContent = r.EncryptedContent
				}
				if len(r.Raw) > 0 {
					blk.Raw = append(json.RawMessage(nil), r.Raw...)
				}
			case EventToolCallStart:
				call := &ToolUse{Index: ev.ToolCall.Index, ID: ev.ToolCall.ID, Name: ev.ToolCall.Name}
				tools[call.Index] = call
				msg.Parts = append(msg.Parts, Part{Kind: PartToolUse, ToolUse: call})
			case EventToolCallArgsDelta:
				if call := tools[ev.ToolCall.Index]; call != nil {
					call.Args = append(call.Args, ev.ToolCall.Args...)
				}
			case EventToolCallEnd:
				if call := tools[ev.ToolCall.Index]; call != nil && ev.ToolCall.Args != "" {
					call.Args = json.RawMessage(ev.ToolCall.Args)
				}
				delete(tools, ev.ToolCall.Index)
			}
		}
		return msg
	}

	t.Run("output_item.done encrypted_content only without summary and empty text on custom model", func(t *testing.T) {
		var turn atomic.Int32
		var mu sync.Mutex
		var bodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if turn.Add(1) == 1 {
				// Reasoning arrives ONLY in output_item.done with no summary and empty message text.
				writeSSE(w, `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_done","type":"reasoning","encrypted_content":"enc_done_only"}}`)
				writeSSE(w, `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_empty","type":"message","content":[{"type":"output_text","text":""}]}}`)
				writeSSE(w, `{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`)
				writeSSE(w, `{"type":"response.function_call_arguments.done","output_index":2,"item_id":"fc_1","arguments":"{\"path\":\"a.go\"}"}`)
				writeSSE(w, `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":100,"output_tokens":10}}}`)
				return
			}
			writeSSE(w, `{"type":"response.output_text.delta","item_id":"msg_2","delta":"ok"}`)
			writeSSE(w, `{"type":"response.completed","response":{"id":"resp_2","status":"completed"}}`)
		}))
		defer srv.Close()

		c := &Client{Provider: Provider{Name: "gateway", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		baseReq := Request{
			Model:    "vendor/gpt-6.3-astra",
			System:   "sys",
			Effort:   "high",
			Messages: []Message{TextMessage("user", "inspect")},
			Tools:    []ToolDef{{Name: "read_file", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}},
		}
		assistant := collectTurn(t, c, baseReq)

		turn2Req := baseReq
		turn2Req.Messages = []Message{
			TextMessage("user", "inspect"),
			assistant,
			{Role: "user", Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "call_1", Content: "file body"}}}},
		}
		collectTurn(t, c, turn2Req)

		mu.Lock()
		gotBodies := append([]map[string]any(nil), bodies...)
		mu.Unlock()
		if len(gotBodies) != 2 {
			t.Fatalf("captured %d requests, want 2", len(gotBodies))
		}
		for i, b := range gotBodies {
			if b["store"] != false {
				t.Fatalf("turn %d store = %#v, want false", i+1, b["store"])
			}
			if rObj, ok := b["reasoning"].(map[string]any); !ok || rObj["effort"] != "high" {
				t.Fatalf("turn %d reasoning = %#v, want effort=high", i+1, b["reasoning"])
			}
			inc, _ := b["include"].([]any)
			if len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
				t.Fatalf("turn %d include = %#v", i+1, inc)
			}
		}
		input := gotBodies[1]["input"].([]any)
		if len(input) != 4 {
			t.Fatalf("turn 2 input len = %d, want 4 (user, reasoning, function_call, function_call_output): %#v", len(input), input)
		}
		reas := input[1].(map[string]any)
		if reas["type"] != "reasoning" || reas["id"] != "rs_done" || reas["encrypted_content"] != "enc_done_only" {
			t.Fatalf("turn 2 inline reasoning item = %#v", reas)
		}
		if summary, ok := reas["summary"].([]any); !ok || len(summary) != 0 {
			t.Fatalf("turn 2 empty reasoning summary = %#v, want []", reas["summary"])
		}
		fc := input[2].(map[string]any)
		if fc["type"] != "function_call" || fc["call_id"] != "call_1" {
			t.Fatalf("turn 2 function_call = %#v", fc)
		}
		fco := input[3].(map[string]any)
		if fco["type"] != "function_call_output" || fco["call_id"] != "call_1" || fco["output"] != "file body" {
			t.Fatalf("turn 2 function_call_output = %#v", fco)
		}
	})

	t.Run("response.completed encrypted_content only without summary restores output_index order", func(t *testing.T) {
		var turn atomic.Int32
		var mu sync.Mutex
		var turn2Body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if turn.Add(1) == 1 {
				// Tool call streams at output_index 1; reasoning only appears in response.completed output[0].
				writeSSE(w, `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`)
				writeSSE(w, `{"type":"response.function_call_arguments.done","output_index":1,"item_id":"fc_1","arguments":"{\"path\":\"b.go\"}"}`)
				writeSSE(w, `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"id":"rs_comp","type":"reasoning","encrypted_content":"enc_completed_only"},{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"b.go\"}"}],"usage":{"input_tokens":50,"output_tokens":5}}}`)
				return
			}
			mu.Lock()
			turn2Body = body
			mu.Unlock()
			writeSSE(w, `{"type":"response.output_text.delta","delta":"done"}`)
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer srv.Close()

		c := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		req := Request{
			Model:    "gpt-5.4",
			System:   "sys",
			Effort:   "medium",
			Messages: []Message{TextMessage("user", "go")},
			Tools:    []ToolDef{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}},
		}
		assistant := collectTurn(t, c, req)
		req.Messages = []Message{
			TextMessage("user", "go"),
			assistant,
			{Role: "user", Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "call_1", Content: "ok"}}}},
		}
		collectTurn(t, c, req)

		mu.Lock()
		gotTurn2 := turn2Body
		mu.Unlock()
		if gotTurn2["store"] != false {
			t.Fatalf("turn 2 store = %#v, want false", gotTurn2["store"])
		}
		input := gotTurn2["input"].([]any)
		if len(input) != 4 {
			t.Fatalf("turn 2 input = %#v, want 4 items", input)
		}
		reas := input[1].(map[string]any)
		fc := input[2].(map[string]any)
		if reas["type"] != "reasoning" || reas["id"] != "rs_comp" || reas["encrypted_content"] != "enc_completed_only" {
			t.Fatalf("reasoning not placed before function_call: %#v", input)
		}
		if fc["type"] != "function_call" || fc["call_id"] != "call_1" {
			t.Fatalf("function_call misplaced: %#v", input)
		}
	})

	t.Run("response.incomplete late encrypted_content and custom -chat model effort", func(t *testing.T) {
		var turn atomic.Int32
		var mu sync.Mutex
		var bodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if turn.Add(1) == 1 {
				writeSSE(w, `{"type":"response.output_text.delta","item_id":"msg_1","delta":"partial"}`)
				writeSSE(w, `{"type":"response.incomplete","response":{"status":"incomplete","output":[{"id":"rs_inc","type":"reasoning","encrypted_content":"enc_inc"},{"id":"msg_1","type":"message","phase":"commentary","content":[{"type":"output_text","text":"partial"}]}],"usage":{"input_tokens":80,"output_tokens":12}}}`)
				return
			}
			writeSSE(w, `{"type":"response.output_text.delta","delta":"complete"}`)
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer srv.Close()

		c := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		req := Request{
			Model:    "custom/my-chat-reasoning",
			System:   "sys",
			Effort:   "low",
			Messages: []Message{TextMessage("user", "go")},
		}
		assistant := collectTurn(t, c, req)
		req.Messages = []Message{TextMessage("user", "go"), assistant, TextMessage("user", "continue")}
		collectTurn(t, c, req)

		mu.Lock()
		gotBodies := append([]map[string]any(nil), bodies...)
		mu.Unlock()
		if len(gotBodies) != 2 {
			t.Fatalf("got %d bodies, want 2", len(gotBodies))
		}
		if rObj, ok := gotBodies[0]["reasoning"].(map[string]any); !ok || rObj["effort"] != "low" {
			t.Fatalf("custom -chat model lost reasoning effort: %#v", gotBodies[0]["reasoning"])
		}
		if gotBodies[1]["store"] != false {
			t.Fatalf("turn 2 store = %#v, want false", gotBodies[1]["store"])
		}
		input := gotBodies[1]["input"].([]any)
		reasIdx, msgIdx := -1, -1
		for i, raw := range input {
			m := raw.(map[string]any)
			if m["type"] == "reasoning" && m["encrypted_content"] == "enc_inc" {
				reasIdx = i
			}
			if m["role"] == "assistant" && m["phase"] == "commentary" && m["content"] == "partial" {
				msgIdx = i
			}
		}
		if reasIdx < 0 || msgIdx < 0 || reasIdx >= msgIdx {
			t.Fatalf("expected late reasoning before assistant message with phase in turn 2 input (reasIdx=%d msgIdx=%d): %#v", reasIdx, msgIdx, input)
		}
	})

	t.Run("restart recovery and phase preservation across output_item.done and response.completed", func(t *testing.T) {
		var turn atomic.Int32
		var mu sync.Mutex
		var turn2Body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if turn.Add(1) == 1 {
				writeSSE(w, `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_restart","type":"reasoning","encrypted_content":"enc_restart","summary":[{"type":"summary_text","text":"plan"}]}}`)
				writeSSE(w, `{"type":"response.output_text.delta","output_index":1,"item_id":"msg_c","delta":"checking file"}`)
				writeSSE(w, `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_c","type":"message","phase":"commentary","content":[{"type":"output_text","text":"checking file"}]}}`)
				writeSSE(w, `{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_r","type":"function_call","call_id":"call_r","name":"read_file"}}`)
				writeSSE(w, `{"type":"response.function_call_arguments.done","output_index":2,"item_id":"fc_r","arguments":"{\"path\":\"x.go\"}"}`)
				writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
				return
			}
			mu.Lock()
			turn2Body = body
			mu.Unlock()
			writeSSE(w, `{"type":"response.output_text.delta","delta":"final"}`)
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer srv.Close()

		c := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		req := Request{
			Model:    "gpt-5.3-codex",
			System:   "sys",
			Effort:   "medium",
			Messages: []Message{TextMessage("user", "start")},
			Tools:    []ToolDef{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}},
		}
		assistant := collectTurn(t, c, req)
		// Simulate process restart via JSON checkpoint persistence + legacy model-less reasoning item.
		persisted := []Message{
			TextMessage("user", "start"),
			{Role: "assistant", Parts: []Part{{Kind: PartReasoning, Reasoning: &ReasoningBlock{
				Protocol:         ProtocolOpenAIResponses,
				Raw:              json.RawMessage(`{"id":"rs_legacy","type":"reasoning","encrypted_content":"enc_legacy"}`),
				EncryptedContent: "enc_legacy",
			}}}},
			assistant,
			{Role: "user", Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "call_r", Content: "body"}}}},
		}
		blob, err := json.Marshal(persisted)
		if err != nil {
			t.Fatalf("marshal checkpoint: %v", err)
		}
		var restored []Message
		if err := json.Unmarshal(blob, &restored); err != nil {
			t.Fatalf("unmarshal checkpoint: %v", err)
		}

		cRestarted := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		req.Messages = restored
		collectTurn(t, cRestarted, req)

		mu.Lock()
		gotTurn2 := turn2Body
		mu.Unlock()
		if gotTurn2["store"] != false {
			t.Fatalf("restarted turn 2 store = %#v, want false", gotTurn2["store"])
		}
		input := gotTurn2["input"].([]any)
		// user, legacy reasoning, restart reasoning, assistant commentary message, function_call, function_call_output
		if len(input) != 6 {
			t.Fatalf("restarted turn 2 input len = %d, want 6: %#v", len(input), input)
		}
		if m := input[1].(map[string]any); m["id"] != "rs_legacy" || m["encrypted_content"] != "enc_legacy" {
			t.Fatalf("legacy reasoning not recovered: %#v", m)
		}
		if m := input[2].(map[string]any); m["id"] != "rs_restart" || m["encrypted_content"] != "enc_restart" {
			t.Fatalf("restarted reasoning not recovered: %#v", m)
		}
		if m := input[3].(map[string]any); m["role"] != "assistant" || m["content"] != "checking file" || m["phase"] != "commentary" {
			t.Fatalf("restarted assistant message phase not recovered: %#v", m)
		}
	})

	t.Run("drops ephemeral-id-only reasoning and isolates across models and protocols", func(t *testing.T) {
		var mu sync.Mutex
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var reqBody map[string]any
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			mu.Lock()
			body = reqBody
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer srv.Close()

		c := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		req := Request{
			Model:  "o3",
			System: "sys",
			Messages: []Message{
				TextMessage("user", "hi"),
				{Role: "assistant", Parts: []Part{
					// Ephemeral ID without encrypted_content: must be dropped.
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{
						Protocol: ProtocolOpenAIResponses,
						Model:    "o3",
						Raw:      json.RawMessage(`{"id":"rs_ephemeral","type":"reasoning","summary":[{"type":"summary_text","text":"no cipher"}]}`),
					}},
					// Foreign Responses model: must be dropped (and suppresses foreign phase).
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{
						Protocol:         ProtocolOpenAIResponses,
						Model:            "gpt-5.4",
						EncryptedContent: "enc_foreign_model",
						Raw:              json.RawMessage(`{"id":"rs_54","type":"reasoning","encrypted_content":"enc_foreign_model"}`),
					}},
					// Anthropic redacted thinking: must be dropped.
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{
						Protocol: ProtocolAnthropic,
						Raw:      json.RawMessage(`{"type":"redacted_thinking","data":"opaque"}`),
					}},
					// OpenAI Chat reasoning: must be dropped.
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{
						Protocol: ProtocolOpenAIChat,
						Text:     "chat reasoning",
					}},
					{Kind: PartText, Text: "prior reply", Phase: "commentary"},
				}},
				{Role: "assistant", Parts: []Part{
					// Compatible reasoning for o3: must be preserved inline.
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{
						Protocol:         ProtocolOpenAIResponses,
						Model:            "o3",
						EncryptedContent: "enc_o3",
						Raw:              json.RawMessage(`{"id":"rs_o3","type":"reasoning","encrypted_content":"enc_o3"}`),
					}},
					{Kind: PartText, Text: "o3 reply", Phase: "final_answer"},
				}},
				TextMessage("user", "next"),
			},
		}
		collectEvents(t, c, req)

		mu.Lock()
		gotBody := body
		mu.Unlock()
		if gotBody["store"] != false {
			t.Fatalf("store = %#v, want false", gotBody["store"])
		}
		input := gotBody["input"].([]any)
		// user, assistant("prior reply" without phase), reasoning(rs_o3), assistant("o3 reply" with phase), user("next")
		if len(input) != 5 {
			t.Fatalf("input len = %d, want 5: %#v", len(input), input)
		}
		if m := input[1].(map[string]any); m["role"] != "assistant" || m["content"] != "prior reply" || m["phase"] != nil {
			t.Fatalf("foreign turn leaked phase or wrong item: %#v", m)
		}
		if m := input[2].(map[string]any); m["type"] != "reasoning" || m["id"] != "rs_o3" || m["encrypted_content"] != "enc_o3" {
			t.Fatalf("compatible o3 reasoning missing: %#v", m)
		}
		if m := input[3].(map[string]any); m["role"] != "assistant" || m["content"] != "o3 reply" || m["phase"] != "final_answer" {
			t.Fatalf("compatible o3 phase missing: %#v", m)
		}
	})

	t.Run("L0/L1/L2 HTML chars stay byte-identical between unpatched Turn 1 and patched Turn 2", func(t *testing.T) {
		var turn atomic.Int32
		var mu sync.Mutex
		var rawBodies [][]byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			}
			mu.Lock()
			rawBodies = append(rawBodies, raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if turn.Add(1) == 1 {
				writeSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_html","type":"reasoning","encrypted_content":"enc_from_added"}}`)
				writeSSE(w, `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_html","type":"reasoning","summary":[{"type":"summary_text","text":"a < b & c > d"}]}}`)
				writeSSE(w, `{"type":"response.output_text.delta","output_index":1,"item_id":"msg_a","delta":""}`)
				writeSSE(w, `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_a","type":"message","phase":"commentary","content":[{"type":"output_text","text":"note <1> & <2>"}]}}`)
				writeSSE(w, `{"type":"response.completed","response":{"status":"completed","output":[{"id":"rs_html","type":"reasoning","encrypted_content":"enc_from_added","summary":[]}]}}`)
				return
			}
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer srv.Close()

		sys := "rules: a < b && c > d"
		l1 := "repo <xml> & friends"
		l2 := "diff: x < y && z > w"
		c := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		req1 := Request{
			Model:  "gpt-5.4",
			System: sys,
			Messages: []Message{{Role: "user", Parts: []Part{
				{Kind: PartText, Text: l1},
				{Kind: PartText, Text: l2},
			}}},
		}
		assistant := collectTurn(t, c, req1)

		req2 := req1
		req2.Messages = append(req1.Messages, assistant, TextMessage("user", "follow-up"))
		collectTurn(t, c, req2)

		mu.Lock()
		gotRawBodies := append([][]byte(nil), rawBodies...)
		mu.Unlock()
		if len(gotRawBodies) != 2 {
			t.Fatalf("captured %d bodies, want 2", len(gotRawBodies))
		}
		if bytes.Contains(gotRawBodies[1], []byte(`\u003c`)) || bytes.Contains(gotRawBodies[1], []byte(`\u003e`)) || bytes.Contains(gotRawBodies[1], []byte(`\u0026`)) {
			t.Fatalf("patched Turn 2 HTML-escaped <, >, or &: %s", gotRawBodies[1])
		}
		var top1, top2 map[string]json.RawMessage
		if err := json.Unmarshal(gotRawBodies[0], &top1); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(gotRawBodies[1], &top2); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(top1["instructions"], top2["instructions"]) {
			t.Fatalf("instructions diverged:\nT1: %s\nT2: %s", top1["instructions"], top2["instructions"])
		}
		var in1, in2 []json.RawMessage
		if err := json.Unmarshal(top1["input"], &in1); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(top2["input"], &in2); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(in1[0], in2[0]) {
			t.Fatalf("L1/L2 user prefix diverged:\nT1: %s\nT2: %s", in1[0], in2[0])
		}
		// Verify merged reasoning kept BOTH encrypted_content from added AND summary from done (not clobbered by completed summary:[]).
		var reas map[string]any
		if err := json.Unmarshal(in2[1], &reas); err != nil {
			t.Fatal(err)
		}
		summary, _ := reas["summary"].([]any)
		if reas["encrypted_content"] != "enc_from_added" || len(summary) != 1 {
			t.Fatalf("merged reasoning lost encrypted_content or summary: %s", in2[1])
		}
		// Verify empty delta did not suppress output_item.done text snapshot.
		var msg map[string]any
		if err := json.Unmarshal(in2[2], &msg); err != nil {
			t.Fatal(err)
		}
		if msg["content"] != "note <1> & <2>" || msg["phase"] != "commentary" {
			t.Fatalf("empty delta suppressed snapshot text or phase: %s", in2[2])
		}
	})

	t.Run("cross-model switch drops phase even without reasoning block and keeps adjacent messages distinct", func(t *testing.T) {
		var turn atomic.Int32
		var mu sync.Mutex
		var bodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if turn.Add(1) == 1 {
				// Two adjacent messages (indices 0 and 1), no reasoning block, late phase on both.
				writeSSE(w, `{"type":"response.output_text.delta","output_index":0,"item_id":"msg_0","delta":"step zero"}`)
				writeSSE(w, `{"type":"response.output_text.delta","output_index":1,"item_id":"msg_1","delta":"step one"}`)
				writeSSE(w, `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_0","type":"message","phase":"commentary","content":[{"type":"output_text","text":"step zero"}]}}`)
				writeSSE(w, `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","phase":"final_answer","content":[{"type":"output_text","text":"step one"}]}}`)
				writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
				return
			}
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer srv.Close()

		c := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		assistant := collectTurn(t, c, Request{Model: "gpt-5.3-codex", Messages: []Message{TextMessage("user", "hi")}})
		// Same model keeps both distinct messages with their phases.
		collectTurn(t, c, Request{Model: "gpt-5.3-codex", Messages: []Message{TextMessage("user", "hi"), assistant, TextMessage("user", "next")}})
		// Different model drops foreign phase even with no reasoning block in the turn.
		collectTurn(t, c, Request{Model: "o3", Messages: []Message{TextMessage("user", "hi"), assistant, TextMessage("user", "next")}})

		mu.Lock()
		gotBodies := append([]map[string]any(nil), bodies...)
		mu.Unlock()
		sameIn := gotBodies[1]["input"].([]any)
		if len(sameIn) != 4 {
			t.Fatalf("same-model input len = %d, want 4: %#v", len(sameIn), sameIn)
		}
		if m0 := sameIn[1].(map[string]any); m0["content"] != "step zero" || m0["phase"] != "commentary" {
			t.Fatalf("same-model msg_0 = %#v", m0)
		}
		if m1 := sameIn[2].(map[string]any); m1["content"] != "step one" || m1["phase"] != "final_answer" {
			t.Fatalf("same-model msg_1 = %#v", m1)
		}
		otherIn := gotBodies[2]["input"].([]any)
		if m0 := otherIn[1].(map[string]any); m0["phase"] != nil {
			t.Fatalf("cross-model switch leaked phase on reasoning-less turn: %#v", m0)
		}
		if m1 := otherIn[2].(map[string]any); m1["phase"] != nil {
			t.Fatalf("cross-model switch leaked phase on msg_1: %#v", m1)
		}
	})

	t.Run("legacy checkpoint without text HasIndex still inserts indexed reasoning before later tools", func(t *testing.T) {
		req := Request{
			Model: "gpt-5.4",
			Messages: []Message{
				TextMessage("user", "hi"),
				{Role: "assistant", Parts: []Part{
					{Kind: PartText, Text: "legacy commentary"},
					{Kind: PartToolUse, ToolUse: &ToolUse{Index: 2, ID: "call_1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
					{Kind: PartReasoning, Reasoning: &ReasoningBlock{
						Index:            0,
						Protocol:         ProtocolOpenAIResponses,
						Model:            "gpt-5.4",
						EncryptedContent: "enc_late",
						Raw:              json.RawMessage(`{"id":"rs_late","type":"reasoning","encrypted_content":"enc_late"}`),
					}},
				}},
			},
		}
		_, plan := buildResponsesFantasyPrompt(req)
		// Base items: user(0), assistant text(1), function_call(2). Reasoning(idx=0) must insert at base index 2 (before function_call).
		if len(plan.inserts) != 1 || plan.inserts[0].atBaseIndex != 2 {
			t.Fatalf("legacy fallback inserts = %+v, want single insert at base index 2", plan.inserts)
		}
	})

	t.Run("reasoning added without output_index adopts late output_index from response.completed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"response.output_item.added","item":{"id":"rs_late_idx","type":"reasoning"}}`)
			writeSSE(w, `{"type":"response.output_text.delta","output_index":0,"item_id":"msg_0","delta":"first"}`)
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed","output":[{"id":"msg_0","type":"message","content":[{"type":"output_text","text":"first"}]},{"id":"rs_late_idx","type":"reasoning","encrypted_content":"enc_late_idx"}]}}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		assistant := collectTurn(t, c, Request{Model: "gpt-5.4", Messages: []Message{TextMessage("user", "hi")}})
		var found *ReasoningBlock
		for _, p := range assistant.Parts {
			if p.Kind == PartReasoning && p.Reasoning != nil {
				found = p.Reasoning
			}
		}
		if found == nil || found.Index != 1 || found.EncryptedContent != "enc_late_idx" {
			t.Fatalf("expected reasoning at index 1 with encrypted_content, got %+v", found)
		}
	})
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
	const brokenDeltaA = `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"a","delta":"{\"x\":"}`
	const brokenDoneA = `{"type":"response.function_call_arguments.done","output_index":1,"item_id":"a","arguments":"{\"x\":"}`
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
		{"truncated open args on completed", []string{startA, brokenDeltaA}, "start:callA args:{\"x\":", true},
		{"truncated closed args on completed", []string{startA, brokenDoneA}, "start:callA end", true},
		{"empty open args on completed", []string{startA}, "start:callA", true},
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

	t.Run("interleaved multi-tool preserves output_index item_id and call_id", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"call_0","name":"read_file"}}`)
			writeSSE(w, `{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"grep"}}`)
			writeSSE(w, `{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_2","delta":"{\"q\":"}`)
			writeSSE(w, `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_0","delta":"{\"path\":\"a.go\"}"}`)
			writeSSE(w, `{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_2","delta":"\"needle\"}"}`)
			writeSSE(w, `{"type":"response.function_call_arguments.done","output_index":2,"item_id":"fc_2","arguments":"{\"q\":\"needle\"}"}`)
			writeSSE(w, `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"call_0","name":"read_file","arguments":"{\"path\":\"a.go\"}"}}`)
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":40,"output_tokens":10}}}`)
			// Duplicate terminal event must not double-count usage.
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":40,"output_tokens":10}}}`)
		}))
		defer server.Close()
		client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}}
		got, err := completeOnce(t.Context(), client, Request{Model: "m"})
		if err != nil {
			t.Fatalf("completeOnce failed: %v", err)
		}
		if got.ToolArgs["read_file"] != `{"path":"a.go"}` || got.ToolArgs["grep"] != `{"q":"needle"}` {
			t.Fatalf("unexpected interleaved tool args: %+v", got.ToolArgs)
		}
		if want := (Usage{UncachedInput: 40, Output: 10}); got.Usage != want {
			t.Fatalf("usage = %+v, want %+v (duplicate terminal must not double-count)", got.Usage, want)
		}
	})

	t.Run("incomplete terminal rejects tool calls and preserves usage", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"call_0","name":"read_file"}}`)
			writeSSE(w, `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_0","arguments":"{\"path\":\"a.go\"}"}`)
			writeSSE(w, `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":90,"input_tokens_details":{"cached_tokens":30},"output_tokens":15}}}`)
		}))
		defer server.Close()
		client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}}
		var gotUsage Usage
		var gotErr error
		var sawDone bool
		for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev.Kind == EventUsage && ev.Usage != nil {
				gotUsage.Add(*ev.Usage)
			}
			if ev.Kind == EventDone {
				sawDone = true
			}
		}
		var closedErr *StreamClosedError
		if sawDone || !errors.As(gotErr, &closedErr) || !closedErr.Truncated {
			t.Fatalf("sawDone=%v err=%T(%v), want truncated StreamClosedError", sawDone, gotErr, gotErr)
		}
		if want := (Usage{UncachedInput: 60, CacheRead: 30, Output: 15}); gotUsage != want {
			t.Fatalf("usage = %+v, want %+v", gotUsage, want)
		}
	})

	t.Run("missing usage vs explicit zero usage", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			frame     string
			wantCount int
		}{
			{"missing usage", `{"type":"response.completed","response":{"status":"completed"}}`, 0},
			{"explicit zero usage", `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":0,"output_tokens":0}}}`, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, tc.frame)
				}))
				defer server.Close()
				client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}}
				usageEvents := 0
				for _, ev := range collectEvents(t, client, Request{Model: "m"}) {
					if ev.Kind == EventUsage {
						usageEvents++
						if *ev.Usage != (Usage{}) {
							t.Fatalf("expected zero usage, got %+v", *ev.Usage)
						}
					}
				}
				if usageEvents != tc.wantCount {
					t.Fatalf("usage events = %d, want %d", usageEvents, tc.wantCount)
				}
			})
		}
	})

	t.Run("duplicate call_id across distinct items rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			frames []string
		}{
			{
				name: "distinct output_index sharing call_id",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"dup_call","name":"first"}}`,
					`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"dup_call","name":"second"}}`,
					`{"type":"response.completed"}`,
				},
			},
			{
				name: "reused output_index sharing closed call_id",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"dup_call","name":"first"}}`,
					`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_0","arguments":"{}"}`,
					`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"dup_call","name":"second"}}`,
					`{"type":"response.completed"}`,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, frame := range tc.frames {
						writeSSE(w, frame)
					}
				}))
				defer server.Close()
				client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}}
				_, err := completeOnce(t.Context(), client, Request{Model: "m"})
				var protoErr *StreamProtocolError
				if !errors.As(err, &protoErr) {
					t.Fatalf("expected *StreamProtocolError for duplicate call_id, got %T (%v)", err, err)
				}
			})
		}
	})

	t.Run("reasoning index bounds and malformed response.output fail safely without panic or OOM", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			frames        []string
			wantErr       bool
			wantTool      string
			wantEncrypted string
		}{
			{
				name: "negative summary_index rejected",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning"}}`,
					`{"type":"response.reasoning_summary_text.delta","output_index":0,"item_id":"rs_1","summary_index":-1,"delta":"x"}`,
					`{"type":"response.completed"}`,
				},
				wantErr: true,
			},
			{
				name: "negative content_index rejected",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning"}}`,
					`{"type":"response.reasoning_text.delta","output_index":0,"item_id":"rs_1","content_index":-1,"delta":"x"}`,
					`{"type":"response.completed"}`,
				},
				wantErr: true,
			},
			{
				name: "negative output_index rejected",
				frames: []string{
					`{"type":"response.output_text.delta","output_index":-1,"delta":"x"}`,
					`{"type":"response.completed"}`,
				},
				wantErr: true,
			},
			{
				name: "huge content_index does not OOM Fantasy",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning"}}`,
					`{"type":"response.reasoning_text.delta","output_index":0,"item_id":"rs_1","content_index":1000000000,"delta":"thought"}`,
					`{"type":"response.reasoning_text.done","output_index":0,"item_id":"rs_1","content_index":1000000000,"text":"thought"}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","encrypted_content":"enc_1"}}`,
					`{"type":"response.output_text.delta","output_index":1,"item_id":"msg_1","delta":"ok"}`,
					`{"type":"response.completed","response":{"status":"completed"}}`,
				},
				wantErr: false,
			},
			{
				name: "malformed response.output item returns StreamProtocolError",
				frames: []string{
					`{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","name":42}]}}`,
				},
				wantErr: true,
			},
			{
				name: "null output_item.done returns StreamProtocolError",
				frames: []string{
					`{"type":"response.output_item.done","output_index":0,"item":null}`,
				},
				wantErr: true,
			},
			{
				name: "null entry in response.output returns StreamProtocolError",
				frames: []string{
					`{"type":"response.completed","response":{"status":"completed","output":[null]}}`,
				},
				wantErr: true,
			},
			{
				name: "provider text with sync prefix item_id is not dropped",
				frames: []string{
					`{"type":"response.output_text.delta","output_index":0,"item_id":"__margo_seq__:1","delta":"ok"}`,
					`{"type":"response.completed","response":{"status":"completed"}}`,
				},
				wantErr: false,
			},
			{
				name: "early argument delta completed via response.completed.output",
				frames: []string{
					`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_early","delta":"{\"x\":1}"}`,
					`{"type":"response.output_text.delta","output_index":1,"item_id":"msg_ok","delta":"ok"}`,
					`{"type":"response.completed","response":{"status":"completed","output":[{"id":"fc_early","type":"function_call","call_id":"call_early","name":"read_file","arguments":"{\"x\":1}"}]}}`,
				},
				wantErr:  false,
				wantTool: `{"x":1}`,
			},
			{
				name: "spoofed empty sync item_id delta does not consume real sync batch",
				frames: []string{
					`{"type":"response.output_text.delta","output_index":0,"item_id":"__margo_seq__:1","delta":""}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","encrypted_content":"enc_1"}}`,
					`{"type":"response.output_text.delta","output_index":1,"item_id":"msg_ok","delta":"ok"}`,
					`{"type":"response.completed","response":{"status":"completed"}}`,
				},
				wantErr:       false,
				wantEncrypted: "enc_1",
			},
			{
				name: "conflicting function_call name on close returns StreamProtocolError",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"other_tool","arguments":"{}"}}`,
					`{"type":"response.completed","response":{"status":"completed"}}`,
				},
				wantErr: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, frame := range tc.frames {
						writeSSE(w, frame)
					}
				}))
				defer server.Close()
				client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}}
				if tc.wantEncrypted != "" {
					var gotEnc, gotText string
					for _, ev := range collectEvents(t, client, Request{Model: "m"}) {
						if ev.Kind == EventReasoningDelta && ev.Reasoning != nil && ev.Reasoning.EncryptedContent != "" {
							gotEnc = ev.Reasoning.EncryptedContent
						}
						if ev.Kind == EventTextDelta {
							gotText += ev.Text
						}
					}
					if gotText != "ok" || gotEnc != tc.wantEncrypted {
						t.Fatalf("got text=%q enc=%q, want ok / %q", gotText, gotEnc, tc.wantEncrypted)
					}
					return
				}
				got, err := completeOnce(t.Context(), client, Request{Model: "m"})
				if tc.wantErr {
					var protoErr *StreamProtocolError
					if !errors.As(err, &protoErr) {
						t.Fatalf("expected *StreamProtocolError, got %T (%v)", err, err)
					}
					return
				}
				if err != nil || got.Text != "ok" {
					t.Fatalf("got %+v, err=%v", got, err)
				}
				if tc.wantTool != "" && got.ToolArgs["read_file"] != tc.wantTool {
					t.Fatalf("got ToolArgs[read_file]=%q, want %q", got.ToolArgs["read_file"], tc.wantTool)
				}
			})
		}
	})

	t.Run("abnormal response.completed status, item.status, and response.cancelled gate tool calls", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			frames        []string
			keepAlive     bool
			wantStreamErr bool
			wantUsage     Usage
		}{
			{
				name: "response.completed with status incomplete rejects tool call",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`,
					`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"path\":\"a.go\"}"}`,
					`{"type":"response.completed","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":10},"output_tokens":8}}}`,
				},
				wantUsage: Usage{UncachedInput: 40, CacheRead: 10, Output: 8},
			},
			{
				name: "response.completed with incomplete_details.reason rejects tool call",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`,
					`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"path\":\"a.go\"}"}`,
					`{"type":"response.completed","response":{"status":"completed","incomplete_details":{"reason":"content_filter"},"usage":{"input_tokens":30,"output_tokens":4}}}`,
				},
				wantUsage: Usage{UncachedInput: 30, Output: 4},
			},
			{
				name: "response.completed with status failed returns StreamError and preserves usage",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`,
					`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"path\":\"a.go\"}"}`,
					`{"type":"response.completed","response":{"status":"failed","error":{"type":"server_error","code":"server_error","message":"upstream failed"},"usage":{"input_tokens":20,"output_tokens":3}}}`,
				},
				wantStreamErr: true,
				wantUsage:     Usage{UncachedInput: 20, Output: 3},
			},
			{
				name: "function_call output_item.done status incomplete rejects tool call",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","status":"incomplete","arguments":"{\"path\":\"a.go\"}"}}`,
					`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":25,"output_tokens":5}}}`,
				},
				wantUsage: Usage{UncachedInput: 25, Output: 5},
			},
			{
				name: "function_call response.output status in_progress rejects tool call",
				frames: []string{
					`{"type":"response.completed","response":{"status":"completed","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","status":"in_progress","arguments":"{\"path\":\"a.go\"}"}],"usage":{"input_tokens":25,"output_tokens":5}}}`,
				},
				wantUsage: Usage{UncachedInput: 25, Output: 5},
			},
			{
				name: "response.completed with status in_progress rejects tool call",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`,
					`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"path\":\"a.go\"}"}`,
					`{"type":"response.completed","response":{"status":"in_progress","usage":{"input_tokens":35,"output_tokens":6}}}`,
				},
				wantUsage: Usage{UncachedInput: 35, Output: 6},
			},
			{
				name: "function_call output_item.done status failed rejects tool call",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","status":"failed","arguments":"{\"path\":\"a.go\"}"}}`,
					`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":25,"output_tokens":5}}}`,
				},
				wantUsage: Usage{UncachedInput: 25, Output: 5},
			},
			{
				name: "response.cancelled closes keep-alive cleanly and preserves usage",
				frames: []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file"}}`,
					`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"path\":\"a.go\"}"}`,
					`{"type":"response.cancelled","response":{"status":"cancelled","usage":{"input_tokens":70,"input_tokens_details":{"cached_tokens":20},"output_tokens":9}}}`,
				},
				keepAlive: true,
				wantUsage: Usage{UncachedInput: 50, CacheRead: 20, Output: 9},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, frame := range tc.frames {
						writeSSE(w, frame)
					}
					if tc.keepAlive {
						select {
						case <-release:
						case <-r.Context().Done():
						}
					}
				}))
				defer server.Close()
				client := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: 2 * time.Second}
				var gotUsage Usage
				var gotErr error
				var sawDone bool
				for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
					if err != nil {
						gotErr = err
						break
					}
					if ev.Kind == EventUsage && ev.Usage != nil {
						gotUsage.Add(*ev.Usage)
					}
					if ev.Kind == EventDone {
						sawDone = true
					}
				}
				if sawDone {
					t.Fatalf("unexpected EventDone on abnormal terminal")
				}
				if tc.wantStreamErr {
					var se *StreamError
					if !errors.As(gotErr, &se) {
						t.Fatalf("expected *StreamError, got %T (%v)", gotErr, gotErr)
					}
				} else {
					var closedErr *StreamClosedError
					if !errors.As(gotErr, &closedErr) || !closedErr.Truncated {
						t.Fatalf("expected truncated *StreamClosedError, got %T (%v)", gotErr, gotErr)
					}
				}
				if gotUsage != tc.wantUsage {
					t.Fatalf("usage = %+v, want %+v", gotUsage, tc.wantUsage)
				}
			})
		}
	})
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
			payload:   `{"type":"response.failed","response":{"error":{"type":"server_error","code":"server_error","message":"upstream server error"}}}`,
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

	t.Run("event error frame with secret redaction", func(t *testing.T) {
		const secret = "sk-responses-secret-99887766"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: error\ndata: {\"type\":\"server_error\",\"code\":\"server_error\",\"message\":\"upstream failed for %s\"}\n\n", secret)
		}))
		defer server.Close()
		client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL, APIKey: secret}, IdleTimeout: time.Second}
		var gotErr error
		for _, err := range client.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "x")}}) {
			if err != nil {
				gotErr = err
			}
		}
		var streamErr *StreamError
		if !errors.As(gotErr, &streamErr) || !streamErr.Retryable() || streamErr.Code != "server_error" {
			t.Fatalf("expected retryable *StreamError(server_error), got %T (%v)", gotErr, gotErr)
		}
		if strings.Contains(streamErr.Error(), secret) || !strings.Contains(streamErr.Error(), "[REDACTED]") {
			t.Fatalf("secret not redacted in stream error: %q", streamErr.Error())
		}
	})

	t.Run("malformed event error frame never leaks raw prompt or source code", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: error\ndata: {\"prompt\":\"SECRET_SOURCE_CODE\"\n\n")
		}))
		defer server.Close()
		client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: time.Second}
		var gotErr error
		for _, err := range client.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "x")}}) {
			if err != nil {
				gotErr = err
			}
		}
		var streamErr *StreamError
		if !errors.As(gotErr, &streamErr) {
			t.Fatalf("expected *StreamError, got %T (%v)", gotErr, gotErr)
		}
		if strings.Contains(streamErr.Error(), "SECRET_SOURCE_CODE") || strings.Contains(streamErr.Summary, "SECRET_SOURCE_CODE") {
			t.Fatalf("raw malformed error frame leaked into summary: %q", streamErr.Error())
		}
		if streamErr.Summary != "malformed SSE error frame" {
			t.Fatalf("Summary = %q, want %q", streamErr.Summary, "malformed SSE error frame")
		}
	})

	t.Run("event error top-level type fallback maps authentication_error to 401 and malformed nested error preserves usage", func(t *testing.T) {
		t.Run("top-level authentication_error", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: error\ndata: {\"type\":\"authentication_error\",\"message\":\"bad token\"}\n\n")
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: time.Second}
			var gotErr error
			for _, err := range client.Stream(t.Context(), Request{Model: "m"}) {
				if err != nil {
					gotErr = err
				}
			}
			var httpErr *HTTPError
			if !errors.As(gotErr, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized || !IsFailoverEligibleError(gotErr) {
				t.Fatalf("expected HTTP 401 failover-eligible error, got %T (%v)", gotErr, gotErr)
			}
		})

		t.Run("malformed nested error type preserves usage and returns StreamProtocolError", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"response.failed","response":{"error":{"type":42},"usage":{"input_tokens":50,"output_tokens":5}}}`)
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: time.Second}
			var gotUsage Usage
			var gotErr error
			for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
				if err != nil {
					gotErr = err
					break
				}
				if ev.Kind == EventUsage && ev.Usage != nil {
					gotUsage.Add(*ev.Usage)
				}
			}
			var protoErr *StreamProtocolError
			if !errors.As(gotErr, &protoErr) {
				t.Fatalf("expected *StreamProtocolError, got %T (%v)", gotErr, gotErr)
			}
			if want := (Usage{UncachedInput: 50, Output: 5}); gotUsage != want {
				t.Fatalf("usage = %+v, want %+v", gotUsage, want)
			}
		})

		t.Run("malformed response.output object preserves usage and returns StreamProtocolError", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"response.completed","response":{"status":"completed","output":{},"usage":{"input_tokens":80,"input_tokens_details":{"cached_tokens":20},"output_tokens":7}}}`)
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: time.Second}
			var gotUsage Usage
			var gotErr error
			for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
				if err != nil {
					gotErr = err
					break
				}
				if ev.Kind == EventUsage && ev.Usage != nil {
					gotUsage.Add(*ev.Usage)
				}
			}
			var protoErr *StreamProtocolError
			if !errors.As(gotErr, &protoErr) {
				t.Fatalf("expected *StreamProtocolError, got %T (%v)", gotErr, gotErr)
			}
			if want := (Usage{UncachedInput: 60, CacheRead: 20, Output: 7}); gotUsage != want {
				t.Fatalf("usage = %+v, want %+v", gotUsage, want)
			}
		})
	})

	t.Run("top-level null error does not abort stream", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"response.output_text.delta","delta":"hello","error":null}`)
			writeSSE(w, `{"type":"response.completed","error":null,"response":{"status":"completed"}}`)
		}))
		defer server.Close()
		client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: time.Second}
		got, err := completeOnce(t.Context(), client, Request{Model: "m"})
		if err != nil || got.Text != "hello" {
			t.Fatalf("got %+v, err=%v", got, err)
		}
	})

	t.Run("custom baseURL prefix and ambient env header isolation", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "ambient-secret")
		t.Setenv("OPENAI_ORG_ID", "ambient-org")
		t.Setenv("OPENAI_PROJECT_ID", "ambient-proj")
		var mu sync.Mutex
		var gotPath, gotAuth, gotOrg, gotProj string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotOrg = r.Header.Get("Openai-Organization")
			gotProj = r.Header.Get("Openai-Project")
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer server.Close()
		client := &Client{
			Provider:   Provider{Name: "custom", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL + "/gateway/openai"},
			HTTPClient: server.Client(),
		}
		collectEvents(t, client, Request{Model: "m"})
		mu.Lock()
		path, auth, org, proj := gotPath, gotAuth, gotOrg, gotProj
		mu.Unlock()
		if path != "/gateway/openai/v1/responses" {
			t.Fatalf("path = %q, want /gateway/openai/v1/responses", path)
		}
		if auth != "" || org != "" || proj != "" {
			t.Fatalf("ambient headers leaked: auth=%q org=%q proj=%q", auth, org, proj)
		}
	})

	t.Run("HTTP 429 Retry-After vs quota exhaustion", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			retryAfter string
			body       string
			retryable  bool
			quota      bool
		}{
			{"rate limit with Retry-After", "45", `{"error":{"type":"rate_limit_error","message":"slow down"}}`, true, false},
			{"insufficient_quota", "", `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"billing limit"}}`, false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(w, tc.body)
				}))
				defer server.Close()
				client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, IdleTimeout: time.Second}
				var gotErr error
				for _, err := range client.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "x")}}) {
					if err != nil {
						gotErr = err
					}
				}
				var httpErr *HTTPError
				if !errors.As(gotErr, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
					t.Fatalf("expected HTTP 429 *HTTPError, got %T (%v)", gotErr, gotErr)
				}
				if httpErr.Retryable() != tc.retryable || httpErr.IsQuotaExhausted() != tc.quota {
					t.Fatalf("retryable=%v quota=%v, want %v %v", httpErr.Retryable(), httpErr.IsQuotaExhausted(), tc.retryable, tc.quota)
				}
				if tc.retryAfter != "" && httpErr.RetryAfter != 45*time.Second {
					t.Fatalf("RetryAfter = %v, want 45s", httpErr.RetryAfter)
				}
			})
		}
	})

	t.Run("zero hidden SDK retries on HTTP 429 500 503", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("HTTP_%d", status), func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(status)
					fmt.Fprint(w, `{"error":{"type":"server_error","message":"transient"}}`)
				}))
				defer server.Close()
				client := &Client{Provider: Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}, HTTPClient: server.Client(), IdleTimeout: time.Second}
				var gotErr error
				for _, err := range client.Stream(t.Context(), Request{Model: "gpt-5.4", Messages: []Message{TextMessage("user", "hi")}}) {
					if err != nil {
						gotErr = err
					}
				}
				var httpErr *HTTPError
				if !errors.As(gotErr, &httpErr) || httpErr.StatusCode != status {
					t.Fatalf("got %T (%v), want HTTP %d", gotErr, gotErr, status)
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("HTTP %d triggered %d requests, want 1 (zero SDK retries)", status, got)
				}
			})
		}
	})

	t.Run("safeFantasyResponsesStream prevents panic when provider ignores yield false", func(t *testing.T) {
		raw := fantasy.StreamResponse(func(yield func(fantasy.StreamPart) bool) {
			_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeWarnings})
			// Deliberately ignore false return and call yield again (Fantasy v0.48.6 bug).
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish})
		})
		count := 0
		for range safeFantasyResponsesStream(raw) {
			count++
			break
		}
		if count != 1 {
			t.Fatalf("count = %d, want 1", count)
		}
	})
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

func TestOpenAIResponsesSplitsSharedReviewPrefix(t *testing.T) {
	t.Run("splits L1+L2 from L3 task identically across roles and preserves multi-turn replay", func(t *testing.T) {
		for _, l1Cache := range []bool{false, true} {
			name := "survey_prefix"
			if l1Cache {
				name = "initial_prefix"
			}
			t.Run(name, func(t *testing.T) {
				makeReq := func(task string, extra ...Message) Request {
					msgs := []Message{{
						Role: "user",
						Parts: []Part{
							{Kind: PartText, Text: "L1 repo rules\n", Cache: l1Cache},
							{Kind: PartText, Text: "L2 change diff\n", Cache: true},
							{Kind: PartText, Text: task},
						},
					}}
					msgs = append(msgs, extra...)
					return Request{
						Model:     "gpt-5",
						System:    "L0 system",
						Effort:    "medium",
						SessionID: "review-sess-1",
						Tools:     []ToolDef{{Name: "read_file", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}},
						Messages:  msgs,
					}
				}

				reqA := makeReq("direction A task")
				reqB := makeReq("conservative filter task")
				bA := captureWireRequest(t, ProtocolOpenAIResponses, reqA)
				bB := captureWireRequest(t, ProtocolOpenAIResponses, reqB)

				// Original caller message slice must not be mutated.
				if len(reqA.Messages) != 1 || len(reqA.Messages[0].Parts) != 3 || !reqA.Messages[0].Parts[1].Cache {
					t.Fatalf("caller request mutated: %+v", reqA.Messages)
				}

				inA := bA["input"].([]any)
				inB := bB["input"].([]any)
				if len(inA) != 2 || len(inB) != 2 {
					t.Fatalf("expected 2 split user messages, got lenA=%d lenB=%d", len(inA), len(inB))
				}
				rawA0, _ := json.Marshal(inA[0])
				rawB0, _ := json.Marshal(inB[0])
				if string(rawA0) != string(rawB0) {
					t.Fatalf("shared L1+L2 user message drifted:\nA=%s\nB=%s", rawA0, rawB0)
				}
				firstParts := inA[0].(map[string]any)["content"].([]any)
				taskParts := inA[1].(map[string]any)["content"].([]any)
				if len(firstParts) != 2 || len(taskParts) != 1 {
					t.Fatalf("unexpected part split: first=%d task=%d", len(firstParts), len(taskParts))
				}
				if taskParts[0].(map[string]any)["text"] != "direction A task" {
					t.Fatalf("second user message text = %#v", taskParts[0])
				}

				// Multi-turn replay after split preserves inline encrypted_content and phase alignment.
				reqTurn2 := makeReq("direction A task",
					Message{
						Role: "assistant",
						Parts: []Part{
							{Kind: PartReasoning, Reasoning: &ReasoningBlock{Index: 0, Protocol: ProtocolOpenAIResponses, Model: "gpt-5", EncryptedContent: "enc_1", Raw: json.RawMessage(`{"id":"rs_1","type":"reasoning","encrypted_content":"enc_1"}`)}},
							{Kind: PartText, Index: 1, HasIndex: true, Text: "checking", Phase: "commentary", PhaseModel: "gpt-5", PhaseProto: ProtocolOpenAIResponses},
							{Kind: PartToolUse, ToolUse: &ToolUse{Index: 2, ID: "call_1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
						},
					},
					Message{
						Role:  "user",
						Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "call_1", Content: "file body"}}},
					},
				)
				b2 := captureWireRequest(t, ProtocolOpenAIResponses, reqTurn2)
				in2 := b2["input"].([]any)
				if len(in2) != 6 {
					t.Fatalf("turn 2 input len = %d, want 6 (L1+L2, L3, reasoning, commentary, call, output): %#v", len(in2), in2)
				}
				if in2[2].(map[string]any)["type"] != "reasoning" || in2[2].(map[string]any)["encrypted_content"] != "enc_1" {
					t.Fatalf("turn 2 reasoning misaligned: %#v", in2[2])
				}
				if in2[3].(map[string]any)["phase"] != "commentary" {
					t.Fatalf("turn 2 phase misaligned: %#v", in2[3])
				}
			})
		}
	})

	t.Run("does not split unmarked, mixed, empty-task, or assistant messages", func(t *testing.T) {
		for _, m := range []Message{
			TextMessage("user", "task"),
			{Role: "user", Parts: []Part{{Kind: PartText, Text: "L1"}, {Kind: PartText, Text: "L2"}, {Kind: PartText, Text: "task"}}},
			{Role: "user", Parts: []Part{{Kind: PartText, Text: "L1"}, {Kind: PartText, Text: "L2", Cache: true}, {Kind: PartText, Text: ""}}},
			{Role: "user", Parts: []Part{{Kind: PartText, Text: "L1"}, {Kind: PartText, Text: "L2", Cache: true}, {Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "c1", Content: "ok"}}}},
			{Role: "assistant", Parts: []Part{{Kind: PartText, Text: "a"}, {Kind: PartText, Text: "b", Cache: true}, {Kind: PartText, Text: "c"}}},
		} {
			got := splitResponsesReviewPrefix([]Message{m})
			if len(got) != 1 {
				t.Fatalf("unexpectedly split message %+v into %d messages", m, len(got))
			}
		}
	})
}
