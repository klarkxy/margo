package llm

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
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

func anthropicOutputTokens(limit, budget, ceiling int) (int, int) {
	tokens := limit
	if tokens == 0 {
		tokens = 16384
	}
	if budget > 0 && tokens <= budget {
		tokens = budget + 1024
	}
	if ceiling <= 0 {
		return tokens, budget
	}
	// Thinking shares max_tokens with visible output. Keep the original
	// turn bound even if the usual thinking allowance would raise it.
	tokens = lowerOutputLimit(ceiling, limit, tokens)
	if budget >= tokens {
		// A thinking budget must be at least 1024 and below max_tokens.
		budget = max(1024, tokens-1024)
		if budget >= tokens {
			budget = 0
		}
	}
	return tokens, budget
}

// Anthropic allows at most 4 cache_control breakpoints per request; the system
// prompt uses 1 when present, leaving 3 for messages. Anthropic's cache lookup
// checks up to 20 content blocks before each breakpoint.
const (
	maxAnthropicMessageBreakpoints = 3
	anthropicCacheLookbackBlocks   = 20
)

type anthropicCacheControl struct {
	Type string `json:"type"`
}

func ephemeralCacheControl() *anthropicCacheControl {
	return &anthropicCacheControl{Type: "ephemeral"}
}

type anthropicRequestBody struct {
	Model      string                   `json:"model"`
	MaxTokens  int                      `json:"max_tokens"`
	Stream     bool                     `json:"stream"`
	System     []anthropicTextBlock     `json:"system,omitempty"`
	Messages   []anthropicWireMessage   `json:"messages"`
	Tools      []anthropicToolPayload   `json:"tools,omitempty"`
	ToolChoice *anthropicToolChoice     `json:"tool_choice,omitempty"`
	Thinking   *anthropicThinkingConfig `json:"thinking,omitempty"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
}

type anthropicThinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens"`
}

