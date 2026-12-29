package agent

import (
	"context"
	"iter"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

// flashRecovery decorates bounded Chat turns to track output budget and offer
// one compact recovery instruction after a truncated final answer.
type flashRecovery struct {
	Streamer
	window, repairInput       int
	input, balance            int // Current turn, shared across stream attempts.
	structured, toolsDisabled bool
	disabled, used            bool
}

func (f *flashRecovery) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	// Explicit "none" opts out of reasoning; all other efforts (including empty
	// after step-down, which encodes as low on bounded Flash requests) remain
	// eligible for the one-shot compact recovery hint.
	if req.Effort != "" {
		f.disabled = strings.EqualFold(strings.TrimSpace(req.Effort), "none")
	}
	return f.Streamer.Stream(ctx, req)
}

func (f *flashRecovery) feedback(tools bool) string {
	s := "Output limit reached. Use the evidence already collected. Skip repeated analysis and preambles. "
	if tools {
		s += "If a critical fact is missing, issue only the necessary tool call now. Otherwise answer directly. "
	}
	if f.structured {
		return s + "Return only complete JSON in the required schema. Use one short clause per text field. Keep every required item, finding and evidence reference."
	}
	return s + "Return the complete requested text. Use one short bullet per fact or question, with its source location. Keep all required sections."
}
