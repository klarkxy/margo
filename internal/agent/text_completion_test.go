package agent

import (
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

type anthropicRetryStream struct{ *fakeStreamer }

func (anthropicRetryStream) EffectiveMaxTokens(model, effort string, limit int) int {
	client := llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolAnthropic}}
	return client.EffectiveMaxTokens(model, effort, limit)
}

func TestTextCompletionReservesExplicitOutputLimit(t *testing.T) {
	secret.UseMemoryForTest(t)
	cfg := RunConfig{Model: "fake", MaxTurns: 2, ContextWindow: 32000, Effort: "high"}
	req := llm.Request{Model: cfg.Model, Effort: cfg.Effort}
	next := []llm.Message{llm.TextMessage("assistant", "cut"), llm.TextMessage("user", "Finish.")}
	const room = 512
	input := cfg.ContextWindow - retryWindowMargin - EstimateMessagesTokens(next) - room
	check := func(client Streamer, want StopReason, wantCap int) {
		t.Helper()
		if gotCap, got := prepareTextCompletion(client, &cfg, 1, 0, input, req, next); got != want || gotCap != wantCap || cfg.Effort != req.Effort {
			t.Errorf("cap %d stop reason %q, effort %q, want %d %q and %q", gotCap, got, cfg.Effort, wantCap, want, req.Effort)
		}
	}
	check(&fakeStreamer{}, StopReasonContextWindow, 0)
	for _, limit := range []int{0, room + 1, room} {
		resolved, err := llm.ClientForModel(t.Context(), store.Config{
			Providers: []store.ProviderConfig{{Name: "test", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://output.invalid"}},
			Models:    map[string]store.ModelSettings{"test/fake": {MaxOutput: limit}},
		}, "test/fake")
		if err != nil {
			t.Fatal(err)
		}
		if limit == room {
			check(resolved.Client, StopReasonNone, room)
		} else {
			check(resolved.Client, StopReasonContextWindow, 0)
		}
	}
}

type dynamicOutputLimitStream struct {
	*fakeStreamer
	limit int
}

func (s *dynamicOutputLimitStream) EffectiveMaxTokens(_ string, _ string, limit int) int {
	if s.limit > 0 {
		if limit <= 0 || s.limit < limit {
			return s.limit
		}
	}
	return limit
}

func TestTextCompletionKeepsRoomCapWhenCatalogChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			win  = 32000
			room = 512
		)
		next := []llm.Message{llm.TextMessage("assistant", "cut"), llm.TextMessage("user", "Finish.")}
		prompt := win - retryWindowMargin - EstimateMessagesTokens(next) - room
		first := textEvents("cut", "length")
		first[1].Usage.UncachedInput = prompt
		stream := &dynamicOutputLimitStream{
			fakeStreamer: &fakeStreamer{responses: [][]llm.Event{
				first,
				{{Kind: llm.EventDone, StopReason: "stop"}},
				textEvents("complete", "stop"),
			}},
			limit: room,
		}
		cfg := runCfg()
		cfg.ContextWindow = win
		cfg.Effort = "high"
		cfg.TextCompletion = &TextCompletion{
			Prompt:     "Finish.",
			Incomplete: func(text string, _ llm.Usage) bool { return text == "cut" },
		}
		// Simulate the remote catalog expiring or raising its limit after
		// completion admission (before turn 2 sends or during stream retry).
		cfg.OnLiveEvent = func(ev LiveEvent) {
			if ev.Kind == LiveEventTurnStart && ev.Turn == 2 {
				stream.limit = 8192
			}
		}
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		if err != nil || res.Text != "complete" || len(stream.requests) != 3 {
			t.Fatalf("requests=%d text=%q err=%v", len(stream.requests), res.Text, err)
		}
		for i, req := range stream.requests[1:] {
			if req.MaxTokens != room {
				t.Fatalf("attempt %d MaxTokens = %d, want %d", i+1, req.MaxTokens, room)
			}
			if eff := stream.EffectiveMaxTokens(req.Model, req.Effort, req.MaxTokens); eff > room {
				t.Fatalf("attempt %d effective max tokens = %d > room %d", i+1, eff, room)
			}
		}
	})
}

func TestTextCompletionRetryFitsWireLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const prompt = 14000
		first := textEvents("cut", "stop")
		first[1].Usage.UncachedInput = prompt
		stream := anthropicRetryStream{&fakeStreamer{responses: [][]llm.Event{
			first, {{Kind: llm.EventDone, StopReason: "stop"}}, textEvents("complete", "stop"),
		}}}
		cfg := runCfg()
		cfg.ContextWindow = 16384
		cfg.Effort = "xhigh"
		cfg.TextCompletion = &TextCompletion{Prompt: "Finish.", Incomplete: func(text string, _ llm.Usage) bool { return text == "cut" }}
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		if err != nil || len(stream.requests) != 3 || res.Text != "complete" || res.Stats.StreamDrops != 1 {
			t.Fatalf("requests=%d stats=%+v err=%v", len(stream.requests), res.Stats, err)
		}
		for _, req := range stream.requests[1:] {
			input := prompt + EstimateMessagesTokens(req.Messages[1:])
			limit := stream.EffectiveMaxTokens(req.Model, req.Effort, req.MaxTokens)
			if limit <= 0 || input+limit+32 > cfg.ContextWindow || req.ToolChoice != llm.ToolChoiceNone {
				t.Fatalf("unbounded correction: input=%d output=%d effort=%q", input, limit, req.Effort)
			}
		}
	})
}

func TestTextCompletionStreamRecoveryStepsDownEffort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := &fakeStreamer{responses: [][]llm.Event{
			textEvents("cut", "stop"),
			{{Kind: llm.EventDone, StopReason: "stop"}},
			textEvents("complete", "stop"),
		}}
		cfg := runCfg()
		cfg.Model, cfg.Effort = "ordinary", "medium"
		cfg.TextCompletion = &TextCompletion{Prompt: "Finish.", Incomplete: func(text string, _ llm.Usage) bool { return text == "cut" }}
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		if err != nil || len(stream.requests) != 3 || res.Text != "complete" || res.Stats.StreamDrops != 1 || res.Stats.FormatRetries != 1 {
			t.Fatalf("requests=%d stats=%+v err=%v", len(stream.requests), res.Stats, err)
		}
		first, retry := stream.requests[1], stream.requests[2]
		if first.Effort != "medium" || retry.Effort != "low" || retry.ToolChoice != llm.ToolChoiceNone || retry.MaxTokens != first.MaxTokens {
			t.Fatalf("correction %q retried at %q with tools=%q max=%d", first.Effort, retry.Effort, retry.ToolChoice, retry.MaxTokens)
		}
	})
}

func TestTextCompletionFailureChargesOnlyTheLastCleanCheckpoint(t *testing.T) {
	for _, billed := range []llm.Usage{{}, {Reasoning: 11}} {
		var saved []TurnCheckpoint
		cfg := runCfg()
		cfg.OnCheckpoint = func(cp TurnCheckpoint) { saved = append(saved, cp) }
		cfg.TextCompletion = &TextCompletion{Prompt: "Finish.", Incomplete: func(text string, _ llm.Usage) bool { return text == "cut" }}
		interrupted := &llm.HTTPError{StatusCode: 503, RetryAfter: time.Hour}
		events := func(reply []llm.Event) func(func(llm.Event, error) bool) {
			return func(yield func(llm.Event, error) bool) {
				for _, ev := range reply {
					if !yield(ev, nil) {
						return
					}
				}
			}
		}
		stream := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
			events(toolEvents("read_file", `{"path":"x.go"}`)), events(textEvents("cut", "stop")),
			func(yield func(llm.Event, error) bool) {
				if yield(llm.Event{Kind: llm.EventUsage, Usage: &billed}, nil) {
					yield(llm.Event{}, interrupted)
				}
			},
		}}
		res, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		// The v8 store charges the partial answer before the repair starts.
		// Only a billed interruption needs one more accounting update.
		wantSaves := 2
		if billed != (llm.Usage{}) {
			wantSaves++
		}
		if !errors.Is(err, interrupted) || len(saved) != wantSaves || stream.calls != 3 {
			t.Fatalf("failed correction: err=%v checkpoints=%d calls=%d", err, len(saved), stream.calls)
		}
		want := saved[0]
		want.PriorUsage = llm.Usage{UncachedInput: 20, Output: 4}
		want.BudgetOutputTokens = 4
		if !reflect.DeepEqual(saved[1], want) {
			t.Fatalf("uncommitted reply in pre-repair checkpoint: %+v", saved[1])
		}
		want.PriorUsage.Add(billed)
		want.BudgetOutputTokens += billed.Reasoning
		last := saved[len(saved)-1]
		if !reflect.DeepEqual(last, want) || res.Usage != want.PriorUsage || last.CompletedTurns != 1 {
			t.Fatalf("partial reply leaked or missing usage: turn=%d usage=%+v budget=%d", last.CompletedTurns, last.PriorUsage, last.BudgetOutputTokens)
		}
		cfg.Resume = &last
		next := &fakeStreamer{responses: [][]llm.Event{textEvents("complete", "stop")}}
		res, err = Run(t.Context(), next, cfg, nil)
		if err != nil || res.Stats.Turns != 2 || res.Usage.Output != 2 || len(next.requests) != 1 || next.requests[0].ToolChoice != "" {
			t.Fatalf("wrong restart after interrupted correction: stats=%+v usage=%+v err=%v", res.Stats, res.Usage, err)
		}
	}
}
