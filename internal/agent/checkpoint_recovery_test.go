package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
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

func TestRetryRollsBackOnlyDiscardedSearchRounds(t *testing.T) {
	for _, fired := range []string{"kept", "removed", "pending"} {
		turn := TurnCheckpoint{CompletedTurns: 4, FormatRetries: 1, SearchCheckpointFired: fired != "pending",
			Messages: []llm.Message{llm.TextMessage("user", "task")}}
		for i, id := range []string{"kept", "removed", "last"} {
			if i == 1 {
				turn.Messages = append(turn.Messages, llm.TextMessage("assistant", "bad"), llm.TextMessage("user", "repair"))
			}
			call := llm.ToolUse{ID: id, Name: "grep"}
			result := []llm.Part{toolResultPart(call, "output", i > 0)}
			if id == fired {
				result = append(result, llm.Part{Kind: llm.PartText, Text: DefaultSearchCheckpointPrompt})
				turn.SearchCheckpointRounds = i + 1
			}
			turn.Messages = append(turn.Messages, llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &call}}}, llm.Message{Role: "user", Parts: result})
		}
		if fired == "pending" {
			turn.SearchCheckpointRounds = 3
		}
		clean := turn.ForRetry(12, 0)
		if clean == nil || clean.CompletedTurns != 1 || clean.SearchCheckpointRounds != 1 || clean.SearchCheckpointFired != (fired == "kept") {
			t.Fatalf("%s: invalid search state: %+v", fired, clean)
		}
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
		if err == nil || res.Stats.FormatRetries != 2 || res.Stats.LimitReminderFired != deadline || len(snapshots) != 4 {
			t.Fatalf("deadline=%t: %+v saved=%d err=%v", deadline, res.Stats, len(snapshots), err)
		}
		cp := snapshots[len(snapshots)-1]
		if cp.PriorUsage != res.Usage || cp.PriorBudgetOutput() != 8 {
			t.Fatalf("correction usage lost: %+v, result %+v", cp, res.Usage)
		}
		data, _ := json.Marshal(cp)
		if cp.CompletedTurns != 1 || cp.LimitReminderUsed || cp.LimitReminderActive || cp.LimitReminderFired || cp.StopReason != "" ||
			cp.FormatRetries != 0 || len(cp.Messages) != 3 || strings.Contains(string(data), limitReminderText) {
			t.Fatalf("saved poisoned turn: %s", data)
		}
	}
}

func TestCheckpointOmitsOnlyInjectedWrapUp(t *testing.T) {
	const hint = "Review time is running low."
	ch := make(chan WrapUpHint, 1)
	ch <- WrapUpHint{Cause: "peer_wrapup", Text: hint}
	cfg := RunConfig{Model: "m", MaxTurns: 10, Tools: []Tool{stubSearchTool{name: "grep", readOnly: true}},
		WrapUpSignal: ch, SearchCheckpointAfter: 1}
	var snapshots []TurnCheckpoint
	cfg.OnCheckpoint = func(cp TurnCheckpoint) { snapshots = append(snapshots, cp) }
	client := &fakeStreamer{responses: [][]llm.Event{toolEvents("grep", "{}"), toolEvents("grep", "{}"), textEvents("done", "stop")}}
	res, err := Run(t.Context(), client, cfg, []llm.Part{{Text: hint, Cache: true}})
	if err != nil || len(snapshots) != 2 {
		t.Fatalf("lost useful turns: snapshots=%d err=%v", len(snapshots), err)
	}
	// Turn 1 checkpoint is captured before Turn 1's uncommitted trailing soft signal.
	turn1 := snapshots[0]
	if turn1.CompletedTurns != 1 || countTextOccurrences(turn1.Messages, hint) != 1 || len(turn1.Messages[2].Parts) != 2 {
		t.Fatalf("turn 1 checkpoint included uncommitted trailing signal: %+v", turn1)
	}
	// Turn 2 checkpoint preserves Turn 1's already-sent historical hint so
	// resuming at Turn 3 keeps a byte-identical cached prefix.
	saved := snapshots[1]
	if saved.CompletedTurns != 2 || saved.ToolCalls["grep"] != 2 || !saved.SearchCheckpointFired || saved.SearchCheckpointRounds != 1 {
		t.Fatalf("lost useful turns: %+v %v", saved, err)
	}
	if countTextOccurrences(res.Messages, hint) != 2 || countTextOccurrences(saved.Messages, hint) != 2 ||
		countTextOccurrences(saved.Messages, DefaultSearchCheckpointPrompt) != 1 || len(saved.CacheMarks) != 1 ||
		len(saved.Messages[2].Parts) != 3 || len(saved.Messages[4].Parts) != 1 {
		t.Fatal("mutated historical prefix, changed a live message, or lost search state")
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var loaded TurnCheckpoint
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	cfg.Resume = &loaded
	retry := &fakeStreamer{responses: [][]llm.Event{toolEvents("grep", "{}"), textEvents("done", "stop")}}
	res, err = Run(t.Context(), retry, cfg, []llm.Part{{Text: "task"}})
	if err != nil || res.Stats.Turns != 4 || res.Stats.ToolCalls["grep"] != 3 ||
		countTextOccurrences(res.Messages, DefaultSearchCheckpointPrompt) != 1 || countTextOccurrences(res.Messages, hint) != 2 {
		t.Fatalf("retry lost counters or replayed a signal: %+v %v", res.Stats, err)
	}
}

func TestRetryRollbackCountsDisabledToolFailuresPerRound(t *testing.T) {
	call := func(id string) llm.Part {
		return llm.Part{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: "read_file"}}
	}
	fail := func(id string) llm.Part { return toolResultPart(*call(id).ToolUse, "rejected", true) }
	cp := TurnCheckpoint{CompletedTurns: 5, FormatRetries: 1, ToolCalls: map[string]int{"read_file": 5},
		ToolFailureStreaks: map[string]int{"read_file": 4, "grep": 2}, SearchCheckpointFired: true, SearchCheckpointRounds: 2,
		Messages: []llm.Message{
			llm.TextMessage("user", "task"),
			{Role: "assistant", Parts: []llm.Part{call("a")}}, {Role: "user", Parts: []llm.Part{fail("a")}},
			{Role: "assistant", Parts: []llm.Part{call("b")}}, {Role: "user", Parts: []llm.Part{fail("b")}},
			llm.TextMessage("assistant", "bad final"), llm.TextMessage("user", "format"),
			{Role: "assistant", Parts: []llm.Part{call("c"), call("d")}}, {Role: "user", Parts: []llm.Part{fail("c"), fail("d")}},
			{Role: "assistant", Parts: []llm.Part{call("e")}}, {Role: "user", Parts: []llm.Part{fail("e")}},
		}}
	clean := cp.ForRetry(10, 0)
	if clean == nil || clean.CompletedTurns != 2 || clean.ToolCalls["read_file"] != 2 || clean.ToolFailureStreaks["read_file"] != 2 ||
		clean.ToolFailureStreaks["grep"] != 2 || !clean.SearchCheckpointFired || clean.SearchCheckpointRounds != 2 || cp.ToolFailureStreaks["read_file"] != 4 {
		t.Fatalf("bad rollback: %+v", clean)
	}
	client := &fakeStreamer{responses: [][]llm.Event{toolEvents("read_file", "{}"), textEvents("done", "stop")}}
	_, err := Run(t.Context(), client, RunConfig{Model: "m", Resume: clean, Tools: []Tool{readTool()}, MaxTurns: 10}, []llm.Part{{Text: "task"}})
	if err != nil || !strings.Contains(toolResultsFromReq(client.requests[1])[2].Content, "3 consecutive times") {
		t.Fatalf("next real failure did not escalate: %v", err)
	}
}

