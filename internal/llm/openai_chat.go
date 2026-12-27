package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"strings"
	"sync"
	"sync/atomic"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	openaisdk "github.com/charmbracelet/openai-go"
	"github.com/charmbracelet/openai-go/packages/param"
	"github.com/charmbracelet/openai-go/packages/ssestream"
	"github.com/charmbracelet/openai-go/shared"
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

const (
	fantasyPartChatEvent fantasy.StreamPartType = "margo_chat_event"
	chatEventMetaKey                            = "margo_chat_event"
)

type chatEventOptionData struct {
	Event Event
}

func (*chatEventOptionData) Options()                        {}
func (chatEventOptionData) MarshalJSON() ([]byte, error)     { return []byte("{}"), nil }
func (*chatEventOptionData) UnmarshalJSON(data []byte) error { return nil }

func chatEventPart(ev Event) fantasy.StreamPart {
	return fantasy.StreamPart{
		Type: fantasyPartChatEvent,
		ProviderMetadata: fantasy.ProviderMetadata{
			chatEventMetaKey: &chatEventOptionData{Event: ev},
		},
	}
}

func toOpenAIChatFantasyPrompt(req Request) fantasy.Prompt {
	prompt := make(fantasy.Prompt, 0, len(req.Messages)+1)
	if req.System != "" {
		prompt = append(prompt, fantasy.NewSystemMessage(req.System))
	}
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			var text strings.Builder
			var reasoning strings.Builder
			var calls []fantasy.ToolCallPart
			for _, p := range m.Parts {
				switch p.Kind {
				case PartText:
					text.WriteString(p.Text)
				case PartReasoning:
					if p.Reasoning != nil && (p.Reasoning.Protocol == "" || p.Reasoning.Protocol == ProtocolOpenAIChat) {
						reasoning.WriteString(p.Reasoning.Text)
					}
				case PartToolUse:
					if p.ToolUse != nil {
						args := "{}"
						if len(p.ToolUse.Args) > 0 {
							args = string(p.ToolUse.Args)
						}
						calls = append(calls, fantasy.ToolCallPart{
							ToolCallID: p.ToolUse.ID,
							ToolName:   p.ToolUse.Name,
							Input:      args,
						})
					}
				}
			}
			parts := make([]fantasy.MessagePart, 0, 2+len(calls))
			if text.Len() > 0 {
				parts = append(parts, fantasy.TextPart{Text: text.String()})
			}
			if reasoning.Len() > 0 {
				parts = append(parts, fantasy.ReasoningPart{Text: reasoning.String()})
			}
			for _, call := range calls {
				parts = append(parts, call)
			}
			if len(parts) > 0 {
				prompt = append(prompt, fantasy.Message{
					Role:    fantasy.MessageRoleAssistant,
					Content: parts,
				})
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
			parts := make([]fantasy.MessagePart, 0, len(m.Parts))
			for _, p := range m.Parts {
				parts = append(parts, fantasy.TextPart{Text: p.Text})
			}
			if len(parts) > 0 {
				prompt = append(prompt, fantasy.Message{
					Role:    fantasy.MessageRoleUser,
					Content: parts,
				})
			}
			continue
		}
		// Fold trailing/leading reminder texts into the last tool result so
		// Chat Completions tool loops never inject a synthetic user turn that
		// clears DeepSeek reasoning_content across tool steps.
		var toolResults []fantasy.ToolResultPart
		var texts []string
		for _, p := range m.Parts {
			switch p.Kind {
			case PartToolResult:
				if p.ToolResult != nil {
					toolResults = append(toolResults, fantasy.ToolResultPart{
						ToolCallID: p.ToolResult.ToolUseID,
						Output:     fantasy.ToolResultOutputContentText{Text: p.ToolResult.Content},
					})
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
				existing := last.Output.(fantasy.ToolResultOutputContentText).Text
				if existing != "" {
					last.Output = fantasy.ToolResultOutputContentText{Text: existing + "\n\n" + joined}
				} else {
					last.Output = fantasy.ToolResultOutputContentText{Text: joined}
				}
			}
			parts := make([]fantasy.MessagePart, len(toolResults))
			for i, tr := range toolResults {
				parts[i] = tr
			}
			prompt = append(prompt, fantasy.Message{
				Role:    fantasy.MessageRoleTool,
				Content: parts,
			})
			continue
		}
		if len(texts) > 0 {
			parts := make([]fantasy.MessagePart, 0, len(m.Parts))
			for _, p := range m.Parts {
				if p.Kind == PartText {
					parts = append(parts, fantasy.TextPart{Text: p.Text})
				}
			}
			prompt = append(prompt, fantasy.Message{
				Role:    fantasy.MessageRoleUser,
				Content: parts,
			})
		}
	}
	return prompt
}

