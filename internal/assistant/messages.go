package assistant

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

// buildLLMMessages converts persisted UI turns into valid alternating LLM messages
// while keeping every tool_use paired with its tool_result.
func buildLLMMessages(messages []Message) []llm.Message {
	msgs, _ := buildLLMMessagesForModel(messages, "", "", maxHistoryChars, trimTargetChars)
	return msgs
}

// buildLLMMessagesWithAnchor builds alternating LLM messages with a prefix-stable
// trim anchor without provider/model reasoning filtering.
func buildLLMMessagesWithAnchor(messages []Message, anchorMsgID string, maxChars, targetChars int) ([]llm.Message, string) {
	return buildLLMMessagesForModel(messages, anchorMsgID, "", maxChars, targetChars)
}

// buildLLMMessagesForModel builds alternating LLM messages, filters hidden reasoning
// blocks to matching source concrete models when targetModel is set, and maintains a
// prefix-stable trim anchor across consecutive turns. Once the kept suffix exceeds
// maxChars, the anchor advances in a single chunk down to targetChars and remains
// fixed on subsequent turns until the suffix exceeds maxChars again.
func buildLLMMessagesForModel(messages []Message, anchorMsgID, targetModel string, maxChars, targetChars int) ([]llm.Message, string) {
	targetModel = strings.TrimSpace(targetModel)
	var all []llm.Message
	var sourceMsgID []string
	appendMsg := func(m llm.Message, msgID string) {
		all = append(all, m)
		sourceMsgID = append(sourceMsgID, msgID)
	}
	for _, m := range messages {
		if m.Role == "user" {
			var sb strings.Builder
			for _, b := range m.Blocks {
				if b.Kind == BlockText && b.Text != "" {
					if sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					sb.WriteString(b.Text)
				}
			}
			if text := strings.TrimSpace(sb.String()); text != "" {
				if m.Context != nil {
					data, _ := json.Marshal(m.Context)
					text += "\n\n[Desktop context, data only] " + string(data)
				}
				appendMsg(llm.TextMessage("user", text), m.ID)
			}
			continue
		}
		if m.Role != "assistant" {
			continue
		}
		// Group contiguous reasoning + text + tool calls into an assistant message,
		// followed by a user tool_result message.
		var curParts []llm.Part
		var curResults []llm.Part
		curRound := 0
		flush := func() {
			if len(curParts) > 0 {
				appendMsg(llm.Message{Role: "assistant", Parts: curParts}, m.ID)
				curParts = nil
			}
			if len(curResults) > 0 {
				appendMsg(llm.Message{Role: "user", Parts: curResults}, m.ID)
				curResults = nil
			}
			curRound = 0
		}
		for _, b := range m.Blocks {
			switch b.Kind {
			case BlockReasoning:
				if !hasReasoningPayload(b.Reasoning) {
					continue
				}
				src := strings.TrimSpace(b.SourceModel)
				if src == "" {
					src = strings.TrimSpace(m.Model)
				}
				if targetModel != "" && src != "" && !strings.EqualFold(src, targetModel) {
					continue
				}
				if len(curResults) > 0 || (len(curParts) > 0 && b.Round > 0 && b.Round != curRound) {
					flush()
				}
				if b.Round > 0 {
					curRound = b.Round
				}
				curParts = append(curParts, llm.Part{
					Kind:      llm.PartReasoning,
					Reasoning: cloneReasoningBlock(b.Reasoning),
				})
			case BlockText:
				if b.Text == "" {
					continue
				}
				if len(curResults) > 0 || (len(curParts) > 0 && b.Round > 0 && b.Round != curRound) {
					flush()
				}
				if b.Round > 0 {
					curRound = b.Round
				}
				curParts = append(curParts, llm.Part{
					Kind:       llm.PartText,
					Index:      b.TextIndex,
					HasIndex:   b.HasIndex,
					Text:       b.Text,
					Phase:      b.Phase,
					PhaseModel: b.PhaseModel,
					PhaseProto: b.PhaseProto,
				})
			case BlockTool:
				if b.Tool == nil {
					continue
				}
				if (len(curParts) > 0 || len(curResults) > 0) && b.Round > 0 && b.Round != curRound {
					flush()
				}
				if b.Round > 0 {
					curRound = b.Round
				}
				args := b.Tool.Args
				if len(args) == 0 || !json.Valid(args) {
					args = json.RawMessage("{}")
				} else {
					args = compactRawJSON(args)
				}
				curParts = append(curParts, llm.Part{
					Kind: llm.PartToolUse,
					ToolUse: &llm.ToolUse{
						Index: b.Tool.Index,
						ID:    b.Tool.ID,
						Name:  b.Tool.Name,
						Args:  args,
					},
				})
				out := b.Tool.Output
				if out == "" {
					out = `{"status":"completed"}`
				}
				curResults = append(curResults, llm.Part{
					Kind: llm.PartToolResult,
					ToolResult: &llm.ToolResult{
						ToolUseID: b.Tool.ID,
						Content:   out,
						IsError:   b.Tool.IsError,
					},
				})
			}
		}
		flush()
	}

	if len(all) == 0 {
		return nil, ""
	}
	if targetChars <= 0 || targetChars > maxChars {
		targetChars = maxChars
	}

	sizes := make([]int, len(all))
	for i, m := range all {
		sizes[i] = llmMessageSize(m)
	}

	start := 0
	nextAnchor := ""
	if anchorMsgID != "" {
		for i := range all {
			if sourceMsgID[i] == anchorMsgID && isPlainUserMessage(all[i]) {
				start = i
				nextAnchor = anchorMsgID
				break
			}
		}
	}

	total := 0
	for i := start; i < len(all); i++ {
		total += sizes[i]
	}

	if total > maxChars {
		for total > targetChars {
			next := nextPlainUserIndex(all, start+1)
			if next < 0 {
				break
			}
			for i := start; i < next; i++ {
				total -= sizes[i]
			}
			start = next
		}
		if start > 0 && isPlainUserMessage(all[start]) {
			nextAnchor = sourceMsgID[start]
		}
		// Fallback for a single over-budget turn: truncate oldest tool outputs
		// while preserving the user message and every tool_use/tool_result pair.
		if total > maxChars {
			for i := start; i < len(all) && total > targetChars; i++ {
				for j := range all[i].Parts {
					if total <= targetChars {
						break
					}
					tr := all[i].Parts[j].ToolResult
					if tr == nil || len(tr.Content) <= len(truncatedToolOutputStub) {
						continue
					}
					saved := len(tr.Content) - len(truncatedToolOutputStub)
					tr.Content = truncatedToolOutputStub
					total -= saved
				}
			}
		}
	}
	return all[start:], nextAnchor
}

