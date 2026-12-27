package llm

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

// NeedsBoundedOutput identifies Chat routes where the gateway's implicit
// completion limit can be much larger than a useful review turn. Match the
// upstream model, including under group prefixes, never the selection alias.
func (c *Client) NeedsBoundedOutput(model string) bool {
	return (c.Provider.Protocol == "" || c.Provider.Protocol == ProtocolOpenAIChat) && isDeepSeekFlash(model)
}

// ToolChoiceNoneBreaksCache identifies Chat routes where sending
// tool_choice="none" strips historical reasoning_content or invalidates the
// KV prefix on the server, so callers should enforce tool-free turns locally.
func (c *Client) ToolChoiceNoneBreaksCache(model string) bool {
	return (c.Provider.Protocol == "" || c.Provider.Protocol == ProtocolOpenAIChat) && isDeepSeekFlash(model)
}

func isDeepSeekFlash(model string) bool {
	return strings.EqualFold(model[strings.LastIndexByte(model, '/')+1:], "deepseek-v4.1-flash")
}

func supportsChatCacheKey(p Provider, model string) bool {
	base := model[strings.LastIndexByte(model, '/')+1:]
	return strings.HasPrefix(strings.ToLower(base), "grok-") ||
		isDeepSeekFlash(model) ||
		p.Name == store.LocalMagpieProviderName
}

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
		if isDeepSeekFlash(req.Model) {
			// DeepSeek Chat uses max_tokens for reasoning and visible text.
			payload["max_tokens"] = req.MaxTokens
			// A stream replay can clear low effort. Omitting it would
			// select the upstream high default on a bounded turn.
			if req.Effort == "" {
				payload["reasoning_effort"] = "low"
			}
		} else {
			payload["max_completion_tokens"] = req.MaxTokens
		}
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
	idle := c.idleTimeout(req.IdleTimeout)
	// Grok, DeepSeek Flash, and local Magpie routes support prompt_cache_key
	// for sticky cache affinity on Chat Completions. Other compatible endpoints
	// can reject unknown fields, so keep their request shape intact.
	withKey := supportsChatCacheKey(c.Provider, req.Model) && !c.isFieldRejected(ProtocolOpenAIChat, "prompt_cache_key", req.Model)
	if withKey {
		payload["prompt_cache_key"] = session
	}
	withEffort := payload["reasoning_effort"] != nil && !c.isFieldRejected(ProtocolOpenAIChat, "reasoning_effort", req.Model)
	if !withEffort {
		delete(payload, "reasoning_effort")
	}
	var resp *http.Response
	var err error
	droppedKey := false
	droppedEffort := false
	for attempt := 0; attempt < 3; attempt++ {
		resp, err = c.post(ctx, ProtocolOpenAIChat, payload, session, idle)
		if err == nil {
			if droppedKey {
				c.markFieldRejected(ProtocolOpenAIChat, "prompt_cache_key", req.Model)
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
	var openCalls chatToolStream
	finishReason := ""
	finished := false
	var hasContent, hasReasoning, answerStarted bool
	// A partially identified call is output, but is not a callable tool.
	// Carry that fact on the diagnostic without flushing arguments or
	// emitting a synthetic event to stream consumers.
	failure := func(data string) *StreamError {
		err := chatStreamError(data, apiKey(c.Provider))
		err.answerStarted = answerStarted
		return err
	}
	var usage chatUsageAccumulator
	return iterateSSE(ctx, resp, idle, func() bool { return finished }, func(msg sseMessage, yield func(Event, error) bool) bool {
		if msg.Event == "error" && (msg.Data == "" || msg.Data == "[DONE]") {
			yield(Event{}, failure(msg.Data))
			return false
		}
		if msg.Data == "" {
			return true
		}
		if msg.Data == "[DONE]" {
			finished = true
			if finishReason == "" && usage.sent == (Usage{}) {
				if len(openCalls.order) > 0 {
					yield(Event{}, &StreamClosedError{Truncated: true, Reason: "stream ended mid-tool-call without finish_reason or usage"})
					return false
				}
				if hasReasoning && !hasContent {
					yield(Event{}, &StreamClosedError{Truncated: true, Reason: "stream ended mid-reasoning without finish_reason or usage"})
					return false
				}
			}
			if !openCalls.flush(true, yield) {
				return false
			}
			stop := finishReason
			if stop == "" {
				stop = "stop"
			}
			return yield(Event{Kind: EventDone, StopReason: stop}, nil)
		}
		var chunk struct {
			Error   json.RawMessage `json:"error"`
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
			Usage *chatUsage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(msg.Data), &chunk); err != nil {
			if msg.Event == "error" {
				yield(Event{}, failure(msg.Data))
				return false
			}
			yield(Event{}, streamProtocolErrorf("decode openai chat stream event: %w", err))
			return false
		}
		// Even a failed request can carry a final usage record. Report it
		// before the terminal error and never emit choices from that record.
		if chunk.Usage != nil {
			if delta := usage.add(*chunk.Usage); delta != (Usage{}) {
				if !yield(Event{Kind: EventUsage, Usage: &delta}, nil) {
					return false
				}
			}
		}
		if msg.Event == "error" || len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			yield(Event{}, failure(msg.Data))
			return false
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				hasContent = true
				answerStarted = answerStarted || strings.TrimSpace(choice.Delta.Content) != ""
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
				if !openCalls.delta(call.Index, call.ID, call.Function.Name, call.Function.Arguments, yield) {
					return false
				}
				answerStarted = answerStarted || len(openCalls.order) > 0
			}
			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
				if !openCalls.flush(true, yield) {
					return false
				}
			}
		}
		return true
	})
}