// chatSSEBoundary adapts three github.com/charmbracelet/openai-go
// v0.0.0-20260921175203-216db9e71b83 ssestream gaps at the wire boundary:
//  1. ssestream.Next treats `"error": null` as an error because gjson.Exists is
//     true for JSON null; strip top-level null error fields.
//  2. ssestream.Next ignores `event: error` frames whose payload lacks a top-
//     level "error" field (or is non-JSON/[DONE]); capture the raw payload and
//     surface a sentinel JSON error so ssestream returns *ssestream.StreamError.
//  3. ssestream.Next returns (false, nil) for both `data: [DONE]` and premature
//     EOF; record sawDone so missing finish_reason after [DONE] is distinguished
//     from a truncated socket close.
//
// Removable once upstream openai-go fixes null error handling, event:error
// dispatch, and [DONE] vs EOF signaling.
type chatSSEBoundary struct {
	sawDone atomic.Bool

	mu       sync.Mutex
	rawError string
}

func (b *chatSSEBoundary) setRawError(data string) {
	b.mu.Lock()
	b.rawError = data
	b.mu.Unlock()
}

func (b *chatSSEBoundary) takeRawError() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw := b.rawError
	b.rawError = ""
	return raw
}

func (b *chatSSEBoundary) wrap(rc io.ReadCloser) io.ReadCloser {
	return newSSEFramePipe(rc, func(event string, data []byte, emit func(string, []byte) error) error {
		trimmed := bytes.TrimSpace(data)
		if event == "error" {
			b.setRawError(string(data))
			return emit("", []byte(`{"error":"margo_sse_error"}`))
		}
		if len(trimmed) == 0 {
			return nil
		}
		if bytes.Equal(trimmed, []byte("[DONE]")) {
			b.sawDone.Store(true)
			if err := emit("", trimmed); err != nil {
				return err
			}
			return io.EOF
		}
		if bytes.Contains(data, []byte(`"error"`)) {
			var probe map[string]json.RawMessage
			if json.Unmarshal(data, &probe) == nil {
				if rawErr, ok := probe["error"]; ok && bytes.Equal(bytes.TrimSpace(rawErr), []byte("null")) {
					delete(probe, "error")
					if cleaned, err := json.Marshal(probe); err == nil {
						data = cleaned
					}
				}
			}
		}
		return emit(event, data)
	})
}

type chatStreamState struct {
	openCalls     chatToolStream
	usage         chatUsageAccumulator
	usageMu       sync.Mutex
	pendingUsage  []Usage
	finishReason  string
	hasContent    bool
	hasReasoning  bool
	sawToolCalls  bool
	answerStarted bool
}

func (s *chatStreamState) appendUsage(delta Usage) {
	s.usageMu.Lock()
	s.pendingUsage = append(s.pendingUsage, delta)
	s.usageMu.Unlock()
}

func (s *chatStreamState) drainPendingUsage() []Usage {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	if len(s.pendingUsage) == 0 {
		return nil
	}
	out := make([]Usage, len(s.pendingUsage))
	copy(out, s.pendingUsage)
	s.pendingUsage = s.pendingUsage[:0]
	return out
}

func (s *chatStreamState) flushPendingUsageToParts(yield func(fantasy.StreamPart) bool) bool {
	for _, u := range s.drainPendingUsage() {
		delta := u
		if !yield(chatEventPart(Event{Kind: EventUsage, Usage: &delta})) {
			return false
		}
	}
	return true
}

