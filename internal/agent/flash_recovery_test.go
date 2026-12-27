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
		{"medium", flashModel, "medium", "length", nil, true},
		{"high", flashModel, "high", "length", nil, true},
		{"unset", flashModel, "", "length", nil, true},
		{"explicit none", flashModel, "none", "length", nil, false},
		{"other model", "other", "low", "length", nil, false},
		{"unrelated API error", flashModel, "low", "", &llm.StreamError{Type: "api_error", Summary: "an empty reply"}, false},
		{"timeout", flashModel, "low", "", &llm.StreamError{Type: "timeout", Summary: reasoningCut}, false},
		{"bare stream drop", flashModel, "low", "", &llm.StreamClosedError{Truncated: true}, false},
		{"unspecified effort", flashModel, "", "", &llm.StreamError{Type: "api_error", Summary: reasoningCut}, true},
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

type stableFlashStreamer struct{ *fakeStreamer }

func (stableFlashStreamer) NeedsBoundedOutput(model string) bool {
	return (&llm.Client{}).NeedsBoundedOutput(model)
}

func (stableFlashStreamer) ToolChoiceNoneBreaksCache(model string) bool {
	return (&llm.Client{}).ToolChoiceNoneBreaksCache(model)
}

type effortAndBoundedStreamer struct{ *fakeStreamer }

func (effortAndBoundedStreamer) NeedsBoundedOutput(model string) bool {
	return (&llm.Client{}).NeedsBoundedOutput(model)
}

func (effortAndBoundedStreamer) EffortScopedCache(model string) bool {
	return model == flashModel
}

func TestFlashSlowReasoningTruncGetsCompactHintBeforeBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cut := &llm.StreamError{Type: "api_error", Summary: reasoningCut}
		st := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			// Attempt 0 (high, 90s): transient idle drop.
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				time.Sleep(90 * time.Second)
				yield(llm.Event{}, &llm.StreamIdleError{Idle: time.Minute})
			},
			// Attempt 1 (low, 90s -> failedTime=3m >= idle=2m): ReasoningOnlyTruncation arms flashRecovery.
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				time.Sleep(90 * time.Second)
				yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 25600, Reasoning: 25600}}, nil)
				yield(llm.Event{}, cut)
			},
			// Attempt 2: slow && drops>=2 MUST NOT abort before flashRecovery's 1 compact-hint replay.
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				for _, ev := range textEvents("recovered", "stop") {
					if !yield(ev, nil) {
						return
					}
				}
			},
		}}}
		cfg := RunConfig{Model: flashModel, Effort: "high", IdleTimeout: 2 * time.Minute, MaxTurns: 4}
		res, err := Run(t.Context(), st, cfg, []llm.Part{{Text: "review"}})
		if err != nil || res.Text != "recovered" || len(st.calls) != 3 {
			t.Fatalf("calls=%d text=%q err=%v", len(st.calls), res.Text, err)
		}
		if !strings.Contains(lastUserText(t, st.calls[2].req), "Output limit reached") {
			t.Fatalf("expected compact recovery hint on attempt 3, got %q", lastUserText(t, st.calls[2].req))
		}
	})
}

