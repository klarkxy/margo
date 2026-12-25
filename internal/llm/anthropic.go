package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
)

func effortBudget(effort string) int {
	switch strings.ToLower(effort) {
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high":
		return 24576
	default:
		return 0
	}
}

func anthropicPayload(req Request) map[string]any {
	return anthropicPayloadWithOptions(req, true)
}

func anthropicPayloadWithOptions(req Request, includeThinking bool) map[string]any {
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = 16384
	}
	payload := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"stream":     true,
		"system": []any{map[string]any{
			"type":          "text",
			"text":          req.System,
			"cache_control": map[string]any{"type": "ephemeral"},
		}},
		"messages": anthropicMessagesWithOptions(req.Messages, includeThinking),
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "input_schema": rawSchema(t.Schema)})
		}
		payload["tools"] = tools
		if req.ToolChoice == ToolChoiceNone {
			payload["tool_choice"] = map[string]any{"type": "none"}
		}
	}
	if includeThinking {
		if budget := effortBudget(req.Effort); budget > 0 {
			payload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
			if maxTokens <= budget {
				payload["max_tokens"] = budget + 1024
			}
		}
	}
	return payload
}

// Anthropic allows at most 4 cache_control breakpoints per request; the system
// prompt uses 1, leaving 3 for messages.
const maxAnthropicMessageBreakpoints = 3

func anthropicMessages(messages []Message) []any {
	return anthropicMessagesWithOptions(messages, true)
}

func anthropicMessagesWithOptions(messages []Message, includeThinking bool) []any {
	out := make([]any, 0, len(messages))
	var lastCacheable map[string]any
	var explicitCached []map[string]any
	for _, m := range messages {
		blocks := make([]any, 0, len(m.Parts))
		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				if p.Text == "" {
					continue
				}
				b := map[string]any{"type": "text", "text": p.Text}
				if p.Cache {
					explicitCached = append(explicitCached, b)
				}
				blocks = append(blocks, b)
				lastCacheable = b
			case PartToolUse:
				if p.ToolUse == nil {
					continue
				}
				input := any(map[string]any{})
				if len(p.ToolUse.Args) > 0 {
					var v any
					if json.Unmarshal(p.ToolUse.Args, &v) == nil {
						input = v
					}
				}
				b := map[string]any{"type": "tool_use", "id": p.ToolUse.ID, "name": p.ToolUse.Name, "input": input}
				if p.Cache {
					explicitCached = append(explicitCached, b)
				}
				blocks = append(blocks, b)
				lastCacheable = b
			case PartToolResult:
				if p.ToolResult == nil {
					continue
				}
				b := map[string]any{"type": "tool_result", "tool_use_id": p.ToolResult.ToolUseID, "content": p.ToolResult.Content}
				if p.ToolResult.IsError {
					b["is_error"] = true
				}
				if p.Cache {
					explicitCached = append(explicitCached, b)
				}
				blocks = append(blocks, b)
				lastCacheable = b
			case PartReasoning:
				if !includeThinking || p.Reasoning == nil || (p.Reasoning.Protocol != "" && p.Reasoning.Protocol != ProtocolAnthropic) {
					continue
				}
				var b map[string]any
				if len(p.Reasoning.Raw) > 0 && json.Unmarshal(p.Reasoning.Raw, &b) == nil {
				} else {
					b = map[string]any{"type": "thinking", "thinking": p.Reasoning.Text, "signature": p.Reasoning.Signature}
				}
				blocks = append(blocks, b)
			}
		}
		if len(blocks) == 0 {
			continue
		}
		out = append(out, map[string]any{"role": m.Role, "content": blocks})
	}
	limit := maxAnthropicMessageBreakpoints
	if lastCacheable != nil {
		limit--
	}
	if len(explicitCached) > limit {
		explicitCached = explicitCached[len(explicitCached)-limit:]
	}
	for _, b := range explicitCached {
		b["cache_control"] = map[string]any{"type": "ephemeral"}
	}
	if lastCacheable != nil {
		lastCacheable["cache_control"] = map[string]any{"type": "ephemeral"}
	}
	return out
}

