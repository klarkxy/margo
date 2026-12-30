package agent

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/klarkxy/margo/internal/llm"
)

// TextCompletion allows one tool-free correction of a plain-text reply within
// the original run. Incomplete sees the usage of the reply it is checking.
type TextCompletion struct {
	Prompt     string
	Incomplete func(text string, usage llm.Usage) bool
}

var ErrIncompleteText = errors.New("could not complete the final text within the agent limits")

// Keep the original limit reason if the agent was already wrapping up. The
// context fuse is independent of that reason (a deadline can take precedence).
func prepareTextCompletion(client Streamer, cfg *RunConfig, turn, tokens, reportedInput int, req llm.Request, messages []llm.Message) (int, StopReason) {
	if cfg.MaxTurns != UnlimitedTurns && turn >= cfg.MaxTurns {
		return 0, StopReasonTurns
	}
	if cfg.MaxTokens > 0 && tokens >= cfg.MaxTokens {
		return 0, StopReasonTokens
	}
	// Providers can omit usage or report a larger prompt than our estimate.
	// Reserve room for both the assistant reply and the correction instruction.
	win := effectiveSafetyContextWindow(cfg.ContextWindow)
	input := max(EstimatePromptTokens(req.System, req.Tools, messages),
		reportedInput+EstimateMessagesTokens(messages[len(req.Messages):]))
	limit, room := wrapUpMaxTokens(win), win-input-retryWindowMargin
	if defaultOutputLimit(client, win, req.Model) > 0 {
		// Flash bounds the actual correction to its remaining room and
		// balance. Requiring an entire wrap-up reserve would reject a
		// smaller, valid request before beginTurn can set that limit.
		limit = min(limit, room)
		if cfg.MaxTokens > 0 {
			limit = min(limit, cfg.MaxTokens-tokens)
		}
	}
	if limit <= 0 || room <= 0 {
		return 0, StopReasonContextWindow
	}
	capTokens := min(limit, room)
	// The model cap can lower the reservation, and thinking can raise it.
	// Use the effective effort, including any earlier stream downgrade.
	// On effort-scoped routes, stream retries keep req.Effort stable, so only
	// check the active effort and only clear it if keeping it would overflow
	// the context window.
	if wire, ok := client.(interface {
		EffectiveMaxTokens(model, effort string, limit int) int
	}); ok {
		scoped := EffortScopedCache(client, req.Model)
		required := wire.EffectiveMaxTokens(req.Model, req.Effort, limit)
		if !scoped {
			// An ordinary stream retry can enable thinking by switching
			// an unrecognized effort to low.
			required = max(required, wire.EffectiveMaxTokens(req.Model, stepDownEffort(req.Effort), limit))
		}
		if required <= room {
			return capTokens, StopReasonNone
		}
		if wire.EffectiveMaxTokens(req.Model, "", limit) > room {
			return 0, StopReasonContextWindow
		}
		cfg.Effort = ""
	} else if limit > room {
		return 0, StopReasonContextWindow
	}
	return capTokens, StopReasonNone
}

// finishReply selects the validation and retry instruction for the configured
// output format.
func (cfg *RunConfig) finishReply(text string, reply streamReply, retries int) (json.RawMessage, string, error) {
	if check := cfg.TextCompletion; check != nil {
		if truncatedStop(reply.stopReason) || text == "" || (check.Incomplete != nil && check.Incomplete(text, reply.usage)) {
			return nil, check.Prompt, ErrIncompleteText
		}
		return nil, "", nil
	}
	if truncatedStop(reply.stopReason) {
		feedback := "Your final reply was cut off at the output length limit. Reply again with the complete text, written more briefly so it fits."
		if cfg.Finish != nil {
			feedback = "Your final reply was cut off at the output length limit. Reply again with the complete JSON, and keep the text fields short so it fits."
		}
		return nil, feedback, errors.New("final reply was cut off at the output length limit")
	}
	if text == "" {
		return nil, "Your reply was empty. Give your final reply as your task describes.", errors.New("final reply was empty")
	}
	if cfg.Finish == nil {
		return nil, "", nil
	}
	raw, err := cfg.Finish(text)
	if err == nil && cfg.RetryFinish != nil && retries < maxFormatRetries {
		err = cfg.RetryFinish(raw)
	}
	if err != nil {
		return raw, fmt.Sprintf("Your final reply could not be used: %v. Reply again with only the JSON, in the format your task asks for.", err), err
	}
	return raw, "", nil
}
