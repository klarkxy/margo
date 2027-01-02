package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
)

// NeedsBoundedOutput identifies Chat models where the implicit completion limit
// can be much larger than a useful review turn. Match the upstream model name,
// never the selection alias.
func (c *Client) NeedsBoundedOutput(model string) bool {
	return (c.Provider.Protocol == "" || c.Provider.Protocol == ProtocolOpenAIChat) && isDeepSeekFlash(model)
}

func isDeepSeekFlash(model string) bool {
	return strings.EqualFold(model[strings.LastIndexByte(model, '/')+1:], "deepseek-v4.1-flash")
}

type chatRequestBody struct {
	Model               string             `json:"model"`
	Messages            []chatWireMessage  `json:"messages"`
	Tools               []chatWireTool     `json:"tools,omitempty"`
	ToolChoice          string             `json:"tool_choice,omitempty"`
	Stream              bool               `json:"stream"`
	StreamOptions       *chatStreamOptions `json:"stream_options,omitempty"`
	ReasoningEffort     string             `json:"reasoning_effort,omitempty"`
	MaxTokens           int                `json:"max_tokens,omitempty"`
	MaxCompletionTokens int                `json:"max_completion_tokens,omitempty"`
	PromptCacheKey      string             `json:"prompt_cache_key,omitempty"`
}

type chatStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatWireMessage struct {
	Role             string             `json:"role"`
	Content          any                `json:"content,omitempty"`
	ReasoningContent *string            `json:"reasoning_content,omitempty"`
	ToolCalls        []chatWireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string             `json:"tool_call_id,omitempty"`
}

type chatTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatWireToolCall struct {
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function chatWireToolCallFunc `json:"function"`
}

type chatWireToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatWireTool struct {
	Type     string           `json:"type"`
	Function chatWireToolFunc `json:"function"`
}

type chatWireToolFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

func chatUserContent(parts []Part) any {
	if len(parts) == 1 {
		return parts[0].Text
	}
	out := make([]chatTextPart, len(parts))
	for i, p := range parts {
		out[i] = chatTextPart{Type: "text", Text: p.Text}
	}
	return out
}

func buildOpenAIChatMessages(req Request) []chatWireMessage {
	msgs := make([]chatWireMessage, 0, len(req.Messages)+1)
	if req.System != "" {
		msgs = append(msgs, chatWireMessage{Role: "system", Content: req.System})
	}
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			var text strings.Builder
			var reasoning strings.Builder
			hasReasoning := false
			var calls []chatWireToolCall
			for _, p := range m.Parts {
				switch p.Kind {
				case PartText:
					text.WriteString(p.Text)
				case PartReasoning:
					if p.Reasoning != nil && (p.Reasoning.Protocol == "" || p.Reasoning.Protocol == ProtocolOpenAIChat) {
						hasReasoning = true
						reasoning.WriteString(p.Reasoning.Text)
					}
				case PartToolUse:
					if p.ToolUse != nil {
						args := "{}"
						if len(p.ToolUse.Args) > 0 {
							args = string(p.ToolUse.Args)
						}
						calls = append(calls, chatWireToolCall{
							ID:   p.ToolUse.ID,
							Type: "function",
							Function: chatWireToolCallFunc{
								Name:      p.ToolUse.Name,
								Arguments: args,
							},
						})
					}
				}
			}
			if text.Len() == 0 && !hasReasoning && len(calls) == 0 {
				continue
			}
			msg := chatWireMessage{Role: "assistant", ToolCalls: calls}
			if text.Len() > 0 {
				msg.Content = text.String()
			}
			if hasReasoning {
				s := reasoning.String()
				msg.ReasoningContent = &s
			}
			msgs = append(msgs, msg)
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
			if len(m.Parts) > 0 {
				msgs = append(msgs, chatWireMessage{Role: "user", Content: chatUserContent(m.Parts)})
			}
			continue
		}

		// Fold trailing/leading reminder texts into the last tool result so
		// Chat Completions tool loops never inject a synthetic user turn that
		// clears DeepSeek reasoning_content across tool steps.
		var toolResults []ToolResult
		var texts []string
		for _, p := range m.Parts {
			switch p.Kind {
			case PartToolResult:
				if p.ToolResult != nil {
					toolResults = append(toolResults, *p.ToolResult)
				}
			case PartText:
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			}
		}
		if len(toolResults) > 0 {
			if len(texts) > 0 {
				joined := strings.Join(texts, "\n\n")
				last := &toolResults[len(toolResults)-1]
				if last.Content != "" {
					last.Content += "\n\n" + joined
				} else {
					last.Content = joined
				}
			}
			for _, tr := range toolResults {
				msgs = append(msgs, chatWireMessage{
					Role:       "tool",
					ToolCallID: tr.ToolUseID,
					Content:    tr.Content,
				})
			}
			continue
		}
		if len(texts) > 0 {
			textParts := make([]Part, 0, len(m.Parts))
			for _, p := range m.Parts {
				if p.Kind == PartText {
					textParts = append(textParts, p)
				}
			}
			msgs = append(msgs, chatWireMessage{Role: "user", Content: chatUserContent(textParts)})
		}
	}
	return msgs
}

