package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const wireHashHexLen = 16 // 64-bit truncated SHA-256 hex digest (opaque, non-reversible)

// WireFingerprint captures opaque, non-reversible SHA-256 hashes of a final
// serialized model request right before it is transmitted on the wire.
// It never stores prompt text, tool outputs, credentials, or raw cache keys.
type WireFingerprint struct {
	Protocol        string
	SystemToolsHash string   // Opaque SHA-256[:16] of wire system/instructions + tools.
	PrefixHash      string   // Opaque SHA-256[:16] of full wire prefix (system + tools + all items).
	ControlHash     string   // Opaque SHA-256[:16] of effective wire control plane.
	ItemCount       int      // Number of conversation message / input items on the wire.
	ItemHashes      []string // Cumulative prefix hashes: ItemHashes[0]==SystemToolsHash, ItemHashes[k]==hash through item k-1.

	Controls WireControlSummary
}

// WireControlSummary records non-sensitive normalized wire control settings so
// telemetry can report which control dimension changed between turns without
// exposing raw prompts, secrets, or session keys.
type WireControlSummary struct {
	Protocol           string
	Model              string
	Effort             string
	ToolChoice         string
	ToolChoiceHash     string
	MaxTokens          int
	HasTools           bool
	HasPromptCacheKey  bool
	PromptCacheKeyHash string
	Store              string
	Include            string
	SystemCacheControl bool
	MsgCacheControl    bool
	MsgTrailingCache   bool
	MsgPinnedCacheHash string
}

// WireDrift summarizes whether the wire prefix or wire control plane changed
// between a previous turn's request and the current turn's request.
type WireDrift struct {
	Comparable         bool
	PrefixChanged      bool
	PrefixDriftScope   string // "", "system_tools", "messages", "truncated"
	MatchedPrefixItems int
	PrevItems          int
	ControlChanged     bool
	ControlDiff        []string
}

type wireFingerprintObserverKey struct{}

// WithWireFingerprintObserver attaches an observer invoked with the opaque
// WireFingerprint of each final serialized HTTP request sent by Client.
func WithWireFingerprintObserver(ctx context.Context, observe func(WireFingerprint)) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, wireFingerprintObserverKey{}, observe)
}

func wireFingerprintObserverFrom(ctx context.Context) func(WireFingerprint) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(wireFingerprintObserverKey{}).(func(WireFingerprint))
	return fn
}

func observeWireFingerprint(ctx context.Context, protocol string, body []byte) {
	fn := wireFingerprintObserverFrom(ctx)
	if fn == nil || len(body) == 0 {
		return
	}
	if fp, ok := ComputeWireFingerprint(protocol, body); ok {
		fn(fp)
	}
}

// SharedPrefixHash returns the opaque hash covering system + tools + the first
// wire message/input item when present (or SystemToolsHash if there are no items).
func (fp WireFingerprint) SharedPrefixHash() string {
	if len(fp.ItemHashes) > 1 {
		return fp.ItemHashes[1]
	}
	return fp.SystemToolsHash
}

// ComparePrev compares cur against an earlier turn's wire fingerprint to
// determine whether prev's entire serialized prompt remained a byte-identical
// prefix of cur and whether any wire control-plane field changed.
func (cur WireFingerprint) ComparePrev(prev WireFingerprint) WireDrift {
	if prev.PrefixHash == "" || cur.PrefixHash == "" || len(prev.ItemHashes) == 0 || len(cur.ItemHashes) == 0 {
		return WireDrift{}
	}
	drift := WireDrift{
		Comparable: true,
		PrevItems:  prev.ItemCount,
	}
	if cur.ItemHashes[0] != prev.ItemHashes[0] {
		drift.PrefixChanged = true
		drift.PrefixDriftScope = "system_tools"
	} else {
		limit := min(prev.ItemCount, cur.ItemCount)
		if limit >= len(prev.ItemHashes) {
			limit = len(prev.ItemHashes) - 1
		}
		if limit >= len(cur.ItemHashes) {
			limit = len(cur.ItemHashes) - 1
		}
		matched := 0
		for i := 1; i <= limit; i++ {
			if cur.ItemHashes[i] == prev.ItemHashes[i] {
				matched = i
			} else {
				break
			}
		}
		drift.MatchedPrefixItems = matched
		if cur.ItemCount < prev.ItemCount {
			drift.PrefixChanged = true
			if matched == cur.ItemCount {
				drift.PrefixDriftScope = "truncated"
			} else {
				drift.PrefixDriftScope = "messages"
			}
		} else if matched < prev.ItemCount {
			drift.PrefixChanged = true
			drift.PrefixDriftScope = "messages"
		}
	}

	if cur.ControlHash != prev.ControlHash {
		drift.ControlChanged = true
		drift.ControlDiff = diffWireControls(prev.Controls, cur.Controls)
	}
	return drift
}

