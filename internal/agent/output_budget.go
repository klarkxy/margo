package agent

import (
	"errors"

	"github.com/klarkxy/margo/internal/llm"
)

var errTokenLimit = errors.New("agent reached token limit without a final reply")
var errRepairWindow = errors.New("no room in the context window for a retry")

// Leave room for message framing, as in the tool wrap-up safety fuse.
const retryWindowMargin = 32

// Use the existing context reserve as a ceiling for reasoning plus visible
// output. Leave other protocols and probes on their provider defaults.
func defaultOutputLimit(client Streamer, contextWindow int, model string) int {
	c, ok := client.(interface{ NeedsBoundedOutput(string) bool })
	if !ok || !c.NeedsBoundedOutput(model) {
		return 0
	}
	return min(maxOutputTokenReserve, outputHeadroom(contextWindow))
}

// A grace turn admitted after exhaustion has its own bounded allowance.
// An in-flight replay never restarts that allowance.
func (f *flashRecovery) beginTurn(req *llm.Request, limit, spent int, repairing, toolsDisabled bool) error {
	f.balance = limit
	if limit > 0 && spent < limit {
		f.balance -= spent
	}
	f.toolsDisabled = toolsDisabled
	f.input = 0
	if repairing {
		// Older checkpoints have no reported prompt size.
		f.input = max(f.repairInput, EstimatePromptTokens(req.System, req.Tools, req.Messages))
	}
	return f.boundOutput(req, 0)
}

// A failed attempt is billed, but its output is not part of the next prompt.
func (f *flashRecovery) observeInput(req llm.Request, usage llm.Usage) {
	reported := usage.UncachedInput + usage.CacheRead + usage.CacheWrite
	f.input = max(f.input, reported, EstimatePromptTokens(req.System, req.Tools, req.Messages))
}

func (f *flashRecovery) boundOutput(req *llm.Request, charged int) error {
	if f.balance > 0 {
		remaining := f.balance - charged
		if remaining <= 0 {
			return errTokenLimit
		}
		req.MaxTokens = min(req.MaxTokens, remaining)
	}
	if f.input > 0 {
		room := f.window - f.input - retryWindowMargin
		if room <= 0 {
			return errRepairWindow
		}
		req.MaxTokens = min(req.MaxTokens, room)
	}
	return nil
}

// A correction replays the failed answer (including Chat reasoning) and
// the validator's feedback. Keep the larger of reported and estimated input.
// A later response may omit usage or repeat an older prompt count.
func (f *flashRecovery) prepareRepair(req llm.Request, messages []llm.Message, usage llm.Usage, truncated bool) bool {
	f.observeInput(req, usage)
	answer := &messages[len(req.Messages)]
	feedback := EstimateMessageTokens(messages[len(req.Messages)+1])
	size := EstimateMessageTokens(*answer)
	if !truncated {
		size = max(size, usage.BudgetOutputTokens())
	}
	if f.input+size+feedback+retryWindowMargin >= f.window {
		// Only the uncommitted assistant reply may be omitted. In particular,
		// never replace a paired tool turn or any part of the cached prefix.
		*answer = llm.TextMessage("assistant", "[Invalid reply omitted to fit the context window.]")
		size = EstimateMessageTokens(*answer)
	}
	f.repairInput = f.input + size + feedback
	return f.repairInput+retryWindowMargin < f.window
}

func compactReplyFeedback(structured bool, retry int) string {
	instruction := "The reply hit the output limit. Keep reasoning brief and start the complete answer immediately. "
	if retry > 1 {
		instruction = "The reply hit the output limit. This is the last retry. Answer directly, using one short clause per point. Omit repeated context. "
	}
	if structured {
		return instruction + "Return only complete JSON. Shorten prose, preserving every required field, finding, and evidence reference."
	}
	return instruction + "Use short bullets under all required headings. Keep all locations, decisive facts, and open questions."
}