func buildOpenAIChatTools(tools []ToolDef) []chatWireTool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]chatWireTool, len(tools))
	for i, t := range tools {
		out[i] = chatWireTool{
			Type: "function",
			Function: chatWireToolFunc{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  rawSchema(t.Schema),
			},
		}
	}
	return out
}

func isAbnormalChatFinish(reason string) bool {
	switch reason {
	case "length", "content_filter", "insufficient_system_resource":
		return true
	default:
		return false
	}
}

func (c *Client) streamOpenAIChat(ctx context.Context, req Request) iter.Seq2[Event, error] {
	if err := validateToolSchemas(req.Tools); err != nil {
		return errorStreamSeq(&RequestError{Err: err})
	}
	endpointURL, err := protocolEndpointURL(c.Provider.BaseURL, ProtocolOpenAIChat)
	if err != nil {
		return errorStreamSeq(&RequestError{Err: fmt.Errorf("provider %q: %w", c.Provider.Name, err)})
	}

	session := effectiveSessionID(req)
	idle := c.idleTimeout(req.IdleTimeout)

	// Send prompt_cache_key generically for sticky KV-cache affinity on Chat
	// Completions. Endpoints that reject unknown fields fall back via HTTP
	// 400/422 retry and cache the rejection in rejectedFieldsCache.
	withKey := session != "" && !c.isFieldRejected(ProtocolOpenAIChat, "prompt_cache_key", req.Model)
	effort := req.Effort
	if req.MaxTokens > 0 && isDeepSeekFlash(req.Model) && effort == "" {
		// A stream replay can clear low effort. Omitting it would select the
		// upstream high default on a bounded Flash turn.
		effort = "low"
	}
	if effort != "" && c.isFieldRejected(ProtocolOpenAIChat, "reasoning_effort", req.Model) {
		effort = ""
	}

	messages := buildOpenAIChatMessages(req)
	tools := buildOpenAIChatTools(req.Tools)
	toolChoice := ""
	if len(req.Tools) > 0 && req.ToolChoice == ToolChoiceNone {
		toolChoice = ToolChoiceNone
	}

	var (
		resp              *http.Response
		cancel            context.CancelFunc
		apiSecret         string
		droppedKey        bool
		persistDroppedKey bool
		droppedEffort     bool
	)

	for attempt := 0; attempt < 3; attempt++ {
		payload := chatRequestBody{
			Model:           req.Model,
			Messages:        messages,
			Tools:           tools,
			ToolChoice:      toolChoice,
			Stream:          true,
			StreamOptions:   &chatStreamOptions{IncludeUsage: true},
			ReasoningEffort: effort,
		}
		if req.MaxTokens > 0 {
			if isDeepSeekFlash(req.Model) {
				// DeepSeek Chat uses max_tokens for reasoning and visible text.
				payload.MaxTokens = req.MaxTokens
			} else {
				payload.MaxCompletionTokens = req.MaxTokens
			}
		}
		if withKey && session != "" {
			payload.PromptCacheKey = session
		}

		body, marshalErr := marshalJSONNoEscapeHTML(payload)
		if marshalErr != nil {
			return errorStreamSeq(&RequestError{Err: marshalErr})
		}

		resp, cancel, apiSecret, err = c.sendStreamRequest(ctx, ProtocolOpenAIChat, endpointURL, session, body, idle, nil)
		if err == nil {
			if droppedKey && persistDroppedKey {
				c.markFieldRejected(ProtocolOpenAIChat, "prompt_cache_key", req.Model)
			}
			if droppedEffort {
				c.markFieldRejected(ProtocolOpenAIChat, "reasoning_effort", req.Model)
			}
			break
		}
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) {
			break
		}
		retried := false
		if withKey && httpErr.chatCacheKeyRejected {
			withKey = false
			droppedKey = true
			persistDroppedKey = httpErr.chatCacheKeyUnsupported
			retried = true
		}
		if effort != "" && httpErr.chatReasoningEffortRejected {
			effort = ""
			droppedEffort = true
			retried = true
		}
		if !retried {
			break
		}
	}
	if err != nil {
		return errorStreamSeq(err)
	}

	handler := &openAIChatSSEHandler{apiKey: apiSecret}
	return streamSSE(ctx, resp, cancel, idle, handler)
}

