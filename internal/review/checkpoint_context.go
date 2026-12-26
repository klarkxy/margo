package review

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// A fresh pool run may cross endpoints before saving its first turn. Hold
// the v8 lease across those sequential attempts. A busy key stays disabled
// throughout the run, so a later candidate cannot adopt an older owner's work.
type freshCheckpoints struct {
	mu      sync.Mutex
	key     string
	release func()
	err     error
}

// ForFreshRun scopes a store to one ExecuteReview call. Release after the
// final candidate, including when a candidate never reached its first save.
func (s *CheckpointStore) ForFreshRun() (*CheckpointStore, func()) {
	f := &freshCheckpoints{}
	return &CheckpointStore{dir: s.dir, fresh: f}, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.release != nil {
			f.release()
		}
		f.err = store.ErrCheckpointBusy
	}
}

func (s *CheckpointStore) acquire(key string) (func(), error) {
	f := s.fresh
	if f == nil {
		return store.AcquireCheckpoint(s.dir, key)
	}
	if !f.mu.TryLock() {
		return nil, store.ErrCheckpointBusy
	}
	if f.key == "" && f.err == nil {
		f.key = key
		f.release, f.err = store.AcquireCheckpoint(s.dir, key)
	}
	if f.key != key || f.err != nil {
		err := f.err
		if err == nil {
			err = store.ErrCheckpointBusy
		}
		f.mu.Unlock()
		return nil, err
	}
	return f.mu.Unlock, nil
}

// Acquire before a fresh purge or a load, release only after CloseKeeping.
// Another process using the same cache key owns its entire output namespace.
func beginCheckpoint(opts Options, common CommonPrompts, key string) (*checkpointCoordinator, func()) {
	s := opts.Checkpoints
	if s == nil {
		return nil, func() {}
	}
	release, err := s.acquire(key)
	if err != nil {
		if opts.Logf != nil {
			opts.Logf("skip checkpoint %s: %v", key, err)
		}
		return nil, func() {}
	}
	skip := func(err error) (*checkpointCoordinator, func()) {
		if opts.Logf != nil {
			opts.Logf("skip checkpoint %s: %v", key, err)
		}
		if s.fresh != nil {
			s.fresh.err = err
		}
		release()
		return nil, func() {}
	}
	if err := s.upgradeLegacy(opts, common, key); err != nil && !errors.Is(err, store.ErrCheckpointBusy) {
		// A collision belongs to someone else. Do not let the normal
		// success cleanup delete it after a failed import.
		return skip(err)
	}
	if opts.Fresh {
		if err := store.DeleteCheckpointFiles(s.dir, key); err != nil {
			return skip(err)
		}
	}
	c := newCheckpointCoordinator(s, key, opts.checkpointEndpoint(), opts.Fresh)
	if !c.cp.refreshRequirements(opts.Input.PR) {
		if err := store.DeleteCheckpointFiles(s.dir, key); err != nil {
			return skip(err)
		}
		c = newCheckpointCoordinator(s, key, opts.checkpointEndpoint(), true)
		c.cp.refreshRequirements(opts.Input.PR)
	}
	c.logf = opts.Logf
	c.cp.setOwner(opts.Input)

	c.cp.refreshMessages(common, opts)
	return c, release
}

func (cp *Checkpoint) refreshMessages(common CommonPrompts, opts Options) {
	// Refresh both sides of each shared prefix before starting any worker.
	// Only locally loaded snapshots are mutated, never the caller's input.
	refresh := func(msgs []llm.Message) {
		stripLegacyWrapUp(msgs)
		if len(msgs) > 0 && msgs[0].Role == "user" && len(msgs[0].Parts) >= 3 {
			msgs[0].Parts[0].Text = common.Repository
			msgs[0].Parts[1].Text = common.Change
		}
	}
	refresh(cp.SurveyMessages)
	for name, turn := range cp.InProgressAgents {
		refresh(turn.Messages)
		// A v7 recheck task can itself contain raw/long thread replies.
		if name == "recheck" && len(opts.Input.Prior) > 0 && turn.BaseHistoryLen >= 0 && turn.BaseHistoryLen < len(turn.Messages) {
			task := turn.Messages[turn.BaseHistoryLen]
			if n := len(task.Parts); task.Role == "user" && (n == 1 || n == 3) && task.Parts[n-1].Kind == llm.PartText {
				task.Parts[n-1].Text = recheckTaskWithOptions(opts.Input.Prior, opts.Language, opts.Experiments.ReasoningFirst)
			}
		}
	}
}

// Older snapshots predate explicit attempt-only part markers. Only recognize
// our exact inline soft messages after real tool results, never user input.
func stripLegacyWrapUp(messages []llm.Message) {
	for i, msg := range messages {
		n := len(msg.Parts)
		if msg.Role != "user" || n < 2 || msg.Parts[0].ToolResult == nil || msg.Parts[n-1].Kind != llm.PartText {
			continue
		}
		switch msg.Parts[n-1].Text {
		case defaultPeerWrapUpMessage, defaultSoftBudgetWrapUpMessage, defaultSoftTimeWrapUpMessage, defaultSoftTurnWrapUpMessage, surveyTimeMessage:
			messages[i].Parts = msg.Parts[: n-1 : n-1]
		}
	}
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
			return strings.EqualFold(owner, pr) && strings.EqualFold(revision, head) && modified.Before(now)
		})
		if err != nil && c.logf != nil {
			c.logf("prune checkpoints for %s: %v", pr, err)
		}
	}
}
