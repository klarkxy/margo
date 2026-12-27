package agent

import (
	"encoding/json"
	"maps"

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
	DisabledToolTurns      int            `json:"disabled_tool_turns,omitempty"`
	BudgetOutputTokens     int            `json:"budget_output_tokens,omitempty"`
	WrapUpCauses           []string       `json:"wrap_up_causes,omitempty"`
	SearchCheckpointRounds int            `json:"search_checkpoint_rounds,omitempty"`
	SearchCheckpointFired  bool           `json:"search_checkpoint_fired,omitempty"`
	DegradedEffortCap      string         `json:"degraded_effort_cap,omitempty"`
	FlashRecoveryUsed      bool           `json:"flash_recovery_used,omitempty"`
	RepairPromptTokens     int            `json:"repair_prompt_tokens,omitempty"`
	StreamDrops            int            `json:"stream_drops,omitempty"`
}

// PriorBudgetOutput returns the exact per-request sum for new checkpoints.
// Legacy checkpoints only have aggregate usage, which gives a lower bound.
func (cp *TurnCheckpoint) PriorBudgetOutput() int {
	return max(cp.BudgetOutputTokens, cp.PriorUsage.BudgetOutputTokens())
}

func (cp *TurnCheckpoint) ValidFor(model string, baseHistoryLen int) bool {
	if cp == nil || cp.CompletedTurns <= 0 {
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
	limitReminderUsed bool,
	limitReminderActive bool,
	contextFuseActive bool,
) TurnCheckpoint {
	marks := ExtractCacheMarks(messages)
	return TurnCheckpoint{
		Model:               model,
		CompletedTurns:      completedTurns,
		BaseHistoryLen:      baseHistoryLen,
		Messages:            CloneMessagesWithCacheMarks(messages, marks),
		CacheMarks:          marks,
		PriorUsage:          cumulativeUsage,
		ToolCalls:           maps.Clone(stats.ToolCalls),
		LimitReminderUsed:   limitReminderUsed,
		LimitReminderActive: limitReminderActive,
		LimitReminderFired:  stats.LimitReminderFired,
		ContextFuseActive:   contextFuseActive,
		StopReason:          stats.StopReason,
		ToolFailureStreaks:  maps.Clone(toolFailureStreaks),
		FormatRetries:       stats.FormatRetries,
		StreamDrops:         stats.StreamDrops,
	}
}
