package agent

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/klarkxy/margo/internal/llm"
)

type TurnCheckpoint struct {
	Model                  string         `json:"model,omitempty"`
	CompletedTurns         int            `json:"completed_turns"`
	BaseHistoryLen         int            `json:"base_history_len"`
	Messages               []llm.Message  `json:"messages"`
	CacheMarks             [][2]int       `json:"cache_marks,omitempty"`
	PriorUsage             llm.Usage      `json:"prior_usage"`
	ToolCalls              map[string]int `json:"tool_calls,omitempty"`
	LimitReminderUsed      bool           `json:"limit_reminder_used,omitempty"`
	LimitReminderActive    bool           `json:"limit_reminder_active,omitempty"`
	LimitReminderFired     bool           `json:"limit_reminder_fired,omitempty"`
	ContextFuseActive      bool           `json:"context_fuse_active,omitempty"`
	StopReason             StopReason     `json:"stop_reason,omitempty"`
	ToolFailureStreaks     map[string]int `json:"tool_failure_streaks,omitempty"`
	FormatRetries          int            `json:"format_retries,omitempty"`
	SearchCheckpointRounds int            `json:"search_checkpoint_rounds,omitempty"`
	SearchCheckpointFired  bool           `json:"search_checkpoint_fired,omitempty"`
	DegradedEffortCap      string         `json:"degraded_effort_cap,omitempty"`
	StreamDrops            int            `json:"stream_drops,omitempty"`
}

func (cp *TurnCheckpoint) ValidFor(model string, baseHistoryLen int) bool {
	if cp == nil || cp.CompletedTurns <= 0 || baseHistoryLen < 0 {
		return false
	}
	if cp.Model != "" && model != "" && cp.Model != model {
		return false
	}
	if cp.BaseHistoryLen != baseHistoryLen {
		return false
	}
	return len(cp.Messages) > baseHistoryLen
}

// ForRetry returns a read-only checkpoint suitable for a new attempt, or nil
// when the worker must restart. The common case shares the immutable snapshot.
// Only execution history survives. A deadline and final-answer corrections
// belong to the attempt that received them.
func (cp *TurnCheckpoint) ForRetry(maxTurns, maxTokens int) *TurnCheckpoint {
	if cp == nil || !cp.ValidFor("", cp.BaseHistoryLen) || cp.ContextFuseActive ||
		(maxTurns > 0 && cp.CompletedTurns >= maxTurns) ||
		(maxTokens > 0 && cp.PriorUsage.Total() >= maxTokens) {
		return nil
	}
	switch cp.StopReason {
	case StopReasonNone, StopReasonDeadline:
	case StopReasonTokens:
		// A larger budget can make an old token limit recoverable.
		if maxTokens > 0 && float64(cp.PriorUsage.Total()) >= 0.9*float64(maxTokens) {
			return nil
		}
	default:
		// Includes exhausted turns and a possibly compacted context.
		return nil
	}
	if cp.StopReason == StopReasonNone && !cp.LimitReminderUsed && !cp.LimitReminderActive &&
		!cp.LimitReminderFired && cp.FormatRetries == 0 {
		return cp
	}

	clean := *cp
	msgs := CloneMessagesWithCacheMarks(cp.Messages, cp.CacheMarks)
	// The first correction or limit reminder marks the end of the clean
	// history. Older writers could also persist rejected tool calls after
	// that boundary. Do not replay them or count them as investigation.
	end := len(msgs)
	for i := cp.BaseHistoryLen; i < len(msgs); i++ {
		msg := &msgs[i]
		if msg.Role != "user" || len(msg.Parts) == 0 {
			continue
		}
		last := msg.Parts[len(msg.Parts)-1]
		if last.Kind != llm.PartText {
			continue
		}
		if last.Text == limitReminderText {
			end = i
			if len(msg.Parts) > 1 {
				msg.Parts = msg.Parts[:len(msg.Parts)-1]
				end++
			} else if i > cp.BaseHistoryLen && msgs[i-1].Role == "assistant" && assistantText(msgs[i-1]) == inlineBridgeAckText {
				end--
			}
			break
		}
		if cp.FormatRetries > 0 && i > cp.BaseHistoryLen && len(msg.Parts) == 1 &&
			msgs[i-1].Role == "assistant" && len(toolUses(msgs[i-1])) == 0 && assistantText(msgs[i-1]) != inlineBridgeAckText {
			end = i - 1
			break
		}
	}
	if end < len(msgs) {
		clean.ToolCalls = maps.Clone(cp.ToolCalls)
		clean.ToolFailureStreaks = maps.Clone(cp.ToolFailureStreaks)
		for _, msg := range msgs[end:] {
			if msg.Role != "assistant" || assistantText(msg) == inlineBridgeAckText {
				continue
			}
			clean.CompletedTurns--
			for _, call := range toolUses(msg) {
				if clean.ToolCalls[call.Name] > 1 {
					clean.ToolCalls[call.Name]--
				} else {
					delete(clean.ToolCalls, call.Name)
				}
				delete(clean.ToolFailureStreaks, call.Name)
			}
		}
		msgs = msgs[:end]
	}
	if clean.CompletedTurns <= 0 || len(msgs) <= cp.BaseHistoryLen {
		return nil
	}
	clean.Messages = slices.Clip(msgs)
	clean.CacheMarks = ExtractCacheMarks(msgs)
	clean.StopReason = StopReasonNone
	clean.LimitReminderUsed, clean.LimitReminderActive, clean.LimitReminderFired = false, false, false
	clean.FormatRetries = 0
	return &clean
}

