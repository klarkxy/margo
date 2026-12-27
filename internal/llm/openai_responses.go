package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
)

const responsesSyncItemPrefix = "__margo_seq__:"

type responsesInputInsert struct {
	atBaseIndex int
	item        map[string]any
}

type responsesInputPatch struct {
	atBaseIndex int
	phase       string
}

type responsesRequestPlan struct {
	expectedBaseLen int
	inserts         []responsesInputInsert
	patches         []responsesInputPatch
	ensureReasoning string
}

func isCompatibleResponsesReasoningOrigin(r *ReasoningBlock, model string) bool {
	if r == nil {
		return false
	}
	if r.Protocol != "" && r.Protocol != ProtocolOpenAIResponses {
		return false
	}
	if r.Model != "" && model != "" && !strings.EqualFold(strings.TrimSpace(r.Model), strings.TrimSpace(model)) {
		return false
	}
	return true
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

func buildResponsesFantasyPrompt(req Request) (fantasy.Prompt, responsesRequestPlan) {
	prompt := make(fantasy.Prompt, 0, len(req.Messages))
	var plan responsesRequestPlan
	baseIdx := 0

	for _, m := range req.Messages {
		if m.Role == "assistant" {
			foreignTurn := false
			for _, p := range m.Parts {
				if p.Kind == PartReasoning && p.Reasoning != nil && !isCompatibleResponsesReasoningOrigin(p.Reasoning, req.Model) {
					foreignTurn = true
					break
				}
			}
			type turnToolPos struct {
				baseIdx   int
				itemIndex int
			}
			var turnTools []turnToolPos
			parts := make([]fantasy.MessagePart, 0, len(m.Parts))
			for _, p := range m.Parts {
				switch p.Kind {
				case PartReasoning:
					if item, ok := responsesInlineReasoningItem(p.Reasoning, req.Model); ok {
						insertAt := baseIdx
						// If reasoning arrived late (e.g. only in response.completed) after
						// a function_call with a larger output_index, restore output_index order.
						if p.Reasoning.Index >= 0 {
							for _, tp := range turnTools {
								if tp.itemIndex > p.Reasoning.Index {
									insertAt = tp.baseIdx
									break
								}
							}
						}
						plan.inserts = append(plan.inserts, responsesInputInsert{
							atBaseIndex: insertAt,
							item:        item,
						})
					}
				case PartText:
					if p.Text != "" {
						parts = append(parts, fantasy.TextPart{Text: p.Text})
						if p.Phase != "" && !foreignTurn {
							plan.patches = append(plan.patches, responsesInputPatch{
								atBaseIndex: baseIdx,
								phase:       p.Phase,
							})
						}
						baseIdx++
					}
				case PartToolUse:
					if p.ToolUse != nil {
						args := "{}"
						if len(p.ToolUse.Args) > 0 {
							args = string(p.ToolUse.Args)
						}
						parts = append(parts, fantasy.ToolCallPart{
							ToolCallID: p.ToolUse.ID,
							ToolName:   p.ToolUse.Name,
							Input:      args,
						})
						turnTools = append(turnTools, turnToolPos{baseIdx: baseIdx, itemIndex: p.ToolUse.Index})
						baseIdx++
					}
				}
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
			if len(m.Parts) == 0 {
				continue
			}
			parts := make([]fantasy.MessagePart, 0, len(m.Parts))
			for _, p := range m.Parts {
				parts = append(parts, fantasy.TextPart{Text: p.Text})
			}
			prompt = append(prompt, fantasy.Message{
				Role:    fantasy.MessageRoleUser,
				Content: parts,
			})
			baseIdx++
			continue
		}
		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				prompt = append(prompt, fantasy.Message{
					Role:    fantasy.MessageRoleUser,
					Content: []fantasy.MessagePart{fantasy.TextPart{Text: p.Text}},
				})
				baseIdx++
			case PartToolResult:
				if p.ToolResult != nil {
					prompt = append(prompt, fantasy.Message{
						Role: fantasy.MessageRoleTool,
						Content: []fantasy.MessagePart{fantasy.ToolResultPart{
							ToolCallID: p.ToolResult.ToolUseID,
							Output:     fantasy.ToolResultOutputContentText{Text: p.ToolResult.Content},
						}},
					})
					baseIdx++
				}
			}
		}
	}

	plan.expectedBaseLen = baseIdx
	return prompt, plan
}

