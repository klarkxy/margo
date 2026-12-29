package agent

import (
	"slices"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
)

const (
	windowSafetyFuseRatio = 0.90
	// DefaultFallbackContextWindow provides a conservative safety-fuse ceiling
	// when a provider omits model context window metadata.
	DefaultFallbackContextWindow = 128_000
	maxOutputTokenReserve        = 25_600
	outputReserveSafetyMargin    = 1_024
	trimmedToolResultMinTokens   = 16
	trimmedToolResultNotice      = "\n...[truncated to fit context window for final summary]"
	trimmedToolResultOmitted     = "[omitted]"
	legacyLimitReminderText      = "You are close to the limit for this task. Stop investigating and give your final reply now, in the format your task asks for."
	limitReminderText            = "You are close to the limit for this task. Stop investigating, do not call any tools, and give your final reply now, in the format your task asks for."
)

// EstimateTextTokens approximates token count for mixed ASCII and non-ASCII text.
func EstimateTextTokens(s string) int {
	asciiBytes, nonASCIIRunes := 0, 0
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			asciiBytes++
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		nonASCIIRunes++
		i += size
	}
	return (asciiBytes+3)/4 + nonASCIIRunes
}

// EstimateMessageTokens approximates token count for a single message.
func EstimateMessageTokens(m llm.Message) int {
	tokens := 4
	for _, p := range m.Parts {
		switch p.Kind {
		case llm.PartText:
			tokens += EstimateTextTokens(p.Text)
		case llm.PartToolUse:
			if p.ToolUse != nil {
				tokens += 8 + EstimateTextTokens(p.ToolUse.ID) + EstimateTextTokens(p.ToolUse.Name) + EstimateTextTokens(string(p.ToolUse.Args))
			}
		case llm.PartToolResult:
			if p.ToolResult != nil {
				tokens += 8 + EstimateTextTokens(p.ToolResult.ToolUseID) + EstimateTextTokens(p.ToolResult.Content)
			}
		case llm.PartReasoning:
			if p.Reasoning != nil {
				tokens += EstimateTextTokens(p.Reasoning.Text) + EstimateTextTokens(string(p.Reasoning.Raw))
			}
		}
	}
	return tokens
}

// EstimateMessagesTokens approximates total token count for a message slice.
func EstimateMessagesTokens(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += EstimateMessageTokens(m)
	}
	return total
}

// EstimatePromptTokens estimates full prompt size when upstream omits usage.
func EstimatePromptTokens(system string, tools []llm.ToolDef, msgs []llm.Message) int {
	total := EstimateTextTokens(system) + EstimateMessagesTokens(msgs)
	for _, t := range tools {
		total += 16 + EstimateTextTokens(t.Name) + EstimateTextTokens(t.Description) + EstimateTextTokens(string(t.Schema))
	}
	return total
}

func effectiveSafetyContextWindow(configured int) int {
	if configured > 0 {
		return configured
	}
	return DefaultFallbackContextWindow
}

// maxInputBudget reserves output headroom (always covering Anthropic
// default/high-effort max_tokens up to 25,600 plus safety margin on standard
// windows >= 128k, and 12.5% on smaller or halved survey windows) so a wrap-up
// turn stays below the hard context limit.
func maxInputBudget(contextWindow int) int {
	if contextWindow <= 0 {
		return 0
	}
	reserve := maxOutputTokenReserve + outputReserveSafetyMargin
	if contextWindow < DefaultFallbackContextWindow {
		reserve = max(contextWindow/8, 64)
	}
	budget := contextWindow - reserve
	if budget < 1 {
		budget = 1
	}
	if ratioCap := int(windowSafetyFuseRatio * float64(contextWindow)); ratioCap < budget {
		return ratioCap
	}
	return budget
}

// wrapUpMaxTokens returns an explicit bounded output token limit for forced
// context-window wrap-up turns so maxInputBudget(win) + wrapUpMaxTokens(win)
// always stays strictly below win with headroom for inline reminders.
func wrapUpMaxTokens(contextWindow int) int {
	return min(outputHeadroom(contextWindow), 16_384)
}

