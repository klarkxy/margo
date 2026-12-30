package agent

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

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
	if cp == nil || cp.CompletedTurns < 0 || baseHistoryLen < 0 || baseHistoryLen >= len(cp.Messages) {
		return false
	}
	if cp.Model != "" && model != "" && cp.Model != model {
		return false
	}
	if cp.BaseHistoryLen != baseHistoryLen {
		return false
	}
	if cp.CompletedTurns == 0 {
		// A charged request, a Flash recovery or a refusal can precede the first tool turn.
		// No tool history, evidence or completed work can be claimed here.
		if (cp.DisabledToolTurns <= 0 && !cp.FlashRecoveryUsed && cp.PriorUsage == (llm.Usage{})) || len(cp.Messages) != baseHistoryLen+1 {
			return false
		}
		task := cp.Messages[baseHistoryLen]
		return task.Role == "user" && len(task.Parts) > 0 && !slices.ContainsFunc(task.Parts, func(p llm.Part) bool {
			return p.Kind != llm.PartText || p.ToolUse != nil || p.ToolResult != nil || p.Reasoning != nil
		})
	}
	return true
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
		!cp.LimitReminderFired && cp.FormatRetries == 0 && cp.RepairPromptTokens == 0 {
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
		if last.Text == limitReminderText || last.Text == legacyLimitReminderText {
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
		clean.rollbackSearch(msgs[end:])
		clean.ToolCalls = maps.Clone(cp.ToolCalls)
		clean.ToolFailureStreaks = maps.Clone(cp.ToolFailureStreaks)
		for _, msg := range msgs[end:] {
			if msg.Role != "assistant" || assistantText(msg) == inlineBridgeAckText {
				continue
			}
			clean.CompletedTurns--
			// Tool calls are counted individually, failure streaks once per
			// name per assistant turn (including disabled parallel calls).
			rolledBack := make(map[string]bool)
			for _, call := range toolUses(msg) {
				if clean.ToolCalls[call.Name] > 1 {
					clean.ToolCalls[call.Name]--
				} else {
					delete(clean.ToolCalls, call.Name)
				}
				// Writers with an explicit disabled-turn counter already exempt
				// rejected calls from the tool's execution failure streak.
				if cp.DisabledToolTurns == 0 && !rolledBack[call.Name] {
					rolledBack[call.Name] = true
					if clean.ToolFailureStreaks[call.Name] > 1 {
						clean.ToolFailureStreaks[call.Name]--
					} else {
						delete(clean.ToolFailureStreaks, call.Name)
					}
				}
			}
		}
		msgs = msgs[:end]
	}
	clean.Messages = slices.Clip(msgs)
	clean.CacheMarks = ExtractCacheMarks(msgs)
	if cp.StopReason != StopReasonNone || cp.LimitReminderUsed || cp.LimitReminderActive || cp.LimitReminderFired {
		if clean.CompletedTurns == 0 {
			return nil
		}
		clean.DisabledToolTurns = 0
		clean.WrapUpCauses = nil
	}
	clean.StopReason = StopReasonNone
	clean.LimitReminderUsed, clean.LimitReminderActive, clean.LimitReminderFired = false, false, false
	clean.FormatRetries = 0
	clean.RepairPromptTokens = 0 // The repair transcript belongs to the old attempt.
	if !clean.ValidFor("", clean.BaseHistoryLen) {
		return nil
	}
	return &clean
}

