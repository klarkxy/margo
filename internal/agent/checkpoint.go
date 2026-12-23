package agent

import (
	"crypto/sha256"
	"encoding/json"
	"maps"

	"github.com/klarkxy/margo/internal/llm"
)

// InlineRead binds host provenance to a specific completed tool exchange.
// The checkpoint already holds the text, so only its digest is needed here.
type InlineRead struct {
	Message, Part int
	CallID        string
	Digest        [sha256.Size]byte
	Page          ReadPage
}

func (cp *TurnCheckpoint) ReplayInlineReads(head string, record func(ReadPage)) {
	if head == "" || cp.CompletedTurns <= 0 || cp.BaseHistoryLen < 0 {
		return
	}
	for _, read := range cp.InlineReads {
		if read.Page.Head != head || read.CallID == "" || read.Message <= cp.BaseHistoryLen || read.Message >= len(cp.Messages) {
			continue
		}
		request, response := cp.Messages[read.Message-1], cp.Messages[read.Message]
		if request.Role != "assistant" || response.Role != "user" || read.Part < 0 || read.Part >= len(response.Parts) {
			continue
		}
		calls := toolUses(request)
		if read.Part >= len(calls) || calls[read.Part].Name != "run_code" || calls[read.Part].ID != read.CallID {
			continue
		}
		p := response.Parts[read.Part]
		result := p.ToolResult
		if p.Kind != llm.PartToolResult || result == nil || result.IsError || result.ToolUseID != read.CallID || read.Page.Start != 0 || read.Page.End != len(result.Content) || sha256.Sum256([]byte(result.Content)) != read.Digest {
			continue
		}
		record(read.Page)
	}
}

// CompactedRead preserves verified head-file read provenance from conversation
// rounds removed by context compaction so checkpointed recheck sessions retain
// evidence across resume.
type CompactedRead struct {
	Path  string `json:"path"`
	First int    `json:"first"`
	Last  int    `json:"last"`
}

type TurnCheckpoint struct {
	InlineReads         []InlineRead    `json:"inline_reads,omitempty"`
	CompactedReads      []CompactedRead `json:"compacted_reads,omitempty"`
	CompactedPages      []ReadPage      `json:"compacted_pages,omitempty"`
	PTC                 *PTCSnapshot    `json:"ptc,omitempty"`
	Model               string          `json:"model,omitempty"`
	CompletedTurns      int             `json:"completed_turns"`
	BaseHistoryLen      int             `json:"base_history_len"`
	Messages            []llm.Message   `json:"messages"`
	CacheMarks          [][2]int        `json:"cache_marks,omitempty"`
	PriorUsage          llm.Usage       `json:"prior_usage"`
	ToolCalls           map[string]int  `json:"tool_calls,omitempty"`
	LimitReminderUsed   bool            `json:"limit_reminder_used,omitempty"`
	LimitReminderActive bool            `json:"limit_reminder_active,omitempty"`
	LimitReminderFired  bool            `json:"limit_reminder_fired,omitempty"`
	StopReason          StopReason      `json:"stop_reason,omitempty"`
	ToolFailureStreaks  map[string]int  `json:"tool_failure_streaks,omitempty"`
	FormatRetries       int             `json:"format_retries,omitempty"`
	Compactions         int             `json:"compactions,omitempty"`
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
		StopReason:          stats.StopReason,
		ToolFailureStreaks:  maps.Clone(toolFailureStreaks),
		FormatRetries:       stats.FormatRetries,
		Compactions:         stats.Compactions,
	}
}
