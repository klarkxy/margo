package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"iter"
	"strings"
)

func openAIResponsesPayload(req Request) map[string]any {
	payload := map[string]any{
		"model":            req.Model,
		"stream":           true,
		"store":            false,
		"instructions":     req.System,
		"input":            openAIResponsesInput(req.Messages),
		"include":          []string{"reasoning.encrypted_content"},
		"prompt_cache_key": effectiveSessionID(req),
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  rawSchema(t.Schema),
			})
		}
		payload["tools"] = tools
		if req.ToolChoice == ToolChoiceNone {
			payload["tool_choice"] = "none"
		}
	}
	if req.Effort != "" {
		payload["reasoning"] = map[string]any{"effort": req.Effort}
	}
	if req.MaxTokens > 0 {
		payload["max_output_tokens"] = req.MaxTokens
	}
	return payload
}

func firstUserText(messages []Message) string {
	for _, m := range messages {
		if m.Role != "user" {
			continue
		}
		for _, p := range m.Parts {
			if p.Kind == PartText {
				return p.Text
			}
		}
	}
	return ""
}

func openAIResponsesInput(messages []Message) []any {
	var out []any
	for _, m := range messages {
		if m.Role == "assistant" {
			for _, p := range m.Parts {
				switch p.Kind {
				case PartReasoning:
					if p.Reasoning != nil && len(p.Reasoning.Raw) > 0 {
						var item any
						if json.Unmarshal(p.Reasoning.Raw, &item) == nil {
							out = append(out, item)
						}
					}
				case PartText:
					if p.Text != "" {
						out = append(out, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": p.Text}}})
					}
				case PartToolUse:
					if p.ToolUse != nil {
						args := "{}"
						if len(p.ToolUse.Args) > 0 {
							args = string(p.ToolUse.Args)
						}
						out = append(out, map[string]any{"type": "function_call", "call_id": p.ToolUse.ID, "name": p.ToolUse.Name, "arguments": args})
					}
				}
			}
			continue
		}
		allText := true
		for _, p := range m.Parts {
			if p.Kind != PartText {
				allText = false
				break
			}
		}
		if allText {
			content := make([]any, 0, len(m.Parts))
			for _, p := range m.Parts {
				content = append(content, map[string]any{"type": "input_text", "text": p.Text})
			}
			out = append(out, map[string]any{"type": "message", "role": "user", "content": content})
			continue
		}
		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				out = append(out, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": p.Text}}})
			case PartToolResult:
				if p.ToolResult != nil {
					out = append(out, map[string]any{"type": "function_call_output", "call_id": p.ToolResult.ToolUseID, "output": p.ToolResult.Content})
				}
			}
		}
	}
	return out
}

// Responses uses item IDs for fragments and call IDs for tool results.
// A provider may send fragments before the start or reuse an output index.
// Keep only identities of closed items, and buffer only pre-start fragments.
type responseCalls map[int]*responseCall

type responseCall struct {
	itemID, callID, name string
	pending              strings.Builder
	fragments            maphash.Hash // Compare final arguments without retaining a second copy.
	closed               map[string]bool
	awaitingSnapshot     bool
}