func (s *chatStreamState) flushPendingUsageToEmit(emit func(Event, error) bool) bool {
	for _, u := range s.drainPendingUsage() {
		delta := u
		if !emit(Event{Kind: EventUsage, Usage: &delta}, nil) {
			return false
		}
	}
	return true
}

func chatUsageFromSDK(u openaisdk.CompletionUsage) chatUsage {
	var out chatUsage
	if raw := u.RawJSON(); raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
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
	session := effectiveSessionID(req)
	idle := c.idleTimeout(req.IdleTimeout)

	// Grok, DeepSeek Flash, and local Magpie routes support prompt_cache_key
	// for sticky cache affinity on Chat Completions. Other compatible endpoints
	// can reject unknown fields, so keep their request shape intact.
	withKey := supportsChatCacheKey(c.Provider, req.Model) && !c.isFieldRejected(ProtocolOpenAIChat, "prompt_cache_key", req.Model)
	effort := req.Effort
	if req.MaxTokens > 0 && isDeepSeekFlash(req.Model) && effort == "" {
		// A stream replay can clear low effort. Omitting it would select the
		// upstream high default on a bounded Flash turn.
		effort = "low"
	}
	if effort != "" && c.isFieldRejected(ProtocolOpenAIChat, "reasoning_effort", req.Model) {
		effort = ""
	}

	call := fantasy.Call{
		Prompt:     toOpenAIChatFantasyPrompt(req),
		Tools:      toFantasyTools(req.Tools),
		ToolChoice: toFantasyToolChoice(req.Tools, req.ToolChoice),
	}

	var (
		stream        fantasy.StreamResponse
		state         *fantasyHTTPState
		boundary      *chatSSEBoundary
		streamState   *chatStreamState
		apiSecret     string
		err           error
		droppedKey    bool
		droppedEffort bool
	)

	for attempt := 0; attempt < 3; attempt++ {
		boundary = &chatSSEBoundary{}
		streamState = &chatStreamState{}

		var baseURL string
		var doer *fantasyHTTPClient
		baseURL, apiSecret, doer, state, err = c.prepareFantasyCall(ctx, ProtocolOpenAIChat, session, idle, boundary.wrap)
		if err != nil {
			return errorStreamSeq(err)
		}

		curEffort := effort
		curWithKey := withKey
		st := streamState

		prepareCall := func(_ fantasy.LanguageModel, params *openaisdk.ChatCompletionNewParams, _ fantasy.Call) ([]fantasy.CallWarning, error) {
			if curEffort != "" {
				params.ReasoningEffort = shared.ReasoningEffort(curEffort)
			}
			if req.MaxTokens > 0 {
				if isDeepSeekFlash(req.Model) {
					// DeepSeek Chat uses max_tokens for reasoning and visible text.
					params.MaxTokens = param.NewOpt(int64(req.MaxTokens))
				} else {
					params.MaxCompletionTokens = param.NewOpt(int64(req.MaxTokens))
				}
			}
			if curWithKey && session != "" {
				params.PromptCacheKey = param.NewOpt(session)
			}
			return nil, nil
		}

		streamUsage := func(chunk openaisdk.ChatCompletionChunk, _ map[string]any, metadata fantasy.ProviderMetadata) (fantasy.Usage, fantasy.ProviderMetadata) {
			if !chunk.JSON.Usage.Valid() {
				return fantasy.Usage{}, metadata
			}
			if delta := st.usage.add(chatUsageFromSDK(chunk.Usage)); delta != (Usage{}) {
				st.appendUsage(delta)
			}
			cur := st.usage.sent
			return fantasy.Usage{
				InputTokens:     int64(cur.UncachedInput),
				OutputTokens:    int64(cur.Output),
				TotalTokens:     int64(cur.Total()),
				ReasoningTokens: int64(cur.Reasoning),
				CacheReadTokens: int64(cur.CacheRead),
			}, metadata
		}

		streamExtra := func(chunk openaisdk.ChatCompletionChunk, yield func(fantasy.StreamPart) bool, extraCtx map[string]any) (map[string]any, bool) {
			if !st.flushPendingUsageToParts(yield) {
				return extraCtx, false
			}
			wrappedYield := func(part fantasy.StreamPart) bool {
				if part.Type == fantasy.StreamPartTypeReasoningDelta && part.Delta != "" {
					st.hasReasoning = true
				}
				return yield(part)
			}
			// Fantasy openaicompat.StreamExtraFunc v0.48.6 fails json.Unmarshal
			// when a finish-only choice omits the "delta" key (RawJSON == "").
			// Filter to choices with a delta object before delegating to it.
			deltaChunk := chunk
			deltaChunk.Choices = nil
			for _, ch := range chunk.Choices {
				if ch.Delta.RawJSON() != "" {
					deltaChunk.Choices = append(deltaChunk.Choices, ch)
				}
			}
			if len(deltaChunk.Choices) > 0 {
				var ok bool
				extraCtx, ok = openaicompat.StreamExtraFunc(deltaChunk, wrappedYield, extraCtx)
				if !ok {
					return extraCtx, false
				}
			}
			emitPart := func(ev Event, evErr error) bool {
				if evErr != nil {
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: evErr})
					return false
				}
				return yield(chatEventPart(ev))
			}
			for _, choice := range chunk.Choices {
				if choice.Delta.Content != "" {
					st.hasContent = true
					st.answerStarted = st.answerStarted || strings.TrimSpace(choice.Delta.Content) != ""
				}
				for _, tc := range choice.Delta.ToolCalls {
					if !st.openCalls.delta(int(tc.Index), tc.ID, tc.Function.Name, tc.Function.Arguments, emitPart) {
						return extraCtx, false
					}
					if len(st.openCalls.order) > 0 {
						st.sawToolCalls = true
						st.answerStarted = true
					}
				}
				if choice.FinishReason != "" {
					st.finishReason = choice.FinishReason
					if isAbnormalChatFinish(choice.FinishReason) && (st.sawToolCalls || len(st.openCalls.order) > 0) {
						yield(fantasy.StreamPart{
							Type:  fantasy.StreamPartTypeError,
							Error: &StreamClosedError{Truncated: true, Reason: "tool call turn ended abnormally (" + choice.FinishReason + ")"},
						})
						return extraCtx, false
					}
					if !st.openCalls.flush(true, emitPart) {
						return extraCtx, false
					}
				}
			}
			return extraCtx, true
		}

		providerOpts := []openaicompat.Option{
			openaicompat.WithBaseURL(baseURL),
			openaicompat.WithAPIKey(fantasySDKKey(apiSecret)),
			openaicompat.WithHTTPClient(doer),
			openaicompat.WithLanguageModelOptions(
				openai.WithLanguageModelPrepareCallFunc(prepareCall),
				openai.WithLanguageModelStreamUsageFunc(streamUsage),
				openai.WithLanguageModelStreamExtraFunc(streamExtra),
			),
		}
		if c.UserAgent != "" {
			providerOpts = append(providerOpts, openaicompat.WithUserAgent(c.UserAgent))
		}
		prov, provErr := openaicompat.New(providerOpts...)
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
			if droppedKey {
				c.markFieldRejected(ProtocolOpenAIChat, "prompt_cache_key", req.Model)
			}
			if droppedEffort {
				c.markFieldRejected(ProtocolOpenAIChat, "reasoning_effort", req.Model)
			}
			break
		}
		state.abort()
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) {
			break
		}
		retried := false
		if withKey && httpErr.chatCacheKeyRejected {
			withKey = false
			droppedKey = true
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

	consumer := &openAIChatConsumer{
		ctx:      ctx,
		apiKey:   apiSecret,
		boundary: boundary,
		state:    streamState,
	}
	return runFantasyStream(ctx, stream, idle, state, consumer)
}