func outputHeadroom(contextWindow int) int {
	win := effectiveSafetyContextWindow(contextWindow)
	avail := win - maxInputBudget(win)
	if avail <= 1 {
		return 1
	}
	margin := min(outputReserveSafetyMargin, max(avail/4, 32))
	if avail <= margin {
		return max(1, avail/2)
	}
	return avail - margin
}

func effectiveMaxInputBudget(contextWindow, maxInputTokens int) int {
	budget := maxInputBudget(effectiveSafetyContextWindow(contextWindow))
	if maxInputTokens > 0 && maxInputTokens < budget {
		return maxInputTokens
	}
	return budget
}

func checkWindowSafetyFuse(contextWindow, reportedPromptTokens int, system string, tools []llm.ToolDef, msgs []llm.Message, reportedMsgCount int) (int, bool) {
	return checkWindowSafetyFuseWithCap(contextWindow, 0, reportedPromptTokens, system, tools, msgs, reportedMsgCount)
}

func checkWindowSafetyFuseWithCap(contextWindow, maxInputTokens, reportedPromptTokens int, system string, tools []llm.ToolDef, msgs []llm.Message, reportedMsgCount int) (int, bool) {
	effective := reportedPromptTokens
	if effective <= 0 {
		effective = EstimatePromptTokens(system, tools, msgs)
	} else if reportedMsgCount >= 0 && reportedMsgCount < len(msgs) {
		effective += EstimateMessagesTokens(msgs[reportedMsgCount:])
	}
	return effective, effective >= effectiveMaxInputBudget(contextWindow, maxInputTokens)
}

// trimToolResultsForWrapUp works backward from the newest tool results so
// earlier cached messages remain byte-identical. Within each turn prefer
// the largest result. Pass 1 keeps a preview (or an omitted placeholder
// when smaller); if saved < excessTokens, Pass 2 collapses any remaining or
// previously-previewed tool results above the placeholder size down to
// trimmedToolResultOmitted. It preserves frozen L0-L2 prefixes and every
// tool_call_id pairing, and returns the estimated number of tokens reclaimed.
func trimToolResultsForWrapUp(messages []llm.Message, frozenEnd, excessTokens int) int {
	if excessTokens <= 0 || frozenEnd >= len(messages) {
		return 0
	}
	type candidate struct {
		msgIdx  int
		partIdx int
		tokens  int
	}
	collect := func(minTok int) []candidate {
		var cands []candidate
		for i := frozenEnd; i < len(messages); i++ {
			if messages[i].Role != "user" {
				continue
			}
			for j, p := range messages[i].Parts {
				if p.Kind != llm.PartToolResult || p.ToolResult == nil {
					continue
				}
				tok := EstimateTextTokens(p.ToolResult.Content)
				if tok > minTok {
					cands = append(cands, candidate{msgIdx: i, partIdx: j, tokens: tok})
				}
			}
		}
		slices.SortFunc(cands, func(a, b candidate) int {
			if a.msgIdx != b.msgIdx {
				return b.msgIdx - a.msgIdx
			}
			if a.tokens != b.tokens {
				return b.tokens - a.tokens
			}
			return a.partIdx - b.partIdx
		})
		return cands
	}
	omittedTok := EstimateTextTokens(trimmedToolResultOmitted)
	saved := 0
	for _, c := range collect(trimmedToolResultMinTokens) {
		if saved >= excessTokens {
			return saved
		}
		msg := &messages[c.msgIdx]
		clonedParts := append([]llm.Part(nil), msg.Parts...)
		tr := *clonedParts[c.partIdx].ToolResult
		// A small overrun should not discard the entire last source read.
		// Keep as much of the original text as the remaining budget permits.
		target := c.tokens - (excessTokens - saved) - EstimateTextTokens(trimmedToolResultNotice)
		preview := trimmedToolResultOmitted
		if target > 0 {
			preview = wrapUpPreview(tr.Content, target) + trimmedToolResultNotice
		}
		newTok := EstimateTextTokens(preview)
		if newTok >= c.tokens {
			preview = trimmedToolResultOmitted
			newTok = omittedTok
			if newTok >= c.tokens {
				continue
			}
		}
		tr.Content = preview
		clonedParts[c.partIdx].ToolResult = &tr
		msg.Parts = clonedParts
		saved += c.tokens - newTok
	}
	if saved >= excessTokens {
		return saved
	}
	// Pass 2: collapse previews and smaller tool results down to the minimal placeholder.
	for _, c := range collect(omittedTok) {
		if saved >= excessTokens {
			break
		}
		msg := &messages[c.msgIdx]
		clonedParts := append([]llm.Part(nil), msg.Parts...)
		tr := *clonedParts[c.partIdx].ToolResult
		if tr.Content == trimmedToolResultOmitted {
			continue
		}
		tr.Content = trimmedToolResultOmitted
		clonedParts[c.partIdx].ToolResult = &tr
		msg.Parts = clonedParts
		saved += c.tokens - omittedTok
	}
	return saved
}

