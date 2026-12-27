package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

const reasoningCut = "an empty reply - cut at its length, the whole output spent on reasoning"

type scriptedFlash struct{ *scriptedDropStreamer }

func (scriptedFlash) NeedsBoundedOutput(model string) bool {
	return (&llm.Client{}).NeedsBoundedOutput(model)
}

func TestFlashRecoveryRequiresExplicitExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort, stop string
		streamErr                 error
		want                      bool
	}{
		{"low final length", flashModel, "low", "length", nil, true},
		{"low final max tokens", flashModel, "low", "max_tokens", nil, true},
		{"ordinary empty", flashModel, "low", "stop", nil, false},
		{"incomplete", flashModel, "low", "incomplete", nil, false},
		{"medium", flashModel, "medium", "length", nil, false},
		{"high", flashModel, "high", "length", nil, false},
		{"unset", flashModel, "", "length", nil, false},
		{"explicit none", flashModel, "none", "length", nil, false},
		{"other model", "other", "low", "length", nil, false},
		{"unrelated API error", flashModel, "low", "", &llm.StreamError{Type: "api_error", Summary: "an empty reply"}, false},
		{"timeout", flashModel, "low", "", &llm.StreamError{Type: "timeout", Summary: reasoningCut}, false},
		{"bare stream drop", flashModel, "low", "", &llm.StreamClosedError{Truncated: true}, false},
		{"unspecified effort", flashModel, "", "", &llm.StreamError{Type: "api_error", Summary: reasoningCut}, false},
		{"different route", "other", "low", "", &llm.StreamError{Type: "api_error", Summary: reasoningCut}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := flashStreamer{&fakeStreamer{responses: [][]llm.Event{textEvents("", tc.stop), textEvents("ok", "stop")}, errs: []error{tc.streamErr}}}
				cfg := RunConfig{Model: tc.model, Effort: tc.effort, MaxTurns: 3, ToolChoice: llm.ToolChoiceNone}
				res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "review"}})
				if err != nil || res.Text != "ok" || len(s.requests) != 2 || s.requests[0].Effort != tc.effort || s.requests[1].ToolChoice != llm.ToolChoiceNone {
					t.Fatalf("requests=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
				}
				if strings.Contains(lastUserText(t, s.requests[1]), "Output limit reached") != tc.want {
					t.Fatal("unexpected recovery policy")
				}
			})
		})
	}
}