func diffWireControls(prev, cur WireControlSummary) []string {
	var diff []string
	if prev.Protocol != cur.Protocol {
		diff = append(diff, "protocol")
	}
	if prev.Model != cur.Model {
		diff = append(diff, "model")
	}
	if prev.Effort != cur.Effort {
		diff = append(diff, "effort")
	}
	if prev.ToolChoice != cur.ToolChoice || prev.ToolChoiceHash != cur.ToolChoiceHash {
		diff = append(diff, "tool_choice")
	}
	if prev.MaxTokens != cur.MaxTokens {
		diff = append(diff, "max_tokens")
	}
	if prev.HasTools != cur.HasTools {
		diff = append(diff, "tools")
	}
	if prev.HasPromptCacheKey != cur.HasPromptCacheKey || prev.PromptCacheKeyHash != cur.PromptCacheKeyHash {
		diff = append(diff, "cache_key")
	}
	if prev.Store != cur.Store {
		diff = append(diff, "store")
	}
	if prev.Include != cur.Include {
		diff = append(diff, "include")
	}
	if prev.SystemCacheControl != cur.SystemCacheControl ||
		prev.MsgCacheControl != cur.MsgCacheControl ||
		prev.MsgTrailingCache != cur.MsgTrailingCache ||
		prev.MsgPinnedCacheHash != cur.MsgPinnedCacheHash {
		diff = append(diff, "cache_control")
	}
	return diff
}

