package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestCheckpointCanceledToolOnlyAdvancesUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	count := 0
	tool := callbackTool{name: "grep", schema: `{"type":"object"}`, fn: func(ctx context.Context, _ json.RawMessage) (string, error) {
		count++
		if count == 2 {
			cancel()
			return "", ctx.Err()
		}
		return "first evidence", nil
	}}
	var saved TurnCheckpoint
	cfg := RunConfig{Model: "m", MaxTurns: 10, Tools: []Tool{tool}, OnCheckpoint: func(cp TurnCheckpoint) { saved = cp }}
	second := toolEvents("grep", "{}")
	second[3].Usage = &llm.Usage{Reasoning: 500}
	stream := &fakeStreamer{responses: [][]llm.Event{toolEvents("grep", "{}"), second, nil}, errs: []error{nil, nil, context.Canceled}}
	res, err := Run(ctx, stream, cfg, []llm.Part{{Text: "task"}})
	if !errors.Is(err, context.Canceled) || count != 2 || saved.PriorUsage != res.Usage || saved.PriorBudgetOutput() != 502 ||
		saved.CompletedTurns != 1 || saved.ToolCalls["grep"] != 1 || len(saved.Messages) != 3 || saved.Messages[2].Parts[0].ToolResult.Content != "first evidence" {
		t.Fatalf("err=%v usage=%+v saved=%+v", err, res.Usage, saved)
	}
}

func TestCheckpointBilledFailureBeforeFirstTool(t *testing.T) {
	for _, invalid := range []bool{true, false} {
		var saved TurnCheckpoint
		cfg := RunConfig{Model: "m", MaxTurns: 12, OnCheckpoint: func(cp TurnCheckpoint) { saved = cp },
			Finish: func(text string) (json.RawMessage, error) {
				if text != "{}" {
					return nil, errors.New("schema")
				}
				return json.RawMessage(text), nil
			}}
		interrupt := &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour}
		bill := llm.Usage{Reasoning: 900}
		first := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
			func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventUsage, Usage: &bill}, nil)
				if !invalid {
					yield(llm.Event{}, interrupt)
					return
				}
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "invalid"}, nil)
				yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
			},
			func(yield func(llm.Event, error) bool) { yield(llm.Event{}, interrupt) },
		}}
		task := []llm.Part{{Text: "task", Cache: true}}
		res, err := Run(t.Context(), first, cfg, task)
		if !errors.Is(err, interrupt) || saved.CompletedTurns != 0 || saved.DisabledToolTurns != 0 || saved.FormatRetries != 0 ||
			saved.PriorUsage != bill || res.Usage != bill || len(saved.Messages) != 1 || saved.ForRetry(12, 0) == nil {
			t.Fatalf("invalid=%t err=%v usage=%+v saved=%+v", invalid, err, res.Usage, saved)
		}
		cfg.Resume = &saved
		next := &fakeStreamer{responses: [][]llm.Event{toolEvents("read_file", "{}"), textEvents("{}", "stop")}}
		res, err = Run(t.Context(), next, cfg, task)
		if err != nil || saved.CompletedTurns != 1 || saved.PriorBudgetOutput() != 902 || res.Usage.Reasoning != 0 || res.Usage.Output != 4 ||
			len(next.requests[0].Messages) != 1 || next.requests[0].ToolChoice == llm.ToolChoiceNone {
			t.Fatalf("incorrect retry: %v %+v %+v", err, res.Usage, saved)
		}
	}
}

