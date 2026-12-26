package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
)

func openAIChatPayload(req Request) map[string]any {
	payload := map[string]any{
		"model":    req.Model,
		"stream":   true,
		"messages": openAIChatMessages(req),
		"stream_options": map[string]any{
			"include_usage": true,
		},
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  rawSchema(t.Schema),
				},
			})
		}
		payload["tools"] = tools
		if req.ToolChoice == ToolChoiceNone {
			payload["tool_choice"] = "none"
		}
	}
	if req.Effort != "" {
		payload["reasoning_effort"] = req.Effort
	}
	if req.MaxTokens > 0 {
		payload["max_completion_tokens"] = req.MaxTokens
	}
	return payload
}

func textPartsContent(parts []Part) []any {
	content := make([]any, 0, len(parts))
	for _, p := range parts {
		if p.Kind == PartText {
			content = append(content, map[string]any{"type": "text", "text": p.Text})
		}
	}
	return content
}

func openAIChatMessages(req Request) []any {
	out := []any{map[string]any{"role": "system", "content": req.System}}
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			msg := map[string]any{"role": "assistant"}
			var text string
			var reasoning string
			var calls []any
			for _, p := range m.Parts {
				switch p.Kind {
				case PartText:
					text += p.Text
				case PartReasoning:
					if p.Reasoning != nil && (p.Reasoning.Protocol == "" || p.Reasoning.Protocol == ProtocolOpenAIChat) {
						reasoning += p.Reasoning.Text
					}
				case PartToolUse:
					if p.ToolUse != nil {
						args := "{}"
						if len(p.ToolUse.Args) > 0 {
							args = string(p.ToolUse.Args)
						}
						calls = append(calls, map[string]any{
							"id":   p.ToolUse.ID,
							"type": "function",
							"function": map[string]any{
								"name":      p.ToolUse.Name,
								"arguments": args,
							},
						})
					}
				}
			}
			if text == "" {
				msg["content"] = nil
			} else {
				msg["content"] = text
			}
			if reasoning != "" {
				msg["reasoning_content"] = reasoning
			}
			if len(calls) > 0 {
				msg["tool_calls"] = calls
			}
			out = append(out, msg)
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
			out = append(out, map[string]any{"role": "user", "content": textPartsContent(m.Parts)})
			continue
		}
		var toolMsgs []map[string]any
		var texts []string
		for _, p := range m.Parts {
			switch p.Kind {
			case PartToolResult:
				if p.ToolResult != nil {
					toolMsgs = append(toolMsgs, map[string]any{
						"role":         "tool",
						"tool_call_id": p.ToolResult.ToolUseID,
						"content":      p.ToolResult.Content,
					})
				}
			case PartText:
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			}
		}
		if len(toolMsgs) > 0 {
			if len(texts) > 0 {
				joined := strings.Join(texts, "\n\n")
				last := toolMsgs[len(toolMsgs)-1]
				if existing, _ := last["content"].(string); existing != "" {
					last["content"] = existing + "\n\n" + joined
				} else {
					last["content"] = joined
				}
			}
			for _, tm := range toolMsgs {
				out = append(out, tm)
			}
			continue
		}
		if len(texts) > 0 {
			out = append(out, map[string]any{"role": "user", "content": textPartsContent(m.Parts)})
		}
	}
	return out
}

func fieldRejectedError(body []byte, field string) bool {
	var failure struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
		Detail []struct {
			Loc []any `json:"loc"`
		} `json:"detail"`
	}
	if json.Unmarshal(body, &failure) != nil {
		return false
	}
	if failure.Error.Param == field {
		return true
	}
	for _, detail := range failure.Detail {
		for _, loc := range detail.Loc {
			if loc == field {
				return true
			}
		}
	}
	return false
}