func TestFlashWrapUpAndFormatRetryKeepWireToolChoiceAndRefuseTools(t *testing.T) {
	// 1. Turn-1 cfg.ToolChoice=none (e.g. conservative-filter): wire stays empty, tool calls still refused client-side.
	t.Run("turn1 disabled keeps wire tool_choice empty", func(t *testing.T) {
		invoked := false
		tool := callbackTool{name: "noop", schema: `{"type":"object"}`, fn: func(context.Context, json.RawMessage) (string, error) {
			invoked = true
			return "bad", nil
		}}
		s := stableFlashStreamer{&fakeStreamer{responses: [][]llm.Event{
			toolEvents("noop", `{}`),
			textEvents(`{"ok":true}`, "stop"),
		}}}
		res, err := Run(t.Context(), s, RunConfig{
			Model: flashModel, Effort: "low", Tools: []Tool{tool}, ToolChoice: llm.ToolChoiceNone, MaxTurns: 4,
		}, []llm.Part{{Text: "filter"}})
		if err != nil || invoked || res.Text != `{"ok":true}` || len(s.requests) != 2 {
			t.Fatalf("invoked=%v reqs=%d text=%q err=%v", invoked, len(s.requests), res.Text, err)
		}
		for i, req := range s.requests {
			if req.ToolChoice != "" || len(req.Tools) != 1 {
				t.Fatalf("turn %d mutated wire ToolChoice=%q tools=%d", i+1, req.ToolChoice, len(req.Tools))
			}
		}
		results := toolResultsFromReq(s.requests[1])
		if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Content, "disabled") {
			t.Fatalf("expected client-side refusal result, got %+v", results)
		}
	})

	// 2. Limit reminder + format retry keep wire ToolChoice empty while enforcing client-side refusal.
	t.Run("wrapup and format retry preserve wire tool_choice", func(t *testing.T) {
		invoked := 0
		tool := callbackTool{name: "noop", schema: `{"type":"object"}`, fn: func(context.Context, json.RawMessage) (string, error) {
			invoked++
			return "ok", nil
		}}
		s := stableFlashStreamer{&fakeStreamer{responses: [][]llm.Event{
			toolEvents("noop", `{}`), // turn 1: turnsLeft=2 -> limit_reminder
			toolEvents("noop", `{}`), // turn 2: toolsDisabled -> refused client-side
			textEvents("bad-json", "stop"),
			textEvents(`{"ok":true}`, "stop"),
		}}}
		res, err := Run(t.Context(), s, RunConfig{
			Model: flashModel, Effort: "low", Tools: []Tool{tool}, MaxTurns: 3,
			Finish: acceptFlashJSON,
		}, []llm.Part{{Text: "review"}})
		if err == nil {
			t.Fatalf("expected ErrTurnLimit after 3 turns, got res=%+v", res)
		}
		if invoked != 1 || len(s.requests) != 3 {
			t.Fatalf("invoked=%d reqs=%d", invoked, len(s.requests))
		}
		for i, req := range s.requests {
			if req.ToolChoice != "" {
				t.Fatalf("turn %d sent ToolChoice=%q, want empty", i+1, req.ToolChoice)
			}
		}
	})

	// 3. Real *llm.Client implements ToolChoiceNoneBreaksCache for Flash.
	if !StableToolChoiceCache(&llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat}}, flashModel) {
		t.Fatal("expected StableToolChoiceCache=true for OpenAIChat Flash")
	}
	if StableToolChoiceCache(&llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat}}, "gpt-4o") {
		t.Fatal("expected StableToolChoiceCache=false for non-Flash")
	}
}

func TestRunConfigMaxInputTokensCapsFuseWithoutShrinkingFlashOutputLimit(t *testing.T) {
	tool := testTool{name: "read_file", schema: `{"type":"object"}`, out: strings.Repeat("x", 12000)}
	turn1 := toolEvents("read_file", `{}`)
	turn1[len(turn1)-2].Usage = &llm.Usage{UncachedInput: 2500, Output: 50}
	s := stableFlashStreamer{&fakeStreamer{responses: [][]llm.Event{turn1, textEvents("done", "stop")}}}
	cfg := RunConfig{
		Model:          flashModel,
		Effort:         "low",
		ContextWindow:  1 << 20, // 1M window -> full 25,600 MaxTokens
		MaxInputTokens: 4000,    // triggers safety fuse at 4000 without shrinking MaxTokens
		MaxTurns:       8,
		Tools:          []Tool{tool},
	}
	res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "survey"}})
	if err != nil || res.Stats.StopReason != StopReasonContextWindow || len(s.requests) != 2 {
		t.Fatalf("stats=%+v reqs=%d err=%v", res.Stats, len(s.requests), err)
	}
	if s.requests[0].MaxTokens != maxOutputTokenReserve {
		t.Fatalf("turn 1 MaxTokens=%d, want full %d", s.requests[0].MaxTokens, maxOutputTokenReserve)
	}
	if s.requests[1].ToolChoice != "" {
		t.Fatalf("expected stable wire ToolChoice on Flash wrap-up, got %q", s.requests[1].ToolChoice)
	}
	if cfg.PromptFits([]llm.Message{llm.TextMessage("user", strings.Repeat("x", 20000))}) {
		t.Fatal("PromptFits ignored MaxInputTokens")
	}
}