// responsesHTTPClient adapts charm.land/fantasy v0.48.6 Responses request
// serialization gaps at the HTTP protocol boundary without altering untouched
// L0/L1/L2 JSON fields:
//  1. Fantasy v0.48.6 prepareParams drops reasoning.effort when a model ID
//     matches nonReasoningModelPattern (`gpt-3|gpt-4|chatgpt-|-chat`), which
//     breaks custom model IDs and Margo's 400/422 reasoning rejection fallback.
//  2. Fantasy v0.48.6 toResponsesPrompt skips ContentTypeReasoning completely
//     (and drops reasoning-only assistant turns), preventing stateless
//     store=false inline replay of encrypted_content items.
//  3. Fantasy v0.48.6 has no assistant message phase field on input items.
//
// Removable once upstream Fantasy preserves ReasoningEffort for arbitrary model
// IDs, replays stateless encrypted reasoning items inline, and carries message phase.
type responsesHTTPClient struct {
	base *fantasyHTTPClient
	plan responsesRequestPlan
}

func (c *responsesHTTPClient) Do(req *http.Request) (*http.Response, error) {
	if req.Body == nil || (len(c.plan.inserts) == 0 && len(c.plan.patches) == 0 && c.plan.ensureReasoning == "") {
		return c.base.Do(req)
	}
	rawBody, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		reqErr := &RequestError{Err: fmt.Errorf("read responses request body: %w", err)}
		c.base.lastErr = reqErr
		return nil, reqErr
	}
	patched, err := patchResponsesRequestBody(rawBody, c.plan)
	if err != nil {
		reqErr := &RequestError{Err: err}
		c.base.lastErr = reqErr
		return nil, reqErr
	}
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(patched))
	out.ContentLength = int64(len(patched))
	out.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(patched)), nil
	}
	return c.base.Do(out)
}

func patchResponsesRequestBody(rawBody []byte, plan responsesRequestPlan) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &top); err != nil {
		return nil, fmt.Errorf("decode responses request body: %w", err)
	}
	changed := false
	// Guarantee stateless mode at the wire boundary.
	if rawStore, ok := top["store"]; !ok || !bytes.Equal(bytes.TrimSpace(rawStore), []byte("false")) {
		top["store"] = json.RawMessage("false")
		changed = true
	}

	if plan.ensureReasoning != "" {
		rawReas, hasReas := top["reasoning"]
		if !hasReas || len(bytes.TrimSpace(rawReas)) == 0 || bytes.Equal(bytes.TrimSpace(rawReas), []byte("null")) {
			encoded, err := json.Marshal(map[string]string{"effort": plan.ensureReasoning})
			if err != nil {
				return nil, err
			}
			top["reasoning"] = encoded
			changed = true
		}
	}

	if len(plan.inserts) > 0 || len(plan.patches) > 0 {
		var baseInput []json.RawMessage
		if rawInput, ok := top["input"]; ok {
			trimmed := bytes.TrimSpace(rawInput)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
				if err := json.Unmarshal(trimmed, &baseInput); err != nil {
					return nil, fmt.Errorf("decode responses input: %w", err)
				}
			}
		}
		if len(baseInput) != plan.expectedBaseLen {
			return nil, fmt.Errorf("responses input count mismatch: got %d, want %d", len(baseInput), plan.expectedBaseLen)
		}
		for _, patch := range plan.patches {
			var item map[string]json.RawMessage
			if err := json.Unmarshal(baseInput[patch.atBaseIndex], &item); err != nil {
				return nil, fmt.Errorf("decode responses assistant message for phase: %w", err)
			}
			phaseJSON, err := json.Marshal(patch.phase)
			if err != nil {
				return nil, err
			}
			item["phase"] = phaseJSON
			updated, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			baseInput[patch.atBaseIndex] = updated
		}
		if len(plan.inserts) > 0 {
			byPos := make(map[int][]json.RawMessage, len(plan.inserts))
			for _, ins := range plan.inserts {
				rawItem, err := json.Marshal(ins.item)
				if err != nil {
					return nil, err
				}
				byPos[ins.atBaseIndex] = append(byPos[ins.atBaseIndex], rawItem)
			}
			spliced := make([]json.RawMessage, 0, len(baseInput)+len(plan.inserts))
			for i := 0; i <= len(baseInput); i++ {
				if added := byPos[i]; len(added) > 0 {
					spliced = append(spliced, added...)
				}
				if i < len(baseInput) {
					spliced = append(spliced, baseInput[i])
				}
			}
			baseInput = spliced
		}
		encodedInput, err := json.Marshal(baseInput)
		if err != nil {
			return nil, err
		}
		top["input"] = encodedInput
		changed = true
	}

	if !changed {
		return rawBody, nil
	}
	return json.Marshal(top)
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