// ComputeWireFingerprint hashes a final serialized JSON request body for the
// given protocol into opaque, non-reversible SHA-256 prefix and control hashes.
func ComputeWireFingerprint(protocol string, body []byte) (WireFingerprint, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		return WireFingerprint{}, false
	}

	proto := strings.TrimSpace(protocol)
	if proto == "" {
		proto = ProtocolOpenAIChat
	}

	var (
		sysParts [][]byte
		items    [][]byte
		controls WireControlSummary
	)
	controls.Protocol = proto
	controls.Model = decodeJSONString(top["model"])
	controls.HasTools = hasNonEmptyJSONArray(top["tools"])
	toolsRaw := normalizedRawValue(top["tools"])

	switch proto {
	case ProtocolOpenAIResponses:
		if raw := normalizedRawValue(top["instructions"]); len(raw) > 0 {
			sysParts = append(sysParts, raw)
		}
		if rawInput := normalizedRawValue(top["input"]); len(rawInput) > 0 {
			var arr []json.RawMessage
			if json.Unmarshal(rawInput, &arr) == nil {
				items = make([][]byte, 0, len(arr))
				for _, item := range arr {
					items = append(items, bytes.TrimSpace(item))
				}
			} else {
				items = [][]byte{rawInput}
			}
		}
		controls.Effort = decodeResponsesReasoningControl(top["reasoning"])
		controls.ToolChoice, controls.ToolChoiceHash = decodeToolChoiceControl(top["tool_choice"])
		controls.MaxTokens = decodeJSONInt(top["max_output_tokens"])
		controls.HasPromptCacheKey, controls.PromptCacheKeyHash = decodePromptCacheKeyControl(top["prompt_cache_key"])
		controls.Store = decodeJSONScalarString(top["store"])
		controls.Include = decodeSortedStringArray(top["include"])

	case ProtocolAnthropic:
		if rawSys := normalizedRawValue(top["system"]); len(rawSys) > 0 {
			stripped, hasCache := stripAnthropicSystemCacheControl(rawSys)
			controls.SystemCacheControl = hasCache
			sysParts = append(sysParts, stripped)
		}
		if rawMsgs := normalizedRawValue(top["messages"]); len(rawMsgs) > 0 {
			var arr []json.RawMessage
			if json.Unmarshal(rawMsgs, &arr) == nil {
				items = make([][]byte, 0, len(arr))
				var pinned []string
				lastMsgIdx := len(arr) - 1
				for msgIdx, msg := range arr {
					stripped, cacheBlocks, lastBlockIdx := stripAnthropicMessageCacheControl(msg)
					for _, blkIdx := range cacheBlocks {
						controls.MsgCacheControl = true
						if msgIdx == lastMsgIdx && blkIdx == lastBlockIdx {
							controls.MsgTrailingCache = true
						} else {
							pinned = append(pinned, strconv.Itoa(msgIdx)+":"+strconv.Itoa(blkIdx))
						}
					}
					items = append(items, stripped)
				}
				if len(pinned) > 0 {
					controls.MsgPinnedCacheHash = hashOpaqueValue("margo.wire.antcc.v1", strings.Join(pinned, ","))
				}
			}
		}
		controls.Effort = decodeAnthropicThinkingControl(top["thinking"])
		controls.ToolChoice, controls.ToolChoiceHash = decodeToolChoiceControl(top["tool_choice"])
		controls.MaxTokens = decodeJSONInt(top["max_tokens"])

	default: // ProtocolOpenAIChat and OpenAI-compatible chat completions
		if rawMsgs := normalizedRawValue(top["messages"]); len(rawMsgs) > 0 {
			var arr []json.RawMessage
			if json.Unmarshal(rawMsgs, &arr) == nil {
				sysEnd := 0
				for sysEnd < len(arr) && isChatSystemRole(arr[sysEnd]) {
					sysParts = append(sysParts, bytes.TrimSpace(arr[sysEnd]))
					sysEnd++
				}
				items = make([][]byte, 0, len(arr)-sysEnd)
				for _, msg := range arr[sysEnd:] {
					items = append(items, bytes.TrimSpace(msg))
				}
			}
		}
		controls.Effort = decodeJSONString(top["reasoning_effort"])
		if controls.Effort == "" {
			controls.Effort = decodeResponsesReasoningControl(top["reasoning"])
		}
		controls.ToolChoice, controls.ToolChoiceHash = decodeToolChoiceControl(top["tool_choice"])
		controls.MaxTokens = decodeJSONInt(top["max_completion_tokens"])
		if controls.MaxTokens == 0 {
			controls.MaxTokens = decodeJSONInt(top["max_tokens"])
		}
		controls.HasPromptCacheKey, controls.PromptCacheKeyHash = decodePromptCacheKeyControl(top["prompt_cache_key"])
	}

	// Compute cumulative SHA-256 chain:
	// state[0] = H(domain_sys, proto, sysParts..., tools)
	// state[k] = H(domain_item, state[k-1], items[k-1])
	state := hashWireSystemTools(proto, sysParts, toolsRaw)
	itemHashes := make([]string, len(items)+1)
	itemHashes[0] = truncateHash(state)
	for i, item := range items {
		state = hashWireNextItem(state, item)
		itemHashes[i+1] = truncateHash(state)
	}

	return WireFingerprint{
		Protocol:        proto,
		SystemToolsHash: itemHashes[0],
		PrefixHash:      itemHashes[len(itemHashes)-1],
		ControlHash:     hashWireControls(controls),
		ItemCount:       len(items),
		ItemHashes:      itemHashes,
		Controls:        controls,
	}, true
}