// Old writers advanced the search tracker on rejected tool turns. It
// stopped counting at the first reminder, which may be in the removed tail.
func (cp *TurnCheckpoint) rollbackSearch(tail []llm.Message) {
	rounds := 0
	for _, msg := range tail {
		if msg.Role == "assistant" && isReadOnlySearchRound(nil, toolUses(msg)) {
			rounds++
		}
		if cp.SearchCheckpointFired && msg.Role == "user" && slices.ContainsFunc(msg.Parts, func(p llm.Part) bool {
			return p.Kind == llm.PartText && p.Text == DefaultSearchCheckpointPrompt
		}) {
			cp.SearchCheckpointFired = false
			break
		}
	}
	if !cp.SearchCheckpointFired {
		cp.SearchCheckpointRounds = max(0, cp.SearchCheckpointRounds-rounds)
	}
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

// retryProgress keeps policy counters separate from the last clean
// transcript. Updating the counters never commits a rejected tool pair.
type retryProgress struct {
	flash        flashRecovery
	last         *TurnCheckpoint
	budgetOutput int
	publish      func(TurnCheckpoint)
}

func (p *retryProgress) sent(cause string) bool {
	return p.last != nil && slices.Contains(p.last.WrapUpCauses, cause)
}

func (p *retryProgress) save(turn TurnCheckpoint, cause string, expired bool) {
	if p.publish == nil {
		return
	}
	turn.BudgetOutputTokens = p.budgetOutput
	turn.FlashRecoveryUsed = p.flash.used
	if !expired {
		if p.last != nil {
			turn.DisabledToolTurns = p.last.DisabledToolTurns
			turn.WrapUpCauses = slices.Clone(p.last.WrapUpCauses)
		}
		if cause != "" && !p.sent(cause) {
			turn.WrapUpCauses = append(turn.WrapUpCauses, cause)
		}
	}
	p.last = &turn
	p.publish(turn)
}

// Billed failures and rejected calls advance accounting, not history.
// Before any completed tool turn, keep just the original task and prefix.
func (p *retryProgress) updateUsage(cfg RunConfig, initial []llm.Part, usage llm.Usage, rejected bool) {
	if p.publish == nil {
		return
	}
	if p.last == nil {
		if len(initial) == 0 || !rejected && !p.flash.used && usage == (llm.Usage{}) {
			return
		}
		prefix := append(slices.Clone(cfg.History), llm.Message{Role: "user", Parts: initial})
		messages, marks := CheckpointMessages(prefix)
		p.last = &TurnCheckpoint{Model: cfg.checkpointIdentity(), BaseHistoryLen: len(cfg.History), Messages: messages, CacheMarks: marks}
	}
	if !rejected && p.last.PriorUsage == usage && p.last.PriorBudgetOutput() == p.budgetOutput && p.last.FlashRecoveryUsed == p.flash.used {
		return
	}
	turn := *p.last
	turn.PriorUsage = usage
	turn.FlashRecoveryUsed = p.flash.used
	turn.BudgetOutputTokens = p.budgetOutput
	if rejected {
		turn.DisabledToolTurns++
	}
	p.last = &turn
	p.publish(turn)
}

func (p *retryProgress) expire() {
	if p.last == nil || p.publish == nil {
		return
	}
	if p.last.CompletedTurns == 0 {
		// With a new budget and no useful work, start from the current task.
		p.publish(TurnCheckpoint{})
		return
	}
	if p.last.DisabledToolTurns != 0 || len(p.last.WrapUpCauses) > 0 {
		turn := *p.last
		turn.DisabledToolTurns = 0
		turn.WrapUpCauses = nil
		p.save(turn, "", true)
	}
}

// A provider's own tokenizer can reject a request below the local estimate.
// Keep unrelated 400s and timeouts out of this irreversible classification.
func contextWindowRejected(err error) bool {
	var stream *llm.StreamError
	var httpErr *llm.HTTPError
	var diagnostic string
	switch {
	case errors.As(err, &stream):
		diagnostic = stream.Type + " " + stream.Code + " " + stream.Summary
	case errors.As(err, &httpErr) && (httpErr.StatusCode == 400 || httpErr.StatusCode == 413 || httpErr.StatusCode == 422):
		diagnostic = httpErr.Body
	default:
		return false
	}
	diagnostic = strings.ToLower(diagnostic)
	for _, marker := range []string{"context_length_exceeded", "maximum context length", "prompt is too long", "exceeds the context window"} {
		if strings.Contains(diagnostic, marker) {
			return true
		}
	}
	return false
}

func (cfg RunConfig) CheckpointFits(cp *TurnCheckpoint) bool {
	return cp != nil && cfg.PromptFits(cp.Messages)
}

// PromptFits uses the live fuse's reserve and the current system and tool
// schemas for both resumed turns and completed survey handoffs.
func (cfg RunConfig) PromptFits(messages []llm.Message) bool {
	_, near := checkWindowSafetyFuseWithCap(cfg.ContextWindow, cfg.MaxInputTokens, 0, cfg.System, toolDefs(cfg.Tools), messages, 0)
	return !near
}

// Wrap-up signals apply only to this attempt. Tag the injected part itself,
// so a search reminder in the same result and later reads remain replayable.
func appendAttemptReminder(messages *[]llm.Message, frozenEnd int, text string) bool {
	if !appendInlineReminder(messages, frozenEnd, text) {
		return false
	}
	last := (*messages)[len(*messages)-1].Parts
	last[len(last)-1].AttemptOnly = true
	return true
}

// CheckpointMessages also handles a survey prefix inherited by another
// worker. The live request and its provider cache marks are never mutated.
// Already-completed historical turns retain any AttemptOnly reminders they
// carried when sent to the model so resuming from a checkpoint does not
// mutate the cached prefix; only an uncommitted trailing user reminder is
// stripped.
func CheckpointMessages(messages []llm.Message) ([]llm.Message, [][2]int) {
	out := CloneMessagesWithCacheMarks(messages, nil)
	if n := len(out); n > 0 && out[n-1].Role == "user" {
		out[n-1].Parts = slices.DeleteFunc(out[n-1].Parts, func(p llm.Part) bool { return p.AttemptOnly })
		if len(out[n-1].Parts) == 0 {
			out = out[:n-1]
			if len(out) > 0 && out[len(out)-1].Role == "assistant" && assistantText(out[len(out)-1]) == inlineBridgeAckText {
				out = out[:len(out)-1]
			}
		}
	}
	for i := range out {
		for j := range out[i].Parts {
			out[i].Parts[j].AttemptOnly = false
		}
	}
	return out, ExtractCacheMarks(out)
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
	clean, marks := CheckpointMessages(messages)
	return TurnCheckpoint{
		Model:              model,
		CompletedTurns:     completedTurns,
		BaseHistoryLen:     baseHistoryLen,
		Messages:           clean,
		CacheMarks:         marks,
		PriorUsage:         cumulativeUsage,
		ToolCalls:          maps.Clone(stats.ToolCalls),
		ToolFailureStreaks: maps.Clone(toolFailureStreaks),
		StreamDrops:        stats.StreamDrops,
	}
}
