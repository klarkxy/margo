package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestRetryLegacyCorrectionAndDeadline(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		call := llm.ToolUse{ID: "read", Name: "read_file", Args: json.RawMessage("{}")}
		msgs := []llm.Message{
			llm.TextMessage("user", "inherited"), llm.TextMessage("assistant", "summary"),
			llm.TextMessage("user", "task"),
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &call}}},
			{Role: "user", Parts: []llm.Part{toolResultPart(call, "useful evidence", false)}},
		}
		if standalone {
			msgs = append(msgs, llm.TextMessage("assistant", inlineBridgeAckText), llm.TextMessage("user", limitReminderText))
		} else {
			msgs[4].Parts = append(msgs[4].Parts, llm.Part{Text: limitReminderText})
		}
		for range 2 {
			msgs = append(msgs, llm.TextMessage("assistant", "bad JSON"), llm.TextMessage("user", "Your final reply could not be used: bad JSON"))
		}
		cp := &TurnCheckpoint{
			Model: "home", BaseHistoryLen: 2, CompletedTurns: 3, Messages: msgs,
			CacheMarks: [][2]int{{0, 0}, {len(msgs) - 1, 0}}, PriorUsage: llm.Usage{Output: 99},
			ToolCalls: map[string]int{"read_file": 1}, LimitReminderUsed: true, LimitReminderActive: true,
			LimitReminderFired: true, StopReason: StopReasonDeadline, FormatRetries: 2,
		}
		before, _ := json.Marshal(cp)
		stream := &fakeStreamer{responses: [][]llm.Event{textEvents("invalid", "stop"), textEvents("{}", "stop")}}
		checked := 0
		res, err := Run(t.Context(), stream, RunConfig{
			CheckpointModel: "home", MaxTurns: 10, History: msgs[:2], Resume: cp,
			Finish: func(text string) (json.RawMessage, error) {
				if !json.Valid([]byte(text)) {
					return nil, errors.New("schema")
				}
				return json.RawMessage(text), nil
			},
			RetryFinish: func(json.RawMessage) error { checked++; return nil },
		}, []llm.Part{{Text: "task"}})
		if err != nil || checked != 1 || res.Stats.FormatRetries != 1 || res.Stats.Turns != 3 ||
			res.Stats.LimitReminderFired || res.Stats.StopReason != "" || res.Stats.ToolCalls["read_file"] != 1 {
			t.Fatalf("resume: %+v checks=%d err=%v", res.Stats, checked, err)
		}
		first := stream.requests[0]
		if first.ToolChoice == llm.ToolChoiceNone || len(first.Messages) != 5 || !first.Messages[0].Parts[0].Cache ||
			len(first.Messages[4].Parts) != 1 || first.Messages[4].Parts[0].ToolResult.Content != "useful evidence" {
			t.Fatalf("poisoned request: %+v", first.Messages)
		}
		after, _ := json.Marshal(cp)
		if string(before) != string(after) {
			t.Fatal("retry mutated original checkpoint")
		}
	}
}

func TestRetryRollsBackRejectedToolCallsAfterFormatError(t *testing.T) {
	read := llm.ToolUse{ID: "good", Name: "read_file"}
	blocked := llm.ToolUse{ID: "blocked", Name: "grep"}
	cp := TurnCheckpoint{
		Model: "home", CompletedTurns: 3, FormatRetries: 1,
		ToolCalls: map[string]int{"read_file": 1, "grep": 1}, ToolFailureStreaks: map[string]int{"grep": 1},
		Messages: []llm.Message{
			llm.TextMessage("user", "task"),
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &read}}},
			{Role: "user", Parts: []llm.Part{toolResultPart(read, "good", false)}},
			llm.TextMessage("assistant", "broken final reply"), llm.TextMessage("user", "retry format"),
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &blocked}}},
			{Role: "user", Parts: []llm.Part{toolResultPart(blocked, "disabled", true)}},
		},
	}
	got := cp.ForRetry(10, 0)
	if got == nil || got.CompletedTurns != 1 || len(got.Messages) != 3 || got.ToolCalls["grep"] != 0 || got.ToolCalls["read_file"] != 1 ||
		got.ToolFailureStreaks["grep"] != 0 || cp.ToolCalls["grep"] != 1 || cp.ToolFailureStreaks["grep"] != 1 {
		t.Fatalf("rollback lost useful work or changed the original: %+v", got)
	}
}

func TestRetrySavesOnlyCleanToolTurn(t *testing.T) {
	for _, deadline := range []bool{true, false} {
		client := &fakeStreamer{responses: [][]llm.Event{
			toolEvents("read_file", "{}"), textEvents("bad", "stop"), textEvents("bad", "stop"), textEvents("bad", "stop"),
		}}
		var snapshots []TurnCheckpoint
		cfg := RunConfig{
			Model: "m", MaxTurns: 10, Tools: []Tool{&countingTool{name: "read_file"}},
			Finish:       func(string) (json.RawMessage, error) { return nil, errors.New("bad schema") },
			OnCheckpoint: func(cp TurnCheckpoint) { snapshots = append(snapshots, cp) },
		}
		if deadline {
			cfg.RemainingTime = func() (time.Duration, time.Duration, bool) { return time.Second, time.Minute, true }
		}
		res, err := Run(t.Context(), client, cfg, []llm.Part{{Text: "task"}})
		if err == nil || res.Stats.FormatRetries != 2 || res.Stats.LimitReminderFired != deadline || len(snapshots) != 1 {
			t.Fatalf("deadline=%t: %+v saved=%d err=%v", deadline, res.Stats, len(snapshots), err)
		}
		cp := snapshots[0]
		data, _ := json.Marshal(cp)
		if cp.CompletedTurns != 1 || cp.LimitReminderUsed || cp.LimitReminderActive || cp.LimitReminderFired || cp.StopReason != "" ||
			cp.FormatRetries != 0 || len(cp.Messages) != 3 || strings.Contains(string(data), limitReminderText) {
			t.Fatalf("saved poisoned turn: %s", data)
		}
	}
}

func TestRetryRejectsExhaustedAndCompactedCheckpoints(t *testing.T) {
	for _, cp := range []TurnCheckpoint{
		{CompletedTurns: 5}, {CompletedTurns: 8}, {CompletedTurns: 2, StopReason: StopReasonTurns},
		{CompletedTurns: 1, StopReason: StopReasonContextWindow}, {CompletedTurns: 1, ContextFuseActive: true, StopReason: StopReasonDeadline},
		{CompletedTurns: 1, PriorUsage: llm.Usage{Output: 101}},
		{CompletedTurns: 1, FormatRetries: 1, Messages: []llm.Message{llm.TextMessage("user", "old"), llm.TextMessage("assistant", "bad"), llm.TextMessage("user", "retry")}},
	} {
		if cp.Messages == nil {
			cp.Messages = []llm.Message{llm.TextMessage("user", "old")}
		}
		client := &fakeStreamer{responses: [][]llm.Event{textEvents("done", "stop")}}
		res, err := Run(t.Context(), client, RunConfig{Model: "m", Resume: &cp, MaxTurns: 5, MaxTokens: 100}, []llm.Part{{Text: "fresh"}})
		if err != nil || res.Stats.Turns != 1 || len(client.requests) != 1 || client.requests[0].Messages[0].Parts[0].Text != "fresh" {
			t.Fatalf("failed to restart %+v: %+v err=%v", cp, res.Stats, err)
		}
	}
}