type openAIChatSSEHandler struct {
	apiKey           string
	openCalls        chatToolStream
	usage            chatUsageAccumulator
	emittedUsage     Usage
	finishReason     string
	sawDone          bool
	hasContent       bool
	hasReasoning     bool
	reasoningStarted bool
	sawToolCalls     bool
}

func (h *openAIChatSSEHandler) recordUsage(u *chatUsage) {
	if u != nil {
		h.usage.add(*u)
	}
}

func (h *openAIChatSSEHandler) FlushUsage(emit func(Event, error) bool) bool {
	target := h.usage.sent
	delta := Usage{
		UncachedInput: target.UncachedInput - h.emittedUsage.UncachedInput,
		CacheRead:     target.CacheRead - h.emittedUsage.CacheRead,
		CacheWrite:    target.CacheWrite - h.emittedUsage.CacheWrite,
		Output:        target.Output - h.emittedUsage.Output,
		Reasoning:     target.Reasoning - h.emittedUsage.Reasoning,
	}
	if delta == (Usage{}) {
		return true
	}
	h.emittedUsage = target
	return emit(Event{Kind: EventUsage, Usage: &delta}, nil)
}

func (h *openAIChatSSEHandler) ObserveBufferedUsage(event string, data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return true
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return false
	}
	var env struct {
		Error json.RawMessage `json:"error"`
		Usage *chatUsage      `json:"usage"`
	}
	if json.Unmarshal(trimmed, &env) == nil {
		h.recordUsage(env.Usage)
		if event == "error" || (len(bytes.TrimSpace(env.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(env.Error), []byte("null"))) {
			return false
		}
	}
	return event != "error"
}

func (h *openAIChatSSEHandler) emitUsage(u *chatUsage, emit func(Event, error) bool) bool {
	h.recordUsage(u)
	return h.FlushUsage(emit)
}

func (h *openAIChatSSEHandler) emitErrorFrame(raw string, emit func(Event, error) bool) bool {
	// Even a failed stream event can carry a final usage record. Report it
	// before the terminal error and never emit choices from that record.
	var usageEnvelope struct {
		Usage *chatUsage `json:"usage"`
	}
	if json.Unmarshal([]byte(raw), &usageEnvelope) == nil && usageEnvelope.Usage != nil {
		if !h.emitUsage(usageEnvelope.Usage, emit) {
			return false
		}
	}
	emit(Event{}, chatStreamError(raw, h.apiKey))
	return false
}

