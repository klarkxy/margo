package agent

import (
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type anthropicRetryStream struct{ *fakeStreamer }

func (anthropicRetryStream) EffectiveMaxTokens(model, effort string, limit int) int {
	client := llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolAnthropic}}
	return client.EffectiveMaxTokens(model, effort, limit)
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

func TestTextCompletionStreamRecoveryRespectsCacheScope(t *testing.T) {
	for _, tc := range []struct {
		model, retryEffort string
	}{
		{"codex/gpt-6.3-astra", "medium"},
		{"ordinary", "low"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := scopedStreamer{&fakeStreamer{responses: [][]llm.Event{
					textEvents("cut", "stop"),
					{{Kind: llm.EventDone, StopReason: "stop"}},
					textEvents("complete", "stop"),
				}}}
				cfg := runCfg()
				cfg.Model, cfg.Effort = tc.model, "medium"
				cfg.TextCompletion = &TextCompletion{Prompt: "Finish.", Incomplete: func(text string, _ llm.Usage) bool { return text == "cut" }}
				res, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
				if err != nil || len(stream.requests) != 3 || res.Text != "complete" || res.Stats.StreamDrops != 1 || res.Stats.FormatRetries != 1 {
					t.Fatalf("requests=%d stats=%+v err=%v", len(stream.requests), res.Stats, err)
				}
				first, retry := stream.requests[1], stream.requests[2]
				if first.Effort != "medium" || retry.Effort != tc.retryEffort || retry.ToolChoice != llm.ToolChoiceNone || retry.MaxTokens != first.MaxTokens {
					t.Fatalf("correction %q retried at %q with tools=%q max=%d", first.Effort, retry.Effort, retry.ToolChoice, retry.MaxTokens)
				}
			})
		})
	}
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