func ExtractCacheMarks(messages []llm.Message) [][2]int {
	var marks [][2]int
	for i, msg := range messages {
		for j, part := range msg.Parts {
			if part.Cache {
				marks = append(marks, [2]int{i, j})
			}
		}
	}
	return marks
}

func CloneMessagesWithCacheMarks(messages []llm.Message, marks [][2]int) []llm.Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]llm.Message, len(messages))
	for i, msg := range messages {
		parts := make([]llm.Part, len(msg.Parts))
		for j, p := range msg.Parts {
			if p.ToolUse != nil {
				tu := *p.ToolUse
				if len(tu.Args) > 0 {
					tu.Args = append(json.RawMessage(nil), tu.Args...)
				}
				p.ToolUse = &tu
			}
			if p.ToolResult != nil {
				tr := *p.ToolResult
				p.ToolResult = &tr
			}
			if p.Reasoning != nil {
				rb := *p.Reasoning
				if len(rb.Raw) > 0 {
					rb.Raw = append(json.RawMessage(nil), rb.Raw...)
				}
				p.Reasoning = &rb
			}
			parts[j] = p
		}
		out[i] = llm.Message{Role: msg.Role, Parts: parts}
	}
	for _, mark := range marks {
		mi, pi := mark[0], mark[1]
		if mi >= 0 && mi < len(out) && pi >= 0 && pi < len(out[mi].Parts) {
			out[mi].Parts[pi].Cache = true
		}
	}
	return out
}

func buildTurnCheckpoint(
	model string,
	completedTurns int,
	baseHistoryLen int,
	messages []llm.Message,
	cumulativeUsage llm.Usage,
	stats Stats,
	toolFailureStreaks map[string]int,
) TurnCheckpoint {
	marks := ExtractCacheMarks(messages)
	return TurnCheckpoint{
		Model:              model,
		CompletedTurns:     completedTurns,
		BaseHistoryLen:     baseHistoryLen,
		Messages:           CloneMessagesWithCacheMarks(messages, marks),
		CacheMarks:         marks,
		PriorUsage:         cumulativeUsage,
		ToolCalls:          maps.Clone(stats.ToolCalls),
		ToolFailureStreaks: maps.Clone(toolFailureStreaks),
		StreamDrops:        stats.StreamDrops,
	}
}