func TestCheckpointBilledCorrectionBeforeUnbilledFailure(t *testing.T) {
	for _, wantRefusals := range []int{0, 1, 2} {
		var saved TurnCheckpoint
		cfg := RunConfig{Model: "m", MaxTurns: 5, Tools: []Tool{readTool()}, SearchCheckpointAfter: 2,
			Finish:       func(string) (json.RawMessage, error) { return nil, errors.New("invalid") },
			OnCheckpoint: func(cp TurnCheckpoint) { saved = cp }}
		interrupt := &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour}
		bad := textEvents("invalid", "stop")
		bad[1].Usage = &llm.Usage{Reasoning: 9}
		client := &fakeStreamer{responses: [][]llm.Event{toolEvents("read_file", `{"path":"a.go"}`), bad}}
		for range wantRefusals {
			client.responses = append(client.responses, toolEvents("grep", "{}"))
		}
		client.errs = append(make([]error, len(client.responses)), interrupt)
		client.responses = append(client.responses, nil)
		res, err := Run(t.Context(), client, cfg, []llm.Part{{Text: "task"}})
		if !errors.Is(err, interrupt) || saved.CompletedTurns != 1 || len(saved.Messages) != 3 || saved.FormatRetries != 0 ||
			saved.PriorUsage != res.Usage || saved.PriorBudgetOutput() != 11+2*wantRefusals || saved.DisabledToolTurns != wantRefusals ||
			saved.SearchCheckpointFired || saved.SearchCheckpointRounds != 1 || res.Stats.SearchCheckpointFired {
			t.Fatalf("refusals=%d: err=%v usage=%+v saved=%+v", wantRefusals, err, res.Usage, saved)
		}
	}
}

func TestCheckpointRefusalBeforeFirstUsefulToolTurn(t *testing.T) {
	var saved TurnCheckpoint
	cfg := RunConfig{Model: "m", MaxTurns: 12, Finish: func(string) (json.RawMessage, error) { return nil, errors.New("invalid JSON") },
		OnCheckpoint: func(cp TurnCheckpoint) { saved = cp }}
	refused := toolEvents("read_file", "{}")
	interrupt := &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour}
	first := &fakeStreamer{responses: [][]llm.Event{textEvents("bad", "stop"), refused, refused, nil}, errs: []error{nil, nil, nil, interrupt}}
	task := []llm.Part{{Text: "original task", Cache: true}}
	if _, err := Run(t.Context(), first, cfg, task); !errors.Is(err, interrupt) {
		t.Fatal(err)
	}
	if saved.CompletedTurns != 0 || saved.DisabledToolTurns != 2 || saved.FormatRetries != 0 || len(saved.Messages) != 1 || saved.PriorBudgetOutput() != 6 {
		t.Fatalf("bad accounting-only checkpoint: %+v", saved)
	}
	data, _ := json.Marshal(saved)
	var loaded TurnCheckpoint
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatal(err)
	}
	cfg.Resume = &loaded
	started := false
	cfg.OnStart = func(cp *TurnCheckpoint) { started = cp != nil && cp.DisabledToolTurns == 2 }
	next := &fakeStreamer{responses: [][]llm.Event{nil}, errs: []error{context.DeadlineExceeded}}
	if _, err := Run(t.Context(), next, cfg, task); !errors.Is(err, context.DeadlineExceeded) || !started || len(next.requests[0].Messages) != 1 {
		t.Fatalf("lost retry state: %v started=%v", err, started)
	}
	if saved.DisabledToolTurns != 0 || saved.ForRetry(12, 0) != nil {
		t.Fatal("expired control-only state remained resumable")
	}
	loaded.Messages[0].Parts[0] = llm.Part{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{Content: "invalid"}}
	if loaded.ForRetry(12, 0) != nil {
		t.Fatal("zero-turn record claimed tool evidence")
	}
}

func TestCheckpointPriorBudgetTracksBilledStreamsOnce(t *testing.T) {
	var saved TurnCheckpoint
	cfg := RunConfig{Model: "m", MaxTurns: 12, Tools: []Tool{&countingTool{name: "read_file"}}, OnCheckpoint: func(cp TurnCheckpoint) { saved = cp }}
	first := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
		func(yield func(llm.Event, error) bool) {
			for _, event := range toolEvents("read_file", "{}") {
				if !yield(event, nil) {
					return
				}
			}
		},
		func(yield func(llm.Event, error) bool) {
			if yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Reasoning: 11}}, nil) {
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour})
			}
		},
	}}
	task := []llm.Part{{Text: "task"}}
	res, err := Run(t.Context(), first, cfg, task)
	if err == nil || saved.PriorUsage != res.Usage || saved.PriorBudgetOutput() != 13 || saved.CompletedTurns != 1 || len(saved.Messages) != 3 {
		t.Fatalf("unexpected failed request accounting: %+v %+v %v", res.Usage, saved, err)
	}
	saved.WrapUpCauses = []string{"soft_time", "soft_turn"}
	cfg.Resume = &saved
	second := &fakeStreamer{responses: [][]llm.Event{toolEvents("read_file", "{}"), textEvents("ok", "stop")}}
	res, err = Run(t.Context(), second, cfg, task)
	if err != nil || res.Usage.Output != 4 || res.Usage.Reasoning != 0 || saved.PriorBudgetOutput() != 15 ||
		!slices.Equal(saved.WrapUpCauses, []string{"soft_time", "soft_turn"}) {
		t.Fatalf("replay changed usage or hints: %+v %+v %v", res.Usage, saved, err)
	}
}