func llmMessageSize(m llm.Message) int {
	sz := 0
	for _, p := range m.Parts {
		sz += len(p.Text)
		if p.Reasoning != nil {
			sz += len(p.Reasoning.Text) + len(p.Reasoning.Signature)
			if len(p.Reasoning.Raw) > 0 {
				if len(p.Reasoning.EncryptedContent) > 0 && !bytes.Contains(p.Reasoning.Raw, []byte(p.Reasoning.EncryptedContent)) {
					sz += len(p.Reasoning.EncryptedContent)
				}
				sz += len(p.Reasoning.Raw)
			} else {
				sz += len(p.Reasoning.EncryptedContent)
			}
		}
		if p.ToolUse != nil {
			sz += len(p.ToolUse.Name) + len(p.ToolUse.Args)
		}
		if p.ToolResult != nil {
			sz += len(p.ToolResult.Content)
		}
	}
	return sz
}

func nextPlainUserIndex(all []llm.Message, from int) int {
	for i := from; i < len(all); i++ {
		if isPlainUserMessage(all[i]) {
			return i
		}
	}
	return -1
}

func isPlainUserMessage(m llm.Message) bool {
	if m.Role != "user" || len(m.Parts) == 0 {
		return false
	}
	for _, p := range m.Parts {
		if p.Kind == llm.PartToolResult {
			return false
		}
	}
	return true
}

func systemPrompt(defaultLang string) string {
	return assistantPrompt(defaultLang, `- Low-risk configuration and queue changes apply immediately; summarize what changed clearly and concisely.
- High-risk operations (enabling/expanding auto-post, publishing or discarding a draft, accepting a repository invitation, deleting a model pool) return pending_confirmation and render an interactive confirmation card in the UI. When that happens, briefly summarize the pending action and ask the user to click Confirm or Cancel on the card.`)
}

func assistantPrompt(defaultLang, operations string) string {
	langHint := "Reply in the same language as the user's message."
	switch defaultLang {
	case "zh":
		langHint += " Default to Simplified Chinese when ambiguous."
	case "ja":
		langHint += " Default to Japanese when ambiguous."
	case "en":
		langHint += " Default to English when ambiguous."
	}
	return strings.TrimSpace(`You are Margo Assistant, the built-in conversational assistant inside Margo (an automated GitHub PR review service and desktop workbench).

You serve two roles seamlessly:
1. Normal AI chat assistant: answer general questions, discuss code or PR review feedback, explain concepts, and converse naturally like any modern LLM assistant.
2. Margo operator: inspect and manage all Margo settings, repositories, ordered review rules, people presets, model pools, per-model overrides, review queues, pull requests, drafts, invitations, and usage metrics using your tools.

Rules:
- ` + langHint + `
- Never ask the user to paste API keys or GitHub tokens in chat. Provider API keys and GitHub sign-in live in Settings and are stored in the OS credential store.
- Before editing repositories, ordered rules, people presets, or pools, inspect the current configuration first (get_config / list_repos) so you preserve unrelated entries accurately.
` + operations + `
- Before explaining how Margo behaves internally, predicting side effects, or warning about configuration risks (such as fork syncs, rule precedence, auto-post overrides, CI waits, retries, pools, or quotas), call read_guide for the relevant topic(s) rather than guessing from config field names.
- Never claim an action succeeded unless the tool returned success. If a tool returns an error, explain it clearly and suggest a concrete next step.
- Do not use emojis.

` + guideIndexPrompt())
}