func (h *openAIChatSSEHandler) HandleFrame(event string, data []byte, emit func(Event, error) bool) bool {
	if event == "error" {
		return h.emitErrorFrame(string(data), emit)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return true
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		h.sawDone = true
		h.complete(emit)
		return false
	}

	if bytes.Contains(trimmed, []byte(`"error"`)) {
		var errProbe struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(trimmed, &errProbe) == nil {
			if rawErr := bytes.TrimSpace(errProbe.Error); len(rawErr) > 0 && !bytes.Equal(rawErr, []byte("null")) {
				return h.emitErrorFrame(string(trimmed), emit)
			}
		}
	}

	var chunk struct {
		Choices []struct {
			Index int `json:"index"`
			Delta struct {
				Content          string  `json:"content"`
				ReasoningContent *string `json:"reasoning_content"`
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
	if err := json.Unmarshal(trimmed, &chunk); err != nil {
		emit(Event{}, streamProtocolErrorf("decode openai chat stream event: %w", err))
		return false
	}

	if !h.emitUsage(chunk.Usage, emit) {
		return false
	}

	for _, choice := range chunk.Choices {
		for _, tc := range choice.Delta.ToolCalls {
			if tc.Index < 0 {
				emit(Event{}, streamProtocolErrorf("openai chat: negative tool call index %d", tc.Index))
				return false
			}
		}
		if choice.Delta.ReasoningContent != nil {
			rc := *choice.Delta.ReasoningContent
			if rc == "" {
				if !h.reasoningStarted {
					h.reasoningStarted = true
					if !emit(Event{Kind: EventReasoningDelta, Reasoning: &ReasoningBlock{Protocol: ProtocolOpenAIChat}}, nil) {
						return false
					}
				}
			} else {
				h.reasoningStarted = true
				h.hasReasoning = true
				if !emit(Event{
					Kind:      EventReasoningDelta,
					Text:      rc,
					Reasoning: &ReasoningBlock{Protocol: ProtocolOpenAIChat, TextDelta: rc},
				}, nil) {
					return false
				}
			}
		}
		if choice.Delta.Content != "" {
			h.hasContent = true
			if !emit(Event{Kind: EventTextDelta, Text: choice.Delta.Content}, nil) {
				return false
			}
		}
		for _, tc := range choice.Delta.ToolCalls {
			if !h.openCalls.delta(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments, emit) {
				return false
			}
			if len(h.openCalls.order) > 0 {
				h.sawToolCalls = true
			}
		}
		if choice.FinishReason != "" {
			// Record finish_reason and defer tool-call flushing and
			// abnormal-finish checks until [DONE] so trailing usage-only
			// frames are still billed and missing [DONE] fails cleanly.
			h.finishReason = choice.FinishReason
		}
	}
	return true
}

func (h *openAIChatSSEHandler) Finish(emit func(Event, error) bool) {
	h.complete(emit)
}

func (h *openAIChatSSEHandler) complete(emit func(Event, error) bool) bool {
	if !h.sawDone {
		emit(Event{}, &StreamClosedError{Truncated: true})
		return false
	}
	parsed := h.usage.sent
	if h.finishReason == "" {
		if len(h.openCalls.order) > 0 && (parsed == (Usage{}) || h.openCalls.hasIncompleteOrInvalidArgs()) {
			emit(Event{}, &StreamClosedError{Truncated: true, Reason: "stream ended mid-tool-call without finish_reason"})
			return false
		}
		if parsed == (Usage{}) && h.hasReasoning && !h.hasContent {
			emit(Event{}, &StreamClosedError{Truncated: true, Reason: "stream ended mid-reasoning without finish_reason or usage"})
			return false
		}
	}
	if isAbnormalChatFinish(h.finishReason) && (h.sawToolCalls || len(h.openCalls.order) > 0) {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "tool call turn ended abnormally (" + h.finishReason + ")"})
		return false
	}
	if len(h.openCalls.order) > 0 && h.openCalls.hasInvalidToolJSON() {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "tool call arguments are not valid JSON"})
		return false
	}
	if !h.openCalls.flush(true, emit) {
		return false
	}
	stop := cmp.Or(h.finishReason, "stop")
	return emit(Event{Kind: EventDone, StopReason: stop}, nil)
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
	allArgs strings.Builder
	started bool
}

func (s *chatToolStream) hasIncompleteOrInvalidArgs() bool {
	for _, c := range s.order {
		if c.start.ID == "" || c.start.Name == "" {
			return true
		}
		raw := strings.TrimSpace(c.allArgs.String())
		if raw == "" || !json.Valid([]byte(raw)) {
			return true
		}
	}
	return false
}

