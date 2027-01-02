package review

import (
	"context"
	"sync"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

const (
	// defaultMaxConcurrentLargePrefills bounds how many direction reviewers
	// may run initial large prompt prefills concurrently per review,
	// decoupling large-prefill bursts from post-prefill generation concurrency
	// across both the gate != nil and gate == nil (warm Planner) paths.
	defaultMaxConcurrentLargePrefills = 2

	// defaultLargePrefillMinTokens is the minimum estimated initial prompt
	// size (system + tools + history + task) that qualifies as a large prefill.
	// Smaller prompts bypass bounded prefill admission with zero overhead.
	defaultLargePrefillMinTokens = 16_000
)

func noopPrefillRelease() {}

// prefillGate bounds concurrent large initial prompt prefills targeting the
// home endpoint across sibling reviewers within a review without limiting
// post-prefill generation concurrency. Reviewers that spill to an overflow
// endpoint release their home prefill permit immediately upon spill (mirroring
// launchGate.handoff) since overflow endpoints have separate WorkerPool limits.
//
// Deadlock invariant: callers MUST acquire prefillGate AFTER launchGate and
// BEFORE acquiring a WorkerPool slot so waiting prefillers never hold worker
// execution slots, and MUST defer release() so errors, panics, and
// cancellations never leak permits.
type prefillGate struct {
	sem chan struct{}
}

func newPrefillGate(limit int) *prefillGate {
	if limit <= 0 {
		return nil
	}
	return &prefillGate{sem: make(chan struct{}, limit)}
}

// Acquire waits for a prefill permit until one is granted, abortCh is closed
// (for example, when passTracker trips the home endpoint), or ctx is canceled.
// When abortCh closes before a permit is granted, Acquire returns
// (noopPrefillRelease, nil) so the caller can immediately observe passTracker
// and exit without holding a permit. The returned release function is idempotent.
func (g *prefillGate) Acquire(ctx context.Context, abortCh <-chan struct{}) (func(), error) {
	if g == nil {
		return noopPrefillRelease, nil
	}
	if err := ctx.Err(); err != nil {
		return noopPrefillRelease, err
	}
	select {
	case <-abortCh:
		return noopPrefillRelease, nil
	default:
	}
	select {
	case g.sem <- struct{}{}:
		return g.newRelease(), nil
	default:
	}
	select {
	case g.sem <- struct{}{}:
		return g.newRelease(), nil
	case <-abortCh:
		return noopPrefillRelease, nil
	case <-ctx.Done():
		return noopPrefillRelease, ctx.Err()
	}
}

func (g *prefillGate) newRelease() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			<-g.sem
		})
	}
}

// InUse reports the number of currently active prefill permits.
func (g *prefillGate) InUse() int {
	if g == nil {
		return 0
	}
	return len(g.sem)
}

func toolDefsForEstimate(tools []agent.Tool) []llm.ToolDef {
	if len(tools) == 0 {
		return nil
	}
	defs := make([]llm.ToolDef, len(tools))
	for i, t := range tools {
		defs[i] = llm.ToolDef{
			Name:        t.Name(),
			Description: t.Description(),
			Schema:      t.Schema(),
		}
	}
	return defs
}

// estimateUncachedPrefillBase estimates the shared uncached prefix tokens that
// each home direction reviewer will prefill before its own task message.
// When the home prefix is warm and verbatim, L0+L1+L2+Survey are already
// KV-cached (0 uncached base tokens). When warm but non-verbatim (slimmed),
// only the newly synthesized final assistant message is uncached. When cold,
// the full prompt prefix is uncached.
func estimateUncachedPrefillBase(system string, tools []llm.ToolDef, history []llm.Message, homeWarm, verbatim bool) int {
	if !homeWarm {
		return agent.EstimatePromptTokens(system, tools, history)
	}
	if verbatim {
		return 0
	}
	if len(history) == 0 {
		return agent.EstimatePromptTokens(system, tools, nil)
	}
	return agent.EstimateMessageTokens(history[len(history)-1])
}

func estimateUncachedPrefillTokens(system string, tools []llm.ToolDef, history []llm.Message, taskText string, homeWarm, verbatim bool) int {
	base := estimateUncachedPrefillBase(system, tools, history, homeWarm, verbatim)
	return base + agent.EstimateTextTokens(taskText) + 4
}