func TestCheckpointExplicitDisabledCounterAlreadyExemptsFailureStreaks(t *testing.T) {
	cp := TurnCheckpoint{Model: "m", CompletedTurns: 3, FormatRetries: 1, DisabledToolTurns: 1, BudgetOutputTokens: 20, WrapUpCauses: []string{"soft_time"},
		ToolCalls: map[string]int{"read_file": 2}, ToolFailureStreaks: map[string]int{"read_file": 1},
		Messages: []llm.Message{
			llm.TextMessage("user", "task"),
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "one", Name: "read_file"}}}},
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "one", IsError: true}}}},
			llm.TextMessage("assistant", "bad"), llm.TextMessage("user", "format"),
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "two", Name: "read_file"}}}},
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "two", IsError: true}}}},
		}}
	normal := cp.ForRetry(12, 0)
	if normal == nil || normal.CompletedTurns != 1 || normal.DisabledToolTurns != 1 || normal.ToolFailureStreaks["read_file"] != 1 ||
		normal.PriorBudgetOutput() != 20 || !slices.Equal(normal.WrapUpCauses, cp.WrapUpCauses) {
		t.Fatalf("lost counter: %+v", normal)
	}
	cp.StopReason = StopReasonDeadline
	expired := cp.ForRetry(12, 0)
	if expired == nil || expired.CompletedTurns != 1 || expired.DisabledToolTurns != 0 || len(expired.WrapUpCauses) != 0 ||
		expired.ToolFailureStreaks["read_file"] != 1 || expired.PriorBudgetOutput() != 20 {
		t.Fatalf("bad expired budget: %+v", expired)
	}
}

func TestCheckpointDeadlineFinalAnswerPreservesUsage(t *testing.T) {
	var saved TurnCheckpoint
	cfg := runCfg()
	cfg.RemainingTime = func() (time.Duration, time.Duration, bool) { return time.Second, time.Minute, true }
	cfg.OnCheckpoint = func(cp TurnCheckpoint) { saved = cp }
	final := textEvents("done", "stop")
	final[1].Usage = &llm.Usage{UncachedInput: 20, Reasoning: 23}
	client := &fakeStreamer{responses: [][]llm.Event{toolEvents("read_file", `{"path":"x"}`), final}}
	task := []llm.Part{{Text: "task"}}
	res, err := Run(t.Context(), client, cfg, task)
	if err != nil || res.Stats.StopReason != StopReasonDeadline || saved.PriorUsage != res.Usage || saved.PriorBudgetOutput() != 25 ||
		saved.CompletedTurns != 1 || len(saved.Messages) != 3 || len(saved.Messages[2].Parts) != 1 || saved.Messages[2].Parts[0].ToolResult == nil {
		t.Fatalf("deadline result: %+v, checkpoint: %+v err=%v", res.Stats, saved, err)
	}
	cfg.Resume, cfg.RemainingTime = &saved, nil
	retry := &fakeStreamer{responses: [][]llm.Event{textEvents("ok", "stop")}}
	next, err := Run(t.Context(), retry, cfg, task)
	if err != nil || next.Usage.Output != 2 || next.Usage.Reasoning != 0 || next.Stats.LimitReminderFired {
		t.Fatalf("resume rebilled history or inherited deadline: %+v %v", next, err)
	}
}
