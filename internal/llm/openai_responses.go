package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"iter"
	"net/http"
	"slices"
	"strings"
)

// responsesRequestBody orders its top-level JSON fields alphabetically so Turn 1
// and Turn 2+ emit byte-identical deterministic top-level key ordering.
type responsesRequestBody struct {
	Include         []string                 `json:"include"`
	Input           []any                    `json:"input"`
	Instructions    string                   `json:"instructions,omitempty"`
	MaxOutputTokens int                      `json:"max_output_tokens,omitempty"`
	Model           string                   `json:"model"`
	PromptCacheKey  string                   `json:"prompt_cache_key,omitempty"`
	Reasoning       *responsesReasoningParam `json:"reasoning,omitempty"`
	Store           bool                     `json:"store"`
	Stream          bool                     `json:"stream"`
	ToolChoice      string                   `json:"tool_choice,omitempty"`
	Tools           []responsesToolDef       `json:"tools,omitempty"`
}

type responsesReasoningParam struct {
	Effort string `json:"effort"`
}

type responsesToolDef struct {
	Description string          `json:"description,omitempty"`
	Name        string          `json:"name"`
	Parameters  json.RawMessage `json:"parameters"`
	Type        string          `json:"type"`
}

type responsesInputTextPart struct {
	Text string `json:"text"`
	Type string `json:"type"`
}

type responsesUserMsg struct {
	Content []responsesInputTextPart `json:"content"`
	Role    string                   `json:"role"`
}

type responsesAssistantMsg struct {
	Content string `json:"content"`
	Phase   string `json:"phase,omitempty"`
	Role    string `json:"role"`
}