func (calls responseCalls) event(kind EventKind, index int, itemID, callID, name, args string, yield func(Event, error) bool) bool {
	c := calls[index]
	if c == nil {
		c = &responseCall{}
		calls[index] = c
	}
	reject := func() bool {
		yield(Event{}, streamProtocolErrorf("openai responses: mismatched function call item"))
		return false
	}
	if itemID != "" && c.closed[itemID] {
		return true // Repeated final snapshot or stale fragment.
	}
	if c.awaitingSnapshot {
		// An argument-done marker without a snapshot still permits a
		// later output_item.done to supply the authoritative arguments.
		if kind == EventToolCallStart && itemID != "" && c.itemID != "" && itemID != c.itemID {
			if !calls.event(EventToolCallEnd, index, c.itemID, "", "", "", yield) {
				return false
			}
		} else if kind == EventToolCallArgsDelta && (itemID == "" || itemID == c.itemID) {
			return true
		}
	}
	if itemID == "" && len(c.closed) > 0 {
		if c.callID == "" && kind != EventToolCallStart {
			return true
		}
		return reject() // Can't disambiguate a reused index.
	}
	if c.itemID != "" && itemID != "" && c.itemID != itemID {
		return reject()
	}
	if itemID != "" {
		c.itemID = itemID
	}
	switch kind {
	case EventToolCallStart:
		if callID == "" {
			callID = c.itemID
		}
		if callID == "" || name == "" {
			return reject()
		}
		if c.callID != "" {
			if c.callID != callID || c.name != name {
				return reject()
			}
			return true
		}
		c.callID, c.name = callID, name
		if !yield(Event{Kind: kind, ToolCall: &ToolCallDelta{Index: index, ID: callID, Name: name}}, nil) {
			return false
		}
		if c.pending.Len() == 0 {
			return true
		}
		kind, args = EventToolCallArgsDelta, c.pending.String()
		c.pending.Reset()
	case EventToolCallArgsDelta:
		if c.callID == "" {
			c.pending.WriteString(args)
			return args == "" || yield(Event{Kind: eventBufferedOutput}, nil)
		}
	case EventToolCallEnd:
		if c.callID == "" || callID != "" && callID != c.callID {
			return reject()
		}
		if c.closed == nil {
			c.closed = make(map[string]bool)
		}
		// The end event still replaces the consumer's arguments. Only a
		// different snapshot extends the idle window.
		if args != "" && c.fragments.Sum64() != maphash.String(c.fragments.Seed(), args) && !yield(Event{Kind: eventBufferedOutput}, nil) {
			return false
		}
		c.fragments.Reset()
		c.closed[c.itemID] = true
		c.awaitingSnapshot = false
		c.callID, c.name, c.itemID = "", "", ""
	}
	if kind == EventToolCallArgsDelta {
		c.fragments.WriteString(args)
	}
	return yield(Event{Kind: kind, ToolCall: &ToolCallDelta{Index: index, ID: itemID, Args: args}}, nil)
}

// On Magpie Astra a different task in the same user message can
// invalidate the entire change prefix. Give the shared repository and change
// their own message on the wire. History and checkpoints keep the original
// three parts, including their cache marks, for other endpoints and retries.
func splitAstraReviewPrefix(messages []Message) []Message {
	if len(messages) == 0 || messages[0].Role != "user" {
		return messages
	}
	p := messages[0].Parts
	if len(p) != 3 || !p[1].Cache || p[0].Kind != PartText || p[1].Kind != PartText || p[2].Kind != PartText || p[2].Text == "" {
		return messages
	}
	out := make([]Message, len(messages)+1)
	out[0] = Message{Role: "user", Parts: p[:2:2]}
	out[1] = Message{Role: "user", Parts: p[2:]}
	copy(out[2:], messages[1:])
	return out
}

