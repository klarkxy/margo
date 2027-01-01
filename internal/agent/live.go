package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
)

type LiveEventKind string

const (
	LiveEventHandoff        LiveEventKind = "handoff"
	LiveEventTurnStart      LiveEventKind = "turn_start"
	LiveEventTurnRetry      LiveEventKind = "turn_retry"
	LiveEventReasoningDelta LiveEventKind = "reasoning_delta"
	LiveEventTextDelta      LiveEventKind = "text_delta"
	LiveEventToolStart      LiveEventKind = "tool_start"
	LiveEventToolDone       LiveEventKind = "tool_done"
	LiveEventTurnDone       LiveEventKind = "turn_done"
	LiveEventFailedUsage    LiveEventKind = "failed_attempt_usage"
)

type LiveEvent struct {
	Kind        LiveEventKind `json:"kind"`
	Turn        int           `json:"turn,omitempty"`
	Text        string        `json:"text,omitempty"`
	ToolID      string        `json:"tool_id,omitempty"`
	Tool        string        `json:"tool,omitempty"`
	ArgsSummary string        `json:"args_summary,omitempty"`
	DurationMs  int64         `json:"duration_ms,omitempty"`
	IsError     bool          `json:"is_error,omitempty"`
	Error       string        `json:"error,omitempty"`
	StopReason  string        `json:"stop_reason,omitempty"`
	Usage       *llm.Usage    `json:"usage,omitempty"`
}

func emitLive(fn func(LiveEvent), ev LiveEvent) {
	if fn != nil {
		fn(ev)
	}
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes-3 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteString("...")
	return b.String()
}

func summarizeToolArgs(name string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	switch name {
	case "read_files":
		if items, ok := m["files"].([]any); ok && len(items) > 0 {
			var paths []string
			for _, it := range items {
				obj, ok := it.(map[string]any)
				if !ok {
					continue
				}
				if p, ok := obj["path"].(string); ok && p != "" {
					paths = append(paths, p)
				}
				if len(paths) >= 3 {
					break
				}
			}
			if len(paths) > 0 {
				summary := strings.Join(paths, ", ")
				if len(items) > len(paths) {
					summary += fmt.Sprintf(" (+%d)", len(items)-len(paths))
				}
				return truncateRunes(summary, 110)
			}
		}
	}
	for _, key := range []string{"path", "file", "pattern", "query", "symbol", "dir", "glob", "id", "ref"} {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return truncateRunes(v, 110)
		}
	}
	return ""
}
