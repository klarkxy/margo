package assistant

import (
	"encoding/json"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

func buildLLMMessages(messages []Message) []llm.Message {
	var all []llm.Message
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
				all = append(all, llm.TextMessage("user", text))
			}
			continue
		}
		if m.Role != "assistant" {
			continue
		}
		// Group contiguous text + tool calls into assistant message, followed by user tool_result message.
		var curParts []llm.Part
		var curResults []llm.Part
		flush := func() {
			if len(curParts) > 0 {
				all = append(all, llm.Message{Role: "assistant", Parts: curParts})
				curParts = nil
			}
			if len(curResults) > 0 {
				all = append(all, llm.Message{Role: "user", Parts: curResults})
				curResults = nil
			}
		}
		for _, b := range m.Blocks {
			switch b.Kind {
			case BlockText:
				if b.Text == "" {
					continue
				}
				if len(curResults) > 0 {
					flush()
				}
				curParts = append(curParts, llm.Part{Kind: llm.PartText, Text: b.Text})
			case BlockTool:
				if b.Tool == nil {
					continue
				}
				args := b.Tool.Args
				if len(args) == 0 || !json.Valid(args) {
					args = json.RawMessage("{}")
				}
				curParts = append(curParts, llm.Part{
					Kind: llm.PartToolUse,
					ToolUse: &llm.ToolUse{
						ID:   b.Tool.ID,
						Name: b.Tool.Name,
						Args: args,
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

	// Trim oldest turns if total size exceeds maxHistoryChars, always starting on a plain user text turn.
	total := 0
	sizes := make([]int, len(all))
	for i, m := range all {
		sz := 0
		for _, p := range m.Parts {
			sz += len(p.Text)
			if p.ToolUse != nil {
				sz += len(p.ToolUse.Name) + len(p.ToolUse.Args)
			}
			if p.ToolResult != nil {
				sz += len(p.ToolResult.Content)
			}
		}
		sizes[i] = sz
		total += sz
	}
	start := 0
	for start < len(all)-1 && total > maxHistoryChars {
		total -= sizes[start]
		start++
		for start < len(all)-1 && !isPlainUserMessage(all[start]) {
			total -= sizes[start]
			start++
		}
	}
	return all[start:]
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
- Never claim an action succeeded unless the tool returned success. If a tool returns an error, explain it clearly and suggest a concrete next step.
- Do not use emojis.`)
}