func TestFlashRecoveryAfterStepDownPreservesToolHistoryAndReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := scriptedFlash{&scriptedDropStreamer{}}
		st.handlers = []func(int, llm.Request, func(llm.Event, error) bool){
			func(n int, req llm.Request, yield func(llm.Event, error) bool) {
				switch n {
				case 0, 3:
					for _, ev := range toolEvents("noop", "{}") {
						if !yield(ev, nil) {
							return
						}
					}
				case 1:
					yield(llm.Event{}, &llm.StreamClosedError{Truncated: true})
				case 2, 4:
					yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 7, Reasoning: 7}}, nil)
					yield(llm.Event{}, &llm.StreamError{Type: "api_error", Summary: reasoningCut})
				case 5:
					for _, ev := range textEvents(`{"ok":true}`, "stop") {
						if !yield(ev, nil) {
							return
						}
					}
				}
			},
		}
		var saved TurnCheckpoint
		cfg := RunConfig{Model: flashModel, Effort: "medium", System: "system", Tools: []Tool{dummyTool{}}, SessionID: "session", MaxTurns: 8,
			OnCheckpoint: func(cp TurnCheckpoint) { saved = cp },
			Finish: func(text string) (json.RawMessage, error) {
				if text != `{"ok":true}` {
					t.Fatal("unexpected final answer")
				}
				return json.RawMessage(text), nil
			}}
		initial := []llm.Part{{Text: "repo", Cache: true}, {Text: "change", Cache: true}, {Text: "task"}}
		res, err := Run(t.Context(), st, cfg, initial)
		if err != nil || len(st.calls) != 6 || res.Stats.ToolCalls["noop"] != 2 || res.Stats.Turns != 3 || res.Stats.FormatRetries != 0 || res.Usage.Output != 20 || !saved.FlashRecoveryUsed || saved.PriorBudgetOutput() != 11 {
			t.Fatalf("calls=%d stats=%+v usage=%+v checkpoint=%+v err=%v", len(st.calls), res.Stats, res.Usage, saved.PriorUsage, err)
		}
		first, low, replay := st.calls[1].req, st.calls[2].req, st.calls[3].req
		if first.Effort != "medium" || low.Effort != "low" || !reflect.DeepEqual(first.Messages, low.Messages) ||
			!reflect.DeepEqual(first.Messages[:2], replay.Messages[:2]) || len(first.Messages[2].Parts) != 1 || len(replay.Messages[2].Parts) != 2 ||
			!reflect.DeepEqual(first.Messages[2].Parts[0], replay.Messages[2].Parts[0]) || !reflect.DeepEqual(replay.Tools, first.Tools) ||
			replay.SessionID != first.SessionID || replay.ToolChoice != first.ToolChoice || replay.MaxTokens != first.MaxTokens || replay.System != first.System {
			t.Fatal("changed cached context, tool pairing or budget")
		}
		for i, c := range st.calls {
			if strings.Contains(lastUserText(t, c.req), "Output limit reached") != (i == 3) {
				t.Fatalf("wrong recovery attempt %d", i)
			}
		}
		if !strings.Contains(lastUserText(t, replay), "complete JSON") || len(saved.Messages) != 5 || !reflect.DeepEqual(saved.CacheMarks, [][2]int{{0, 0}, {0, 1}}) {
			t.Fatal("invalid recovery or checkpoint")
		}
		cfg.Resume = &saved
		next := flashStreamer{&fakeStreamer{responses: [][]llm.Event{nil, textEvents(`{"ok":true}`, "stop")}, errs: []error{&llm.StreamError{Type: "api_error", Summary: reasoningCut}}}}
		got, err := Run(t.Context(), next, cfg, initial)
		if err != nil || got.Usage.Output != 2 || len(next.requests) != 2 || !reflect.DeepEqual(next.requests[0].Messages, next.requests[1].Messages) {
			t.Fatal("resume granted another recovery or recharged prior usage")
		}
	})
}

