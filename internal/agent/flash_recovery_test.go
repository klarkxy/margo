package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type scriptedFlash struct{ *scriptedDropStreamer }

func (scriptedFlash) NeedsBoundedOutput(model string) bool {
	return (&llm.Client{}).NeedsBoundedOutput(model)
}

func TestFlashRecoveryRequiresExplicitExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort, stop string
		want                      bool
	}{
		{"low final length", flashModel, "low", "length", true},
		{"low final max tokens", flashModel, "low", "max_tokens", true},
		{"ordinary empty", flashModel, "low", "stop", false},
		{"incomplete", flashModel, "low", "incomplete", false},
		{"medium", flashModel, "medium", "length", true},
		{"high", flashModel, "high", "length", true},
		{"unset", flashModel, "", "length", true},
		{"explicit none", flashModel, "none", "length", false},
		{"other model", "other", "low", "length", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := flashStreamer{&fakeStreamer{responses: [][]llm.Event{textEvents("", tc.stop), textEvents("ok", "stop")}}}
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
				case 0:
					for _, ev := range toolEvents("noop", "{}") {
						if !yield(ev, nil) {
							return
						}
					}
				case 1:
					yield(llm.Event{}, &llm.StreamClosedError{Truncated: true})
				case 2:
					yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 7, Reasoning: 7}}, nil)
					yield(llm.Event{Kind: llm.EventDone, StopReason: "length"}, nil)
				case 3:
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
		if err != nil || len(st.calls) != 4 || res.Stats.ToolCalls["noop"] != 1 || res.Stats.Turns != 3 || res.Stats.FormatRetries != 1 || res.Usage.Output != 11 || !saved.FlashRecoveryUsed || saved.PriorBudgetOutput() != 9 {
			t.Fatalf("calls=%d stats=%+v usage=%+v checkpoint=%+v err=%v", len(st.calls), res.Stats, res.Usage, saved.PriorUsage, err)
		}
		first, low, replay := st.calls[1].req, st.calls[2].req, st.calls[3].req
		if first.Effort != "medium" || low.Effort != "low" || replay.Effort != "low" || !reflect.DeepEqual(first.Messages, low.Messages) ||
			!reflect.DeepEqual(first.Messages, replay.Messages[:3]) || !reflect.DeepEqual(replay.Tools, first.Tools) ||
			replay.SessionID != first.SessionID || replay.MaxTokens != first.MaxTokens || replay.System != first.System {
			t.Fatal("changed cached context, tool pairing or budget")
		}
		for i, c := range st.calls {
			if strings.Contains(lastUserText(t, c.req), "Output limit reached") != (i == 3) {
				t.Fatalf("wrong recovery attempt %d", i)
			}
		}
		if !strings.Contains(lastUserText(t, replay), "complete JSON") || len(saved.Messages) != 3 || !reflect.DeepEqual(saved.CacheMarks, [][2]int{{0, 0}, {0, 1}}) {
			t.Fatal("invalid recovery or checkpoint")
		}
		cfg.Resume = &saved
		next := flashStreamer{&fakeStreamer{responses: [][]llm.Event{textEvents("", "length"), textEvents(`{"ok":true}`, "stop")}}}
		got, err := Run(t.Context(), next, cfg, initial)
		if err != nil || got.Usage.Output != 4 || len(next.requests) != 2 || strings.Contains(lastUserText(t, next.requests[1]), "Output limit reached") {
			t.Fatal("resume granted another recovery or recharged prior usage")
		}
	})
}

func TestFlashCheckpointRemembersLengthRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour}
		first := flashStreamer{&fakeStreamer{responses: [][]llm.Event{textEvents("", "length"), nil}, errs: []error{nil, stop}}}
		var cp TurnCheckpoint
		cfg := RunConfig{Model: flashModel, Effort: "low", MaxTurns: 8, OnCheckpoint: func(next TurnCheckpoint) { cp = next }}
		initial := []llm.Part{{Kind: llm.PartText, Text: "review", Cache: true}}
		res, err := Run(t.Context(), first, cfg, initial)
		if !errors.Is(err, stop) || len(first.requests) != 2 || !strings.Contains(lastUserText(t, first.requests[1]), "Output limit reached") ||
			res.Usage.Total() != 12 || cp.CompletedTurns != 0 || !cp.FlashRecoveryUsed || !cp.ValidFor(flashModel, 0) || !reflect.DeepEqual(cp.Messages, first.requests[0].Messages) {
			t.Fatalf("interrupted recovery: calls=%d cp=%+v err=%v", len(first.requests), cp, err)
		}
		data, err := json.Marshal(cp)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &cfg.Resume); err != nil {
			t.Fatal(err)
		}
		next := flashStreamer{&fakeStreamer{responses: [][]llm.Event{textEvents("", "length"), textEvents("ok", "stop")}}}
		res, err = Run(t.Context(), next, cfg, initial)
		if err != nil || res.Text != "ok" || len(next.requests) != 2 || res.Stats.Turns != 2 || res.Usage.Total() != 24 {
			t.Fatalf("resume: calls=%d stats=%+v err=%v", len(next.requests), res.Stats, err)
		}
		if !reflect.DeepEqual(next.requests[0].Messages, first.requests[0].Messages) || strings.Contains(lastUserText(t, next.requests[1]), "Output limit reached") {
			t.Fatal("spent recovery prompt was replayed or granted again")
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

func (stableFlashStreamer) AdaptiveToolChoiceCache(model string) bool {
	return (&llm.Client{}).AdaptiveToolChoiceCache(model)
}

type anthropicStableChoiceStreamer struct{ *fakeStreamer }

func (anthropicStableChoiceStreamer) ToolChoiceNoneBreaksCache(model string) bool {
	return (&llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolAnthropic}}).ToolChoiceNoneBreaksCache(model)
}