func hashWireSystemTools(proto string, sysParts [][]byte, toolsRaw []byte) [sha256.Size]byte {
	h := sha256.New()
	_, _ = h.Write([]byte("margo.wire.sys.v1\x00"))
	writeHashSegment(h, []byte(proto))
	var countBuf [8]byte
	binary.BigEndian.PutUint64(countBuf[:], uint64(len(sysParts)))
	_, _ = h.Write(countBuf[:])
	for _, p := range sysParts {
		writeHashSegment(h, p)
	}
	writeHashSegment(h, toolsRaw)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

func hashWireNextItem(prev [sha256.Size]byte, item []byte) [sha256.Size]byte {
	h := sha256.New()
	_, _ = h.Write([]byte("margo.wire.item.v1\x00"))
	_, _ = h.Write(prev[:])
	writeHashSegment(h, item)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

func hashWireControls(c WireControlSummary) string {
	h := sha256.New()
	_, _ = h.Write([]byte("margo.wire.ctrl.v1\x00"))
	writeHashSegment(h, []byte(c.Protocol))
	writeHashSegment(h, []byte(c.Model))
	writeHashSegment(h, []byte(c.Effort))
	writeHashSegment(h, []byte(c.ToolChoice))
	writeHashSegment(h, []byte(c.ToolChoiceHash))
	writeHashSegment(h, []byte(strconv.Itoa(c.MaxTokens)))
	writeHashSegment(h, []byte(strconv.FormatBool(c.HasTools)))
	writeHashSegment(h, []byte(strconv.FormatBool(c.HasPromptCacheKey)))
	writeHashSegment(h, []byte(c.PromptCacheKeyHash))
	writeHashSegment(h, []byte(c.Store))
	writeHashSegment(h, []byte(c.Include))
	writeHashSegment(h, []byte(strconv.FormatBool(c.SystemCacheControl)))
	writeHashSegment(h, []byte(strconv.FormatBool(c.MsgCacheControl)))
	writeHashSegment(h, []byte(strconv.FormatBool(c.MsgTrailingCache)))
	writeHashSegment(h, []byte(c.MsgPinnedCacheHash))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return truncateHash(sum)
}

func writeHashSegment(h interface{ Write([]byte) (int, error) }, data []byte) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(data)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(data)
}

func truncateHash(sum [sha256.Size]byte) string {
	return hex.EncodeToString(sum[:wireHashHexLen/2])
}

func hashOpaqueValue(domain, value string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(domain))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(value))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return truncateHash(sum)
}

func normalizedRawValue(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return trimmed
}

func hasNonEmptyJSONArray(raw json.RawMessage) bool {
	trimmed := normalizedRawValue(raw)
	if len(trimmed) == 0 {
		return false
	}
	var arr []json.RawMessage
	return json.Unmarshal(trimmed, &arr) == nil && len(arr) > 0
}