// isUnsupportedFieldError reports whether an HTTP 400/422 error body indicates
// that one of fields is unknown/unsupported as a request parameter (rather than
// an invalid enum value or a combination conflict with another parameter such
// as tool_choice or max_tokens).
func isUnsupportedFieldError(body []byte, sanitizedLower string, fields ...string) bool {
	var failure struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Param   string `json:"param"`
			Message string `json:"message"`
		} `json:"error"`
		Detail []struct {
			Type string `json:"type"`
			Loc  []any  `json:"loc"`
			Msg  string `json:"msg"`
		} `json:"detail"`
	}
	parsed := json.Unmarshal(body, &failure) == nil

	matchesField := func(s string) bool {
		lower := strings.ToLower(s)
		for _, f := range fields {
			if lower == f || strings.Contains(lower, f) {
				return true
			}
		}
		return false
	}

	paramMatch := false
	locMatch := false
	locExtra := false
	locValueErr := false
	msgLower := sanitizedLower
	if parsed {
		if failure.Error.Message != "" {
			msgLower = strings.ToLower(failure.Error.Message)
		}
		if failure.Error.Param != "" && matchesField(failure.Error.Param) {
			paramMatch = true
		}
		for _, detail := range failure.Detail {
			hit := false
			for _, loc := range detail.Loc {
				if s, ok := loc.(string); ok && matchesField(s) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
			locMatch = true
			dType := strings.ToLower(detail.Type)
			dMsg := strings.ToLower(detail.Msg)
			if strings.Contains(dType, "enum") || strings.Contains(dType, "literal") || strings.Contains(dType, "value_error") {
				locValueErr = true
			}
			if dType == "extra_forbidden" || containsAnySubstr(dMsg,
				"extra", "not permitted", "unknown", "unsupported", "unrecognized", "not allowed", "unexpected",
			) {
				locExtra = true
			}
		}
	}

	if !paramMatch && !locMatch && !matchesField(msgLower) {
		return false
	}
	if locValueErr {
		return false
	}
	if parsed {
		switch strings.ToLower(strings.TrimSpace(failure.Error.Code)) {
		case "invalid_value", "invalid_enum", "enum":
			return false
		}
	}
	// Reject value/range errors and cross-parameter conflicts so they never
	// disable effort/thinking permanently for the model.
	if containsAnySubstr(msgLower,
		"invalid value",
		"must be one of",
		"supported values",
		"allowed values",
		"valid values",
		"expected one of",
		"tool_choice",
		"cannot be used with",
		"cannot be combined",
		"max_tokens",
		"must be greater than",
		"must be less than",
		"at least",
		"minimum",
		"maximum",
	) {
		return false
	}

	if locExtra {
		return true
	}
	if parsed {
		switch strings.ToLower(strings.TrimSpace(failure.Error.Code)) {
		case "unknown_parameter", "unsupported_parameter", "extra_forbidden", "unrecognized_request_argument":
			return true
		}
	}
	return containsAnySubstr(msgLower,
		"unknown parameter",
		"unknown field",
		"unrecognized",
		"extra field",
		"extra inputs are not permitted",
		"unexpected keyword",
		"unexpected field",
		"additional properties are not allowed",
		"unsupported parameter",
		"unsupported field",
		"unsupported option",
		"not supported",
		"does not support",
		"not allowed",
		"not permitted",
	)
}