type anthropicToolPayload struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicWireMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type anthropicTextBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicToolUseBlock struct {
	Type         string                 `json:"type"`
	ID           string                 `json:"id"`
	Name         string                 `json:"name"`
	Input        json.RawMessage        `json:"input"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicToolResultBlock struct {
	Type         string                 `json:"type"`
	ToolUseID    string                 `json:"tool_use_id"`
	Content      string                 `json:"content"`
	IsError      bool                   `json:"is_error,omitempty"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicThinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

type anthropicRedactedThinkingBlock struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

type anthropicPartRef struct {
	msgIdx   int
	partIdx  int
	blockPos int
}

func (r anthropicPartRef) samePart(o anthropicPartRef) bool {
	return r.msgIdx == o.msgIdx && r.partIdx == o.partIdx
}

func setAnthropicBlockCache(msgs []anthropicWireMessage, ref anthropicPartRef) {
	switch blk := msgs[ref.msgIdx].Content[ref.partIdx].(type) {
	case *anthropicTextBlock:
		blk.CacheControl = ephemeralCacheControl()
	case *anthropicToolUseBlock:
		blk.CacheControl = ephemeralCacheControl()
	case *anthropicToolResultBlock:
		blk.CacheControl = ephemeralCacheControl()
	}
}

func buildAnthropicMessages(req Request, includeThinking bool, thinkingFromMsgIdx int) ([]anthropicTextBlock, []anthropicWireMessage) {
	var system []anthropicTextBlock
	maxMsgBreakpoints := maxAnthropicMessageBreakpoints + 1
	if req.System != "" {
		maxMsgBreakpoints = maxAnthropicMessageBreakpoints
		system = []anthropicTextBlock{{
			Type:         "text",
			Text:         req.System,
			CacheControl: ephemeralCacheControl(),
		}}
	}

	// Identify the exclusive message boundary of the previous turn's request so
	// wide parallel tool turns (>20 content blocks) retain a breakpoint at the
	// previous turn's cached tail within Anthropic's 20-block lookback window.
	prevBoundaryMsgIdx := -1
	if len(req.Messages) >= 3 && req.Messages[len(req.Messages)-1].Role != "assistant" && req.Messages[len(req.Messages)-2].Role == "assistant" {
		prevBoundaryMsgIdx = len(req.Messages) - 2
	} else if len(req.Messages) >= 2 {
		prevBoundaryMsgIdx = len(req.Messages) - 1
	}

	msgs := make([]anthropicWireMessage, 0, len(req.Messages))
	var explicitCached []anthropicPartRef
	hasLastCacheable := false
	var lastCacheable anthropicPartRef
	hasPrevTurnEnd := false
	var prevTurnEnd anthropicPartRef
	blockPos := 0

	recordCacheable := func(reqMsgIdx int, ref anthropicPartRef, explicit bool) {
		if explicit {
			explicitCached = append(explicitCached, ref)
		}
		if prevBoundaryMsgIdx > 0 && reqMsgIdx < prevBoundaryMsgIdx {
			prevTurnEnd = ref
			hasPrevTurnEnd = true
		}
		lastCacheable = ref
		hasLastCacheable = true
	}

	appendMsg := func(role string, blocks []any, cacheable []bool, explicit []bool, reqMsgIdx int) {
		if len(blocks) == 0 {
			return
		}
		var msgIdx int
		var startPartIdx int
		if len(msgs) > 0 && msgs[len(msgs)-1].Role == role {
			msgIdx = len(msgs) - 1
			startPartIdx = len(msgs[msgIdx].Content)
			msgs[msgIdx].Content = append(msgs[msgIdx].Content, blocks...)
		} else {
			msgIdx = len(msgs)
			startPartIdx = 0
			msgs = append(msgs, anthropicWireMessage{Role: role, Content: blocks})
		}
		for i := range blocks {
			pos := blockPos
			blockPos++
			if !cacheable[i] {
				continue
			}
			recordCacheable(reqMsgIdx, anthropicPartRef{
				msgIdx:   msgIdx,
				partIdx:  startPartIdx + i,
				blockPos: pos,
			}, explicit[i])
		}
	}

	for reqMsgIdx, m := range req.Messages {
		if m.Role == "assistant" {
			blocks := make([]any, 0, len(m.Parts))
			cacheable := make([]bool, 0, len(m.Parts))
			explicit := make([]bool, 0, len(m.Parts))
			for _, p := range m.Parts {
				switch p.Kind {
				case PartText:
					if p.Text == "" {
						continue
					}
					blocks = append(blocks, &anthropicTextBlock{Type: "text", Text: p.Text})
					cacheable = append(cacheable, true)
					explicit = append(explicit, p.Cache)
				case PartToolUse:
					if p.ToolUse == nil {
						continue
					}
					blocks = append(blocks, &anthropicToolUseBlock{
						Type:  "tool_use",
						ID:    p.ToolUse.ID,
						Name:  p.ToolUse.Name,
						Input: rawSchema(p.ToolUse.Args),
					})
					cacheable = append(cacheable, true)
					explicit = append(explicit, p.Cache)
				case PartReasoning:
					allowThinking := includeThinking || (thinkingFromMsgIdx >= 0 && reqMsgIdx >= thinkingFromMsgIdx)
					if !allowThinking || p.Reasoning == nil || (p.Reasoning.Protocol != "" && p.Reasoning.Protocol != ProtocolAnthropic) {
						continue
					}
					blk, ok := anthropicReasoningBlock(p.Reasoning)
					if !ok {
						continue
					}
					blocks = append(blocks, blk)
					cacheable = append(cacheable, false) // Thinking blocks never receive cache_control.
					explicit = append(explicit, false)
				}
			}
			appendMsg("assistant", blocks, cacheable, explicit, reqMsgIdx)
			continue
		}

		blocks := make([]any, 0, len(m.Parts))
		cacheable := make([]bool, 0, len(m.Parts))
		explicit := make([]bool, 0, len(m.Parts))
		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				if p.Text == "" {
					continue
				}
				blocks = append(blocks, &anthropicTextBlock{Type: "text", Text: p.Text})
				cacheable = append(cacheable, true)
				explicit = append(explicit, p.Cache)
			case PartToolResult:
				if p.ToolResult == nil {
					continue
				}
				blocks = append(blocks, &anthropicToolResultBlock{
					Type:      "tool_result",
					ToolUseID: p.ToolResult.ToolUseID,
					Content:   p.ToolResult.Content,
					IsError:   p.ToolResult.IsError,
				})
				cacheable = append(cacheable, true)
				explicit = append(explicit, p.Cache)
			}
		}
		appendMsg("user", blocks, cacheable, explicit, reqMsgIdx)
	}

	needLookbackBridge := hasLastCacheable && hasPrevTurnEnd &&
		!prevTurnEnd.samePart(lastCacheable) &&
		lastCacheable.blockPos-prevTurnEnd.blockPos > anthropicCacheLookbackBlocks

	reserved := 0
	if hasLastCacheable {
		reserved++
	}
	if needLookbackBridge {
		reserved++
	}

	filteredExplicit := make([]anthropicPartRef, 0, len(explicitCached))
	for _, ref := range explicitCached {
		if hasLastCacheable && ref.samePart(lastCacheable) {
			continue
		}
		if needLookbackBridge && ref.samePart(prevTurnEnd) {
			continue
		}
		filteredExplicit = append(filteredExplicit, ref)
	}
	limit := max(0, maxMsgBreakpoints-reserved)
	if len(filteredExplicit) > limit {
		filteredExplicit = filteredExplicit[len(filteredExplicit)-limit:]
	}
	for _, ref := range filteredExplicit {
		setAnthropicBlockCache(msgs, ref)
	}
	if needLookbackBridge {
		setAnthropicBlockCache(msgs, prevTurnEnd)
	}
	if hasLastCacheable {
		setAnthropicBlockCache(msgs, lastCacheable)
	}
	return system, msgs
}