// A gateway can split a tool's ID, name and arguments across chunks.
// Queue only incomplete starts and calls waiting behind them so interleaved
// deltas still create one complete start per index, in first-seen order.
type chatToolStream struct {
	calls   map[int]*chatTool
	order   []*chatTool
	started int
}

type chatTool struct {
	start   ToolCallDelta
	pending strings.Builder
	started bool
}

func (s *chatToolStream) delta(index int, id, name, args string, yield func(Event, error) bool) bool {
	if id == "" && name == "" && args == "" {
		return true
	}
	c := s.calls[index]
	if c == nil {
		if s.calls == nil {
			s.calls = make(map[int]*chatTool)
		}
		c = &chatTool{start: ToolCallDelta{Index: index}}
		s.calls[index] = c
		s.order = append(s.order, c)
	}
	if id != "" && c.start.ID != "" && id != c.start.ID || name != "" && c.start.Name != "" && name != c.start.Name {
		yield(Event{}, streamProtocolErrorf("openai chat: conflicting tool call identity"))
		return false
	}
	if !c.started {
		newIdentity := c.start.ID == "" && id != "" || c.start.Name == "" && name != ""
		if c.start.ID == "" {
			c.start.ID = id
		}
		if c.start.Name == "" {
			c.start.Name = name
		}
		if !s.flush(false, yield) {
			return false
		}
		if !c.started {
			c.pending.WriteString(args)
			return !newIdentity && args == "" || yield(Event{Kind: eventBufferedOutput}, nil)
		}
	}
	return args == "" || yield(Event{Kind: EventToolCallArgsDelta, ToolCall: &ToolCallDelta{Index: index, Args: args}}, nil)
}

func (s *chatToolStream) flush(finish bool, yield func(Event, error) bool) bool {
	for s.started < len(s.order) {
		c := s.order[s.started]
		if c.start.ID == "" || c.start.Name == "" {
			if !finish {
				break
			}
			yield(Event{}, streamProtocolErrorf("openai chat: incomplete tool call identity"))
			return false
		}
		if !yield(Event{Kind: EventToolCallStart, ToolCall: &c.start}, nil) {
			return false
		}
		c.started = true
		s.started++
		if c.pending.Len() > 0 {
			args := &ToolCallDelta{Index: c.start.Index, Args: c.pending.String()}
			c.pending.Reset()
			if !yield(Event{Kind: EventToolCallArgsDelta, ToolCall: args}, nil) {
				return false
			}
		}
	}
	if finish {
		for _, c := range s.order {
			if !yield(Event{Kind: EventToolCallEnd, ToolCall: &ToolCallDelta{Index: c.start.Index}}, nil) {
				return false
			}
		}
		*s = chatToolStream{}
	}
	return true
}