func (c *Client) streamOpenAIResponses(ctx context.Context, req Request) iter.Seq2[Event, error] {
	withReasoning := req.Effort != "" && !c.isFieldRejected(ProtocolOpenAIResponses, "reasoning", req.Model)
	payloadReq := req
	if c.magpieAstraCache(req.Model) {
		payloadReq.Messages = splitAstraReviewPrefix(req.Messages)
	}
	if !withReasoning {
		payloadReq.Effort = ""
	}
	payload := openAIResponsesPayload(payloadReq)
	session := effectiveSessionID(req)
	idle := c.idleTimeout(req.IdleTimeout)
	resp, err := c.post(ctx, ProtocolOpenAIResponses, payload, session, idle)
	var e *HTTPError
	if withReasoning && errors.As(err, &e) && e.responsesReasoningRejected {
		delete(payload, "reasoning")
		resp, err = c.post(ctx, ProtocolOpenAIResponses, payload, session, idle)
		if err == nil {
			c.markFieldRejected(ProtocolOpenAIResponses, "reasoning", req.Model)
		}
	}
	if err != nil {
		return func(yield func(Event, error) bool) { yield(Event{}, err) }
	}
	finished := false
	calls := responseCalls{}
	return iterateSSE(ctx, resp, idle, func() bool { return finished }, func(msg sseMessage, yield func(Event, error) bool) bool {
		if msg.Data == "" || msg.Data == "[DONE]" {
			return true
		}
		var ev struct {
			Type        string          `json:"type"`
			Delta       string          `json:"delta"`
			Arguments   string          `json:"arguments"`
			ItemID      string          `json:"item_id"`
			OutputIndex int             `json:"output_index"`
			Item        json.RawMessage `json:"item"`
			Response    struct {
				Error *struct {
					Type string `json:"type"`
					Code any    `json:"code"`
				} `json:"error"`
				Usage *struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					InputTokensDetails struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
					OutputTokensDetails struct {
						ReasoningTokens int `json:"reasoning_tokens"`
					} `json:"output_tokens_details"`
				} `json:"usage"`
			} `json:"response"`
			Error *struct {
				Type string `json:"type"`
				Code any    `json:"code"`
			} `json:"error"`
			Code any `json:"code"`
		}
		if err := json.Unmarshal([]byte(msg.Data), &ev); err != nil {
			yield(Event{}, streamProtocolErrorf("decode openai responses stream event: %w", err))
			return false
		}
		switch ev.Type {
		case "response.output_text.delta":
			return yield(Event{Kind: EventTextDelta, Text: ev.Delta}, nil)
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			r := &ReasoningBlock{Index: ev.OutputIndex, Protocol: ProtocolOpenAIResponses, TextDelta: ev.Delta}
			kind := EventReasoningDelta
			if ev.Type == "response.reasoning_summary_text.delta" {
				kind = eventReasoningSummaryDelta
			}
			return yield(Event{Kind: kind, Text: ev.Delta, Reasoning: r}, nil)
		case "response.output_item.added", "response.output_item.done":
			var item struct {
				ID                string `json:"id"`
				Type              string `json:"type"`
				CallID            string `json:"call_id"`
				Name              string `json:"name"`
				Arguments         string `json:"arguments"`
				EncryptedContent  string `json:"encrypted_content"`
				EncryptedContents string `json:"encrypted_contents"`
			}
			if err := json.Unmarshal(ev.Item, &item); err != nil {
				yield(Event{}, streamProtocolErrorf("decode openai responses output item: %w", err))
				return false
			}
			if item.Type == "function_call" {
				kind := EventToolCallStart
				if ev.Type == "response.output_item.done" {
					kind = EventToolCallEnd
				}
				return calls.event(kind, ev.OutputIndex, item.ID, item.CallID, item.Name, item.Arguments, yield)
			}
			if item.Type == "reasoning" && ev.Type == "response.output_item.done" {
				encrypted := item.EncryptedContent
				if encrypted == "" {
					encrypted = item.EncryptedContents
				}
				r := &ReasoningBlock{Index: ev.OutputIndex, Protocol: ProtocolOpenAIResponses, EncryptedContent: encrypted, Raw: ev.Item, Complete: true}
				return yield(Event{Kind: EventReasoningDelta, Reasoning: r}, nil)
			}
		case "response.function_call_arguments.delta":
			return calls.event(EventToolCallArgsDelta, ev.OutputIndex, ev.ItemID, "", "", ev.Delta, yield)
		case "response.function_call_arguments.done":
			if ev.Arguments == "" {
				c := calls[ev.OutputIndex]
				if c != nil && c.callID != "" && (ev.ItemID == "" || ev.ItemID == c.itemID) {
					c.awaitingSnapshot = true
					return true
				}
			}
			return calls.event(EventToolCallEnd, ev.OutputIndex, ev.ItemID, "", "", ev.Arguments, yield)
		case "response.incomplete", "response.completed", "response.failed", "error":
			if usage := ev.Response.Usage; usage != nil {
				input := max(0, usage.InputTokens)
				cached := min(input, max(0, usage.InputTokensDetails.CachedTokens))
				u := &Usage{
					UncachedInput: input - cached,
					CacheRead:     cached,
					Output:        usage.OutputTokens,
					Reasoning:     usage.OutputTokensDetails.ReasoningTokens,
				}
				if !yield(Event{Kind: EventUsage, Usage: u}, nil) {
					return false
				}
			}
			if ev.Type == "response.completed" || ev.Type == "response.incomplete" {
				for _, call := range calls {
					if call.pending.Len() != 0 {
						yield(Event{}, streamProtocolErrorf("openai responses: function call arguments without a start"))
						return false
					}
				}
				finished = true
				return yield(Event{Kind: EventDone, StopReason: strings.TrimPrefix(ev.Type, "response.")}, nil)
			}
			summary := SanitizeErrorBodyWithSecrets(msg.Data, apiKey(c.Provider))
			if summary == "" {
				summary = ev.Type
			}
			errType, errCode := "", ""
			if ev.Response.Error != nil {
				errType = ev.Response.Error.Type
				if ev.Response.Error.Code != nil {
					errCode = fmt.Sprint(ev.Response.Error.Code)
				}
			}
			if ev.Error != nil {
				if errType == "" {
					errType = ev.Error.Type
				}
				if errCode == "" && ev.Error.Code != nil {
					errCode = fmt.Sprint(ev.Error.Code)
				}
			}
			if errCode == "" && ev.Code != nil {
				errCode = fmt.Sprint(ev.Code)
			}
			yield(Event{}, newStreamError("openai responses stream error", errType, errCode, summary, apiKey(c.Provider), msg.Data))
			return false
		}
		return true
	})
}
