package review

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Acquire before a fresh purge or a load, release only after CloseKeeping.
// Another process using the same cache key owns its entire output namespace.
func beginCheckpoint(opts Options, common CommonPrompts, key string) (*checkpointCoordinator, func()) {
	s := opts.Checkpoints
	if s == nil {
		return nil, func() {}
	}
	release, err := store.AcquireCheckpoint(s.dir, key)
	if err != nil {
		if opts.Logf != nil {
			opts.Logf("skip checkpoint %s: %v", key, err)
		}
		return nil, func() {}
	}
	if err := s.upgradeLegacy(opts, common, key); err != nil && opts.Logf != nil {
		opts.Logf("upgrade checkpoint %s: %v", key, err)
	}
	c := newCheckpointCoordinator(s, key, opts.checkpointEndpoint(), opts.Fresh)
	if !c.cp.refreshRequirements(opts.Input.PR) {
		c = newCheckpointCoordinator(s, key, opts.checkpointEndpoint(), true)
		c.cp.refreshRequirements(opts.Input.PR)
	}
	c.logf = opts.Logf
	c.cp.setOwner(opts.Input)

	// Refresh both sides of each shared prefix before starting any worker.
	// Only locally loaded snapshots are mutated, never the caller's input.
	refresh := func(msgs []llm.Message) {
		if len(msgs) > 0 && msgs[0].Role == "user" && len(msgs[0].Parts) >= 3 {
			msgs[0].Parts[0].Text = common.Repository
			msgs[0].Parts[1].Text = common.Change
		}
	}
	refresh(c.cp.SurveyMessages)
	for _, turn := range c.cp.InProgressAgents {
		refresh(turn.Messages)
	}
	return c, release
}

func (cp *Checkpoint) setOwner(in *source.ReviewInput) {
	if pr := in.PR; pr != nil {
		id := state.NewPRKey(pr.Owner, pr.Repo, pr.Number)
		if state.ValidatePRKey(id) == nil {
			cp.PR = id.String()
			cp.Head = in.Head
		}
	}
}

// A confirmed edit to a linked requirement invalidates the previous decisions.
// A failed fetch supplies no such evidence. Keep the last known digest through
// outages so an edit during one is detected when GitHub becomes available.
func (cp *Checkpoint) refreshRequirements(pr *source.PRRef) bool {
	if pr == nil {
		return true
	}
	for _, issue := range pr.Issues {
		if !issue.IsRequirement() || issue.ReadError != "" {
			continue
		}
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(gh.NormalizeText(issue.Body))))
		if prior, ok := cp.Requirements[issue.Number]; ok && prior != digest {
			return false
		}
		if cp.Requirements == nil {
			cp.Requirements = make(map[int]string)
		}
		cp.Requirements[issue.Number] = digest
	}
	return true
}

func (c *checkpointCoordinator) finish(opts Options) {
	if c == nil {
		return
	}
	pr, head := c.cp.PR, c.cp.Head
	if opts.AttemptID != "" && pr != "" && head != "" {
		// The engine owns the durable finish. Draft or journal persistence
		// can still fail after the model returns a complete or partial result.
		return
	}
	c.clear()
	if pr != "" && head != "" {
		now := time.Now()
		err := c.store.Prune(func(owner, revision string, modified time.Time) bool {
			return strings.EqualFold(owner, pr) && strings.EqualFold(revision, head) && !modified.After(now)
		})
		if err != nil && c.logf != nil {
			c.logf("prune checkpoints for %s: %v", pr, err)
		}
	}
}
