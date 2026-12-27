package agent

import (
	"testing"
	"testing/synctest"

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