type chatUsage struct {
	PromptTokens          int  `json:"prompt_tokens"`
	CompletionTokens      int  `json:"completion_tokens"`
	PromptCacheHitTokens  *int `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens *int `json:"prompt_cache_miss_tokens"`
	PromptTokensDetails   struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u chatUsage) normalized() Usage {
	// Gateways can expose both the OpenAI and DeepSeek counters. They
	// describe the same input and must never be added together.
	var hit, miss int
	if u.PromptCacheHitTokens != nil {
		hit = max(0, *u.PromptCacheHitTokens)
	}
	if u.PromptCacheMissTokens != nil {
		miss = max(0, *u.PromptCacheMissTokens)
	}
	total := u.PromptTokens
	if total == 0 && u.PromptCacheHitTokens != nil && u.PromptCacheMissTokens != nil {
		total = hit + miss
	}
	if cached := u.PromptTokensDetails.CachedTokens; cached != nil {
		hit = max(0, *cached)
	} else if u.PromptCacheHitTokens == nil && u.PromptCacheMissTokens != nil && *u.PromptCacheMissTokens >= 0 && total > 0 {
		hit = max(0, total-miss)
	}
	if total > 0 {
		hit = min(hit, total)
		miss = total - hit
	}
	return Usage{UncachedInput: miss, CacheRead: hit, Output: u.CompletionTokens, Reasoning: u.CompletionTokensDetails.ReasoningTokens}
}

// Chat usage records are cumulative but may contain only some counters.
// Merge the native hit and miss counters independently. An explicitly
// reported cached_tokens (including zero) takes precedence on later frames.
type chatUsageAccumulator struct {
	totals chatUsage
	sent   Usage
}

func (a *chatUsageAccumulator) add(u chatUsage) Usage {
	t := &a.totals
	t.PromptTokens = max(t.PromptTokens, u.PromptTokens)
	if n := u.PromptCacheHitTokens; n != nil && (t.PromptCacheHitTokens == nil || *n > *t.PromptCacheHitTokens) {
		t.PromptCacheHitTokens = n
	}
	if n := u.PromptCacheMissTokens; n != nil && (t.PromptCacheMissTokens == nil || *n > *t.PromptCacheMissTokens) {
		t.PromptCacheMissTokens = n
	}
	if u.PromptTokensDetails.CachedTokens != nil {
		t.PromptTokensDetails = u.PromptTokensDetails
	}
	t.CompletionTokens = max(t.CompletionTokens, u.CompletionTokens)
	t.CompletionTokensDetails.ReasoningTokens = max(t.CompletionTokensDetails.ReasoningTokens, u.CompletionTokensDetails.ReasoningTokens)
	current := t.normalized()
	// Either input counter can decrease as the provider refines the split.
	delta := Usage{
		UncachedInput: current.UncachedInput - a.sent.UncachedInput,
		CacheRead:     current.CacheRead - a.sent.CacheRead,
		Output:        current.Output - a.sent.Output,
		Reasoning:     current.Reasoning - a.sent.Reasoning,
	}
	a.sent = current
	return delta
}

// A gateway may report an upstream error after the HTTP 200 headers, even
// after sending some text. Never accept that partial answer as a final reply.
func chatStreamError(data, key string) *StreamError {
	var fields map[string]any
	_ = json.Unmarshal([]byte(data), &fields)
	if nested, ok := fields["error"].(map[string]any); ok {
		fields = nested
	}
	return newStreamError("openai chat stream error", stringField(fields, "type"), codeField(fields, "code"), SanitizeErrorBodyWithSecrets(data, key), key, data)
}
