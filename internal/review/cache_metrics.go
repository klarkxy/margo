package review

import "github.com/klarkxy/margo/internal/llm"

// InputBucket reports measured prompt tokens, including cache writes. Reads
// are a subset. These values never replace usage for billing or rate limits.
type InputBucket struct {
	Input int64 `json:"input"`
	Read  int64 `json:"cache_read"`
}

func (b *InputBucket) add(input, read int) {
	b.Input += int64(input)
	b.Read += int64(read)
}

// PromptReuse separates first requests, prompt growth and potential prefix
// reuse. The overlap is an upper bound based on prompt sizes.
// A cache can cover more than the previous prompt (e.g. generated output).
type PromptReuse struct {
	First      InputBucket `json:"first,omitzero"`
	PriorSized InputBucket `json:"prior_sized,omitzero"`
	Growth     InputBucket `json:"growth,omitzero"`
	Unpaired   InputBucket `json:"unpaired,omitzero"`
}

type promptReuseTracker struct {
	metrics   PromptReuse
	lastTurn  int
	lastInput int
}

func (p *promptReuseTracker) observe(turn int, u llm.Usage) {
	input := u.UncachedInput + u.CacheRead + u.CacheWrite
	if input <= 0 {
		p.lastInput = 0
		return
	}
	hit := min(input, max(0, u.CacheRead))
	switch {
	case turn == 1 && p.lastTurn == 0:
		p.metrics.First.add(input, hit)
	case p.lastInput > 0 && turn == p.lastTurn+1:
		prior := min(p.lastInput, input)
		read := min(prior, hit)
		p.metrics.PriorSized.add(prior, read)
		p.metrics.Growth.add(input-prior, hit-read)
	default:
		// Resumed agents, missing usage and gaps have no measured predecessor.
		p.metrics.Unpaired.add(input, hit)
	}
	p.lastInput, p.lastTurn = input, turn
}