func TestFlashRecoveryHonorsBreakerAndCancellation(t *testing.T) {
	for _, limit := range []int{1, 2, 3} {
		synctest.Test(t, func(t *testing.T) {
			cause := &llm.StreamError{Type: "api_error", Summary: reasoningCut}
			st := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
				func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
					yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 25600, Reasoning: 25600}}, nil)
					yield(llm.Event{}, cause)
				},
			}}}
			var failed llm.Usage
			cfg := RunConfig{Model: flashModel, Effort: "low", MaxConsecutiveStreamDrops: limit, OnLiveEvent: func(ev LiveEvent) {
				if ev.Kind == LiveEventFailedUsage {
					failed.Add(*ev.Usage)
				}
			}}
			res, err := Run(t.Context(), st, cfg, []llm.Part{{Text: "task"}})
			var breaker *llm.StreamBreakerError
			if !errors.As(err, &breaker) || !errors.Is(err, cause) || breaker.Drops != limit || llm.IsTransientError(err) ||
				len(st.calls) != limit || res.Stats.StreamDrops != limit || res.Usage != failed || failed.Output != limit*25600 || len(res.Messages) != 1 || res.Text != "" {
				t.Fatalf("calls=%d failed=%+v stats=%+v err=%v", len(st.calls), failed, res.Stats, err)
			}
			for i, c := range st.calls {
				if strings.Contains(lastUserText(t, c.req), "Output limit reached") != (i == 1) {
					t.Fatalf("unexpected recovery on attempt %d", i)
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := flashStreamer{&fakeStreamer{responses: [][]llm.Event{nil, textEvents("late", "stop")}, errs: []error{&llm.StreamError{Type: "api_error", Summary: reasoningCut}}}}
	res, err := Run(ctx, s, RunConfig{Model: flashModel, Effort: "low", OnLiveEvent: func(ev LiveEvent) {
		if ev.Kind == LiveEventTurnRetry {
			cancel()
		}
	}}, []llm.Part{{Text: "task"}})
	if !errors.Is(err, context.Canceled) || len(s.requests) != 1 || res.Text != "" {
		t.Fatalf("replayed after cancellation: %v", err)
	}
}

func TestFlashIgnoresContradictoryEmptyReply(t *testing.T) {
	for _, ev := range []llm.Event{
		{Kind: llm.EventTextDelta, Text: "visible answer"},
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "id", Name: "noop"}},
	} {
		synctest.Test(t, func(t *testing.T) {
			st := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
				func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
					yield(ev, nil)
					yield(llm.Event{}, &llm.StreamError{Type: "api_error", Summary: reasoningCut})
				},
				func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
					for _, part := range textEvents("ok", "stop") {
						if !yield(part, nil) {
							return
						}
					}
				},
			}}}
			res, err := Run(t.Context(), st, RunConfig{Model: flashModel, Effort: "low", Tools: []Tool{dummyTool{}}}, []llm.Part{{Text: "task"}})
			if err != nil || len(st.calls) != 2 || res.Text != "ok" || len(res.Stats.ToolCalls) != 0 ||
				!reflect.DeepEqual(st.calls[0].req.Messages, st.calls[1].req.Messages) {
				t.Fatalf("misclassified partial response: kind=%d err=%v", ev.Kind, err)
			}
		})
	}
}

type deadlineFlash struct {
	flashStreamer
	deadlines []time.Time
}

func (s *deadlineFlash) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	d, _ := ctx.Deadline()
	s.deadlines = append(s.deadlines, d)
	return s.flashStreamer.Stream(ctx, req)
}

func TestFlashRecoverySharesTurnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		parent, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
		defer cancel()
		s := &deadlineFlash{flashStreamer: flashStreamer{&fakeStreamer{
			responses: [][]llm.Event{nil, textEvents("too late", "stop")},
			errs:      []error{&llm.StreamError{Type: "api_error", Summary: reasoningCut}},
			delays:    []time.Duration{time.Minute, 15 * time.Minute},
		}}}
		res, err := Run(parent, s, RunConfig{Model: flashModel, Effort: "low"}, []llm.Part{{Text: "task"}})
		if err == nil || res.Text != "" || len(s.deadlines) != 2 || !s.deadlines[0].Equal(s.deadlines[1]) ||
			!time.Now().Equal(s.deadlines[0]) || !strings.Contains(lastUserText(t, s.requests[1]), "Output limit reached") {
			t.Fatalf("recovery changed deadline: deadlines=%v elapsed=%v err=%v", s.deadlines, time.Since(start), err)
		}
		if parent.Err() != nil {
			if !errors.Is(err, context.DeadlineExceeded) || llm.IsFailoverEligibleError(err) {
				t.Fatalf("lost parent deadline: %v", err)
			}
		} else if !llm.IsFailoverEligibleError(err) {
			t.Fatalf("lost provider timeout: %v", err)
		}
	})
}

func TestFlashCheckpointRemembersUnbilledRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cut := &llm.StreamError{Type: "api_error", Summary: reasoningCut}
		stop := &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour}
		first := flashStreamer{&fakeStreamer{responses: [][]llm.Event{nil, nil}, errs: []error{cut, stop}}}
		var cp TurnCheckpoint
		cfg := RunConfig{Model: flashModel, Effort: "low", MaxTurns: 8, OnCheckpoint: func(next TurnCheckpoint) { cp = next }}
		initial := []llm.Part{{Kind: llm.PartText, Text: "review", Cache: true}}
		res, err := Run(t.Context(), first, cfg, initial)
		if !errors.Is(err, stop) || len(first.requests) != 2 || !strings.Contains(lastUserText(t, first.requests[1]), "Output limit reached") ||
			res.Usage != (llm.Usage{}) || cp.CompletedTurns != 0 || !cp.FlashRecoveryUsed || !cp.ValidFor(flashModel, 0) || !reflect.DeepEqual(cp.Messages, first.requests[0].Messages) {
			t.Fatalf("interrupted recovery: calls=%d cp=%+v err=%v", len(first.requests), cp, err)
		}
		data, err := json.Marshal(cp)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &cfg.Resume); err != nil {
			t.Fatal(err)
		}
		next := flashStreamer{&fakeStreamer{responses: [][]llm.Event{nil, textEvents("ok", "stop")}, errs: []error{cut}}}
		res, err = Run(t.Context(), next, cfg, initial)
		if err != nil || res.Text != "ok" || len(next.requests) != 2 || res.Stats.Turns != 1 || res.Usage.Total() != 12 {
			t.Fatalf("resume: calls=%d stats=%+v err=%v", len(next.requests), res.Stats, err)
		}
		for _, req := range next.requests {
			if !reflect.DeepEqual(req.Messages, first.requests[0].Messages) {
				t.Fatal("spent recovery prompt was replayed or granted again")
			}
		}
	})
}

func TestFlashLegacyCorrectionKeepsChargesButDropsRepairPrompt(t *testing.T) {
	task := llm.TextMessage("user", "review")
	legacy := TurnCheckpoint{
		Model: flashModel, CompletedTurns: 1, FormatRetries: 1, FlashRecoveryUsed: true, RepairPromptTokens: 31999,
		PriorUsage: llm.Usage{UncachedInput: 38, Output: 4},
		Messages:   []llm.Message{task, llm.TextMessage("assistant", "stale answer"), llm.TextMessage("user", "stale correction")},
	}
	clean := legacy.ForRetry(8, 100)
	if clean == nil || clean.RepairPromptTokens != 0 || clean.FormatRetries != 0 || clean.CompletedTurns != 0 || !clean.FlashRecoveryUsed ||
		clean.PriorUsage != legacy.PriorUsage || !reflect.DeepEqual(clean.Messages, legacy.Messages[:1]) || legacy.RepairPromptTokens != 31999 {
		t.Fatalf("invalid recovery from legacy correction: %+v", clean)
	}
	// A stale prompt estimate can also occur on an otherwise clean task.
	orphan := *clean
	orphan.RepairPromptTokens = 31999
	if next := orphan.ForRetry(8, 100); next == nil || next.RepairPromptTokens != 0 || !next.FlashRecoveryUsed {
		t.Fatal("stale estimate survived without its repair")
	}

	s := flashStreamer{&fakeStreamer{responses: [][]llm.Event{textEvents("cut", "length"), textEvents("ok", "stop")}}}
	cfg := RunConfig{Model: flashModel, Effort: "low", MaxTurns: 8, MaxTokens: 100, ContextWindow: 32000, Resume: &legacy}
	res, err := Run(t.Context(), s, cfg, task.Parts)
	if err != nil || res.Text != "ok" || len(s.requests) != 2 || res.Stats.FormatRetries != 1 || res.Usage.Total() != 24 {
		t.Fatalf("resume: calls=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
	}
	if s.requests[0].MaxTokens != 58 || s.requests[1].MaxTokens != 46 || !reflect.DeepEqual(s.requests[0].Messages, legacy.Messages[:1]) ||
		strings.Contains(lastUserText(t, s.requests[1]), "Output limit reached") {
		t.Fatal("legacy correction reset the billed balance, reissued recovery, or leaked a stale prompt")
	}
}