func containsAnySubstr(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func (c *Client) streamOpenAIChat(ctx context.Context, req Request) iter.Seq2[Event, error] {
	payload := openAIChatPayload(req)
	session := effectiveSessionID(req)
	// Grok supports the routing key on Chat Completions. Other compatible
	// endpoints can reject unknown fields, so keep their request shape intact.
	model := req.Model[strings.LastIndexByte(req.Model, '/')+1:]
	withKey := strings.HasPrefix(strings.ToLower(model), "grok-") && !c.chatCacheKeyRejected.Load()
	if withKey {
		payload["prompt_cache_key"] = session
	}
	withEffort := req.Effort != "" && !c.isFieldRejected(ProtocolOpenAIChat, "reasoning_effort", req.Model)
	if !withEffort {
		delete(payload, "reasoning_effort")
	}
	var resp *http.Response
	var err error
	droppedKey := false
	droppedEffort := false
	for attempt := 0; attempt < 3; attempt++ {
		resp, err = c.post(ctx, ProtocolOpenAIChat, payload, session)
		if err == nil {
			if droppedKey {
				c.chatCacheKeyRejected.Store(true)
			}
			if droppedEffort {
				c.markFieldRejected(ProtocolOpenAIChat, "reasoning_effort", req.Model)
			}
			break
		}
		var e *HTTPError
		if !errors.As(err, &e) {
			break
		}
		retried := false
		if withKey && e.chatCacheKeyRejected {
			delete(payload, "prompt_cache_key")
			withKey = false
			droppedKey = true
			retried = true
		}
		if withEffort && e.chatReasoningEffortRejected {
			delete(payload, "reasoning_effort")
			withEffort = false
			droppedEffort = true
			retried = true
		}
		if !retried {
			break
		}
	}
	if err != nil {
		return func(yield func(Event, error) bool) { yield(Event{}, err) }
	}
	openCalls := map[int]bool{}
	finishReason := ""
	finished := false
	hasContent := false
	hasReasoning := false
	hasToolCalls := false
	hasUsage := false
	return iterateSSE(ctx, resp, c.idleTimeout(req.IdleTimeout), func() bool { return finished }, func(msg sseMessage, yield func(Event, error) bool) bool {
		if msg.Data == "" {
			return true
		}
		if msg.Data == "[DONE]" {
			finished = true
			if finishReason == "" && !hasUsage {
				if len(openCalls) > 0 {
					yield(Event{}, &StreamClosedError{Truncated: true, Reason: "stream ended mid-tool-call without finish_reason or usage"})
					return false
				}
				if hasReasoning && !hasContent && !hasToolCalls {
					yield(Event{}, &StreamClosedError{Truncated: true, Reason: "stream ended mid-reasoning without finish_reason or usage"})
					return false
				}
			}
			stop := finishReason
			if stop == "" {
				stop = "stop"
			}
			return yield(Event{Kind: EventDone, StopReason: stop}, nil)
		}
		var chunk struct {
			Choices []struct {
				Index int `json:"index"`
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CompletionTokens    int `json:"completion_tokens"`
				PromptTokensDetails struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
				CompletionTokensDetails struct {
					ReasoningTokens int `json:"reasoning_tokens"`
				} `json:"completion_tokens_details"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(msg.Data), &chunk); err != nil {
			return yield(Event{}, fmt.Errorf("decode openai chat stream event: %w", err))
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				hasContent = true
				if !yield(Event{Kind: EventTextDelta, Text: choice.Delta.Content}, nil) {
					return false
				}
			}
			if choice.Delta.ReasoningContent != "" {
				hasReasoning = true
				r := &ReasoningBlock{Protocol: ProtocolOpenAIChat, TextDelta: choice.Delta.ReasoningContent}
				if !yield(Event{Kind: EventReasoningDelta, Text: choice.Delta.ReasoningContent, Reasoning: r}, nil) {
					return false
				}
			}
			for _, call := range choice.Delta.ToolCalls {
				hasToolCalls = true
				if !openCalls[call.Index] && (call.ID != "" || call.Function.Name != "") {
					openCalls[call.Index] = true
					if !yield(Event{Kind: EventToolCallStart, ToolCall: &ToolCallDelta{Index: call.Index, ID: call.ID, Name: call.Function.Name}}, nil) {
						return false
					}
				}
				if call.Function.Arguments != "" {
					if !yield(Event{Kind: EventToolCallArgsDelta, ToolCall: &ToolCallDelta{Index: call.Index, Args: call.Function.Arguments}}, nil) {
						return false
					}
				}
			}
			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
				for idx := range openCalls {
					delete(openCalls, idx)
					if !yield(Event{Kind: EventToolCallEnd, ToolCall: &ToolCallDelta{Index: idx}}, nil) {
						return false
					}
				}
			}
		}
		if chunk.Usage != nil {
			cached := chunk.Usage.PromptTokensDetails.CachedTokens
			uncached := chunk.Usage.PromptTokens - cached
			if uncached < 0 {
				uncached = 0
			}
			u := &Usage{
				UncachedInput: uncached,
				CacheRead:     cached,
				Output:        chunk.Usage.CompletionTokens,
				Reasoning:     chunk.Usage.CompletionTokensDetails.ReasoningTokens,
			}
			if u.Total() > 0 || u.Reasoning > 0 {
				hasUsage = true
			}
			if !yield(Event{Kind: EventUsage, Usage: u}, nil) {
				return false
			}
		}
		return true
	})
}