func TestRunConfigTurnOutputCapWaterFillsAndPreservesDedupReceipts(t *testing.T) {
	priorBody := makeBodyRead("pkg/a.go", 1, 25, 100)
	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "h1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/a.go","start_line":1,"end_line":25}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "h1", Content: priorBody}}}},
	}
	bigB := strings.Repeat("b", 2400)
	bigC := strings.Repeat("c", 2400)
	cfg := RunConfig{
		ToolOutputCap: 8192,
		TurnOutputCap: 2000,
		Tools: []Tool{
			funcTool{name: "read_file", fn: func(_ context.Context, raw json.RawMessage) (string, error) {
				if strings.Contains(string(raw), "pkg/a.go") {
					return priorBody, nil
				}
				if strings.Contains(string(raw), "pkg/b.go") {
					return bigB, nil
				}
				return bigC, nil
			}},
		},
	}
	results := executeCalls(t.Context(), cfg, history, []*llm.ToolUse{
		{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/a.go","start_line":1,"end_line":25}`)},
		{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/b.go"}`)},
		{ID: "c3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/c.go"}`)},
	})
	if !IsDedupReceipt(results[0].ToolResult.Content) {
		t.Fatalf("expected dedup receipt preserved, got %q", results[0].ToolResult.Content)
	}
	total := len(results[0].ToolResult.Content) + len(results[1].ToolResult.Content) + len(results[2].ToolResult.Content)
	if total > cfg.TurnOutputCap {
		t.Fatalf("turn output %d exceeded TurnOutputCap %d", total, cfg.TurnOutputCap)
	}
	if len(results[1].ToolResult.Content) < 800 || len(results[2].ToolResult.Content) < 800 {
		t.Fatalf("unfair water-fill split: b=%d c=%d", len(results[1].ToolResult.Content), len(results[2].ToolResult.Content))
	}
}

func TestOnFirstResponseNotReleasedOnStreamRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fired := 0
		firedBeforeSecond := false
		st := &scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 503})
			},
			func(_ int, _ llm.Request, yield func(llm.Event, error) bool) {
				firedBeforeSecond = fired > 0
				for _, ev := range textEvents("ok", "stop") {
					if !yield(ev, nil) {
						return
					}
				}
			},
		}}
		cfg := RunConfig{
			Model:           "m",
			OnFirstResponse: func() { fired++ },
		}
		res, err := Run(t.Context(), st, cfg, []llm.Part{{Text: "task"}})
		if err != nil || res.Text != "ok" || fired != 1 || firedBeforeSecond {
			t.Fatalf("fired=%d firedBeforeSecond=%v err=%v", fired, firedBeforeSecond, err)
		}
	})
}

func TestEffortScopedContextFusePreservesEffortWithBoundedOutput(t *testing.T) {
	turn := toolEvents("noop", `{}`)
	turn[len(turn)-2].Usage = &llm.Usage{UncachedInput: 30000, Output: 2}
	s := effortAndBoundedStreamer{&fakeStreamer{responses: [][]llm.Event{turn, textEvents("done", "stop")}}}
	cfg := RunConfig{
		Model: flashModel, Effort: "high", Tools: []Tool{dummyTool{}}, MaxTurns: 8, ContextWindow: 32000,
	}
	res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "task"}})
	if err != nil || res.Stats.StopReason != StopReasonContextWindow || len(s.requests) != 2 {
		t.Fatalf("stats=%+v reqs=%d err=%v", res.Stats, len(s.requests), err)
	}
	if s.requests[1].Effort != "high" {
		t.Fatalf("effort-scoped bounded route mutated effort to %q on context fuse", s.requests[1].Effort)
	}
}

func TestTurnOutputCapRestoresIntraTurnReceiptsAndEnforcesCap(t *testing.T) {
	bodyFull := makeBodyRead("pkg/x.go", 1, 60, 100)
	bodySub := makeBodyRead("pkg/x.go", 10, 50, 100)
	bodyPart := makeBodyRead("pkg/x.go", 20, 75, 100)
	batchBody := "=== [1/2] ===\n" + bodySub + "=== [2/2] ===\n" + makeBodyRead("pkg/y.go", 1, 10, 10)

	cfg := RunConfig{
		ToolOutputCap: 8192,
		TurnOutputCap: 2200,
		Tools: []Tool{
			funcTool{name: "read_file", fn: func(_ context.Context, raw json.RawMessage) (string, error) {
				switch {
				case strings.Contains(string(raw), `"start_line":10`):
					return bodySub, nil
				case strings.Contains(string(raw), `"start_line":20`):
					return bodyPart, nil
				default:
					return bodyFull, nil
				}
			}},
			stubTool{name: "read_files", out: batchBody},
		},
	}

	// Whole-read and inline-partial intra-turn receipts pointing to call 0 (compacted by TurnOutputCap)
	// must be restored cleanly and still bounded within TurnOutputCap.
	results := executeCalls(t.Context(), cfg, nil, []*llm.ToolUse{
		{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":1,"end_line":60}`)},
		{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":10,"end_line":50}`)},
		{ID: "c3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":20,"end_line":75}`)},
	})
	total := 0
	for i, r := range results {
		c := r.ToolResult.Content
		total += len(c)
		if strings.Contains(c, dedupReceiptPrefix) {
			t.Fatalf("call %d retained dangling intra-turn dedup receipt after sibling compaction:\n%s", i, c)
		}
	}
	if total > cfg.TurnOutputCap {
		t.Fatalf("restored intra-turn receipts bypassed TurnOutputCap: %d > %d", total, cfg.TurnOutputCap)
	}

	// Batch read_files intra-turn section receipt pointing to compacted call 0 must also be restored & bounded.
	batchResults := executeCalls(t.Context(), cfg, nil, []*llm.ToolUse{
		{ID: "b1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":1,"end_line":60}`)},
		{ID: "b2", Name: "read_files", Args: json.RawMessage(`{"files":[{"path":"pkg/x.go","start_line":10,"end_line":50},{"path":"pkg/y.go"}]}`)},
	})
	batchTotal := len(batchResults[0].ToolResult.Content) + len(batchResults[1].ToolResult.Content)
	if strings.Contains(batchResults[1].ToolResult.Content, dedupReceiptPrefix) {
		t.Fatalf("batch retained dangling intra-turn receipt:\n%s", batchResults[1].ToolResult.Content)
	}
	if batchTotal > cfg.TurnOutputCap {
		t.Fatalf("restored batch result bypassed TurnOutputCap: %d > %d", batchTotal, cfg.TurnOutputCap)
	}
}