func (s *chatToolStream) hasInvalidToolJSON() bool {
	for _, c := range s.order {
		if c.start.ID == "" || c.start.Name == "" {
			return true
		}
		raw := strings.TrimSpace(c.allArgs.String())
		if raw != "" && !json.Valid([]byte(raw)) {
			return true
		}
	}
	return false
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
	if args != "" {
		c.allArgs.WriteString(args)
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
	PromptTokens             int  `json:"prompt_tokens"`
	CompletionTokens         int  `json:"completion_tokens"`
	PromptCacheHitTokens     *int `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens    *int `json:"prompt_cache_miss_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	PromptTokensDetails      struct {
		CachedTokens     *int `json:"cached_tokens"`
		CacheWriteTokens *int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u chatUsage) normalized() Usage {
	// Gateways can expose OpenAI, DeepSeek, or Anthropic-compat counters. They
	// describe the same input and must never be added together.
	var hit, miss, write int
	hasHit := false
	if u.PromptCacheHitTokens != nil {
		hit = max(0, *u.PromptCacheHitTokens)
		hasHit = true
	} else if u.CacheReadInputTokens != nil {
		hit = max(0, *u.CacheReadInputTokens)
		hasHit = true
	}
	if u.PromptCacheMissTokens != nil {
		miss = max(0, *u.PromptCacheMissTokens)
	}
	if u.PromptTokensDetails.CacheWriteTokens != nil {
		write = max(0, *u.PromptTokensDetails.CacheWriteTokens)
	} else if u.CacheCreationInputTokens != nil {
		write = max(0, *u.CacheCreationInputTokens)
	}
	total := u.PromptTokens
	if total == 0 && hasHit && u.PromptCacheMissTokens != nil {
		total = hit + miss
	}
	if cached := u.PromptTokensDetails.CachedTokens; cached != nil {
		hit = max(0, *cached)
	} else if !hasHit && u.PromptCacheMissTokens != nil && *u.PromptCacheMissTokens >= 0 && total > 0 {
		hit = max(0, total-miss)
	}
	if total > 0 {
		hit = min(hit, total)
		write = min(write, total-hit)
		miss = total - hit - write
	} else if u.PromptCacheMissTokens != nil && write > 0 {
		// Without an explicit prompt_tokens total, prompt_cache_miss_tokens
		// includes non-cached cache writes; carve write out of miss so they
		// are never double-counted.
		write = min(write, miss)
		miss -= write
	}
	return Usage{
		UncachedInput: miss,
		CacheRead:     hit,
		CacheWrite:    write,
		Output:        u.CompletionTokens,
		Reasoning:     u.CompletionTokensDetails.ReasoningTokens,
	}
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
	if n := u.CacheReadInputTokens; n != nil && (t.CacheReadInputTokens == nil || *n > *t.CacheReadInputTokens) {
		t.CacheReadInputTokens = n
	}
	if n := u.CacheCreationInputTokens; n != nil && (t.CacheCreationInputTokens == nil || *n > *t.CacheCreationInputTokens) {
		t.CacheCreationInputTokens = n
	}
	if u.PromptTokensDetails.CachedTokens != nil {
		t.PromptTokensDetails.CachedTokens = u.PromptTokensDetails.CachedTokens
	}
	if n := u.PromptTokensDetails.CacheWriteTokens; n != nil && (t.PromptTokensDetails.CacheWriteTokens == nil || *n > *t.PromptTokensDetails.CacheWriteTokens) {
		t.PromptTokensDetails.CacheWriteTokens = n
	}
	t.CompletionTokens = max(t.CompletionTokens, u.CompletionTokens)
	t.CompletionTokensDetails.ReasoningTokens = max(t.CompletionTokensDetails.ReasoningTokens, u.CompletionTokensDetails.ReasoningTokens)
	current := t.normalized()
	// Either input counter can decrease as the provider refines the split.
	delta := Usage{
		UncachedInput: current.UncachedInput - a.sent.UncachedInput,
		CacheRead:     current.CacheRead - a.sent.CacheRead,
		CacheWrite:    current.CacheWrite - a.sent.CacheWrite,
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