type openAIChatConsumer struct {
	ctx      context.Context
	apiKey   string
	boundary *chatSSEBoundary
	state    *chatStreamState
}

func (c *openAIChatConsumer) FlushUsage(emit func(Event, error) bool) bool {
	return c.state.flushPendingUsageToEmit(emit)
}

func (c *openAIChatConsumer) HandlePart(part fantasy.StreamPart, emit func(Event, error) bool) bool {
	switch part.Type {
	case fantasyPartChatEvent:
		if data, ok := part.ProviderMetadata[chatEventMetaKey].(*chatEventOptionData); ok {
			return emit(data.Event, nil)
		}
	case fantasy.StreamPartTypeTextDelta:
		if part.Delta != "" {
			return emit(Event{Kind: EventTextDelta, Text: part.Delta}, nil)
		}
	case fantasy.StreamPartTypeReasoningDelta:
		if part.Delta != "" {
			r := &ReasoningBlock{Protocol: ProtocolOpenAIChat, TextDelta: part.Delta}
			return emit(Event{Kind: EventReasoningDelta, Text: part.Delta, Reasoning: r}, nil)
		}
	case fantasy.StreamPartTypeFinish:
		return c.complete(emit)
	}
	return true
}

func (c *openAIChatConsumer) Finish(emit func(Event, error) bool) {
	if !c.boundary.sawDone.Load() && c.state.finishReason == "" {
		emit(Event{}, &StreamClosedError{Truncated: true})
		return
	}
	c.complete(emit)
}