func TestOnToolResultsSeesPostCompactionAndSkipsDisabledTurns(t *testing.T) {
	store := &OutputStore{Dir: t.TempDir()}
	defer store.Close()
	big := makeBodyRead("pkg/big.go", 1, 80, 80) // > 2500 bytes -> compacted under ToolOutputCap=1024
	var observed [][]string
	s := &fakeStreamer{responses: [][]llm.Event{
		toolEvents("read_file", `{"path":"pkg/big.go"}`),
		toolEvents("read_file", `{"path":"pkg/big.go"}`), // turn 2 has turnsLeft=1 -> limit_reminder disabled on turn 2? MaxTurns=3 -> turn 1 triggers limit_reminder -> turn 2 is toolsDisabled
		textEvents("done", "stop"),
	}}
	cfg := RunConfig{
		Model:         "m",
		MaxTurns:      3,
		ToolOutputCap: 1024,
		Tools:         []Tool{stubTool{name: "read_file", out: big}, store},
		OnToolResults: func(_ []llm.Message, _ []*llm.ToolUse, results []llm.Part) {
			var contents []string
			for _, p := range results {
				if p.ToolResult != nil {
					contents = append(contents, p.ToolResult.Content)
				}
			}
			observed = append(observed, contents)
		},
	}
	res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "task"}})
	if err != nil || res.Text != "done" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(observed) != 1 || len(observed[0]) != 1 {
		t.Fatalf("expected OnToolResults once (skipping disabled turn), got %d calls", len(observed))
	}
	if !strings.HasSuffix(observed[0][0], compactedSuffix) || len(observed[0][0]) > 1024 {
		t.Fatalf("OnToolResults did not see post-compaction content (len=%d)", len(observed[0][0]))
	}
}