func TestAdaptiveAndStrictStableToolChoicePolicy(t *testing.T) {
	// 1. Public caller contract: explicit ToolChoice=none without PreferStableToolChoice preserves wire ToolChoice=none.
	t.Run("public explicit ToolChoiceNone contract preserved", func(t *testing.T) {
		tool := dummyTool{}
		s := stableFlashStreamer{&fakeStreamer{responses: [][]llm.Event{
			textEvents(`{"ok":true}`, "stop"),
		}}}
		res, err := Run(t.Context(), s, RunConfig{
			Model: "vendor/model-a", Tools: []Tool{tool}, ToolChoice: llm.ToolChoiceNone, MaxTurns: 4,
		}, []llm.Part{{Text: "task"}})
		if err != nil || res.Text != `{"ok":true}` || len(s.requests) != 1 {
			t.Fatalf("reqs=%d text=%q err=%v", len(s.requests), res.Text, err)
		}
		if s.requests[0].ToolChoice != llm.ToolChoiceNone {
			t.Fatalf("explicit caller ToolChoiceNone mutated to %q", s.requests[0].ToolChoice)
		}
	})

	// 2. Internal opt-in (PreferStableToolChoice, e.g. conservative-filter):
	// Turn 1 keeps wire tool_choice empty and refuses prohibited tool call client-side;
	// Turn 2 escalates wire tool_choice to "none" because disabledToolTurns > 0.
	t.Run("opt-in PreferStableToolChoice keeps turn 1 stable then escalates after prohibited tool call", func(t *testing.T) {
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
			Model: flashModel, Effort: "low", Tools: []Tool{tool},
			ToolChoice: llm.ToolChoiceNone, PreferStableToolChoice: true, MaxTurns: 3,
		}, []llm.Part{{Text: "filter"}})
		if err != nil || invoked || res.Text != `{"ok":true}` || len(s.requests) != 2 {
			t.Fatalf("invoked=%v reqs=%d text=%q err=%v", invoked, len(s.requests), res.Text, err)
		}
		if s.requests[0].ToolChoice != "" || len(s.requests[0].Tools) != 1 {
			t.Fatalf("turn 1 should keep wire ToolChoice empty, got %q tools=%d", s.requests[0].ToolChoice, len(s.requests[0].Tools))
		}
		if s.requests[1].ToolChoice != llm.ToolChoiceNone || len(s.requests[1].Tools) != 1 {
			t.Fatalf("turn 2 should escalate wire ToolChoice to none after prohibited tool call, got %q tools=%d", s.requests[1].ToolChoice, len(s.requests[1].Tools))
		}
		results := toolResultsFromReq(s.requests[1])
		if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Content, "disabled") {
			t.Fatalf("expected client-side refusal result, got %+v", results)
		}
	})

	// 3. Internally disabled turns (wrap-up + format retry):
	// 1st disabled turn keeps wire ToolChoice empty when recovery turn remains,
	// then escalates to "none" on prohibited tool call or on the absolute final turn.
	t.Run("internally disabled turns keep first turn stable and escalate on refusal or final turn", func(t *testing.T) {
		invoked := 0
		tool := callbackTool{name: "noop", schema: `{"type":"object"}`, fn: func(context.Context, json.RawMessage) (string, error) {
			invoked++
			return "ok", nil
		}}
		s := stableFlashStreamer{&fakeStreamer{responses: [][]llm.Event{
			toolEvents("noop", `{}`),          // turn 1 (of 3): turnsNear -> injects limit_reminder
			textEvents("bad-json", "stop"),    // turn 2 (of 3): 1st disabled turn, recovery turn 3 remains -> wire ToolChoice=""
			textEvents(`{"ok":true}`, "stop"), // turn 3 (of 3): absolute final turn -> escalates wire ToolChoice="none"
		}}}
		res, err := Run(t.Context(), s, RunConfig{
			Model: "vendor/model-a", Effort: "low", Tools: []Tool{tool}, MaxTurns: 3,
			Finish: acceptFlashJSON,
		}, []llm.Part{{Text: "review"}})
		if err != nil || invoked != 1 || len(s.requests) != 3 || res.Text != `{"ok":true}` {
			t.Fatalf("invoked=%d reqs=%d res=%+v err=%v", invoked, len(s.requests), res, err)
		}
		if s.requests[0].ToolChoice != "" {
			t.Fatalf("turn 1 ToolChoice = %q, want empty", s.requests[0].ToolChoice)
		}
		if s.requests[1].ToolChoice != "" {
			t.Fatalf("turn 2 (1st disabled turn with recovery turn remaining) ToolChoice = %q, want empty", s.requests[1].ToolChoice)
		}
		if s.requests[2].ToolChoice != llm.ToolChoiceNone {
			t.Fatalf("turn 3 (absolute final turn) ToolChoice = %q, want %q", s.requests[2].ToolChoice, llm.ToolChoiceNone)
		}
	})

	// 4. Proven stable-choice protocol (Anthropic) never escalates to wire ToolChoice="none".
	t.Run("anthropic preserves strict stable wire tool_choice across refusals and final turn", func(t *testing.T) {
		invoked := false
		tool := callbackTool{name: "noop", schema: `{"type":"object"}`, fn: func(context.Context, json.RawMessage) (string, error) {
			invoked = true
			return "bad", nil
		}}
		s := anthropicStableChoiceStreamer{&fakeStreamer{responses: [][]llm.Event{
			toolEvents("noop", `{}`),
			toolEvents("noop", `{}`),
			textEvents(`{"ok":true}`, "stop"),
		}}}
		res, err := Run(t.Context(), s, RunConfig{
			Model: "claude-sonnet-4-5", Effort: "high", Tools: []Tool{tool}, ToolChoice: llm.ToolChoiceNone, MaxTurns: 3,
		}, []llm.Part{{Text: "filter"}})
		if err != nil || invoked || len(s.requests) != 3 || res.Text != `{"ok":true}` {
			t.Fatalf("invoked=%v reqs=%d err=%v", invoked, len(s.requests), err)
		}
		for i, req := range s.requests {
			if req.ToolChoice != "" {
				t.Fatalf("anthropic turn %d sent ToolChoice=%q, want empty", i+1, req.ToolChoice)
			}
		}
	})

	// 5. Real *llm.Client capabilities across protocols.
	if !StableToolChoiceCache(&llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolAnthropic}}, "claude-sonnet-4-5") {
		t.Fatal("expected StableToolChoiceCache=true for Anthropic")
	}
	for _, proto := range []string{llm.ProtocolOpenAIChat, llm.ProtocolOpenAIResponses} {
		c := &llm.Client{Provider: llm.Provider{Protocol: proto}}
		if StableToolChoiceCache(c, flashModel) {
			t.Fatalf("expected StableToolChoiceCache=false for %s", proto)
		}
		if !AdaptiveToolChoiceCache(c, "vendor/model-a") || !AdaptiveToolChoiceCache(c, flashModel) {
			t.Fatalf("expected AdaptiveToolChoiceCache=true across models for %s", proto)
		}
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