func anthropicReasoningBlock(r *ReasoningBlock) (any, bool) {
	if len(r.Raw) > 0 {
		var blk struct {
			Type      string `json:"type"`
			Data      string `json:"data"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
		}
		if json.Unmarshal(r.Raw, &blk) == nil {
			if blk.Type == "redacted_thinking" && blk.Data != "" {
				return anthropicRedactedThinkingBlock{
					Type: "redacted_thinking",
					Data: blk.Data,
				}, true
			}
			if blk.Type == "thinking" && blk.Signature != "" {
				return anthropicThinkingBlock{
					Type:      "thinking",
					Thinking:  blk.Thinking,
					Signature: blk.Signature,
				}, true
			}
		}
	}
	if r.Signature != "" {
		return anthropicThinkingBlock{
			Type:      "thinking",
			Thinking:  r.Text,
			Signature: r.Signature,
		}, true
	}
	return nil, false
}

func anthropicToolPayloads(tools []ToolDef) []anthropicToolPayload {
	if len(tools) == 0 {
		return nil
	}
	out := make([]anthropicToolPayload, 0, len(tools))
	for _, t := range tools {
		out = append(out, anthropicToolPayload{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: rawSchema(t.Schema),
		})
	}
	return out
}

// activeAnthropicToolExchangeStart returns the first message index belonging to
// a trailing unfinished tool_use -> tool_result exchange, or -1 if the
// conversation does not end in a pending tool exchange. Scoping empty-effort
// thinking preservation to this suffix keeps earlier completed turns (such as
// inherited Survey history) byte-identical across turns while preserving signed
// thinking blocks required by Anthropic during active tool loops.
func activeAnthropicToolExchangeStart(messages []Message) int {
	hasToolResult := func(m Message) bool {
		if m.Role == "assistant" {
			return false
		}
		for _, p := range m.Parts {
			if p.Kind == PartToolResult && p.ToolResult != nil {
				return true
			}
		}
		return false
	}
	hasToolUse := func(m Message) bool {
		if m.Role != "assistant" {
			return false
		}
		for _, p := range m.Parts {
			if p.Kind == PartToolUse && p.ToolUse != nil {
				return true
			}
		}
		return false
	}
	start := -1
	for i := len(messages) - 1; i >= 1; i -= 2 {
		if !hasToolResult(messages[i]) || !hasToolUse(messages[i-1]) {
			break
		}
		start = i - 1
	}
	return start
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

func isAbnormalAnthropicStop(reason string) bool {
	switch reason {
	case "max_tokens", "model_context_window_exceeded", "refusal", "content_filtered", "guardrail_intervened":
		return true
	default:
		return false
	}
}

func marshalRedactedThinking(data string) json.RawMessage {
	raw, _ := json.Marshal(struct {
		Type string `json:"type"`
		Data string `json:"data"`
	}{
		Type: "redacted_thinking",
		Data: data,
	})
	return raw
}

type anthropicThinkingState struct {
	text      strings.Builder
	signature strings.Builder
}

type anthropicSSEHandler struct {
	apiKey          string
	recordedUsage   Usage
	emittedUsage    Usage
	openBlocks      map[int]string
	openToolArgs    map[int]*strings.Builder
	seenToolIDs     map[string]bool
	thinkingBlocks  map[int]*anthropicThinkingState
	sawToolUse      bool
	invalidToolJSON bool
	stopReason      string
	sawStop         bool
}

func newAnthropicSSEHandler(apiKey string) *anthropicSSEHandler {
	return &anthropicSSEHandler{
		apiKey:         apiKey,
		openBlocks:     make(map[int]string),
		openToolArgs:   make(map[int]*strings.Builder),
		seenToolIDs:    make(map[string]bool),
		thinkingBlocks: make(map[int]*anthropicThinkingState),
	}
}

func (h *anthropicSSEHandler) recordUsage(u anthropicUsage) {
	h.recordedUsage.UncachedInput = max(h.recordedUsage.UncachedInput, u.InputTokens)
	h.recordedUsage.CacheRead = max(h.recordedUsage.CacheRead, u.CacheReadInputTokens)
	h.recordedUsage.CacheWrite = max(h.recordedUsage.CacheWrite, u.CacheCreationInputTokens)
	h.recordedUsage.Output = max(h.recordedUsage.Output, u.OutputTokens)
	h.recordedUsage.Reasoning = max(h.recordedUsage.Reasoning, u.OutputTokensDetails.ThinkingTokens)
}

func (h *anthropicSSEHandler) FlushUsage(emit func(Event, error) bool) bool {
	delta := Usage{
		UncachedInput: max(0, h.recordedUsage.UncachedInput-h.emittedUsage.UncachedInput),
		CacheRead:     max(0, h.recordedUsage.CacheRead-h.emittedUsage.CacheRead),
		CacheWrite:    max(0, h.recordedUsage.CacheWrite-h.emittedUsage.CacheWrite),
		Output:        max(0, h.recordedUsage.Output-h.emittedUsage.Output),
		Reasoning:     max(0, h.recordedUsage.Reasoning-h.emittedUsage.Reasoning),
	}
	if delta == (Usage{}) {
		return true
	}
	h.emittedUsage.Add(delta)
	return emit(Event{Kind: EventUsage, Usage: &delta}, nil)
}

func (h *anthropicSSEHandler) ObserveBufferedUsage(event string, data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return true
	}
	var ev struct {
		Type    string          `json:"type"`
		Delta   json.RawMessage `json:"delta"`
		Message *struct {
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
		Usage anthropicUsage  `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(trimmed, &ev) != nil {
		return event != "error"
	}
	isErr := (len(bytes.TrimSpace(ev.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(ev.Error), []byte("null"))) || event == "error" || ev.Type == "error"
	if ev.Type == "message_start" || ev.Type == "message_delta" || isErr {
		u := ev.Usage
		if ev.Message != nil && ev.Message.Usage != nil {
			nested := ev.Message.Usage
			u.InputTokens = max(u.InputTokens, nested.InputTokens)
			u.CacheReadInputTokens = max(u.CacheReadInputTokens, nested.CacheReadInputTokens)
			u.CacheCreationInputTokens = max(u.CacheCreationInputTokens, nested.CacheCreationInputTokens)
			u.OutputTokens = max(u.OutputTokens, nested.OutputTokens)
			u.OutputTokensDetails.ThinkingTokens = max(u.OutputTokensDetails.ThinkingTokens, nested.OutputTokensDetails.ThinkingTokens)
		}
		h.recordUsage(u)
	}
	if isErr || ev.Type == "message_stop" {
		return false
	}
	if ev.Type == "message_delta" && len(ev.Delta) > 0 && !h.hasOpenTool() {
		var delta struct {
			StopReason string `json:"stop_reason"`
		}
		if json.Unmarshal(ev.Delta, &delta) == nil && delta.StopReason != "" {
			return false
		}
	}
	return true
}

func (h *anthropicSSEHandler) emitUsage(u anthropicUsage, emit func(Event, error) bool) bool {
	h.recordUsage(u)
	return h.FlushUsage(emit)
}

func (h *anthropicSSEHandler) hasOpenTool() bool {
	for _, typ := range h.openBlocks {
		if typ == "tool_use" {
			return true
		}
	}
	return false
}

func (h *anthropicSSEHandler) HandleFrame(event string, data []byte, emit func(Event, error) bool) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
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
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		emit(Event{}, streamProtocolErrorf("decode anthropic stream event: %w", err))
		return false
	}

	isErrFrame := ev.Error != nil || event == "error" || ev.Type == "error"
	if ev.Type == "message_start" || ev.Type == "message_delta" || isErrFrame {
		u := ev.Usage
		if ev.Message != nil && ev.Message.Usage != nil {
			nested := ev.Message.Usage
			u.InputTokens = max(u.InputTokens, nested.InputTokens)
			u.CacheReadInputTokens = max(u.CacheReadInputTokens, nested.CacheReadInputTokens)
			u.CacheCreationInputTokens = max(u.CacheCreationInputTokens, nested.CacheCreationInputTokens)
			u.OutputTokens = max(u.OutputTokens, nested.OutputTokens)
			u.OutputTokensDetails.ThinkingTokens = max(u.OutputTokensDetails.ThinkingTokens, nested.OutputTokensDetails.ThinkingTokens)
		}
		if !h.emitUsage(u, emit) {
			return false
		}
	}
	if isErrFrame {
		errType := cmp.Or(ev.Type, "error")
		errMsg := string(trimmed)
		if ev.Error != nil {
			errType = ev.Error.Type
			errMsg = ev.Error.Message
		}
		emit(Event{}, newStreamError("anthropic stream error", errType, "", SanitizeErrorTextWithSecrets(errMsg, h.apiKey), h.apiKey, string(trimmed)))
		return false
	}

	switch ev.Type {
	case "content_block_start":
		if ev.Index < 0 {
			emit(Event{}, streamProtocolErrorf("anthropic: negative content block index %d", ev.Index))
			return false
		}
		var block struct {
			Type      string          `json:"type"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			Text      string          `json:"text"`
			Data      string          `json:"data"`
			Thinking  string          `json:"thinking"`
			Signature string          `json:"signature"`
		}
		if err := json.Unmarshal(ev.ContentBlock, &block); err != nil {
			emit(Event{}, streamProtocolErrorf("decode anthropic content block: %w", err))
			return false
		}
		if prev, exists := h.openBlocks[ev.Index]; exists && (prev == "tool_use" || block.Type == "tool_use") {
			emit(Event{}, streamProtocolErrorf("anthropic: overlapping tool blocks"))
			return false
		}
		if block.Type == "redacted_thinking" {
			return emit(Event{
				Kind: EventReasoningDelta,
				Reasoning: &ReasoningBlock{
					Index:    ev.Index,
					Protocol: ProtocolAnthropic,
					Raw:      marshalRedactedThinking(block.Data),
					Complete: true,
				},
			}, nil)
		}
		h.openBlocks[ev.Index] = block.Type
		switch block.Type {
		case "thinking":
			st := &anthropicThinkingState{}
			h.thinkingBlocks[ev.Index] = st
			if block.Thinking != "" {
				st.text.WriteString(block.Thinking)
				if !emit(Event{
					Kind: EventReasoningDelta,
					Text: block.Thinking,
					Reasoning: &ReasoningBlock{
						Index:     ev.Index,
						Protocol:  ProtocolAnthropic,
						TextDelta: block.Thinking,
					},
				}, nil) {
					return false
				}
			}
			if block.Signature != "" {
				st.signature.WriteString(block.Signature)
				if !emit(Event{
					Kind: EventReasoningDelta,
					Reasoning: &ReasoningBlock{
						Index:          ev.Index,
						Protocol:       ProtocolAnthropic,
						SignatureDelta: block.Signature,
					},
				}, nil) {
					return false
				}
			}
		case "tool_use":
			if block.ID == "" {
				emit(Event{}, streamProtocolErrorf("anthropic: tool_use block missing id"))
				return false
			}
			if h.seenToolIDs[block.ID] {
				emit(Event{}, streamProtocolErrorf("anthropic: duplicate tool_use id %q", block.ID))
				return false
			}
			h.sawToolUse = true
			h.seenToolIDs[block.ID] = true
			buf := &strings.Builder{}
			h.openToolArgs[ev.Index] = buf
			if !emit(Event{
				Kind: EventToolCallStart,
				ToolCall: &ToolCallDelta{
					Index: ev.Index,
					ID:    block.ID,
					Name:  block.Name,
				},
			}, nil) {
				return false
			}
			if trimmedInput := bytes.TrimSpace(block.Input); len(trimmedInput) > 0 && !bytes.Equal(trimmedInput, []byte("{}")) && !bytes.Equal(trimmedInput, []byte("null")) {
				rawArgs := string(trimmedInput)
				buf.WriteString(rawArgs)
				return emit(Event{
					Kind: EventToolCallArgsDelta,
					ToolCall: &ToolCallDelta{
						Index: ev.Index,
						Args:  rawArgs,
					},
				}, nil)
			}
		case "text":
			if block.Text != "" {
				return emit(Event{Kind: EventTextDelta, Text: block.Text}, nil)
			}
		}

	case "content_block_delta":
		if ev.Index < 0 {
			emit(Event{}, streamProtocolErrorf("anthropic: negative content block index %d", ev.Index))
			return false
		}
		var delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			Signature   string `json:"signature"`
			PartialJSON string `json:"partial_json"`
		}
		if err := json.Unmarshal(ev.Delta, &delta); err != nil {
			emit(Event{}, streamProtocolErrorf("decode anthropic content delta: %w", err))
			return false
		}
		switch delta.Type {
		case "text_delta":
			if delta.Text != "" {
				return emit(Event{Kind: EventTextDelta, Text: delta.Text}, nil)
			}
		case "thinking_delta":
			st := h.thinkingBlocks[ev.Index]
			if st == nil {
				st = &anthropicThinkingState{}
				h.thinkingBlocks[ev.Index] = st
			}
			if delta.Thinking != "" {
				st.text.WriteString(delta.Thinking)
				return emit(Event{
					Kind: EventReasoningDelta,
					Text: delta.Thinking,
					Reasoning: &ReasoningBlock{
						Index:     ev.Index,
						Protocol:  ProtocolAnthropic,
						TextDelta: delta.Thinking,
					},
				}, nil)
			}
		case "signature_delta":
			st := h.thinkingBlocks[ev.Index]
			if st == nil {
				st = &anthropicThinkingState{}
				h.thinkingBlocks[ev.Index] = st
			}
			if delta.Signature != "" {
				st.signature.WriteString(delta.Signature)
				return emit(Event{
					Kind: EventReasoningDelta,
					Reasoning: &ReasoningBlock{
						Index:          ev.Index,
						Protocol:       ProtocolAnthropic,
						SignatureDelta: delta.Signature,
					},
				}, nil)
			}
		case "input_json_delta":
			blockType := h.openBlocks[ev.Index]
			if blockType != "tool_use" && blockType != "server_tool_use" {
				emit(Event{}, streamProtocolErrorf("anthropic: tool arguments outside a tool block"))
				return false
			}
			if blockType == "tool_use" {
				if buf := h.openToolArgs[ev.Index]; buf != nil {
					buf.WriteString(delta.PartialJSON)
				}
				if delta.PartialJSON != "" {
					return emit(Event{
						Kind: EventToolCallArgsDelta,
						ToolCall: &ToolCallDelta{
							Index: ev.Index,
							Args:  delta.PartialJSON,
						},
					}, nil)
				}
			}
		}

	case "content_block_stop":
		if ev.Index < 0 {
			emit(Event{}, streamProtocolErrorf("anthropic: negative content block index %d", ev.Index))
			return false
		}
		blockType := h.openBlocks[ev.Index]
		delete(h.openBlocks, ev.Index)
		switch blockType {
		case "thinking":
			st := h.thinkingBlocks[ev.Index]
			delete(h.thinkingBlocks, ev.Index)
			if st != nil {
				r := ReasoningBlock{
					Index:     ev.Index,
					Protocol:  ProtocolAnthropic,
					Text:      st.text.String(),
					Signature: st.signature.String(),
					Complete:  true,
				}
				return emit(Event{Kind: EventReasoningDelta, Reasoning: &r}, nil)
			}
		case "tool_use":
			buf := h.openToolArgs[ev.Index]
			delete(h.openToolArgs, ev.Index)
			if buf != nil {
				if raw := strings.TrimSpace(buf.String()); raw != "" && !json.Valid([]byte(raw)) {
					h.invalidToolJSON = true
				}
			}
			return emit(Event{
				Kind:     EventToolCallEnd,
				ToolCall: &ToolCallDelta{Index: ev.Index},
			}, nil)
		}

	case "message_delta":
		if len(ev.Delta) > 0 {
			var delta struct {
				StopReason string `json:"stop_reason"`
			}
			if err := json.Unmarshal(ev.Delta, &delta); err != nil {
				emit(Event{}, streamProtocolErrorf("decode anthropic message delta: %w", err))
				return false
			}
			if delta.StopReason != "" {
				h.stopReason = delta.StopReason
				if isAbnormalAnthropicStop(delta.StopReason) && h.sawToolUse {
					emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool call turn ended abnormally (" + delta.StopReason + ")"})
					return false
				}
				if !h.hasOpenTool() {
					h.Finish(emit)
					return false
				}
			}
		}

	case "message_stop":
		h.sawStop = true
		h.Finish(emit)
		return false
	}
	return true
}

func (h *anthropicSSEHandler) Finish(emit func(Event, error) bool) {
	if h.hasOpenTool() {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool block missing content_block_stop"})
		return
	}
	if isAbnormalAnthropicStop(h.stopReason) && h.sawToolUse {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool call turn ended abnormally (" + h.stopReason + ")"})
		return
	}
	if h.invalidToolJSON {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool call arguments are not valid JSON"})
		return
	}
	if h.stopReason != "" {
		emit(Event{Kind: EventDone, StopReason: h.stopReason}, nil)
		return
	}
	if h.sawStop {
		return
	}
	emit(Event{}, &StreamClosedError{Truncated: true})
}

func (c *Client) streamAnthropic(ctx context.Context, req Request) iter.Seq2[Event, error] {
	if err := validateToolSchemas(req.Tools); err != nil {
		return errorStreamSeq(&RequestError{Err: err})
	}
	endpointURL, err := protocolEndpointURL(c.Provider.BaseURL, ProtocolAnthropic)
	if err != nil {
		return errorStreamSeq(&RequestError{Err: fmt.Errorf("provider %q: %w", c.Provider.Name, err)})
	}

	thinkingRejected := c.isFieldRejected(ProtocolAnthropic, "thinking", req.Model)
	requestedBudget := 0
	if !thinkingRejected {
		requestedBudget = effortBudget(req.Effort)
	}
	ceiling := c.outputLimit(req.Model)
	tools := anthropicToolPayloads(req.Tools)
	var toolChoice *anthropicToolChoice
	if len(req.Tools) > 0 && req.ToolChoice == ToolChoiceNone {
		toolChoice = &anthropicToolChoice{Type: ToolChoiceNone}
	}

	session := effectiveSessionID(req)
	idle := c.idleTimeout(req.IdleTimeout)

	var (
		resp         *http.Response
		cancel       context.CancelFunc
		apiSecret    string
		droppedThink bool
	)

	for attempt := 0; attempt < 2; attempt++ {
		tokens, budget := anthropicOutputTokens(req.MaxTokens, requestedBudget, ceiling)
		includeThinking := budget > 0
		thinkingFromMsgIdx := -1
		if !includeThinking && !thinkingRejected && !droppedThink {
			thinkingFromMsgIdx = activeAnthropicToolExchangeStart(req.Messages)
		}
		system, msgs := buildAnthropicMessages(req, includeThinking, thinkingFromMsgIdx)

		payload := anthropicRequestBody{
			Model:      req.Model,
			MaxTokens:  tokens,
			Stream:     true,
			System:     system,
			Messages:   msgs,
			Tools:      tools,
			ToolChoice: toolChoice,
		}
		if budget > 0 {
			payload.Thinking = &anthropicThinkingConfig{
				Type:         "enabled",
				BudgetTokens: budget,
			}
		}

		body, marshalErr := marshalJSONNoEscapeHTML(payload)
		if marshalErr != nil {
			return errorStreamSeq(&RequestError{Err: marshalErr})
		}

		resp, cancel, apiSecret, err = c.sendStreamRequest(ctx, ProtocolAnthropic, endpointURL, session, body, idle, nil)
		if err == nil {
			if droppedThink {
				c.markFieldRejected(ProtocolAnthropic, "thinking", req.Model)
			}
			break
		}
		var httpErr *HTTPError
		if budget > 0 && errors.As(err, &httpErr) && httpErr.anthropicThinkingRejected {
			requestedBudget = 0
			droppedThink = true
			continue
		}
		break
	}
	if err != nil {
		return errorStreamSeq(err)
	}

	return streamSSE(ctx, resp, cancel, idle, newAnthropicSSEHandler(apiSecret))
}

func PromptCacheKey(system, repoContext string) string {
	sum := sha256.Sum256([]byte(system + repoContext))
	return hex.EncodeToString(sum[:])[:32]
}
