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
	trimmedToolResultPreviewMax  = 256
	trimmedToolResultMinTokens   = 32
	trimmedToolResultNotice      = "\n...[truncated to fit context window for final summary]"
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
// windows >= 64k) so a wrap-up turn stays below the hard context limit.
func maxInputBudget(contextWindow int) int {
	if contextWindow <= 0 {
		return 0
	}
	reserve := maxOutputTokenReserve + outputReserveSafetyMargin
	if contextWindow < 64_000 {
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
// context-window wrap-up turns so input + max_tokens cannot exceed the window.
func wrapUpMaxTokens(contextWindow int) int {
	win := effectiveSafetyContextWindow(contextWindow)
	avail := win - maxInputBudget(win) - outputReserveSafetyMargin
	if avail <= 0 {
		avail = max(win/8, 256)
	}
	return min(avail, 16_384)
}

func checkWindowSafetyFuse(contextWindow, reportedPromptTokens int, system string, tools []llm.ToolDef, msgs []llm.Message, reportedMsgCount int) (int, bool) {
	win := effectiveSafetyContextWindow(contextWindow)
	effective := reportedPromptTokens
	if effective <= 0 {
		effective = EstimatePromptTokens(system, tools, msgs)
	} else if reportedMsgCount >= 0 && reportedMsgCount < len(msgs) {
		effective += EstimateMessagesTokens(msgs[reportedMsgCount:])
	}
	return effective, effective >= maxInputBudget(win)
}

// trimToolResultsForWrapUp deterministically trims the largest tool_result
// payloads after frozenEnd until the estimated prompt fits inside maxInput.
// It preserves frozen L0-L2 prefixes and every tool_call_id pairing.
func trimToolResultsForWrapUp(messages []llm.Message, frozenEnd, excessTokens int) {
	if excessTokens <= 0 || frozenEnd >= len(messages) {
		return
	}
	type candidate struct {
		msgIdx  int
		partIdx int
		tokens  int
	}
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
			if tok > trimmedToolResultMinTokens {
				cands = append(cands, candidate{msgIdx: i, partIdx: j, tokens: tok})
			}
		}
	}
	slices.SortFunc(cands, func(a, b candidate) int {
		if a.tokens != b.tokens {
			return b.tokens - a.tokens
		}
		if a.msgIdx != b.msgIdx {
			return b.msgIdx - a.msgIdx
		}
		return a.partIdx - b.partIdx
	})
	saved := 0
	for _, c := range cands {
		if saved >= excessTokens {
			break
		}
		msg := &messages[c.msgIdx]
		clonedParts := append([]llm.Part(nil), msg.Parts...)
		tr := *clonedParts[c.partIdx].ToolResult
		preview := truncateUTF8Prefix(tr.Content, trimmedToolResultPreviewMax) + trimmedToolResultNotice
		newTok := EstimateTextTokens(preview)
		if newTok >= c.tokens {
			continue
		}
		tr.Content = preview
		clonedParts[c.partIdx].ToolResult = &tr
		msg.Parts = clonedParts
		saved += c.tokens - newTok
	}
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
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
