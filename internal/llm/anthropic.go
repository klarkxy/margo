package llm

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	anthoption "github.com/anthropics/anthropic-sdk-go/option"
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

func anthropicEphemeralCache() fantasy.ProviderOptions {
	return anthropic.NewProviderCacheControlOptions(&anthropic.ProviderCacheControlOptions{
		CacheControl: anthropic.CacheControl{Type: "ephemeral"},
	})
}

type anthropicPartRef struct {
	msgIdx   int
	partIdx  int
	blockPos int
}

func (r anthropicPartRef) samePart(o anthropicPartRef) bool {
	return r.msgIdx == o.msgIdx && r.partIdx == o.partIdx
}

func setAnthropicPartCache(prompt fantasy.Prompt, ref anthropicPartRef) {
	cache := anthropicEphemeralCache()
	switch p := prompt[ref.msgIdx].Content[ref.partIdx].(type) {
	case fantasy.TextPart:
		p.ProviderOptions = cache
		prompt[ref.msgIdx].Content[ref.partIdx] = p
	case fantasy.ToolCallPart:
		p.ProviderOptions = cache
		prompt[ref.msgIdx].Content[ref.partIdx] = p
	case fantasy.ToolResultPart:
		p.ProviderOptions = cache
		prompt[ref.msgIdx].Content[ref.partIdx] = p
	}
}

func toAnthropicFantasyPrompt(req Request, includeThinking bool, thinkingFromMsgIdx int) fantasy.Prompt {
	prompt := make(fantasy.Prompt, 0, len(req.Messages)+1)
	maxMsgBreakpoints := maxAnthropicMessageBreakpoints + 1
	if req.System != "" {
		maxMsgBreakpoints = maxAnthropicMessageBreakpoints
		prompt = append(prompt, fantasy.Message{
			Role: fantasy.MessageRoleSystem,
			Content: []fantasy.MessagePart{
				fantasy.TextPart{Text: req.System, ProviderOptions: anthropicEphemeralCache()},
			},
		})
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

	for reqMsgIdx, m := range req.Messages {
		if m.Role == "assistant" {
			parts := make([]fantasy.MessagePart, 0, len(m.Parts))
			var cacheFlags []bool
			for _, p := range m.Parts {
				switch p.Kind {
				case PartText:
					if p.Text == "" {
						continue
					}
					parts = append(parts, fantasy.TextPart{Text: p.Text})
					cacheFlags = append(cacheFlags, p.Cache)
				case PartToolUse:
					if p.ToolUse == nil {
						continue
					}
					args := "{}"
					if len(p.ToolUse.Args) > 0 {
						args = string(p.ToolUse.Args)
					}
					parts = append(parts, fantasy.ToolCallPart{
						ToolCallID: p.ToolUse.ID,
						ToolName:   p.ToolUse.Name,
						Input:      args,
					})
					cacheFlags = append(cacheFlags, p.Cache)
				case PartReasoning:
					allowThinking := includeThinking || (thinkingFromMsgIdx >= 0 && reqMsgIdx >= thinkingFromMsgIdx)
					if !allowThinking || p.Reasoning == nil || (p.Reasoning.Protocol != "" && p.Reasoning.Protocol != ProtocolAnthropic) {
						continue
					}
					rp, ok := anthropicReasoningPart(p.Reasoning)
					if !ok {
						continue
					}
					parts = append(parts, rp)
					cacheFlags = append(cacheFlags, false) // Thinking blocks never receive cache_control.
				}
			}
			if len(parts) == 0 {
				continue
			}
			msgIdx := len(prompt)
			prompt = append(prompt, fantasy.Message{
				Role:    fantasy.MessageRoleAssistant,
				Content: parts,
			})
			for i, part := range parts {
				pos := blockPos
				blockPos++
				if part.GetType() == fantasy.ContentTypeReasoning {
					continue
				}
				recordCacheable(reqMsgIdx, anthropicPartRef{msgIdx: msgIdx, partIdx: i, blockPos: pos}, cacheFlags[i])
			}
			continue
		}

		// Fantasy's Anthropic provider merges adjacent User and Tool messages
		// into a single Anthropic user message while preserving block order.
		var curRole fantasy.MessageRole
		var curParts []fantasy.MessagePart
		var curFlags []bool
		flushUserRun := func() {
			if len(curParts) == 0 {
				return
			}
			msgIdx := len(prompt)
			prompt = append(prompt, fantasy.Message{
				Role:    curRole,
				Content: curParts,
			})
			for i := range curParts {
				pos := blockPos
				blockPos++
				recordCacheable(reqMsgIdx, anthropicPartRef{msgIdx: msgIdx, partIdx: i, blockPos: pos}, curFlags[i])
			}
			curRole = ""
			curParts = nil
			curFlags = nil
		}

		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				if p.Text == "" {
					continue
				}
				if curRole != "" && curRole != fantasy.MessageRoleUser {
					flushUserRun()
				}
				curRole = fantasy.MessageRoleUser
				curParts = append(curParts, fantasy.TextPart{Text: p.Text})
				curFlags = append(curFlags, p.Cache)
			case PartToolResult:
				if p.ToolResult == nil {
					continue
				}
				if curRole != "" && curRole != fantasy.MessageRoleTool {
					flushUserRun()
				}
				curRole = fantasy.MessageRoleTool
				var out fantasy.ToolResultOutputContent
				if p.ToolResult.IsError {
					out = fantasy.ToolResultOutputContentError{Error: errors.New(p.ToolResult.Content)}
				} else {
					out = fantasy.ToolResultOutputContentText{Text: p.ToolResult.Content}
				}
				curParts = append(curParts, fantasy.ToolResultPart{
					ToolCallID: p.ToolResult.ToolUseID,
					Output:     out,
				})
				curFlags = append(curFlags, p.Cache)
			}
		}
		flushUserRun()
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
		setAnthropicPartCache(prompt, ref)
	}
	if needLookbackBridge {
		setAnthropicPartCache(prompt, prevTurnEnd)
	}
	if hasLastCacheable {
		setAnthropicPartCache(prompt, lastCacheable)
	}
	return prompt
}