func (calls responseCalls) hasSeenItem(itemID, callID string) bool {
	for _, c := range calls {
		if itemID != "" && (c.itemID == itemID || c.closed[itemID]) {
			return true
		}
		if callID != "" && (c.callID == callID || c.closedCalls[callID]) {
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

func (calls responseCalls) freeIndex(preferred int) int {
	if c := calls[preferred]; c == nil || (c.callID == "" && len(c.closed) == 0) {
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
	outputIndex int
	encrypted   string
	hasRaw      bool
}

type responsesMessageSeen struct {
	textSeen     bool
	phase        string
	phaseEmitted bool
}

type responsesOutputItemEnvelope struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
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

func (item responsesOutputItemEnvelope) outputText() string {
	var b strings.Builder
	for _, part := range item.Content {
		if part.Type == "output_text" {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

// responsesSSEBoundary adapts charm.land/fantasy v0.48.6 and
// github.com/charmbracelet/openai-go v0.0.0-20260921175203-216db9e71b83
// Responses streaming gaps at the wire boundary:
//  1. openai-go ssestream treats top-level `"error": null` as an error and
//     ignores `event: error` frames lacking a top-level `"error"` field; strip
//     null error keys and capture typed *StreamError payloads (with usage first).
//  2. openai-go apijson decodes leniently without returning
//     *json.UnmarshalTypeError for mismatched field types; strictly validate
//     envelopes and output items into *StreamProtocolError.
//  3. Fantasy v0.48.6 ignores response.function_call_arguments.done, drops
//     pre-start argument deltas, ignores item_id/output_index mismatch and
//     index reuse, loses output_index on parts, and emits tool calls before
//     validating terminal completion; enforce responseCalls ordering/validation
//     and gate tool execution on abnormal/truncated terminal states.
//  4. Fantasy v0.48.6 drops done.Item.EncryptedContent on reasoning items,
//     drops standalone reasoning deltas/done without prior output_item.added,
//     ignores response.completed/incomplete response.output[] (late reasoning
//     items and message phase), drops usage on response.failed, collapses
//     missing vs zero usage, and reads past terminal events until EOF; observe
//     these fields in exact FIFO order via zero-delta sync markers, emit usage
//     once without double subtraction, and close cleanly on the first terminal.
//
// Removable once upstream openai-go and Fantasy v0.48.6+ close these gaps.
type responsesSSEBoundary struct {
	model  string
	apiKey string

	mu                  sync.Mutex
	nextSeq             uint64
	batches             map[uint64][]Event
	calls               responseCalls
	sawAnyToolCall      bool
	terminated          bool
	stopReason          string
	usageEmitted        bool
	pendingUsage        *Usage
	streamErr           error
	reasoningByID       map[string]responsesReasoningSeen
	reasoningByIndex    map[int]responsesReasoningSeen
	reasoningAddedIndex map[string]int
	messagesByID        map[string]*responsesMessageSeen
	messagesByIndex     map[int]*responsesMessageSeen
}

func newResponsesSSEBoundary(model, apiKey string) *responsesSSEBoundary {
	return &responsesSSEBoundary{
		model:               model,
		apiKey:              apiKey,
		batches:             make(map[uint64][]Event),
		calls:               make(responseCalls),
		reasoningByID:       make(map[string]responsesReasoningSeen),
		reasoningByIndex:    make(map[int]responsesReasoningSeen),
		reasoningAddedIndex: make(map[string]int),
		messagesByID:        make(map[string]*responsesMessageSeen),
		messagesByIndex:     make(map[int]*responsesMessageSeen),
	}
}

func (b *responsesSSEBoundary) enqueueLocked(events []Event) uint64 {
	b.nextSeq++
	seq := b.nextSeq
	b.batches[seq] = events
	return seq
}

func (b *responsesSSEBoundary) popBatch(seq uint64) []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	batch := b.batches[seq]
	delete(b.batches, seq)
	if len(batch) == 0 {
		return nil
	}
	out := batch[:0]
	for _, ev := range batch {
		if ev.Kind == EventUsage {
			if b.pendingUsage == nil {
				continue
			}
			b.pendingUsage = nil
		}
		out = append(out, ev)
	}
	return out
}

func (b *responsesSSEBoundary) drainPendingUsage() *Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.pendingUsage
	b.pendingUsage = nil
	return u
}

func (b *responsesSSEBoundary) getOrCreateMessageLocked(itemID string, outputIndex int) *responsesMessageSeen {
	if itemID != "" {
		if m := b.messagesByID[itemID]; m != nil {
			if b.messagesByIndex[outputIndex] == nil {
				b.messagesByIndex[outputIndex] = m
			}
			return m
		}
	}
	if m := b.messagesByIndex[outputIndex]; m != nil {
		if itemID != "" {
			b.messagesByID[itemID] = m
		}
		return m
	}
	m := &responsesMessageSeen{}
	if itemID != "" {
		b.messagesByID[itemID] = m
	}
	b.messagesByIndex[outputIndex] = m
	return m
}

func (b *responsesSSEBoundary) phaseForTextDelta(itemID string) string {
	if itemID == "" {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.messagesByID[itemID]
	if m == nil || m.phase == "" {
		return ""
	}
	m.phaseEmitted = true
	return m.phase
}

func (b *responsesSSEBoundary) terminalState() (stopReason string, streamErr error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopReason, b.streamErr
}

func stripNullTopLevelError(data []byte) []byte {
	if !bytes.Contains(data, []byte(`"error"`)) {
		return data
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal(data, &probe) != nil {
		return data
	}
	if rawErr, ok := probe["error"]; ok && bytes.Equal(bytes.TrimSpace(rawErr), []byte("null")) {
		delete(probe, "error")
		if cleaned, err := json.Marshal(probe); err == nil {
			return cleaned
		}
	}
	return data
}

func emitResponsesSync(emit func(string, []byte) error, seq uint64) error {
	frame := fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"%s%d","delta":""}`, responsesSyncItemPrefix, seq)
	return emit("", []byte(frame))
}

func (b *responsesSSEBoundary) recordReasoningLocked(itemID string, outputIndex int, encrypted string, raw []byte) {
	seen := responsesReasoningSeen{
		outputIndex: outputIndex,
		encrypted:   encrypted,
		hasRaw:      len(raw) > 0,
	}
	b.reasoningByIndex[outputIndex] = seen
	if itemID != "" {
		b.reasoningByID[itemID] = seen
	}
}

func (b *responsesSSEBoundary) lookupReasoningLocked(itemID string, outputIndex int) (responsesReasoningSeen, bool) {
	if itemID != "" {
		if seen, ok := b.reasoningByID[itemID]; ok {
			return seen, true
		}
	}
	seen, ok := b.reasoningByIndex[outputIndex]
	return seen, ok
}

func (b *responsesSSEBoundary) wrap(rc io.ReadCloser) io.ReadCloser {
	return newSSEFramePipe(rc, func(event string, data []byte, emit func(string, []byte) error) error {
		trimmed := bytes.TrimSpace(data)
		b.mu.Lock()
		if b.terminated {
			b.mu.Unlock()
			return io.EOF
		}
		b.mu.Unlock()

		if event != "error" && (len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]"))) {
			return nil
		}

		var ev struct {
			Type        string          `json:"type"`
			Delta       string          `json:"delta"`
			Arguments   string          `json:"arguments"`
			ItemID      string          `json:"item_id"`
			OutputIndex int             `json:"output_index"`
			Item        json.RawMessage `json:"item"`
			Response    struct {
				Output []json.RawMessage `json:"output"`
				Error  *struct {
					Type string `json:"type"`
					Code any    `json:"code"`
				} `json:"error"`
				Usage *responsesWireUsage `json:"usage"`
			} `json:"response"`
			Usage *responsesWireUsage `json:"usage"`
			Error json.RawMessage     `json:"error"`
			Code  any                 `json:"code"`
		}
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			if event == "error" {
				raw := string(trimmed)
				summary := SanitizeErrorTextWithSecrets(raw, b.apiKey)
				if summary == "" {
					summary = "error"
				}
				b.mu.Lock()
				b.terminated = true
				b.streamErr = newStreamError("openai responses stream error", "", "", summary, b.apiKey, raw)
				b.mu.Unlock()
				if err := emit("error", []byte(`{"type":"error","error":{"message":"margo_sse_error"}}`)); err != nil {
					return err
				}
				return io.EOF
			}
			return streamProtocolErrorf("decode openai responses stream event: %w", err)
		}

		trimmedErr := bytes.TrimSpace(ev.Error)
		hasTopErr := len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, []byte("null"))

		if event == "error" || ev.Type == "response.failed" || ev.Type == "error" || hasTopErr {
			var usageSeq uint64
			raw := string(trimmed)
			summary := SanitizeErrorBodyWithSecrets(raw, b.apiKey)
			if summary == "" {
				summary = cmp.Or(ev.Type, "error")
			}
			errType, errCode := "", ""
			if ev.Response.Error != nil {
				errType = ev.Response.Error.Type
				if ev.Response.Error.Code != nil {
					errCode = fmt.Sprint(ev.Response.Error.Code)
				}
			}
			if hasTopErr {
				var topErr struct {
					Type string `json:"type"`
					Code any    `json:"code"`
				}
				if json.Unmarshal(trimmedErr, &topErr) == nil {
					if errType == "" {
						errType = topErr.Type
					}
					if errCode == "" && topErr.Code != nil {
						errCode = fmt.Sprint(topErr.Code)
					}
				}
			}
			if errCode == "" && ev.Code != nil {
				errCode = fmt.Sprint(ev.Code)
			}
			b.mu.Lock()
			b.terminated = true
			usage := ev.Response.Usage
			if usage == nil {
				usage = ev.Usage
			}
			if usage != nil && !b.usageEmitted {
				b.usageEmitted = true
				u := normalizeResponsesUsage(usage)
				b.pendingUsage = &u
				usageSeq = b.enqueueLocked([]Event{{Kind: EventUsage, Usage: &u}})
			}
			b.streamErr = newStreamError("openai responses stream error", errType, errCode, summary, b.apiKey, raw)
			b.mu.Unlock()
			if usageSeq != 0 {
				if err := emitResponsesSync(emit, usageSeq); err != nil {
					return err
				}
			}
			forward := trimmed
			if ev.Type != "response.failed" && ev.Type != "error" && !hasTopErr {
				forward = []byte(`{"type":"error","error":{"message":"margo_sse_error"}}`)
			}
			if err := emit(event, forward); err != nil {
				return err
			}
			return io.EOF
		}

		cleaned := stripNullTopLevelError(trimmed)

		switch ev.Type {
		case "response.output_text.delta":
			b.mu.Lock()
			msg := b.getOrCreateMessageLocked(ev.ItemID, ev.OutputIndex)
			msg.textSeen = true
			b.mu.Unlock()
			return emit(event, cleaned)

		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			kind := EventReasoningDelta
			if ev.Type == "response.reasoning_summary_text.delta" {
				kind = eventReasoningSummaryDelta
			}
			r := &ReasoningBlock{
				Index:     ev.OutputIndex,
				Protocol:  ProtocolOpenAIResponses,
				Model:     b.model,
				TextDelta: ev.Delta,
			}
			b.mu.Lock()
			if ev.ItemID != "" {
				b.reasoningAddedIndex[ev.ItemID] = ev.OutputIndex
			}
			seq := b.enqueueLocked([]Event{{Kind: kind, Text: ev.Delta, Reasoning: r}})
			b.mu.Unlock()
			if err := emitResponsesSync(emit, seq); err != nil {
				return err
			}
			return emit(event, cleaned)

		case "response.output_item.added", "response.output_item.done":
			var item responsesOutputItemEnvelope
			if err := json.Unmarshal(ev.Item, &item); err != nil {
				return streamProtocolErrorf("decode openai responses output item: %w", err)
			}
			var batch []Event
			var protoErr error
			b.mu.Lock()
			switch item.Type {
			case "function_call":
				b.sawAnyToolCall = true
				kind := EventToolCallStart
				if ev.Type == "response.output_item.done" {
					kind = EventToolCallEnd
				}
				b.calls.event(kind, ev.OutputIndex, item.ID, item.CallID, item.Name, item.Arguments, func(e Event, err error) bool {
					if err != nil {
						protoErr = err
						return false
					}
					batch = append(batch, e)
					return true
				})
			case "reasoning":
				if ev.Type == "response.output_item.added" {
					if item.ID != "" {
						b.reasoningAddedIndex[item.ID] = ev.OutputIndex
					}
				} else {
					encrypted := cmp.Or(item.EncryptedContent, item.EncryptedContents)
					rawCopy := bytes.Clone(ev.Item)
					b.recordReasoningLocked(item.ID, ev.OutputIndex, encrypted, rawCopy)
					batch = append(batch, Event{
						Kind: EventReasoningDelta,
						Reasoning: &ReasoningBlock{
							Index:            ev.OutputIndex,
							Protocol:         ProtocolOpenAIResponses,
							Model:            b.model,
							EncryptedContent: encrypted,
							Raw:              rawCopy,
							Complete:         true,
						},
					})
				}
			case "message":
				msg := b.getOrCreateMessageLocked(item.ID, ev.OutputIndex)
				if item.Phase != "" {
					msg.phase = item.Phase
				}
				if ev.Type == "response.output_item.done" {
					text := item.outputText()
					if !msg.textSeen && text != "" {
						msg.textSeen = true
						if msg.phase != "" {
							msg.phaseEmitted = true
						}
						batch = append(batch, Event{Kind: EventTextDelta, Text: text, Phase: msg.phase})
					} else if msg.textSeen && msg.phase != "" && !msg.phaseEmitted {
						msg.phaseEmitted = true
						batch = append(batch, Event{Kind: EventTextDelta, Phase: msg.phase})
					}
				}
			}
			var seq uint64
			if len(batch) > 0 {
				seq = b.enqueueLocked(batch)
			}
			b.mu.Unlock()
			if seq != 0 {
				if err := emitResponsesSync(emit, seq); err != nil {
					return err
				}
			}
			if protoErr != nil {
				return protoErr
			}
			return emit(event, cleaned)

		case "response.function_call_arguments.delta":
			var batch []Event
			var protoErr error
			b.mu.Lock()
			b.sawAnyToolCall = true
			b.calls.event(EventToolCallArgsDelta, ev.OutputIndex, ev.ItemID, "", "", ev.Delta, func(e Event, err error) bool {
				if err != nil {
					protoErr = err
					return false
				}
				batch = append(batch, e)
				return true
			})
			var seq uint64
			if len(batch) > 0 {
				seq = b.enqueueLocked(batch)
			}
			b.mu.Unlock()
			if seq != 0 {
				if err := emitResponsesSync(emit, seq); err != nil {
					return err
				}
			}
			if protoErr != nil {
				return protoErr
			}
			return emit(event, cleaned)

		case "response.function_call_arguments.done":
			var batch []Event
			var protoErr error
			b.mu.Lock()
			b.sawAnyToolCall = true
			if ev.Arguments == "" {
				c := b.calls[ev.OutputIndex]
				if c != nil && c.callID != "" && (ev.ItemID == "" || ev.ItemID == c.itemID) {
					c.awaitingSnapshot = true
					b.mu.Unlock()
					return emit(event, cleaned)
				}
			}
			b.calls.event(EventToolCallEnd, ev.OutputIndex, ev.ItemID, "", "", ev.Arguments, func(e Event, err error) bool {
				if err != nil {
					protoErr = err
					return false
				}
				batch = append(batch, e)
				return true
			})
			var seq uint64
			if len(batch) > 0 {
				seq = b.enqueueLocked(batch)
			}
			b.mu.Unlock()
			if seq != 0 {
				if err := emitResponsesSync(emit, seq); err != nil {
					return err
				}
			}
			if protoErr != nil {
				return protoErr
			}
			return emit(event, cleaned)

		case "response.completed", "response.incomplete":
			var usageBatch []Event
			var contentBatch []Event
			var terminalErr error
			b.mu.Lock()
			b.terminated = true
			usage := ev.Response.Usage
			if usage == nil {
				usage = ev.Usage
			}
			if usage != nil && !b.usageEmitted {
				b.usageEmitted = true
				u := normalizeResponsesUsage(usage)
				b.pendingUsage = &u
				usageBatch = append(usageBatch, Event{Kind: EventUsage, Usage: &u})
			}

			for idx, rawItem := range ev.Response.Output {
				var item responsesOutputItemEnvelope
				if err := json.Unmarshal(rawItem, &item); err != nil {
					continue
				}
				switch item.Type {
				case "reasoning":
					encrypted := cmp.Or(item.EncryptedContent, item.EncryptedContents)
					prev, seen := b.lookupReasoningLocked(item.ID, idx)
					outIdx := idx
					if seen {
						outIdx = prev.outputIndex
					} else if item.ID != "" {
						if addedIdx, ok := b.reasoningAddedIndex[item.ID]; ok {
							outIdx = addedIdx
						}
					}
					if !seen || (encrypted != "" && prev.encrypted != encrypted) || !prev.hasRaw {
						rawCopy := bytes.Clone(rawItem)
						b.recordReasoningLocked(item.ID, outIdx, encrypted, rawCopy)
						contentBatch = append(contentBatch, Event{
							Kind: EventReasoningDelta,
							Reasoning: &ReasoningBlock{
								Index:            outIdx,
								Protocol:         ProtocolOpenAIResponses,
								Model:            b.model,
								EncryptedContent: encrypted,
								Raw:              rawCopy,
								Complete:         true,
							},
						})
					}
				case "message":
					msg := b.getOrCreateMessageLocked(item.ID, idx)
					if item.Phase != "" {
						msg.phase = item.Phase
					}
					text := item.outputText()
					if !msg.textSeen && text != "" {
						msg.textSeen = true
						if msg.phase != "" {
							msg.phaseEmitted = true
						}
						contentBatch = append(contentBatch, Event{Kind: EventTextDelta, Text: text, Phase: msg.phase})
					} else if msg.textSeen && msg.phase != "" && !msg.phaseEmitted {
						msg.phaseEmitted = true
						contentBatch = append(contentBatch, Event{Kind: EventTextDelta, Phase: msg.phase})
					}
				case "function_call":
					b.sawAnyToolCall = true
					if ev.Type == "response.completed" {
						if openIdx, isOpen := b.calls.openIndexForItem(item.ID, item.CallID); isOpen {
							if item.Arguments != "" {
								b.calls.event(EventToolCallEnd, openIdx, item.ID, item.CallID, item.Name, item.Arguments, func(e Event, err error) bool {
									if err != nil {
										terminalErr = err
										return false
									}
									contentBatch = append(contentBatch, e)
									return true
								})
							}
						} else if !b.calls.hasSeenItem(item.ID, item.CallID) {
							callIdx := b.calls.freeIndex(idx)
							ok := b.calls.event(EventToolCallStart, callIdx, item.ID, item.CallID, item.Name, "", func(e Event, err error) bool {
								if err != nil {
									terminalErr = err
									return false
								}
								contentBatch = append(contentBatch, e)
								return true
							})
							if ok {
								b.calls.event(EventToolCallEnd, callIdx, item.ID, item.CallID, item.Name, item.Arguments, func(e Event, err error) bool {
									if err != nil {
										terminalErr = err
										return false
									}
									contentBatch = append(contentBatch, e)
									return true
								})
							}
						}
					}
				}
			}

			if terminalErr == nil {
				if ev.Type == "response.incomplete" && b.sawAnyToolCall {
					terminalErr = &StreamClosedError{Truncated: true, Reason: "openai responses: tool call truncated at incomplete"}
				} else if ev.Type == "response.completed" {
					terminalErr = b.calls.validateCompleted()
				}
			}

			if terminalErr != nil {
				var usageSeq uint64
				if len(usageBatch) > 0 {
					usageSeq = b.enqueueLocked(usageBatch)
				}
				b.mu.Unlock()
				if usageSeq != 0 {
					if err := emitResponsesSync(emit, usageSeq); err != nil {
						return err
					}
				}
				return terminalErr
			}

			b.stopReason = strings.TrimPrefix(ev.Type, "response.")
			combined := make([]Event, 0, len(contentBatch)+len(usageBatch))
			combined = append(combined, contentBatch...)
			combined = append(combined, usageBatch...)
			var finalSeq uint64
			if len(combined) > 0 {
				finalSeq = b.enqueueLocked(combined)
			}
			b.mu.Unlock()
			if finalSeq != 0 {
				if err := emitResponsesSync(emit, finalSeq); err != nil {
					return err
				}
			}
			if err := emit(event, cleaned); err != nil {
				return err
			}
			return io.EOF
		}

		return emit(event, cleaned)
	})
}

type openAIResponsesConsumer struct {
	ctx      context.Context
	boundary *responsesSSEBoundary
}

func (c *openAIResponsesConsumer) HandlePart(part fantasy.StreamPart, emit func(Event, error) bool) bool {
	switch part.Type {
	case fantasy.StreamPartTypeTextDelta:
		if strings.HasPrefix(part.ID, responsesSyncItemPrefix) {
			if seq, err := strconv.ParseUint(strings.TrimPrefix(part.ID, responsesSyncItemPrefix), 10, 64); err == nil {
				for _, ev := range c.boundary.popBatch(seq) {
					if !emit(ev, nil) {
						return false
					}
				}
			}
			return true
		}
		if part.Delta != "" {
			phase := c.boundary.phaseForTextDelta(part.ID)
			return emit(Event{Kind: EventTextDelta, Text: part.Delta, Phase: phase}, nil)
		}
	case fantasy.StreamPartTypeFinish:
		stopReason, _ := c.boundary.terminalState()
		if stopReason == "" {
			stopReason = "completed"
		}
		return emit(Event{Kind: EventDone, StopReason: stopReason}, nil)
	}
	return true
}

func (c *openAIResponsesConsumer) FlushUsage(emit func(Event, error) bool) bool {
	if u := c.boundary.drainPendingUsage(); u != nil {
		return emit(Event{Kind: EventUsage, Usage: u}, nil)
	}
	return true
}

func (c *openAIResponsesConsumer) Finish(emit func(Event, error) bool) {
	if !c.FlushUsage(emit) {
		return
	}
	if stopReason, streamErr := c.boundary.terminalState(); streamErr != nil {
		emit(Event{}, streamErr)
		return
	} else if stopReason != "" {
		emit(Event{Kind: EventDone, StopReason: stopReason}, nil)
		return
	}
	emit(Event{}, &StreamClosedError{Truncated: true})
}

func (c *openAIResponsesConsumer) MapError(err error, emit func(Event, error) bool) error {
	if !c.FlushUsage(emit) {
		return nil
	}
	if _, streamErr := c.boundary.terminalState(); streamErr != nil {
		return streamErr
	}
	return mapFantasyStreamError(c.ctx, "openai responses", err)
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
	session := effectiveSessionID(req)
	idle := c.idleTimeout(req.IdleTimeout)

	prompt, basePlan := buildResponsesFantasyPrompt(payloadReq)
	tools := toFantasyTools(payloadReq.Tools)
	toolChoice := toFantasyToolChoice(payloadReq.Tools, payloadReq.ToolChoice)
	var maxOut *int64
	if payloadReq.MaxTokens > 0 {
		v := int64(payloadReq.MaxTokens)
		maxOut = &v
	}

	var (
		stream        fantasy.StreamResponse
		state         *fantasyHTTPState
		boundary      *responsesSSEBoundary
		err           error
		droppedEffort bool
	)

	for attempt := 0; attempt < 2; attempt++ {
		boundary = newResponsesSSEBoundary(payloadReq.Model, apiKey(c.Provider))
		var baseURL, apiSecret string
		var doer *fantasyHTTPClient
		baseURL, apiSecret, doer, state, err = c.prepareFantasyCall(ctx, ProtocolOpenAIResponses, session, idle, boundary.wrap)
		if err != nil {
			return errorStreamSeq(err)
		}

		plan := basePlan
		storeFalse := false
		respOpts := &openai.ResponsesProviderOptions{
			Store:   &storeFalse,
			Include: []openai.IncludeType{openai.IncludeReasoningEncryptedContent},
		}
		if payloadReq.System != "" {
			sys := payloadReq.System
			respOpts.Instructions = &sys
		}
		if session != "" {
			key := session
			respOpts.PromptCacheKey = &key
		}
		if withReasoning && payloadReq.Effort != "" {
			effort := openai.ReasoningEffort(payloadReq.Effort)
			respOpts.ReasoningEffort = &effort
			plan.ensureReasoning = payloadReq.Effort
		}

		call := fantasy.Call{
			Prompt:          prompt,
			MaxOutputTokens: maxOut,
			Tools:           tools,
			ToolChoice:      toolChoice,
			ProviderOptions: openai.NewResponsesProviderOptions(respOpts),
		}

		httpDoer := &responsesHTTPClient{base: doer, plan: plan}
		providerOpts := []openai.Option{
			openai.WithBaseURL(baseURL),
			openai.WithAPIKey(fantasySDKKey(apiSecret)),
			openai.WithHTTPClient(httpDoer),
			openai.WithUseResponsesAPI(),
			openai.WithResponsesAPIFunc(func(string) bool { return true }),
		}
		if c.UserAgent != "" {
			providerOpts = append(providerOpts, openai.WithUserAgent(c.UserAgent))
		}
		prov, provErr := openai.New(providerOpts...)
		if provErr != nil {
			state.abort()
			return errorStreamSeq(&RequestError{Err: provErr})
		}
		model, modelErr := prov.LanguageModel(ctx, payloadReq.Model)
		if modelErr != nil {
			state.abort()
			return errorStreamSeq(&RequestError{Err: modelErr})
		}
		stream, err = model.Stream(ctx, call)
		if err == nil && doer.lastErr != nil {
			err = doer.lastErr
		}
		if err == nil {
			if droppedEffort {
				c.markFieldRejected(ProtocolOpenAIResponses, "reasoning", req.Model)
			}
			break
		}
		state.abort()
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

	consumer := &openAIResponsesConsumer{
		ctx:      ctx,
		boundary: boundary,
	}
	return runFantasyStream(ctx, stream, idle, state, consumer)
}