type anthropicBlockState struct {
	typeName  string
	reasoning ReasoningBlock
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	OutputTokensDetails      struct {
		ThinkingTokens int `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

func (c *Client) streamAnthropic(ctx context.Context, req Request) iter.Seq2[Event, error] {
	thinkingRejected := c.isFieldRejected(ProtocolAnthropic, "thinking", req.Model)
	withThinking := effortBudget(req.Effort) > 0 && !thinkingRejected
	payloadReq := req
	if !withThinking {
		payloadReq.Effort = ""
	}
	payload := anthropicPayloadWithOptions(payloadReq, !thinkingRejected)
	session := effectiveSessionID(req)
	resp, err := c.post(ctx, ProtocolAnthropic, payload, session)
	var e *HTTPError
	if withThinking && errors.As(err, &e) && e.anthropicThinkingRejected {
		noEffortReq := req
		noEffortReq.Effort = ""
		payload = anthropicPayloadWithOptions(noEffortReq, false)
		resp, err = c.post(ctx, ProtocolAnthropic, payload, session)
		if err == nil {
			c.markFieldRejected(ProtocolAnthropic, "thinking", req.Model)
		}
	}
	if err != nil {
		return func(yield func(Event, error) bool) { yield(Event{}, err) }
	}
	blocks := map[int]*anthropicBlockState{}
	finished := false
	var sentInput, sentCacheRead, sentCacheWrite int
	return iterateSSE(ctx, resp, c.idleTimeout(req.IdleTimeout), func() bool { return finished }, func(msg sseMessage, yield func(Event, error) bool) bool {
		if msg.Data == "" || msg.Data == "[DONE]" {
			return true
		}
		var ev struct {
			Type         string          `json:"type"`
			Index        int             `json:"index"`
			ContentBlock json.RawMessage `json:"content_block"`
			Delta        json.RawMessage `json:"delta"`
			Message      *struct {
				Usage *anthropicUsage `json:"usage"`
			} `json:"message"`
			Usage anthropicUsage `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(msg.Data), &ev); err != nil {
			return yield(Event{}, fmt.Errorf("decode anthropic stream event: %w", err))
		}
		if ev.Error != nil {
			yield(Event{}, &StreamError{
				Prefix:  "anthropic stream error",
				Type:    ev.Error.Type,
				Summary: SanitizeErrorTextWithSecrets(ev.Error.Message, apiKey(c.Provider)),
			})
			return false
		}
		switch ev.Type {
		case "message_start":
			startUsage := ev.Usage
			if ev.Message != nil && ev.Message.Usage != nil {
				startUsage.InputTokens = max(startUsage.InputTokens, ev.Message.Usage.InputTokens)
				startUsage.CacheReadInputTokens = max(startUsage.CacheReadInputTokens, ev.Message.Usage.CacheReadInputTokens)
				startUsage.CacheCreationInputTokens = max(startUsage.CacheCreationInputTokens, ev.Message.Usage.CacheCreationInputTokens)
			}
			deltaIn := max(0, startUsage.InputTokens-sentInput)
			deltaRead := max(0, startUsage.CacheReadInputTokens-sentCacheRead)
			deltaWrite := max(0, startUsage.CacheCreationInputTokens-sentCacheWrite)
			if deltaIn != 0 || deltaRead != 0 || deltaWrite != 0 {
				sentInput += deltaIn
				sentCacheRead += deltaRead
				sentCacheWrite += deltaWrite
				u := &Usage{UncachedInput: deltaIn, CacheRead: deltaRead, CacheWrite: deltaWrite}
				if !yield(Event{Kind: EventUsage, Usage: u}, nil) {
					return false
				}
			}
		case "content_block_start":
			var block struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			_ = json.Unmarshal(ev.ContentBlock, &block)
			st := &anthropicBlockState{typeName: block.Type}
			if block.Type == "thinking" {
				st.reasoning = ReasoningBlock{Index: ev.Index, Protocol: ProtocolAnthropic}
			}
			if block.Type == "redacted_thinking" {
				r := &ReasoningBlock{Index: ev.Index, Protocol: ProtocolAnthropic, Raw: append([]byte(nil), ev.ContentBlock...), Complete: true}
				return yield(Event{Kind: EventReasoningDelta, Reasoning: r}, nil)
			}
			blocks[ev.Index] = st
			if block.Type == "tool_use" {
				return yield(Event{Kind: EventToolCallStart, ToolCall: &ToolCallDelta{Index: ev.Index, ID: block.ID, Name: block.Name}}, nil)
			}
		case "content_block_delta":
			var delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
			}
			_ = json.Unmarshal(ev.Delta, &delta)
			st := blocks[ev.Index]
			switch delta.Type {
			case "text_delta":
				return yield(Event{Kind: EventTextDelta, Text: delta.Text}, nil)
			case "thinking_delta":
				if st != nil {
					st.reasoning.Text += delta.Thinking
				}
				return yield(Event{Kind: EventReasoningDelta, Text: delta.Thinking, Reasoning: &ReasoningBlock{Index: ev.Index, Protocol: ProtocolAnthropic, TextDelta: delta.Thinking}}, nil)
			case "signature_delta":
				if st != nil {
					st.reasoning.Signature += delta.Signature
				}
				return yield(Event{Kind: EventReasoningDelta, Reasoning: &ReasoningBlock{Index: ev.Index, Protocol: ProtocolAnthropic, SignatureDelta: delta.Signature}}, nil)
			case "input_json_delta":
				return yield(Event{Kind: EventToolCallArgsDelta, ToolCall: &ToolCallDelta{Index: ev.Index, Args: delta.PartialJSON}}, nil)
			}
		case "content_block_stop":
			st := blocks[ev.Index]
			if st == nil {
				return true
			}
			delete(blocks, ev.Index)
			if st.typeName == "tool_use" {
				return yield(Event{Kind: EventToolCallEnd, ToolCall: &ToolCallDelta{Index: ev.Index}}, nil)
			}
			if st.typeName == "thinking" {
				r := st.reasoning
				r.Complete = true
				return yield(Event{Kind: EventReasoningDelta, Reasoning: &r}, nil)
			}
		case "message_delta":
			var delta struct {
				StopReason string `json:"stop_reason"`
			}
			_ = json.Unmarshal(ev.Delta, &delta)
			deltaIn := max(0, ev.Usage.InputTokens-sentInput)
			deltaRead := max(0, ev.Usage.CacheReadInputTokens-sentCacheRead)
			deltaWrite := max(0, ev.Usage.CacheCreationInputTokens-sentCacheWrite)
			if deltaIn != 0 || deltaRead != 0 || deltaWrite != 0 {
				sentInput += deltaIn
				sentCacheRead += deltaRead
				sentCacheWrite += deltaWrite
				u := &Usage{UncachedInput: deltaIn, CacheRead: deltaRead, CacheWrite: deltaWrite}
				if !yield(Event{Kind: EventUsage, Usage: u}, nil) {
					return false
				}
			}
			if ev.Usage.OutputTokens != 0 || ev.Usage.OutputTokensDetails.ThinkingTokens != 0 {
				if !yield(Event{Kind: EventUsage, Usage: &Usage{Output: ev.Usage.OutputTokens, Reasoning: ev.Usage.OutputTokensDetails.ThinkingTokens}}, nil) {
					return false
				}
			}
			if delta.StopReason != "" {
				if !yield(Event{Kind: EventDone, StopReason: delta.StopReason}, nil) {
					return false
				}
			}
		case "message_stop":
			finished = true
		}
		return true
	})
}

func PromptCacheKey(system, repoContext string) string {
	sum := sha256.Sum256([]byte(system + repoContext))
	return hex.EncodeToString(sum[:])[:32]
}