type responsesFunctionCallInput struct {
	Arguments string `json:"arguments"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
}

type responsesFunctionCallOutput struct {
	CallID string `json:"call_id"`
	Output string `json:"output"`
	Type   string `json:"type"`
}

func isCompatibleResponsesOrigin(protocol, originModel, targetModel string) bool {
	if protocol != "" && protocol != ProtocolOpenAIResponses {
		return false
	}
	if originModel != "" && targetModel != "" && !strings.EqualFold(strings.TrimSpace(originModel), strings.TrimSpace(targetModel)) {
		return false
	}
	return true
}

func isCompatibleResponsesReasoningOrigin(r *ReasoningBlock, model string) bool {
	if r == nil {
		return false
	}
	return isCompatibleResponsesOrigin(r.Protocol, r.Model, model)
}

func isCompatibleResponsesPhaseOrigin(p Part, model string) bool {
	if p.Phase == "" {
		return false
	}
	return isCompatibleResponsesOrigin(p.PhaseProto, p.PhaseModel, model)
}

// responsesInlineReasoningItem builds a stateless inline reasoning item for
// input[] from a compatible ReasoningBlock. Under store=false, reasoning items
// without encrypted_content cannot be resolved by ephemeral ID and are dropped.
func responsesInlineReasoningItem(r *ReasoningBlock, model string) (map[string]any, bool) {
	if !isCompatibleResponsesReasoningOrigin(r, model) {
		return nil, false
	}
	if len(r.Raw) > 0 {
		var item map[string]any
		if err := json.Unmarshal(r.Raw, &item); err != nil || item == nil {
			return nil, false
		}
		typ, _ := item["type"].(string)
		if typ != "reasoning" {
			return nil, false
		}
		encrypted, _ := item["encrypted_content"].(string)
		if encrypted == "" {
			if alt, ok := item["encrypted_contents"].(string); ok && alt != "" {
				encrypted = alt
			}
		}
		if encrypted == "" {
			encrypted = r.EncryptedContent
		}
		if encrypted == "" {
			return nil, false
		}
		item["encrypted_content"] = encrypted
		delete(item, "encrypted_contents")
		if _, ok := item["summary"]; !ok || item["summary"] == nil {
			item["summary"] = []any{}
		}
		return item, true
	}
	if r.EncryptedContent != "" {
		return map[string]any{
			"type":              "reasoning",
			"encrypted_content": r.EncryptedContent,
			"summary":           []any{},
		}, true
	}
	return nil, false
}

func buildResponsesInput(req Request) []any {
	input := make([]any, 0, len(req.Messages))

	for _, m := range req.Messages {
		if m.Role == "assistant" {
			foreignTurn := false
			for _, p := range m.Parts {
				if p.Kind == PartReasoning && p.Reasoning != nil && !isCompatibleResponsesReasoningOrigin(p.Reasoning, req.Model) {
					foreignTurn = true
					break
				}
			}

			type replayEntry struct {
				part          Part
				reasoningItem map[string]any
				itemIndex     int
				hasIndex      bool
			}
			entries := make([]replayEntry, 0, len(m.Parts))
			anyIndexed := false
			for _, p := range m.Parts {
				switch p.Kind {
				case PartReasoning:
					if item, ok := responsesInlineReasoningItem(p.Reasoning, req.Model); ok {
						entries = append(entries, replayEntry{
							part:          p,
							reasoningItem: item,
							itemIndex:     p.Reasoning.Index,
							hasIndex:      p.Reasoning.Index >= 0,
						})
						if p.Reasoning.Index > 0 || p.Reasoning.Protocol == ProtocolOpenAIResponses {
							anyIndexed = true
						}
					}
				case PartText:
					if p.Text != "" {
						hasIdx := p.HasIndex || p.Index > 0
						if hasIdx {
							anyIndexed = true
						}
						entries = append(entries, replayEntry{
							part:      p,
							itemIndex: p.Index,
							hasIndex:  hasIdx,
						})
					}
				case PartToolUse:
					if p.ToolUse != nil {
						if p.ToolUse.Index > 0 {
							anyIndexed = true
						}
						entries = append(entries, replayEntry{
							part:      p,
							itemIndex: p.ToolUse.Index,
							hasIndex:  p.ToolUse.Index > 0,
						})
					}
				}
			}
			// When a Responses assistant turn carries explicit output indices (e.g. a
			// reasoning item recovered only from response.completed/incomplete), sort
			// stably by output_index so replay preserves exact server item order.
			if anyIndexed && len(entries) > 1 {
				allSortable := true
				for i := range entries {
					if entries[i].part.Kind == PartToolUse && !entries[i].hasIndex {
						entries[i].hasIndex = true
					}
					if !entries[i].hasIndex {
						allSortable = false
						break
					}
				}
				if allSortable {
					slices.SortStableFunc(entries, func(a, b replayEntry) int {
						return cmp.Compare(a.itemIndex, b.itemIndex)
					})
				} else {
					// Fallback for mixed/legacy checkpoints where some PartText entries
					// lack explicit HasIndex: keep non-reasoning entries in place and
					// insert each indexed PartReasoning before the first indexed entry
					// with a strictly larger output_index.
					ordered := make([]replayEntry, 0, len(entries))
					for _, e := range entries {
						if e.part.Kind == PartReasoning && e.hasIndex && e.itemIndex >= 0 {
							insertAt := len(ordered)
							for i, existing := range ordered {
								if existing.hasIndex && existing.itemIndex > e.itemIndex {
									insertAt = i
									break
								}
							}
							ordered = slices.Insert(ordered, insertAt, e)
						} else {
							ordered = append(ordered, e)
						}
					}
					entries = ordered
				}
			}

			for _, e := range entries {
				switch e.part.Kind {
				case PartReasoning:
					input = append(input, e.reasoningItem)
				case PartText:
					phase := ""
					if !foreignTurn && isCompatibleResponsesPhaseOrigin(e.part, req.Model) {
						phase = e.part.Phase
					}
					input = append(input, responsesAssistantMsg{
						Content: e.part.Text,
						Phase:   phase,
						Role:    "assistant",
					})
				case PartToolUse:
					args := "{}"
					if len(e.part.ToolUse.Args) > 0 {
						args = string(e.part.ToolUse.Args)
					}
					input = append(input, responsesFunctionCallInput{
						Arguments: args,
						CallID:    e.part.ToolUse.ID,
						Name:      e.part.ToolUse.Name,
						Type:      "function_call",
					})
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
			if len(m.Parts) == 0 {
				continue
			}
			parts := make([]responsesInputTextPart, len(m.Parts))
			for i, p := range m.Parts {
				parts[i] = responsesInputTextPart{Text: p.Text, Type: "input_text"}
			}
			input = append(input, responsesUserMsg{Content: parts, Role: "user"})
			continue
		}
		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				input = append(input, responsesUserMsg{
					Content: []responsesInputTextPart{{Text: p.Text, Type: "input_text"}},
					Role:    "user",
				})
			case PartToolResult:
				if p.ToolResult != nil {
					input = append(input, responsesFunctionCallOutput{
						CallID: p.ToolResult.ToolUseID,
						Output: p.ToolResult.Content,
						Type:   "function_call_output",
					})
				}
			}
		}
	}
	return input
}

func buildResponsesTools(tools []ToolDef) []responsesToolDef {
	if len(tools) == 0 {
		return nil
	}
	out := make([]responsesToolDef, len(tools))
	for i, t := range tools {
		out[i] = responsesToolDef{
			Description: t.Description,
			Name:        t.Name,
			Parameters:  rawSchema(t.Schema),
			Type:        "function",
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
	rawArgs              strings.Builder
	fragments            maphash.Hash // Compare final arguments without retaining a second copy.
	closed               map[string]bool
	closedCalls          map[string]bool
	awaitingSnapshot     bool
	invalidClosedArgs    bool
}

func (calls responseCalls) isClosedItem(itemID, callID string) bool {
	for _, c := range calls {
		if itemID != "" {
			if c.closed[itemID] {
				return true
			}
			continue
		}
		if callID != "" && c.closedCalls[callID] {
			return true
		}
	}
	return false
}

func (calls responseCalls) openIndexForItem(itemID, callID string) (int, bool) {
	for idx, c := range calls {
		if c.callID == "" {
			continue
		}
		if (itemID != "" && c.itemID == itemID) || (callID != "" && c.callID == callID) {
			return idx, true
		}
	}
	return 0, false
}

func (calls responseCalls) pendingIndexForItem(itemID string) (int, bool) {
	if itemID == "" {
		return 0, false
	}
	for idx, c := range calls {
		if c.callID == "" && c.itemID == itemID && c.pending.Len() > 0 {
			return idx, true
		}
	}
	return 0, false
}

func (calls responseCalls) freeIndex(preferred int) int {
	if c := calls[preferred]; c == nil || (c.callID == "" && c.pending.Len() == 0 && len(c.closed) == 0) {
		return preferred
	}
	next := preferred + 1
	for idx := range calls {
		if idx >= next {
			next = idx + 1
		}
	}
	return next
}

func (calls responseCalls) hasDuplicateCallID(index int, itemID, callID string) bool {
	if callID == "" {
		return false
	}
	for idx, c := range calls {
		if idx == index {
			if c.callID == callID && c.itemID != "" && itemID != "" && c.itemID != itemID {
				return true
			}
			if c.closedCalls[callID] && (itemID == "" || !c.closed[itemID]) {
				return true
			}
			continue
		}
		if c.callID == callID || c.closedCalls[callID] {
			return true
		}
	}
	return false
}

func (calls responseCalls) validateCompleted() error {
	for _, call := range calls {
		if call.pending.Len() != 0 {
			return streamProtocolErrorf("openai responses: function call arguments without a start")
		}
		if call.invalidClosedArgs {
			return &StreamClosedError{Truncated: true, Reason: "openai responses: invalid function call arguments"}
		}
		if call.callID != "" {
			raw := strings.TrimSpace(call.rawArgs.String())
			if raw == "" || !json.Valid([]byte(raw)) {
				return &StreamClosedError{Truncated: true, Reason: "openai responses: incomplete function call arguments"}
			}
		}
	}
	return nil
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
		if calls.hasDuplicateCallID(index, c.itemID, callID) {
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
		if c.callID == "" || (callID != "" && callID != c.callID) || (name != "" && name != c.name) {
			return reject()
		}
		if c.closed == nil {
			c.closed = make(map[string]bool)
		}
		if c.closedCalls == nil {
			c.closedCalls = make(map[string]bool)
		}
		finalArgs := args
		if finalArgs == "" {
			finalArgs = c.rawArgs.String()
		}
		trimmedFinal := strings.TrimSpace(finalArgs)
		if trimmedFinal == "" || !json.Valid([]byte(trimmedFinal)) {
			c.invalidClosedArgs = true
		}
		// The end event still replaces the consumer's arguments. Only a
		// different snapshot extends the idle window.
		if args != "" && c.fragments.Sum64() != maphash.String(c.fragments.Seed(), args) && !yield(Event{Kind: eventBufferedOutput}, nil) {
			return false
		}
		c.fragments.Reset()
		c.rawArgs.Reset()
		c.closed[c.itemID] = true
		c.closedCalls[c.callID] = true
		c.awaitingSnapshot = false
		c.callID, c.name, c.itemID = "", "", ""
	}
	if kind == EventToolCallArgsDelta {
		c.fragments.WriteString(args)
		c.rawArgs.WriteString(args)
	}
	return yield(Event{Kind: kind, ToolCall: &ToolCallDelta{Index: index, ID: itemID, Args: args}}, nil)
}

type responsesWireUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func normalizeResponsesUsage(usage *responsesWireUsage) Usage {
	input := max(0, usage.InputTokens)
	cached := min(input, max(0, usage.InputTokensDetails.CachedTokens))
	return Usage{
		UncachedInput: input - cached,
		CacheRead:     cached,
		Output:        max(0, usage.OutputTokens),
		Reasoning:     max(0, usage.OutputTokensDetails.ReasoningTokens),
	}
}

type responsesReasoningSeen struct {
	itemID         string
	outputIndex    int
	hasOutputIndex bool
	encrypted      string
	raw            []byte
	emitted        bool
}

type responsesMessageSeen struct {
	itemID         string
	textSeen       bool
	outputIndex    int
	hasOutputIndex bool
	emittedIndex   int
	hasEmittedIdx  bool
	phase          string
	phaseEmitted   bool
}

type responsesOutputItemEnvelope struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	Status            string `json:"status"`
	CallID            string `json:"call_id"`
	Name              string `json:"name"`
	Arguments         string `json:"arguments"`
	EncryptedContent  string `json:"encrypted_content"`
	EncryptedContents string `json:"encrypted_contents"`
	Phase             string `json:"phase"`
	Content           []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

func isNonCompletedResponsesToolStatus(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	return s != "" && s != "completed"
}

func (item responsesOutputItemEnvelope) outputText() string {
	var b strings.Builder
	for _, part := range item.Content {
		if part.Type == "output_text" {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

func jsonArrayNonEmpty(raw json.RawMessage) bool {
	var elems []json.RawMessage
	return json.Unmarshal(raw, &elems) == nil && len(elems) > 0
}

func jsonStringValue(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// mergeReasoningItemRaw combines partial reasoning item JSON snapshots across
// output_item.added, output_item.done, and response.completed/incomplete so
// neither non-empty summary/content nor encrypted_content is clobbered.
func mergeReasoningItemRaw(prevRaw, nextRaw []byte) ([]byte, string, bool) {
	if len(prevRaw) == 0 {
		var next map[string]json.RawMessage
		if json.Unmarshal(nextRaw, &next) == nil && next != nil {
			enc := cmp.Or(jsonStringValue(next["encrypted_content"]), jsonStringValue(next["encrypted_contents"]))
			return bytes.Clone(nextRaw), enc, true
		}
		return bytes.Clone(nextRaw), "", true
	}
	var merged map[string]json.RawMessage
	var next map[string]json.RawMessage
	if json.Unmarshal(prevRaw, &merged) != nil || merged == nil || json.Unmarshal(nextRaw, &next) != nil || next == nil {
		return bytes.Clone(nextRaw), "", !bytes.Equal(bytes.TrimSpace(prevRaw), bytes.TrimSpace(nextRaw))
	}
	modified := false
	for k, v := range next {
		trimmed := bytes.TrimSpace(v)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		existing := bytes.TrimSpace(merged[k])
		switch k {
		case "encrypted_content", "encrypted_contents":
			if jsonStringValue(trimmed) != "" && !bytes.Equal(existing, trimmed) {
				merged[k] = trimmed
				modified = true
			}
		case "summary", "content":
			if (jsonArrayNonEmpty(trimmed) || len(existing) == 0) && !bytes.Equal(existing, trimmed) {
				merged[k] = trimmed
				modified = true
			}
		default:
			if !bytes.Equal(existing, trimmed) {
				merged[k] = trimmed
				modified = true
			}
		}
	}
	enc := cmp.Or(jsonStringValue(merged["encrypted_content"]), jsonStringValue(merged["encrypted_contents"]))
	if !modified {
		return bytes.Clone(prevRaw), enc, false
	}
	out, err := marshalJSONNoEscapeHTML(merged)
	if err != nil {
		return bytes.Clone(nextRaw), enc, true
	}
	return out, enc, true
}

func decodeStructuredErrorObject(raw json.RawMessage) (errType, errCode string, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", nil
	}
	switch trimmed[0] {
	case '{':
		var obj struct {
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return "", "", err
		}
		code := ""
		if obj.Code != nil {
			code = fmt.Sprint(obj.Code)
		}
		return obj.Type, code, nil
	case '"':
		var msg string
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return "", "", err
		}
		return "", "", nil
	default:
		var obj struct {
			Type string `json:"type"`
		}
		return "", "", json.Unmarshal(trimmed, &obj)
	}
}

type responsesSSEHandler struct {
	model               string
	apiKey              string
	calls               responseCalls
	sawAnyToolCall      bool
	incompleteToolCall  bool
	usageEmitted        bool
	pendingUsage        *Usage
	reasoningByID       map[string]*responsesReasoningSeen
	reasoningByIndex    map[int]*responsesReasoningSeen
	reasoningAddedOrder []*responsesReasoningSeen
	reasoningAddedIndex map[string]int
	messagesByID        map[string]*responsesMessageSeen
	messagesByIndex     map[int]*responsesMessageSeen
}

func newResponsesSSEHandler(model, apiKey string) *responsesSSEHandler {
	return &responsesSSEHandler{
		model:               model,
		apiKey:              apiKey,
		calls:               make(responseCalls),
		reasoningByID:       make(map[string]*responsesReasoningSeen),
		reasoningByIndex:    make(map[int]*responsesReasoningSeen),
		reasoningAddedIndex: make(map[string]int),
		messagesByID:        make(map[string]*responsesMessageSeen),
		messagesByIndex:     make(map[int]*responsesMessageSeen),
	}
}

func (h *responsesSSEHandler) getOrCreateMessage(itemID string, outputIndex int, hasOutputIndex bool) *responsesMessageSeen {
	if itemID != "" {
		if m := h.messagesByID[itemID]; m != nil {
			if hasOutputIndex && !m.hasOutputIndex {
				m.outputIndex = outputIndex
				m.hasOutputIndex = true
				if existing := h.messagesByIndex[outputIndex]; existing == nil {
					h.messagesByIndex[outputIndex] = m
				}
			}
			return m
		}
		if hasOutputIndex {
			if m := h.messagesByIndex[outputIndex]; m != nil && m.itemID == "" {
				m.itemID = itemID
				h.messagesByID[itemID] = m
				return m
			}
		}
		m := &responsesMessageSeen{
			itemID:         itemID,
			outputIndex:    outputIndex,
			hasOutputIndex: hasOutputIndex,
		}
		h.messagesByID[itemID] = m
		if hasOutputIndex {
			h.messagesByIndex[outputIndex] = m
		}
		return m
	}
	idxKey := 0
	if hasOutputIndex {
		idxKey = outputIndex
	}
	if m := h.messagesByIndex[idxKey]; m != nil && m.itemID == "" {
		if hasOutputIndex && !m.hasOutputIndex {
			m.outputIndex = outputIndex
			m.hasOutputIndex = true
		}
		return m
	}
	m := &responsesMessageSeen{
		outputIndex:    outputIndex,
		hasOutputIndex: hasOutputIndex,
	}
	h.messagesByIndex[idxKey] = m
	return m
}

func (h *responsesSSEHandler) lookupReasoning(itemID string, outputIndex int, hasOutputIndex bool) *responsesReasoningSeen {
	if itemID != "" {
		if seen := h.reasoningByID[itemID]; seen != nil {
			return seen
		}
		if hasOutputIndex {
			if seen := h.reasoningByIndex[outputIndex]; seen != nil && seen.itemID == "" {
				return seen
			}
		}
		return nil
	}
	if hasOutputIndex {
		if seen := h.reasoningByIndex[outputIndex]; seen != nil && seen.itemID == "" {
			return seen
		}
	}
	return nil
}

func (h *responsesSSEHandler) upsertReasoning(itemID string, outputIndex int, hasOutputIndex bool, raw []byte, emitted bool) (*responsesReasoningSeen, bool) {
	prev := h.lookupReasoning(itemID, outputIndex, hasOutputIndex)
	if prev != nil {
		if hasOutputIndex && !prev.hasOutputIndex {
			prev.outputIndex = outputIndex
			prev.hasOutputIndex = true
			h.reasoningByIndex[outputIndex] = prev
		}
		mergedRaw, mergedEnc, modified := mergeReasoningItemRaw(prev.raw, raw)
		changed := !prev.emitted || modified
		prev.raw = mergedRaw
		if mergedEnc != "" {
			prev.encrypted = mergedEnc
		}
		if itemID != "" && prev.itemID == "" {
			prev.itemID = itemID
			h.reasoningByID[itemID] = prev
		}
		if emitted {
			prev.emitted = true
		}
		return prev, changed
	}
	mergedRaw, enc, _ := mergeReasoningItemRaw(nil, raw)
	seen := &responsesReasoningSeen{
		itemID:         itemID,
		outputIndex:    outputIndex,
		hasOutputIndex: hasOutputIndex,
		encrypted:      enc,
		raw:            mergedRaw,
		emitted:        emitted,
	}
	if itemID != "" {
		h.reasoningByID[itemID] = seen
	}
	if hasOutputIndex {
		h.reasoningByIndex[outputIndex] = seen
	}
	if !emitted {
		h.reasoningAddedOrder = append(h.reasoningAddedOrder, seen)
	}
	return seen, true
}

func (h *responsesSSEHandler) messageDoneEvent(msg *responsesMessageSeen, text string) (Event, bool) {
	var outText string
	switch {
	case !msg.textSeen && text != "":
		msg.textSeen = true
		outText = text
	case msg.textSeen && ((msg.phase != "" && !msg.phaseEmitted) || (msg.hasOutputIndex && (!msg.hasEmittedIdx || msg.emittedIndex != msg.outputIndex))):
	default:
		return Event{}, false
	}
	phaseModel, phaseProto := "", ""
	if msg.phase != "" {
		msg.phaseEmitted = true
		phaseModel, phaseProto = h.model, ProtocolOpenAIResponses
	}
	if msg.hasOutputIndex {
		msg.emittedIndex = msg.outputIndex
		msg.hasEmittedIdx = true
	}
	return Event{
		Kind:       EventTextDelta,
		Index:      msg.outputIndex,
		HasIndex:   msg.hasOutputIndex,
		MessageID:  msg.itemID,
		Text:       outText,
		Phase:      msg.phase,
		PhaseModel: phaseModel,
		PhaseProto: phaseProto,
	}, true
}

func (h *responsesSSEHandler) emitUsageOnce(usage *responsesWireUsage, emit func(Event, error) bool) bool {
	if usage == nil || h.usageEmitted {
		return true
	}
	h.usageEmitted = true
	h.pendingUsage = nil
	u := normalizeResponsesUsage(usage)
	return emit(Event{Kind: EventUsage, Usage: &u}, nil)
}

func (h *responsesSSEHandler) ObserveBufferedUsage(event string, data []byte) bool {
	if h.usageEmitted {
		return false
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return true
	}
	var ev struct {
		Type     string `json:"type"`
		Response struct {
			Usage *responsesWireUsage `json:"usage"`
		} `json:"response"`
		Usage *responsesWireUsage `json:"usage"`
		Error json.RawMessage     `json:"error"`
	}
	if json.Unmarshal(trimmed, &ev) != nil {
		return event != "error"
	}
	hasTopErr := len(bytes.TrimSpace(ev.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(ev.Error), []byte("null"))
	isTerminal := event == "error" || hasTopErr ||
		ev.Type == "response.completed" || ev.Type == "response.incomplete" ||
		ev.Type == "response.failed" || ev.Type == "error" ||
		ev.Type == "response.cancelled" || ev.Type == "response.canceled"
	if !isTerminal {
		return true
	}
	usage := ev.Response.Usage
	if usage == nil {
		usage = ev.Usage
	}
	if usage != nil {
		u := normalizeResponsesUsage(usage)
		h.pendingUsage = &u
	}
	return false
}

func (h *responsesSSEHandler) FlushUsage(emit func(Event, error) bool) bool {
	if h.usageEmitted || h.pendingUsage == nil {
		return true
	}
	u := h.pendingUsage
	h.pendingUsage = nil
	h.usageEmitted = true
	return emit(Event{Kind: EventUsage, Usage: u}, nil)
}

func (h *responsesSSEHandler) HandleFrame(event string, data []byte, emit func(Event, error) bool) bool {
	trimmed := bytes.TrimSpace(data)
	if event != "error" && (len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]"))) {
		return true
	}

	var ev struct {
		Type         string          `json:"type"`
		Delta        string          `json:"delta"`
		Arguments    string          `json:"arguments"`
		ItemID       string          `json:"item_id"`
		OutputIndex  *int            `json:"output_index"`
		SummaryIndex *int            `json:"summary_index"`
		ContentIndex *int            `json:"content_index"`
		Item         json.RawMessage `json:"item"`
		Response     struct {
			Status            string `json:"status"`
			IncompleteDetails *struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
			Output json.RawMessage     `json:"output"`
			Error  json.RawMessage     `json:"error"`
			Usage  *responsesWireUsage `json:"usage"`
		} `json:"response"`
		Usage *responsesWireUsage `json:"usage"`
		Error json.RawMessage     `json:"error"`
		Code  any                 `json:"code"`
	}
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		if event == "error" {
			// Never pass unparsed raw error frames through SanitizeErrorTextWithSecrets,
			// which could echo prompt/source fields into public reports. Still supply
			// raw for non-exposed quota/reset classification inside newStreamError.
			raw := string(trimmed)
			summary := SanitizeErrorBodyWithSecrets(raw, h.apiKey)
			if summary == "" {
				summary = "malformed SSE error frame"
			}
			emit(Event{}, newStreamError("openai responses stream error", "", "", summary, h.apiKey, raw))
			return false
		}
		emit(Event{}, streamProtocolErrorf("decode openai responses stream event: %w", err))
		return false
	}

	outIdx := 0
	hasOutIdx := false
	if ev.OutputIndex != nil {
		outIdx = *ev.OutputIndex
		hasOutIdx = true
	}

	trimmedErr := bytes.TrimSpace(ev.Error)
	hasTopErr := len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, []byte("null"))
	trimmedRespErr := bytes.TrimSpace(ev.Response.Error)
	hasRespErr := len(trimmedRespErr) > 0 && !bytes.Equal(trimmedRespErr, []byte("null"))
	respStatus := strings.ToLower(strings.TrimSpace(ev.Response.Status))

	frameUsage := ev.Response.Usage
	if frameUsage == nil {
		frameUsage = ev.Usage
	}

	emitStreamFailure := func() bool {
		if !h.emitUsageOnce(frameUsage, emit) {
			return false
		}
		var errType, errCode string
		if hasRespErr {
			t, c, err := decodeStructuredErrorObject(trimmedRespErr)
			if err != nil {
				emit(Event{}, streamProtocolErrorf("decode openai responses stream error: %w", err))
				return false
			}
			errType, errCode = t, c
		}
		if hasTopErr {
			t, c, err := decodeStructuredErrorObject(trimmedErr)
			if err != nil {
				emit(Event{}, streamProtocolErrorf("decode openai responses stream error: %w", err))
				return false
			}
			if errType == "" {
				errType = t
			}
			if errCode == "" {
				errCode = c
			}
		}
		if errType == "" && ev.Type != "" && ev.Type != "error" && ev.Type != "response.failed" {
			errType = ev.Type
		}
		if errCode == "" && ev.Code != nil {
			errCode = fmt.Sprint(ev.Code)
		}
		raw := string(trimmed)
		summary := SanitizeErrorBodyWithSecrets(raw, h.apiKey)
		if summary == "" {
			summary = SanitizeErrorTextWithSecrets(cmp.Or(errType, ev.Type, "error"), h.apiKey)
		}
		emit(Event{}, newStreamError("openai responses stream error", errType, errCode, summary, h.apiKey, raw))
		return false
	}

	if event == "error" || ev.Type == "response.failed" || ev.Type == "error" || hasTopErr {
		return emitStreamFailure()
	}

	if ev.Type == "response.cancelled" || ev.Type == "response.canceled" {
		if !h.emitUsageOnce(frameUsage, emit) {
			return false
		}
		emit(Event{}, &StreamClosedError{Truncated: true, Reason: "openai responses: response cancelled"})
		return false
	}

	if hasOutIdx && outIdx < 0 {
		emit(Event{}, streamProtocolErrorf("openai responses: negative output_index %d", outIdx))
		return false
	}
	if ev.SummaryIndex != nil && *ev.SummaryIndex < 0 {
		emit(Event{}, streamProtocolErrorf("openai responses: negative summary_index %d", *ev.SummaryIndex))
		return false
	}
	if ev.ContentIndex != nil && *ev.ContentIndex < 0 {
		emit(Event{}, streamProtocolErrorf("openai responses: negative content_index %d", *ev.ContentIndex))
		return false
	}

	switch ev.Type {
	case "response.output_text.delta":
		msg := h.getOrCreateMessage(ev.ItemID, outIdx, hasOutIdx)
		if ev.Delta == "" {
			return true
		}
		msg.textSeen = true
		phaseModel, phaseProto := "", ""
		if msg.phase != "" {
			msg.phaseEmitted = true
			phaseModel, phaseProto = h.model, ProtocolOpenAIResponses
		}
		if msg.hasOutputIndex {
			msg.emittedIndex = msg.outputIndex
			msg.hasEmittedIdx = true
		}
		return emit(Event{
			Kind:       EventTextDelta,
			Index:      msg.outputIndex,
			HasIndex:   msg.hasOutputIndex,
			MessageID:  ev.ItemID,
			Text:       ev.Delta,
			Phase:      msg.phase,
			PhaseModel: phaseModel,
			PhaseProto: phaseProto,
		}, nil)

	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		kind := EventReasoningDelta
		if ev.Type == "response.reasoning_summary_text.delta" {
			kind = eventReasoningSummaryDelta
		}
		if ev.ItemID != "" && hasOutIdx {
			h.reasoningAddedIndex[ev.ItemID] = outIdx
		}
		return emit(Event{
			Kind: kind,
			Text: ev.Delta,
			Reasoning: &ReasoningBlock{
				Index:     outIdx,
				Protocol:  ProtocolOpenAIResponses,
				Model:     h.model,
				TextDelta: ev.Delta,
			},
		}, nil)

	case "response.output_item.added", "response.output_item.done":
		var item *responsesOutputItemEnvelope
		if err := json.Unmarshal(ev.Item, &item); err != nil {
			emit(Event{}, streamProtocolErrorf("decode openai responses output item: %w", err))
			return false
		}
		if item == nil {
			emit(Event{}, streamProtocolErrorf("decode openai responses output item: null item"))
			return false
		}
		switch item.Type {
		case "function_call":
			h.sawAnyToolCall = true
			kind := EventToolCallStart
			if ev.Type == "response.output_item.done" {
				kind = EventToolCallEnd
				if isNonCompletedResponsesToolStatus(item.Status) {
					h.incompleteToolCall = true
				}
			}
			return h.calls.event(kind, outIdx, item.ID, item.CallID, item.Name, item.Arguments, emit)
		case "reasoning":
			if ev.Type == "response.output_item.added" {
				if item.ID != "" && hasOutIdx {
					h.reasoningAddedIndex[item.ID] = outIdx
				}
				h.upsertReasoning(item.ID, outIdx, hasOutIdx, ev.Item, false)
				return true
			}
			seen, _ := h.upsertReasoning(item.ID, outIdx, hasOutIdx, ev.Item, true)
			encrypted := cmp.Or(seen.encrypted, item.EncryptedContent, item.EncryptedContents)
			return emit(Event{
				Kind: EventReasoningDelta,
				Reasoning: &ReasoningBlock{
					Index:            seen.outputIndex,
					Protocol:         ProtocolOpenAIResponses,
					Model:            h.model,
					EncryptedContent: encrypted,
					Raw:              bytes.Clone(seen.raw),
					Complete:         true,
				},
			}, nil)
		case "message":
			msg := h.getOrCreateMessage(item.ID, outIdx, hasOutIdx)
			if item.Phase != "" {
				msg.phase = item.Phase
			}
			if ev.Type == "response.output_item.done" {
				if doneEv, ok := h.messageDoneEvent(msg, item.outputText()); ok {
					return emit(doneEv, nil)
				}
			}
		}

	case "response.function_call_arguments.delta":
		h.sawAnyToolCall = true
		return h.calls.event(EventToolCallArgsDelta, outIdx, ev.ItemID, "", "", ev.Delta, emit)

	case "response.function_call_arguments.done":
		h.sawAnyToolCall = true
		if ev.Arguments == "" {
			c := h.calls[outIdx]
			if c != nil && c.callID != "" && (ev.ItemID == "" || ev.ItemID == c.itemID) {
				c.awaitingSnapshot = true
				return true
			}
		}
		return h.calls.event(EventToolCallEnd, outIdx, ev.ItemID, "", "", ev.Arguments, emit)

	case "response.completed", "response.incomplete":
		if respStatus == "failed" || hasRespErr {
			return emitStreamFailure()
		}
		if respStatus == "cancelled" || respStatus == "canceled" {
			if !h.emitUsageOnce(frameUsage, emit) {
				return false
			}
			emit(Event{}, &StreamClosedError{Truncated: true, Reason: "openai responses: response cancelled"})
			return false
		}

		incompleteReason := ""
		if ev.Response.IncompleteDetails != nil {
			incompleteReason = strings.TrimSpace(ev.Response.IncompleteDetails.Reason)
		}
		isIncomplete := ev.Type == "response.incomplete" || (respStatus != "" && respStatus != "completed") || incompleteReason != ""

		var contentBatch []Event
		var terminalErr error
		var outputItems []json.RawMessage
		trimmedOutput := bytes.TrimSpace(ev.Response.Output)
		if len(trimmedOutput) > 0 && !bytes.Equal(trimmedOutput, []byte("null")) {
			if err := json.Unmarshal(trimmedOutput, &outputItems); err != nil {
				terminalErr = streamProtocolErrorf("decode openai responses output: %w", err)
			}
		}

		for idx, rawItem := range outputItems {
			var item *responsesOutputItemEnvelope
			if err := json.Unmarshal(rawItem, &item); err != nil {
				terminalErr = streamProtocolErrorf("decode openai responses output item: %w", err)
				break
			}
			if item == nil {
				terminalErr = streamProtocolErrorf("decode openai responses output item: null item")
				break
			}
			switch item.Type {
			case "reasoning":
				resolvedIdx := idx
				if prev := h.lookupReasoning(item.ID, idx, true); prev != nil && prev.hasOutputIndex {
					resolvedIdx = prev.outputIndex
				} else if item.ID != "" {
					if addedIdx, ok := h.reasoningAddedIndex[item.ID]; ok {
						resolvedIdx = addedIdx
					}
				}
				seen, changed := h.upsertReasoning(item.ID, resolvedIdx, true, rawItem, true)
				if changed {
					encrypted := cmp.Or(seen.encrypted, item.EncryptedContent, item.EncryptedContents)
					contentBatch = append(contentBatch, Event{
						Kind: EventReasoningDelta,
						Reasoning: &ReasoningBlock{
							Index:            seen.outputIndex,
							Protocol:         ProtocolOpenAIResponses,
							Model:            h.model,
							EncryptedContent: encrypted,
							Raw:              bytes.Clone(seen.raw),
							Complete:         true,
						},
					})
				}
			case "message":
				msg := h.getOrCreateMessage(item.ID, idx, true)
				if !msg.hasOutputIndex {
					msg.outputIndex = idx
					msg.hasOutputIndex = true
				}
				if item.Phase != "" {
					msg.phase = item.Phase
				}
				if doneEv, ok := h.messageDoneEvent(msg, item.outputText()); ok {
					contentBatch = append(contentBatch, doneEv)
				}
			case "function_call":
				h.sawAnyToolCall = true
				if isNonCompletedResponsesToolStatus(item.Status) {
					h.incompleteToolCall = true
					continue
				}
				if !isIncomplete {
					collectCall := func(e Event, err error) bool {
						if err != nil {
							terminalErr = err
							return false
						}
						contentBatch = append(contentBatch, e)
						return true
					}
					if openIdx, isOpen := h.calls.openIndexForItem(item.ID, item.CallID); isOpen {
						if item.Arguments != "" {
							h.calls.event(EventToolCallEnd, openIdx, item.ID, item.CallID, item.Name, item.Arguments, collectCall)
						}
					} else if pendingIdx, isPending := h.calls.pendingIndexForItem(item.ID); isPending {
						if h.calls.event(EventToolCallStart, pendingIdx, item.ID, item.CallID, item.Name, "", collectCall) {
							h.calls.event(EventToolCallEnd, pendingIdx, item.ID, item.CallID, item.Name, item.Arguments, collectCall)
						}
					} else if !h.calls.isClosedItem(item.ID, item.CallID) {
						callIdx := h.calls.freeIndex(idx)
						if h.calls.event(EventToolCallStart, callIdx, item.ID, item.CallID, item.Name, "", collectCall) {
							h.calls.event(EventToolCallEnd, callIdx, item.ID, item.CallID, item.Name, item.Arguments, collectCall)
						}
					}
				}
			}
		}

		// Emit any encrypted reasoning captured in output_item.added that did
		// not receive a matching output_item.done or response.output entry.
		if terminalErr == nil {
			for _, added := range h.reasoningAddedOrder {
				if !added.emitted && added.encrypted != "" {
					added.emitted = true
					contentBatch = append(contentBatch, Event{
						Kind: EventReasoningDelta,
						Reasoning: &ReasoningBlock{
							Index:            added.outputIndex,
							Protocol:         ProtocolOpenAIResponses,
							Model:            h.model,
							EncryptedContent: added.encrypted,
							Raw:              bytes.Clone(added.raw),
							Complete:         true,
						},
					})
				}
			}
		}

		if terminalErr == nil {
			if isIncomplete && h.sawAnyToolCall {
				terminalErr = &StreamClosedError{Truncated: true, Reason: "openai responses: tool call truncated at incomplete"}
			} else if h.incompleteToolCall {
				terminalErr = &StreamClosedError{Truncated: true, Reason: "openai responses: incomplete function call item"}
			} else if !isIncomplete {
				terminalErr = h.calls.validateCompleted()
			}
		}

		if terminalErr != nil {
			if !h.emitUsageOnce(frameUsage, emit) {
				return false
			}
			emit(Event{}, terminalErr)
			return false
		}

		for _, itemEv := range contentBatch {
			if !emit(itemEv, nil) {
				return false
			}
		}
		if !h.emitUsageOnce(frameUsage, emit) {
			return false
		}
		stopReason := "completed"
		if isIncomplete {
			stopReason = "incomplete"
		}
		emit(Event{Kind: EventDone, StopReason: stopReason}, nil)
		return false
	}

	return true
}

func (h *responsesSSEHandler) Finish(emit func(Event, error) bool) {
	emit(Event{}, &StreamClosedError{Truncated: true})
}

// splitResponsesReviewPrefix isolates the shared repository and change prefix
// into its own user message on the wire when a review prompt packs
// [L1, L2(Cache:true), L3_task] into messages[0]. Keeping L1+L2 in a separate
// input item lets downstream roles reuse the shared change prefix when the task
// changes, while leaving history and checkpoints untouched for other protocols
// and retries.
func splitResponsesReviewPrefix(messages []Message) []Message {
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
	if err := validateToolSchemas(req.Tools); err != nil {
		return errorStreamSeq(&RequestError{Err: err})
	}
	endpointURL, err := protocolEndpointURL(c.Provider.BaseURL, ProtocolOpenAIResponses)
	if err != nil {
		return errorStreamSeq(&RequestError{Err: fmt.Errorf("provider %q: %w", c.Provider.Name, err)})
	}

	withReasoning := req.Effort != "" && !c.isFieldRejected(ProtocolOpenAIResponses, "reasoning", req.Model)
	payloadReq := req
	payloadReq.Messages = splitResponsesReviewPrefix(req.Messages)
	if !withReasoning {
		payloadReq.Effort = ""
	}
	session := effectiveSessionID(req)
	idle := c.idleTimeout(req.IdleTimeout)

	input := buildResponsesInput(payloadReq)
	tools := buildResponsesTools(payloadReq.Tools)
	toolChoice := ""
	if len(payloadReq.Tools) > 0 && payloadReq.ToolChoice == ToolChoiceNone {
		toolChoice = ToolChoiceNone
	}

	var (
		resp          *http.Response
		cancel        context.CancelFunc
		apiSecret     string
		droppedEffort bool
	)

	for attempt := 0; attempt < 2; attempt++ {
		payload := responsesRequestBody{
			Include:        []string{"reasoning.encrypted_content"},
			Input:          input,
			Instructions:   payloadReq.System,
			Model:          payloadReq.Model,
			PromptCacheKey: session,
			Store:          false,
			Stream:         true,
			ToolChoice:     toolChoice,
			Tools:          tools,
		}
		if payloadReq.MaxTokens > 0 {
			payload.MaxOutputTokens = payloadReq.MaxTokens
		}
		if withReasoning && payloadReq.Effort != "" {
			payload.Reasoning = &responsesReasoningParam{Effort: payloadReq.Effort}
		}

		body, marshalErr := marshalJSONNoEscapeHTML(payload)
		if marshalErr != nil {
			return errorStreamSeq(&RequestError{Err: marshalErr})
		}

		resp, cancel, apiSecret, err = c.sendStreamRequest(ctx, ProtocolOpenAIResponses, endpointURL, session, body, idle, nil)
		if err == nil {
			if droppedEffort {
				c.markFieldRejected(ProtocolOpenAIResponses, "reasoning", req.Model)
			}
			break
		}
		var httpErr *HTTPError
		if withReasoning && errors.As(err, &httpErr) && httpErr.responsesReasoningRejected {
			withReasoning = false
			payloadReq.Effort = ""
			droppedEffort = true
			continue
		}
		break
	}
	if err != nil {
		return errorStreamSeq(err)
	}

	return streamSSE(ctx, resp, cancel, idle, newResponsesSSEHandler(payloadReq.Model, apiSecret))
}