func TestCheckpointSeparatesRetryCountersFromExpiredBudget(t *testing.T) {
	for _, expired := range []bool{false, true} {
		signal := make(chan WrapUpHint, 1)
		signal <- WrapUpHint{Cause: "peer_wrapup", Text: "finish soon"}
		var saved TurnCheckpoint
		cfg := RunConfig{Model: "m", MaxTurns: 12, Tools: []Tool{stubSearchTool{name: "grep", readOnly: true}},
			SearchCheckpointAfter: 1, WrapUpSignal: signal,
			Finish: func(text string) (json.RawMessage, error) {
				if text != "{}" {
					return nil, errors.New("schema")
				}
				return json.RawMessage(text), nil
			},
			OnCheckpoint: func(cp TurnCheckpoint) { saved = cp }}
		interrupt := errors.New("normal interruption")
		if expired {
			interrupt = context.DeadlineExceeded
		}
		client := &scriptedTurnStreamer{fn: func(i int, req llm.Request) ([]llm.Event, error) {
			switch i {
			case 1:
				return toolEvents("grep", "{}"), nil
			case 2:
				return textEvents("bad", "stop"), nil
			case 3:
				if req.ToolChoice != llm.ToolChoiceNone {
					t.Error("fixture did not exercise a disabled tool turn")
				}
				return toolEvents("grep", "{}"), nil
			default:
				return nil, interrupt
			}
		}}
		_, err := Run(t.Context(), client, cfg, []llm.Part{{Text: "task"}})
		if !errors.Is(err, interrupt) {
			t.Fatal(err)
		}
		raw, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		var loaded TurnCheckpoint
		if err := json.Unmarshal(raw, &loaded); err != nil {
			t.Fatal(err)
		}
		if loaded.CompletedTurns != 1 || loaded.ToolCalls["grep"] != 1 || len(loaded.Messages) != 3 || loaded.FormatRetries != 0 ||
			!loaded.SearchCheckpointFired || loaded.SearchCheckpointRounds != 1 || strings.Contains(string(raw), "finish soon") {
			t.Fatalf("unclean retry: %+v", loaded)
		}
		if expired && (loaded.DisabledToolTurns != 0 || len(loaded.WrapUpCauses) > 0) ||
			!expired && (loaded.DisabledToolTurns != 1 || !slices.Contains(loaded.WrapUpCauses, "peer_wrapup")) {
			t.Fatalf("expired=%t count=%d causes=%v", expired, loaded.DisabledToolTurns, loaded.WrapUpCauses)
		}
		signal <- WrapUpHint{Cause: "peer_wrapup", Text: "finish soon"}
		cfg.Resume = &loaded
		retry := &fakeStreamer{responses: [][]llm.Event{toolEvents("grep", "{}"), textEvents("{}", "stop")}}
		res, err := Run(t.Context(), retry, cfg, []llm.Part{{Text: "task"}})
		if err != nil || res.Stats.Turns != 3 || (countTextOccurrences(res.Messages, "finish soon") == 1) != expired ||
			countTextOccurrences(res.Messages, DefaultSearchCheckpointPrompt) != 1 || saved.DisabledToolTurns != loaded.DisabledToolTurns {
			t.Fatalf("expired=%v stats=%+v err=%v", expired, res.Stats, err)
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
