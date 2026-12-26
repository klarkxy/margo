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
