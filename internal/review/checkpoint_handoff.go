package review

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

// A foreign snapshot stays pinned until the new endpoint actually makes
// progress. Rebuild its tool rounds using the destination's prompt and tools.
func (c *checkpointCoordinator) handoff(name string, cfg agent.RunConfig, initial []llm.Part) (*agent.TurnCheckpoint, string) {
	model := workerCheckpointModel(cfg)
	if c == nil || model == "" {
		return nil, ""
	}
	c.mu.Lock()
	old := c.cp.InProgressAgents[name]
	c.mu.Unlock()
	if old.Model == "" || old.Model == model || old.CompletedTurns <= 0 {
		return nil, ""
	}
	clean := old.ForRetry(cfg.MaxTurns, cfg.MaxTokens)
	if clean == nil || len(initial) == 0 || (name == "recheck" && old.LimitReminderFired) {
		return nil, "restarted"
	}
	next := *clean
	n := next.BaseHistoryLen
	if next.Messages[n].Role != "user" || len(next.Messages) < n+3 {
		return nil, "restarted"
	}
	tail, ok := portableRounds(next.Messages[n+1:], cfg)
	if !ok {
		return nil, "restarted"
	}
	next.Model = model
	next.Messages = slices.Clone(clean.Messages[:n:n])
	next.Messages = append(next.Messages, llm.Message{Role: "user", Parts: initial})
	next.Messages = append(next.Messages, tail...)
	next.CacheMarks = agent.ExtractCacheMarks(next.Messages)
	next.DegradedEffortCap = ""
	next.StreamDrops = 0
	// Resolve any receipts against the original survey before replacing it.
	cp := workerHistoryForRetry(&next, cfg)
	if cp == nil {
		return nil, "restarted"
	}
	if cfg.CheckpointFits(cp) {
		return cp, "resumed"
	}
	// Preserve the task and the longest recent suffix of complete rounds.
	// Never seed evidence from omitted rounds or leave dangling read receipts.
	start := cp.BaseHistoryLen + 1
	short := *cp
	for cut := start + 2; cut < len(cp.Messages); cut += 2 {
		short.Messages = append(cp.Messages[:start:start], cp.Messages[cut:]...)
		if cfg.CheckpointFits(&short) && agent.RebaseReadReceipts(cp, &short) {
			short.CacheMarks = agent.ExtractCacheMarks(short.Messages)
			return &short, "compacted"
		}
	}
	return nil, "restarted"
}

// Reconstruct only public text and matched calls/results. In particular,
// reasoning signatures, phase metadata and provider call IDs are not portable.
func portableRounds(msgs []llm.Message, cfg agent.RunConfig) ([]llm.Message, bool) {
	if len(msgs) == 0 || len(msgs)%2 != 0 {
		return nil, false
	}
	// The inherited survey may itself have been handed off before.
	used := make(map[string]bool)
	for _, msg := range cfg.History {
		for _, p := range msg.Parts {
			if p.ToolUse != nil {
				used[p.ToolUse.ID] = true
			}
		}
	}
	serial := 0
	out := make([]llm.Message, len(msgs))
	for i := 0; i < len(msgs); i += 2 {
		if msgs[i].Role != "assistant" || msgs[i+1].Role != "user" {
			return nil, false
		}
		ids := make(map[string]string)
		for j := i; j <= i+1; j++ {
			out[j].Role = msgs[j].Role
			for _, p := range msgs[j].Parts {
				var part llm.Part
				switch p.Kind {
				case llm.PartReasoning:
					continue
				case llm.PartText:
					if strings.TrimSpace(p.Text) == "" {
						continue
					}
					part.Text = p.Text
				case llm.PartToolUse:
					call := p.ToolUse
					if j != i || call == nil || call.ID == "" || ids[call.ID] != "" || !json.Valid(call.Args) ||
						!strings.HasPrefix(strings.TrimSpace(string(call.Args)), "{") ||
						!slices.ContainsFunc(cfg.Tools, func(t agent.Tool) bool { return t.Name() == call.Name }) {
						return nil, false
					}
					var id string
					for id == "" || used[id] {
						serial++
						id = fmt.Sprintf("call_history_%d", serial)
					}
					ids[call.ID] = id
					part.Kind = llm.PartToolUse
					part.ToolUse = &llm.ToolUse{ID: id, Name: call.Name, Args: call.Args}
				case llm.PartToolResult:
					if j == i || p.ToolResult == nil || ids[p.ToolResult.ToolUseID] == "" {
						return nil, false
					}
					result := *p.ToolResult
					result.ToolUseID = ids[result.ToolUseID]
					delete(ids, p.ToolResult.ToolUseID)
					part.Kind, part.ToolResult = llm.PartToolResult, &result
				default:
					return nil, false
				}
				out[j].Parts = append(out[j].Parts, part)
			}
			if len(out[j].Parts) == 0 || (j == i && len(ids) == 0) {
				return nil, false
			}
		}
		if len(ids) != 0 {
			return nil, false
		}
	}
	return out, true
}