func wrapUpPreview(text string, target int) string {
	if target <= 0 {
		return ""
	}
	ascii, other := 0, 0
	for i, r := range text {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			other++
		}
		if (ascii+3)/4+other > target {
			return text[:i]
		}
	}
	return text
}

// compactTailForWrapUp drops oldest non-frozen (assistant, user) tool-exchange
// pairs after frozenEnd when even aggressive tool-result trimming leaves the
// prompt above the input budget (e.g. hundreds of tiny tool calls whose call
// framing alone overflows the window). Preserves frozen L0-L2 prefixes, valid
// tool_use/tool_result pairing, and strict assistant/user alternation.
func compactTailForWrapUp(messages *[]llm.Message, frozenEnd, excessTokens int) int {
	if excessTokens <= 0 || frozenEnd >= len(*messages) {
		return 0
	}
	msgs := *messages
	saved := 0
	// Drop complete (assistant, user) pairs from frozenEnd while keeping at least
	// the latest (assistant, user) pair if possible.
	for saved < excessTokens && len(msgs)-frozenEnd >= 4 {
		if msgs[frozenEnd].Role == "assistant" && msgs[frozenEnd+1].Role == "user" {
			saved += EstimateMessageTokens(msgs[frozenEnd]) + EstimateMessageTokens(msgs[frozenEnd+1])
			msgs = append(msgs[:frozenEnd:frozenEnd], msgs[frozenEnd+2:]...)
			continue
		}
		break
	}
	// If the single remaining non-frozen tail still exceeds the budget (e.g. one
	// turn with hundreds of tool calls), replace the non-frozen tail with a
	// concise role-alternating bridge so the wrap-up turn stays inside the window.
	if saved < excessTokens && len(msgs) > frozenEnd {
		tailTok := EstimateMessagesTokens(msgs[frozenEnd:])
		bridge := []llm.Message{
			llm.TextMessage("assistant", "[earlier tool calls omitted to fit context window]"),
			llm.TextMessage("user", "[tool results omitted to fit context window]"),
		}
		if frozenEnd > 0 && msgs[frozenEnd-1].Role == "assistant" {
			bridge = bridge[1:]
		}
		bridgeTok := EstimateMessagesTokens(bridge)
		if tailTok > bridgeTok {
			msgs = append(msgs[:frozenEnd:frozenEnd], bridge...)
			saved += tailTok - bridgeTok
		}
	}
	*messages = msgs
	return saved
}

func frozenPrefixLen(baseHistoryLen, initialPartsLen int, messages []llm.Message) int {
	frozen := baseHistoryLen
	if initialPartsLen > 0 {
		frozen++
	}
	for i, msg := range messages {
		for _, p := range msg.Parts {
			if p.Cache && i+1 > frozen {
				frozen = i + 1
			}
		}
	}
	return max(0, min(frozen, len(messages)))
}
