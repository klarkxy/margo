package agent

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

// flashRecovery decorates actual attempts inside the normal retry loop.
// It owns neither a retry nor a timeout. One agent can use the compact
// instruction once, on a stream replay or a final-answer repair.
type flashRecovery struct {
	Streamer
	window, repairInput       int
	input, balance            int // Current turn, shared across stream attempts.
	structured, toolsDisabled bool
	disabled, pending, used   bool
}

func (f *flashRecovery) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	// Explicit "none" opts out of reasoning; all other efforts (including empty
	// after step-down, which encodes as low on bounded Flash requests) remain
	// eligible for the one-shot compact recovery hint.
	if req.Effort != "" {
		f.disabled = strings.EqualFold(strings.TrimSpace(req.Effort), "none")
	}
	if f.pending {
		f.pending = false
		req.Messages = slices.Clone(req.Messages)
		// Chat appends a new text part after the existing user content or
		// inlines it in the last tool result. Never change the transcript.
		hint := f.feedback(len(req.Tools) != 0 && !f.toolsDisabled && req.ToolChoice != llm.ToolChoiceNone)
		room := f.window - f.input - EstimateTextTokens(hint) - retryWindowMargin
		if room > 0 && appendInlineReminder(&req.Messages, 0, hint) {
			req.MaxTokens = min(req.MaxTokens, room)
			f.used = true
		}
	}
	return f.Streamer.Stream(ctx, req)
}

func (f *flashRecovery) failed(ctx context.Context, err error, usage llm.Usage) error {
	var stream *llm.StreamError
	if f.disabled || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		!errors.As(err, &stream) || !stream.ReasoningOnlyTruncation() {
		return err
	}
	f.pending = !f.used
	// Older retry loops only count a truncated stream as a drop. Retain
	// the typed provider error as the cause and respect the same breaker.
	if !isEmptyOrTruncatedStreamDrop(ctx, err, usage) {
		return &llm.StreamClosedError{Truncated: true, Err: err}
	}
	return err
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
