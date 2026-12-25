package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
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

func (c *Client) streamOpenAIResponses(ctx context.Context, req Request) iter.Seq2[Event, error] {
	withReasoning := req.Effort != "" && !c.isFieldRejected(ProtocolOpenAIResponses, "reasoning", req.Model)
	payloadReq := req
	if !withReasoning {
		payloadReq.Effort = ""
	}
	payload := openAIResponsesPayload(payloadReq)
	session := effectiveSessionID(req)
	resp, err := c.post(ctx, ProtocolOpenAIResponses, payload, session)
	var e *HTTPError
	if withReasoning && errors.As(err, &e) && e.responsesReasoningRejected {
		delete(payload, "reasoning")
		resp, err = c.post(ctx, ProtocolOpenAIResponses, payload, session)
		if err == nil {
			c.markFieldRejected(ProtocolOpenAIResponses, "reasoning", req.Model)
		}
	}
	if err != nil {
		return func(yield func(Event, error) bool) { yield(Event{}, err) }
	}
	finished := false
	items := map[string]json.RawMessage{}
	return iterateSSE(ctx, resp, c.idleTimeout(req.IdleTimeout), func() bool { return finished }, func(msg sseMessage, yield func(Event, error) bool) bool {
		if msg.Data == "" || msg.Data == "[DONE]" {
			return true
		}
		var ev struct {
			Type        string          `json:"type"`
			Delta       string          `json:"delta"`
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
			return yield(Event{}, fmt.Errorf("decode openai responses stream event: %w", err))
		}
		switch ev.Type {
		case "response.output_text.delta":
			return yield(Event{Kind: EventTextDelta, Text: ev.Delta}, nil)
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			r := &ReasoningBlock{Index: ev.OutputIndex, Protocol: ProtocolOpenAIResponses, TextDelta: ev.Delta}
			return yield(Event{Kind: EventReasoningDelta, Text: ev.Delta, Reasoning: r}, nil)
		case "response.output_item.added", "response.output_item.done":
			var item struct {
				ID                string `json:"id"`
				Type              string `json:"type"`
				CallID            string `json:"call_id"`
				Name              string `json:"name"`
				EncryptedContent  string `json:"encrypted_content"`
				EncryptedContents string `json:"encrypted_contents"`
			}
			_ = json.Unmarshal(ev.Item, &item)
			if item.ID != "" {
				items[item.ID] = append([]byte(nil), ev.Item...)
			}
			if item.Type == "function_call" && ev.Type == "response.output_item.added" {
				id := item.CallID
				if id == "" {
					id = item.ID
				}
				return yield(Event{Kind: EventToolCallStart, ToolCall: &ToolCallDelta{Index: ev.OutputIndex, ID: id, Name: item.Name}}, nil)
			}
			if item.Type == "reasoning" && ev.Type == "response.output_item.done" {
				encrypted := item.EncryptedContent
				if encrypted == "" {
					encrypted = item.EncryptedContents
				}
				r := &ReasoningBlock{Index: ev.OutputIndex, Protocol: ProtocolOpenAIResponses, EncryptedContent: encrypted, Raw: append([]byte(nil), ev.Item...), Complete: true}
				return yield(Event{Kind: EventReasoningDelta, Reasoning: r}, nil)
			}
		case "response.function_call_arguments.delta":
			return yield(Event{Kind: EventToolCallArgsDelta, ToolCall: &ToolCallDelta{Index: ev.OutputIndex, ID: ev.ItemID, Args: ev.Delta}}, nil)
		case "response.function_call_arguments.done":
			return yield(Event{Kind: EventToolCallEnd, ToolCall: &ToolCallDelta{Index: ev.OutputIndex, ID: ev.ItemID}}, nil)
		case "response.incomplete", "response.completed":
			if ev.Response.Usage != nil {
				cached := ev.Response.Usage.InputTokensDetails.CachedTokens
				uncached := ev.Response.Usage.InputTokens - cached
				if uncached < 0 {
					uncached = 0
				}
				u := &Usage{
					UncachedInput: uncached,
					CacheRead:     cached,
					Output:        ev.Response.Usage.OutputTokens,
					Reasoning:     ev.Response.Usage.OutputTokensDetails.ReasoningTokens,
				}
				if !yield(Event{Kind: EventUsage, Usage: u}, nil) {
					return false
				}
			}
			finished = true
			stopReason := "completed"
			if ev.Type == "response.incomplete" {
				stopReason = "incomplete"
			}
			return yield(Event{Kind: EventDone, StopReason: stopReason}, nil)
		case "response.failed", "error":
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
			yield(Event{}, &StreamError{
				Prefix:  "openai responses stream error",
				Type:    errType,
				Code:    errCode,
				Summary: summary,
			})
			return false
		}
		return true
	})
}