func anthropicReasoningPart(r *ReasoningBlock) (fantasy.ReasoningPart, bool) {
	if len(r.Raw) > 0 {
		var blk struct {
			Type      string `json:"type"`
			Data      string `json:"data"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
		}
		if json.Unmarshal(r.Raw, &blk) == nil {
			if blk.Type == "redacted_thinking" && blk.Data != "" {
				return fantasy.ReasoningPart{
					ProviderOptions: fantasy.ProviderOptions{
						anthropic.Name: &anthropic.ReasoningOptionMetadata{RedactedData: blk.Data},
					},
				}, true
			}
			if blk.Type == "thinking" && blk.Signature != "" {
				return fantasy.ReasoningPart{
					Text: blk.Thinking,
					ProviderOptions: fantasy.ProviderOptions{
						anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: blk.Signature},
					},
				}, true
			}
		}
	}
	if r.Signature != "" {
		return fantasy.ReasoningPart{
			Text: r.Text,
			ProviderOptions: fantasy.ProviderOptions{
				anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: r.Signature},
			},
		}, true
	}
	return fantasy.ReasoningPart{}, false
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

// anthropicSSEBoundary adapts github.com/anthropics/anthropic-sdk-go v1.84.0
// and charm.land/fantasy v0.48.6 stream gaps at the wire boundary:
//  1. anthropic-sdk-go ssestream skips SSE frames with an empty `event:` line;
//     synthesize `event: <type>` from the JSON payload's "type" field.
//  2. anthropic-sdk-go apijson decodes leniently without returning
//     *json.UnmarshalTypeError for mismatched field types; validate typed frame
//     envelopes and surface decode errors as *StreamProtocolError.
//  3. Fantasy v0.48.6 drops top-level message_start.usage, thinking_tokens,
//     message_delta input/cache growth, usage on error events, overlapping
//     tool_use block checks, stray input_json_delta checks, and block indices
//     for tool calls; observe these minimal signals on the wire.
//  4. Fantasy v0.48.6 keeps reading until EOF after message_stop and requires
//     both message_delta(stop_reason) and message_stop; stop cleanly after
//     message_stop and record stop_reason/sawStop for terminal validation.
//
// Removable once upstream anthropic-sdk-go and Fantasy cover these invariants.
type anthropicSSEBoundary struct {
	mu              sync.Mutex
	sentUsage       Usage
	usageDeltas     []Usage
	openBlocks      map[int]string
	openToolIDs     map[int]string
	openToolArgs    map[int]*strings.Builder
	toolIndex       map[string]int
	closedTools     map[string]bool
	sawToolUse      bool
	invalidToolJSON bool
	stopReason      string
	sawStop         bool
	errType         string
	errMessage      string
	errRaw          string
}

func newAnthropicSSEBoundary() *anthropicSSEBoundary {
	return &anthropicSSEBoundary{
		openBlocks:   make(map[int]string),
		openToolIDs:  make(map[int]string),
		openToolArgs: make(map[int]*strings.Builder),
		toolIndex:    make(map[string]int),
		closedTools:  make(map[string]bool),
	}
}

func (b *anthropicSSEBoundary) recordUsageLocked(u anthropicUsage) {
	delta := Usage{
		UncachedInput: max(0, u.InputTokens-b.sentUsage.UncachedInput),
		CacheRead:     max(0, u.CacheReadInputTokens-b.sentUsage.CacheRead),
		CacheWrite:    max(0, u.CacheCreationInputTokens-b.sentUsage.CacheWrite),
		Output:        max(0, u.OutputTokens-b.sentUsage.Output),
		Reasoning:     max(0, u.OutputTokensDetails.ThinkingTokens-b.sentUsage.Reasoning),
	}
	if delta != (Usage{}) {
		b.sentUsage.Add(delta)
		b.usageDeltas = append(b.usageDeltas, delta)
	}
}

func (b *anthropicSSEBoundary) drainUsage() []Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.usageDeltas) == 0 {
		return nil
	}
	out := make([]Usage, len(b.usageDeltas))
	copy(out, b.usageDeltas)
	b.usageDeltas = b.usageDeltas[:0]
	return out
}

func (b *anthropicSSEBoundary) lookupToolIndex(id string) (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	idx, ok := b.toolIndex[id]
	return idx, ok
}

func (b *anthropicSSEBoundary) isToolClosed(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closedTools[id]
}

func (b *anthropicSSEBoundary) hasOpenToolLocked() bool {
	for _, typ := range b.openBlocks {
		if typ == "tool_use" {
			return true
		}
	}
	return false
}

func (b *anthropicSSEBoundary) terminalInfo() (stopReason string, sawStop, hasOpenTool, sawToolUse, invalidToolJSON bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopReason, b.sawStop, b.hasOpenToolLocked(), b.sawToolUse, b.invalidToolJSON
}

func (b *anthropicSSEBoundary) streamErrorInfo() (errType, errMsg, raw string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.errType, b.errMessage, b.errRaw
}

func isAbnormalAnthropicStop(reason string) bool {
	switch reason {
	case "max_tokens", "model_context_window_exceeded", "refusal", "content_filtered", "guardrail_intervened":
		return true
	default:
		return false
	}
}

func (b *anthropicSSEBoundary) wrap(rc io.ReadCloser) io.ReadCloser {
	return newSSEFramePipe(rc, func(event string, data []byte, emit func(string, []byte) error) error {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
			return nil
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
			return streamProtocolErrorf("decode anthropic stream event: %w", err)
		}

		b.mu.Lock()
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
			b.recordUsageLocked(u)
		}
		if isErrFrame {
			if ev.Error != nil {
				b.errType = ev.Error.Type
				b.errMessage = ev.Error.Message
			} else {
				b.errType = cmp.Or(ev.Type, "error")
				b.errMessage = string(trimmed)
			}
			b.errRaw = string(trimmed)
			b.mu.Unlock()
			if err := emit("error", trimmed); err != nil {
				return err
			}
			// End the pipe immediately on terminal SSE errors so anthropic-sdk-go's
			// DumpResponse(true) never hangs waiting on a keep-alive connection.
			return io.EOF
		}

		finishNow := false
		switch ev.Type {
		case "content_block_start":
			if ev.Index < 0 {
				b.mu.Unlock()
				return streamProtocolErrorf("anthropic: negative content block index %d", ev.Index)
			}
			var block struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if err := json.Unmarshal(ev.ContentBlock, &block); err != nil {
				b.mu.Unlock()
				return streamProtocolErrorf("decode anthropic content block: %w", err)
			}
			if prev, exists := b.openBlocks[ev.Index]; exists && (prev == "tool_use" || block.Type == "tool_use") {
				b.mu.Unlock()
				return streamProtocolErrorf("anthropic: overlapping tool blocks")
			}
			if block.Type != "redacted_thinking" {
				b.openBlocks[ev.Index] = block.Type
			}
			if block.Type == "tool_use" {
				if block.ID == "" {
					b.mu.Unlock()
					return streamProtocolErrorf("anthropic: tool_use block missing id")
				}
				if _, dup := b.toolIndex[block.ID]; dup {
					b.mu.Unlock()
					return streamProtocolErrorf("anthropic: duplicate tool_use id %q", block.ID)
				}
				b.sawToolUse = true
				b.toolIndex[block.ID] = ev.Index
				b.openToolIDs[ev.Index] = block.ID
				b.openToolArgs[ev.Index] = &strings.Builder{}
			}
		case "content_block_delta":
			if ev.Index < 0 {
				b.mu.Unlock()
				return streamProtocolErrorf("anthropic: negative content block index %d", ev.Index)
			}
			var delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
			}
			if err := json.Unmarshal(ev.Delta, &delta); err != nil {
				b.mu.Unlock()
				return streamProtocolErrorf("decode anthropic content delta: %w", err)
			}
			if delta.Type == "input_json_delta" {
				blockType := b.openBlocks[ev.Index]
				if blockType != "tool_use" && blockType != "server_tool_use" {
					b.mu.Unlock()
					return streamProtocolErrorf("anthropic: tool arguments outside a tool block")
				}
				if blockType == "tool_use" {
					if buf := b.openToolArgs[ev.Index]; buf != nil {
						buf.WriteString(delta.PartialJSON)
					}
				}
			}
		case "content_block_stop":
			if ev.Index < 0 {
				b.mu.Unlock()
				return streamProtocolErrorf("anthropic: negative content block index %d", ev.Index)
			}
			if b.openBlocks[ev.Index] == "tool_use" {
				if id := b.openToolIDs[ev.Index]; id != "" {
					b.closedTools[id] = true
				}
				if buf := b.openToolArgs[ev.Index]; buf != nil {
					if raw := strings.TrimSpace(buf.String()); raw != "" && !json.Valid([]byte(raw)) {
						b.invalidToolJSON = true
					}
				}
			}
			delete(b.openBlocks, ev.Index)
			delete(b.openToolIDs, ev.Index)
			delete(b.openToolArgs, ev.Index)
		case "message_delta":
			if len(ev.Delta) > 0 {
				var delta struct {
					StopReason string `json:"stop_reason"`
				}
				if err := json.Unmarshal(ev.Delta, &delta); err != nil {
					b.mu.Unlock()
					return streamProtocolErrorf("decode anthropic message delta: %w", err)
				}
				if delta.StopReason != "" {
					b.stopReason = delta.StopReason
					if isAbnormalAnthropicStop(delta.StopReason) && b.sawToolUse {
						b.mu.Unlock()
						return &StreamClosedError{Truncated: true, Reason: "anthropic: tool call turn ended abnormally (" + delta.StopReason + ")"}
					}
					if !b.hasOpenToolLocked() {
						finishNow = true
					}
				}
			}
		case "message_stop":
			b.sawStop = true
		}
		b.mu.Unlock()

		evName := event
		if evName == "" {
			evName = cmp.Or(ev.Type, "message_delta")
		}
		if err := emit(evName, trimmed); err != nil {
			return err
		}
		if finishNow {
			if err := emit("message_stop", []byte(`{"type":"message_stop"}`)); err != nil {
				return err
			}
			return io.EOF
		}
		if ev.Type == "message_stop" {
			return io.EOF
		}
		return nil
	})
}

type anthropicThinkingState struct {
	text      strings.Builder
	signature strings.Builder
}

type anthropicStreamConsumer struct {
	ctx             context.Context
	apiKey          string
	boundary        *anthropicSSEBoundary
	thinkingBlocks  map[int]*anthropicThinkingState
	redactedEmitted map[int]bool
}

func (c *anthropicStreamConsumer) FlushUsage(emit func(Event, error) bool) bool {
	return c.flushUsage(emit)
}

func (c *anthropicStreamConsumer) flushUsage(emit func(Event, error) bool) bool {
	for _, u := range c.boundary.drainUsage() {
		delta := u
		if !emit(Event{Kind: EventUsage, Usage: &delta}, nil) {
			return false
		}
	}
	return true
}

func parseAnthropicBlockIndex(id string) int {
	n, err := strconv.Atoi(id)
	if err != nil {
		return 0
	}
	return n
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

func (c *anthropicStreamConsumer) HandlePart(part fantasy.StreamPart, emit func(Event, error) bool) bool {
	if !c.flushUsage(emit) {
		return false
	}
	switch part.Type {
	case fantasy.StreamPartTypeTextDelta:
		if part.Delta != "" {
			return emit(Event{Kind: EventTextDelta, Text: part.Delta}, nil)
		}
	case fantasy.StreamPartTypeReasoningStart:
		idx := parseAnthropicBlockIndex(part.ID)
		if meta := anthropic.GetReasoningMetadata(fantasy.ProviderOptions(part.ProviderMetadata)); meta != nil && meta.RedactedData != "" {
			c.redactedEmitted[idx] = true
			r := &ReasoningBlock{
				Index:    idx,
				Protocol: ProtocolAnthropic,
				Raw:      marshalRedactedThinking(meta.RedactedData),
				Complete: true,
			}
			return emit(Event{Kind: EventReasoningDelta, Reasoning: r}, nil)
		}
		c.thinkingBlocks[idx] = &anthropicThinkingState{}
	case fantasy.StreamPartTypeReasoningDelta:
		idx := parseAnthropicBlockIndex(part.ID)
		st := c.thinkingBlocks[idx]
		if st == nil {
			st = &anthropicThinkingState{}
			c.thinkingBlocks[idx] = st
		}
		if part.Delta != "" {
			st.text.WriteString(part.Delta)
			return emit(Event{
				Kind: EventReasoningDelta,
				Text: part.Delta,
				Reasoning: &ReasoningBlock{
					Index:     idx,
					Protocol:  ProtocolAnthropic,
					TextDelta: part.Delta,
				},
			}, nil)
		}
		if meta := anthropic.GetReasoningMetadata(fantasy.ProviderOptions(part.ProviderMetadata)); meta != nil && meta.Signature != "" {
			st.signature.WriteString(meta.Signature)
			return emit(Event{
				Kind: EventReasoningDelta,
				Reasoning: &ReasoningBlock{
					Index:          idx,
					Protocol:       ProtocolAnthropic,
					SignatureDelta: meta.Signature,
				},
			}, nil)
		}
	case fantasy.StreamPartTypeReasoningEnd:
		idx := parseAnthropicBlockIndex(part.ID)
		if c.redactedEmitted[idx] {
			delete(c.redactedEmitted, idx)
			return true
		}
		st := c.thinkingBlocks[idx]
		delete(c.thinkingBlocks, idx)
		if st == nil {
			return true
		}
		sig := st.signature.String()
		if sig == "" {
			if meta := anthropic.GetReasoningMetadata(fantasy.ProviderOptions(part.ProviderMetadata)); meta != nil {
				sig = meta.Signature
			}
		}
		r := ReasoningBlock{
			Index:     idx,
			Protocol:  ProtocolAnthropic,
			Text:      st.text.String(),
			Signature: sig,
			Complete:  true,
		}
		return emit(Event{Kind: EventReasoningDelta, Reasoning: &r}, nil)
	case fantasy.StreamPartTypeToolInputStart:
		if part.ProviderExecuted {
			return true
		}
		idx, ok := c.boundary.lookupToolIndex(part.ID)
		if !ok {
			return true
		}
		return emit(Event{
			Kind: EventToolCallStart,
			ToolCall: &ToolCallDelta{
				Index: idx,
				ID:    part.ID,
				Name:  part.ToolCallName,
			},
		}, nil)
	case fantasy.StreamPartTypeToolInputDelta:
		if part.ProviderExecuted {
			return true
		}
		idx, ok := c.boundary.lookupToolIndex(part.ID)
		if !ok {
			return true
		}
		return emit(Event{
			Kind: EventToolCallArgsDelta,
			ToolCall: &ToolCallDelta{
				Index: idx,
				Args:  part.ToolCallInput,
			},
		}, nil)
	case fantasy.StreamPartTypeToolInputEnd:
		if part.ProviderExecuted {
			return true
		}
		idx, ok := c.boundary.lookupToolIndex(part.ID)
		if !ok || !c.boundary.isToolClosed(part.ID) {
			return true
		}
		return emit(Event{
			Kind:     EventToolCallEnd,
			ToolCall: &ToolCallDelta{Index: idx},
		}, nil)
	case fantasy.StreamPartTypeFinish:
		if !c.flushUsage(emit) {
			return false
		}
		stopReason, _, hasOpenTool, sawToolUse, invalidToolJSON := c.boundary.terminalInfo()
		if stopReason == "" {
			stopReason = string(part.FinishReason)
		}
		if hasOpenTool {
			emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool block missing content_block_stop"})
			return false
		}
		if isAbnormalAnthropicStop(stopReason) && sawToolUse {
			emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool call turn ended abnormally (" + stopReason + ")"})
			return false
		}
		if invalidToolJSON {
			emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool call arguments are not valid JSON"})
			return false
		}
		return emit(Event{Kind: EventDone, StopReason: stopReason}, nil)
	}
	return true
}

func (c *anthropicStreamConsumer) Finish(emit func(Event, error) bool) {
	if !c.flushUsage(emit) {
		return
	}
	stopReason, sawStop, hasOpenTool, sawToolUse, invalidToolJSON := c.boundary.terminalInfo()
	if hasOpenTool {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool block missing content_block_stop"})
		return
	}
	if isAbnormalAnthropicStop(stopReason) && sawToolUse {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool call turn ended abnormally (" + stopReason + ")"})
		return
	}
	if invalidToolJSON {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "anthropic: tool call arguments are not valid JSON"})
		return
	}
	if stopReason != "" {
		emit(Event{Kind: EventDone, StopReason: stopReason}, nil)
		return
	}
	if sawStop {
		return
	}
	emit(Event{}, &StreamClosedError{Truncated: true})
}

func (c *anthropicStreamConsumer) MapError(err error, emit func(Event, error) bool) error {
	if !c.flushUsage(emit) {
		return nil
	}
	if errType, errMsg, raw := c.boundary.streamErrorInfo(); raw != "" {
		return newStreamError("anthropic stream error", errType, "", SanitizeErrorTextWithSecrets(errMsg, c.apiKey), c.apiKey, raw)
	}
	// Fantasy requires both message_delta(stop_reason) and message_stop before
	// emitting Finish; when a stream delivered an explicit stop_reason or
	// message_stop cleanly without open tool blocks, accept that terminal.
	var providerErr *fantasy.ProviderError
	if errors.As(err, &providerErr) && errors.Is(providerErr.Cause, io.ErrUnexpectedEOF) {
		stopReason, sawStop, hasOpenTool, sawToolUse, invalidToolJSON := c.boundary.terminalInfo()
		if hasOpenTool {
			return &StreamClosedError{Truncated: true, Reason: "anthropic: tool block missing content_block_stop"}
		}
		if isAbnormalAnthropicStop(stopReason) && sawToolUse {
			return &StreamClosedError{Truncated: true, Reason: "anthropic: tool call turn ended abnormally (" + stopReason + ")"}
		}
		if invalidToolJSON {
			return &StreamClosedError{Truncated: true, Reason: "anthropic: tool call arguments are not valid JSON"}
		}
		if stopReason != "" {
			emit(Event{Kind: EventDone, StopReason: stopReason}, nil)
			return nil
		}
		if sawStop {
			return nil
		}
	}
	return mapFantasyStreamError(c.ctx, "anthropic", err)
}

type anthropicToolPayload struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func anthropicToolPayloads(tools []ToolDef) []anthropicToolPayload {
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

// anthropicStripThinkingDoer wraps fantasyHTTPClient when thinking is disabled
// or rejected so Fantasy v0.48.6's auto-adaptive thinking default for models
// like claude-mythos-preview cannot re-inject a top-level "thinking" field.
type anthropicStripThinkingDoer struct {
	next anthoption.HTTPClient
}

func (d anthropicStripThinkingDoer) Do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		if bytes.Contains(body, []byte(`"thinking"`)) {
			var top map[string]json.RawMessage
			if json.Unmarshal(body, &top) == nil {
				if _, ok := top["thinking"]; ok {
					delete(top, "thinking")
					if rewritten, err := json.Marshal(top); err == nil {
						body = rewritten
					}
				}
			}
		}
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
	}
	return d.next.Do(req)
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

func (c *Client) streamAnthropic(ctx context.Context, req Request) iter.Seq2[Event, error] {
	tools, toolErr := toFantasyTools(req.Tools)
	if toolErr != nil {
		return errorStreamSeq(&RequestError{Err: toolErr})
	}
	thinkingRejected := c.isFieldRejected(ProtocolAnthropic, "thinking", req.Model)
	requestedBudget := 0
	if !thinkingRejected {
		requestedBudget = effortBudget(req.Effort)
	}
	ceiling := c.outputLimit(req.Model)

	session := effectiveSessionID(req)
	idle := c.idleTimeout(req.IdleTimeout)

	var (
		stream       fantasy.StreamResponse
		state        *fantasyHTTPState
		boundary     *anthropicSSEBoundary
		apiSecret    string
		err          error
		droppedThink bool
	)

	for attempt := 0; attempt < 2; attempt++ {
		boundary = newAnthropicSSEBoundary()
		var baseURL string
		var doer *fantasyHTTPClient
		baseURL, apiSecret, doer, state, err = c.prepareFantasyCall(ctx, ProtocolAnthropic, session, idle, boundary.wrap)
		if err != nil {
			return errorStreamSeq(err)
		}

		tokens, budget := anthropicOutputTokens(req.MaxTokens, requestedBudget, ceiling)
		maxTokens := int64(tokens)
		includeThinking := budget > 0
		thinkingFromMsgIdx := -1
		if !includeThinking && !thinkingRejected && !droppedThink {
			thinkingFromMsgIdx = activeAnthropicToolExchangeStart(req.Messages)
		}
		sendReasoning := includeThinking || thinkingFromMsgIdx >= 0
		anthOpts := &anthropic.ProviderOptions{
			SendReasoning: &sendReasoning,
		}
		if budget > 0 {
			anthOpts.Thinking = &anthropic.ThinkingProviderOption{BudgetTokens: int64(budget)}
		}
		if len(req.Tools) > 0 {
			// Preserve full raw tool schemas (e.g. additionalProperties:false),
			// which Fantasy v0.48.6's anthropic toTools drops when rebuilding
			// ToolInputSchemaParam from only properties/required.
			anthOpts.ExtraBody = map[string]any{
				"tools": anthropicToolPayloads(req.Tools),
			}
		}
		call := fantasy.Call{
			Prompt:          toAnthropicFantasyPrompt(req, includeThinking, thinkingFromMsgIdx),
			MaxOutputTokens: &maxTokens,
			Tools:           tools,
			ToolChoice:      toFantasyToolChoice(req.Tools, req.ToolChoice),
			ProviderOptions: anthropic.NewProviderOptions(anthOpts),
		}

		var httpClient anthoption.HTTPClient = doer
		if budget == 0 {
			httpClient = anthropicStripThinkingDoer{next: doer}
		}
		providerOpts := []anthropic.Option{
			anthropic.WithBaseURL(baseURL),
			anthropic.WithAPIKey(fantasySDKKey(apiSecret)),
			anthropic.WithHTTPClient(httpClient),
		}
		if c.UserAgent != "" {
			providerOpts = append(providerOpts, anthropic.WithUserAgent(c.UserAgent))
		}
		prov, provErr := anthropic.New(providerOpts...)
		if provErr != nil {
			state.abort()
			return errorStreamSeq(&RequestError{Err: provErr})
		}
		model, modelErr := prov.LanguageModel(ctx, req.Model)
		if modelErr != nil {
			state.abort()
			return errorStreamSeq(&RequestError{Err: modelErr})
		}
		stream, err = model.Stream(ctx, call)
		if err == nil && doer.lastErr != nil {
			err = doer.lastErr
		}
		if err == nil {
			if droppedThink {
				c.markFieldRejected(ProtocolAnthropic, "thinking", req.Model)
			}
			break
		}
		state.abort()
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

	consumer := &anthropicStreamConsumer{
		ctx:             ctx,
		apiKey:          apiSecret,
		boundary:        boundary,
		thinkingBlocks:  make(map[int]*anthropicThinkingState),
		redactedEmitted: make(map[int]bool),
	}
	return runFantasyStream(ctx, stream, idle, state, consumer)
}

func PromptCacheKey(system, repoContext string) string {
	sum := sha256.Sum256([]byte(system + repoContext))
	return hex.EncodeToString(sum[:])[:32]
}