func decodeJSONString(raw json.RawMessage) string {
	trimmed := normalizedRawValue(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	return ""
}

func decodeJSONInt(raw json.RawMessage) int {
	trimmed := normalizedRawValue(raw)
	if len(trimmed) == 0 {
		return 0
	}
	var n int
	if json.Unmarshal(trimmed, &n) == nil {
		return n
	}
	return 0
}

func decodeJSONScalarString(raw json.RawMessage) string {
	trimmed := normalizedRawValue(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	var b bool
	if json.Unmarshal(trimmed, &b) == nil {
		return strconv.FormatBool(b)
	}
	return ""
}

func decodeSortedStringArray(raw json.RawMessage) string {
	trimmed := normalizedRawValue(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var arr []string
	if json.Unmarshal(trimmed, &arr) != nil || len(arr) == 0 {
		return ""
	}
	cp := slices.Clone(arr)
	sort.Strings(cp)
	return strings.Join(cp, ",")
}

func decodePromptCacheKeyControl(raw json.RawMessage) (bool, string) {
	key := decodeJSONString(raw)
	if key == "" {
		return false, ""
	}
	return true, hashOpaqueValue("margo.wire.ck.v1", key)
}

func decodeToolChoiceControl(raw json.RawMessage) (string, string) {
	trimmed := normalizedRawValue(raw)
	if len(trimmed) == 0 {
		return "", ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s, ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) == nil && obj != nil {
		typ := decodeJSONString(obj["type"])
		canonical, err := marshalJSONNoEscapeHTML(obj)
		if err != nil {
			canonical = trimmed
		}
		switch typ {
		case "none", "auto", "any", "required":
			// Only include a hash if extra fields (beyond "type") exist.
			if len(obj) == 1 {
				return typ, ""
			}
			return typ, hashOpaqueValue("margo.wire.tc.v1", string(canonical))
		default:
			if typ == "" {
				typ = "specific"
			}
			return typ, hashOpaqueValue("margo.wire.tc.v1", string(canonical))
		}
	}
	return "other", hashOpaqueValue("margo.wire.tc.v1", string(trimmed))
}

func decodeResponsesReasoningControl(raw json.RawMessage) string {
	trimmed := normalizedRawValue(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil || len(obj) == 0 {
		return ""
	}
	effort := decodeJSONString(obj["effort"])
	summary := decodeJSONString(obj["summary"])
	if summary != "" {
		return effort + "/" + summary
	}
	if effort != "" {
		return effort
	}
	canonical, err := marshalJSONNoEscapeHTML(obj)
	if err != nil {
		canonical = trimmed
	}
	return "other:" + hashOpaqueValue("margo.wire.reas.v1", string(canonical))
}

func decodeAnthropicThinkingControl(raw json.RawMessage) string {
	trimmed := normalizedRawValue(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil || len(obj) == 0 {
		return ""
	}
	typ := decodeJSONString(obj["type"])
	budget := decodeJSONInt(obj["budget_tokens"])
	switch {
	case typ == "enabled" && budget > 0:
		return "enabled:" + strconv.Itoa(budget)
	case typ != "":
		if budget > 0 {
			return typ + ":" + strconv.Itoa(budget)
		}
		return typ
	default:
		canonical, err := marshalJSONNoEscapeHTML(obj)
		if err != nil {
			canonical = trimmed
		}
		return "other:" + hashOpaqueValue("margo.wire.think.v1", string(canonical))
	}
}

func isChatSystemRole(raw json.RawMessage) bool {
	var msg struct {
		Role string `json:"role"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return false
	}
	return msg.Role == "system" || msg.Role == "developer"
}

// stripAnthropicSystemCacheControl removes ephemeral cache_control markers
// from Anthropic system blocks while canonicalizing block object key order so
// prefix hashes remain stable when cache_control presence is tracked separately
// in WireControlSummary.SystemCacheControl.
func stripAnthropicSystemCacheControl(raw []byte) ([]byte, bool) {
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return raw, false
	}
	hasCache := false
	out := make([]json.RawMessage, len(blocks))
	for i, blk := range blocks {
		cleaned, found := stripCacheControlObject(blk)
		if found {
			hasCache = true
		}
		out[i] = cleaned
	}
	encoded, err := marshalJSONNoEscapeHTML(out)
	if err != nil {
		return raw, hasCache
	}
	return encoded, hasCache
}

// stripAnthropicMessageCacheControl removes ephemeral cache_control markers
// from content blocks within an Anthropic wire message while canonicalizing
// block object keys. It returns the canonical message bytes, the indices of
// content blocks that carried cache_control, and the index of the final block
// in this message so the caller can distinguish normal trailing-breakpoint
// advancement from pinned prefix-breakpoint changes.
func stripAnthropicMessageCacheControl(raw json.RawMessage) ([]byte, []int, int) {
	trimmed := bytes.TrimSpace(raw)
	var msg map[string]json.RawMessage
	if json.Unmarshal(trimmed, &msg) != nil || msg == nil {
		return trimmed, nil, -1
	}
	var cacheBlocks []int
	lastBlockIdx := -1
	if rawContent, ok := msg["content"]; ok {
		var blocks []json.RawMessage
		if json.Unmarshal(bytes.TrimSpace(rawContent), &blocks) == nil {
			lastBlockIdx = len(blocks) - 1
			cleaned := make([]json.RawMessage, len(blocks))
			for i, blk := range blocks {
				c, found := stripCacheControlObject(blk)
				if found {
					cacheBlocks = append(cacheBlocks, i)
				}
				cleaned[i] = c
			}
			if encoded, err := marshalJSONNoEscapeHTML(cleaned); err == nil {
				msg["content"] = encoded
			}
		}
	}
	encoded, err := marshalJSONNoEscapeHTML(msg)
	if err != nil {
		return trimmed, cacheBlocks, lastBlockIdx
	}
	return encoded, cacheBlocks, lastBlockIdx
}

func stripCacheControlObject(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		return trimmed, false
	}
	_, hasCache := obj["cache_control"]
	if hasCache {
		delete(obj, "cache_control")
	}
	encoded, err := marshalJSONNoEscapeHTML(obj)
	if err != nil {
		return trimmed, hasCache
	}
	return encoded, hasCache
}