func (c *openAIChatConsumer) complete(emit func(Event, error) bool) bool {
	if !c.state.flushPendingUsageToEmit(emit) {
		return false
	}
	if !c.boundary.sawDone.Load() && c.state.finishReason == "" {
		emit(Event{}, &StreamClosedError{Truncated: true})
		return false
	}
	if c.state.finishReason == "" {
		if len(c.state.openCalls.order) > 0 && (c.state.usage.sent == (Usage{}) || c.state.openCalls.hasIncompleteOrInvalidArgs()) {
			emit(Event{}, &StreamClosedError{Truncated: true, Reason: "stream ended mid-tool-call without finish_reason"})
			return false
		}
		if c.state.usage.sent == (Usage{}) && c.state.hasReasoning && !c.state.hasContent {
			emit(Event{}, &StreamClosedError{Truncated: true, Reason: "stream ended mid-reasoning without finish_reason or usage"})
			return false
		}
	}
	if isAbnormalChatFinish(c.state.finishReason) && (c.state.sawToolCalls || len(c.state.openCalls.order) > 0) {
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "tool call turn ended abnormally (" + c.state.finishReason + ")"})
		return false
	}
	if !c.state.openCalls.flush(true, emit) {
		return false
	}
	stop := cmp.Or(c.state.finishReason, "stop")
	return emit(Event{Kind: EventDone, StopReason: stop}, nil)
}

func (c *openAIChatConsumer) MapError(err error, emit func(Event, error) bool) error {
	if !c.state.flushPendingUsageToEmit(emit) {
		return nil
	}
	// Fantasy emits NewIncompleteStreamError (wrapping io.ErrUnexpectedEOF)
	// whenever [DONE] arrived without finish_reason. Distinguish a genuine
	// [DONE] terminator from an unexpected EOF using boundary.sawDone.
	var providerErr *fantasy.ProviderError
	if errors.As(err, &providerErr) && errors.Is(providerErr.Cause, io.ErrUnexpectedEOF) && c.boundary.sawDone.Load() {
		c.complete(emit)
		return nil
	}
	var sseErr *ssestream.StreamError
	if errors.As(err, &sseErr) {
		raw := c.boundary.takeRawError()
		if raw == "" {
			raw = string(sseErr.Event.Data)
		}
		// Even a failed stream event can carry a final usage record. Report it
		// before the terminal error and never emit choices from that record.
		var usageEnvelope struct {
			Usage *chatUsage `json:"usage"`
		}
		if json.Unmarshal([]byte(raw), &usageEnvelope) == nil && usageEnvelope.Usage != nil {
			if delta := c.state.usage.add(*usageEnvelope.Usage); delta != (Usage{}) {
				if !emit(Event{Kind: EventUsage, Usage: &delta}, nil) {
					return nil
				}
			}
		}
		se := chatStreamError(raw, c.apiKey)
		se.answerStarted = c.state.answerStarted
		return se
	}
	return mapFantasyStreamError(c.ctx, "openai chat", err)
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
