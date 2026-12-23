package agent

import (
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

// DefaultSearchCheckpointRounds is the recommended threshold when the
// opt-in search-checkpoint experiment is enabled.
const DefaultSearchCheckpointRounds = 5

// DefaultSearchCheckpointPrompt is appended once after N read-only search
// rounds on multi-file reviews to remind the reviewer to check every assigned hunk.
const DefaultSearchCheckpointPrompt = "Search checkpoint: you have spent several rounds inspecting context. Before continuing or finishing, double-check each assigned hunk in your diff to make sure no concrete bug, edge case, or contract break was overlooked. Keep investigating only if needed, or reply with your final JSON."

const searchCheckpointAckText = "Understood. Reviewing the search checkpoint."

type searchCheckpointTracker struct {
	after  int
	text   string
	rounds int
	fired  bool
}

func newSearchCheckpointTracker(after int, text string, priorRounds int, priorFired bool) *searchCheckpointTracker {
	if after <= 0 {
		return nil
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		trimmed = DefaultSearchCheckpointPrompt
	}
	return &searchCheckpointTracker{
		after:  after,
		text:   trimmed,
		rounds: priorRounds,
		fired:  priorFired,
	}
}

func (t *searchCheckpointTracker) state() (rounds int, fired bool) {
	if t == nil {
		return 0, false
	}
	return t.rounds, t.fired
}

func isReadOnlySearchRound(tools []Tool, calls []*llm.ToolUse) bool {
	if len(calls) == 0 {
		return false
	}
	for _, call := range calls {
		if call == nil {
			continue
		}
		if tool := findTool(tools, call.Name); tool != nil {
			if ro, ok := tool.(interface{ ReadOnly() bool }); ok {
				if !ro.ReadOnly() {
					return false
				}
				continue
			}
		}
		if !isKnownReadOnlyToolName(call.Name) {
			return false
		}
	}
	return true
}

func isKnownReadOnlyToolName(name string) bool {
	switch name {
	case "read_file", "read_base_file", "read_files", "read_diff",
		"grep", "find_files", "git_log", "blame", "file_stats",
		"read_result", "read_discussion":
		return true
	default:
		return false
	}
}

func (t *searchCheckpointTracker) recordRound(tools []Tool, calls []*llm.ToolUse) {
	if t == nil || t.fired {
		return
	}
	if isReadOnlySearchRound(tools, calls) {
		t.rounds++
	}
}

func (t *searchCheckpointTracker) shouldFire(limitActiveOrUsed bool) bool {
	if t == nil || t.fired || limitActiveOrUsed {
		return false
	}
	return t.rounds >= t.after
}

// apply appends the search-checkpoint reminder strictly after frozenEnd,
// preserving both the L0-L2 cached prefix and Anthropic strict role alternation.
func (t *searchCheckpointTracker) apply(messages *[]llm.Message, frozenEnd int) bool {
	if t == nil || t.fired || messages == nil {
		return false
	}
	t.fired = true
	msgs := *messages
	n := len(msgs)
	if n > frozenEnd && n > 0 && msgs[n-1].Role == "user" {
		// Attach as a trailing text block on the brand-new current-turn user
		// tool-result message so earlier messages (including L0-L2 and prior
		// turns) stay byte-identical and Anthropic role alternation holds.
		cloned := slices.Clone(msgs[n-1].Parts)
		cloned = append(cloned, llm.Part{Kind: llm.PartText, Text: t.text})
		msgs[n-1].Parts = cloned
		*messages = msgs
		return true
	}
	if n > 0 && msgs[n-1].Role == "user" {
		// Defensive fallback if the last message is inside frozenEnd: never
		// mutate frozenEnd; insert a minimal non-cached assistant bridge first.
		*messages = append(msgs,
			llm.TextMessage("assistant", searchCheckpointAckText),
			llm.TextMessage("user", t.text),
		)
		return true
	}
	*messages = append(msgs, llm.TextMessage("user", t.text))
	return true
}
