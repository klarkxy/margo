package agent

import (
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
)

const windowSafetyFuseRatio = 0.90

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

func checkWindowSafetyFuse(contextWindow, reportedPromptTokens int, system string, tools []llm.ToolDef, msgs []llm.Message, reportedMsgCount int) (int, bool) {
	effective := reportedPromptTokens
	if effective <= 0 {
		effective = EstimatePromptTokens(system, tools, msgs)
	} else if reportedMsgCount >= 0 && reportedMsgCount < len(msgs) {
		effective += EstimateMessagesTokens(msgs[reportedMsgCount:])
	}
	return effective, contextWindow > 0 && float64(effective) >= windowSafetyFuseRatio*float64(contextWindow)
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
