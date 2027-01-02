package review

import (
	"context"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

// All four stages validate the same snapshot before replaying messages or
// crediting read evidence. In particular, an in-flight request timing out says
// nothing about the health of the preceding completed tool round.
func (c *checkpointCoordinator) runAgent(ctx context.Context, name string, client agent.Streamer, cfg agent.RunConfig, initial []llm.Part, seed func(*agent.TurnCheckpoint)) (agent.Result, error) {
	res, _, err := c.runAgentWithOwnership(ctx, name, client, cfg, initial, seed)
	return res, err
}

// Recheck validation continues after the stream returns. Use the same
// ownership decision for validation failures and stream failures.
func (c *checkpointCoordinator) runAgentWithOwnership(ctx context.Context, name string, client agent.Streamer, cfg agent.RunConfig, initial []llm.Part, seed func(*agent.TurnCheckpoint)) (agent.Result, bool, error) {
	cfg.Resume, cfg.OnCheckpoint = c.agentHooks(name, cfg)
	var handoff string
	if cfg.Resume == nil {
		cfg.Resume, handoff = c.handoff(name, cfg, initial)
	}
	// A fallback endpoint can hit its own fuse before it has produced any
	// checkpoint. It must not erase another endpoint's resumable history.
	ownsTurn := false
	onStart := cfg.OnStart
	cfg.OnStart = func(accepted *agent.TurnCheckpoint) {
		ownsTurn = accepted != nil && handoff == ""
		if handoff != "" && cfg.OnLiveEvent != nil {
			if accepted == nil {
				handoff = "restarted"
			}
			cfg.OnLiveEvent(agent.LiveEvent{Kind: agent.LiveEventHandoff, Text: handoff})
		}
		if onStart != nil {
			onStart(accepted)
		}
		if seed != nil {
			seed(accepted)
		}
	}
	if save := cfg.OnCheckpoint; save != nil {
		cfg.OnCheckpoint = func(turn agent.TurnCheckpoint) {
			// An accounting-only fallback has no evidence of its own. Neither
			// its refusal nor its expiry may displace an unaccepted snapshot.
			if !ownsTurn && handoff != "" && cfg.Resume != nil && turn.CompletedTurns <= cfg.Resume.CompletedTurns {
				return
			}
			if !ownsTurn && turn.CompletedTurns == 0 {
				c.mu.Lock()
				_, pinned := c.cp.InProgressAgents[name]
				c.mu.Unlock()
				if pinned {
					return
				}
			}
			ownsTurn = true
			save(turn)
		}
	}
	run := runAgent
	if name == "survey" {
		run = runSurveyWithCompletion
	}
	res, err := run(context.WithValue(ctx, softRoleKey{}, name), client, cfg, initial)
	if ownsTurn {
		c.clearExhaustedProgress(name, err)
		switch res.Stats.StopReason {
		case agent.StopReasonContextWindow, agent.StopReasonTokens:
			c.clearInProgressAgent(name)
		case agent.StopReasonTurns:
			// A near-limit reminder alone does not mean that the worker
			// exhausted its turns (notably the short planner stage).
			if err == nil || classifyFailure(err) == store.FailureTurnLimit {
				c.clearInProgressAgent(name)
			}
		}
	}
	// Flush any coalesced mid-turn checkpoint synchronously at agent exit so
	// crash/failover recovery sees the agent's latest durable progress.
	c.flush()
	return res, ownsTurn, err
}

func (c *checkpointCoordinator) agentHooks(name string, cfg agent.RunConfig) (*agent.TurnCheckpoint, func(agent.TurnCheckpoint)) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	existing, ok := c.cp.InProgressAgents[name]
	c.mu.Unlock()
	var resume *agent.TurnCheckpoint
	if model := workerCheckpointModel(cfg); ok && (existing.Model == "" || model == "" || existing.Model == model) {
		// Never seed recheck evidence from a legacy forced final turn.
		var clean *agent.TurnCheckpoint
		if name != "recheck" || !existing.LimitReminderFired {
			clean = existing.ForRetry(cfg.MaxTurns, cfg.MaxTokens)
		}
		resume = workerHistoryForRetry(clean, cfg)
		// An incompatible planner tail cannot be replayed on the current
		// survey. Keep an otherwise valid turn rejected only by the window
		// check in agent.Run, and never retire a fallback's pinned owner.
		invalidPlanner := name == "planner" && existing.Model == model && model != "" &&
			inheritedSurveyTask(cfg.History) != "" && resume == nil
		if clean == nil || invalidPlanner {
			c.clearInProgressAgent(name)
		} else if clean != &existing {
			c.saveTurn(name, *clean)
		}
	}
	return resume, func(next agent.TurnCheckpoint) {
		if next.CompletedTurns == 0 && !next.ValidFor(next.Model, next.BaseHistoryLen) {
			c.clearInProgressAgent(name)
			return
		}
		c.saveTurn(name, next)
	}
}

func workerCheckpointModel(cfg agent.RunConfig) string {
	if model := strings.TrimSpace(cfg.CheckpointModel); model != "" {
		return model
	}
	return strings.TrimSpace(cfg.Model)
}

// A raw survey and its compact replacement can have equal message counts.
// Always use the currently selected inherited history and revalidate receipts
// against it. Only a worker with no inherited history needs no rebase.
func workerHistoryForRetry(turn *agent.TurnCheckpoint, cfg agent.RunConfig) *agent.TurnCheckpoint {
	model := workerCheckpointModel(cfg)
	if turn == nil || !turn.ValidFor(model, turn.BaseHistoryLen) {
		return nil
	}
	n := turn.BaseHistoryLen
	if n == 0 && len(cfg.History) == 0 {
		return turn
	}
	if turn.Model != model || model == "" || n < 2 || len(cfg.History) < 2 ||
		turn.Messages[n].Role != "user" || turn.Messages[n-1].Role != "assistant" || cfg.History[len(cfg.History)-1].Role != "assistant" {
		return nil
	}
	old, current := turn.Messages[0], cfg.History[0]
	if old.Role != "user" || current.Role != "user" || len(old.Parts) != 3 || len(current.Parts) != 3 {
		return nil
	}
	for i := range old.Parts {
		if old.Parts[i].Kind != llm.PartText || current.Parts[i].Kind != llm.PartText || old.Parts[i].Text != current.Parts[i].Text {
			return nil
		}
	}
	rebased := *turn
	rebased.BaseHistoryLen = len(cfg.History)
	rebased.Messages = append(append([]llm.Message(nil), cfg.History...), turn.Messages[n:]...)
	rebased.CacheMarks = agent.ExtractCacheMarks(cfg.History)
	for _, mark := range turn.CacheMarks {
		if mark[0] >= n && mark[0] < len(turn.Messages) {
			rebased.CacheMarks = append(rebased.CacheMarks, [2]int{mark[0] - n + len(cfg.History), mark[1]})
		}
	}
	if !agent.RebaseReadReceipts(turn, &rebased) {
		return nil
	}
	return &rebased
}

func (c *checkpointCoordinator) saveTurn(name string, next agent.TurnCheckpoint) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.cp.InProgressAgents[name] = next
	seq := c.markDirtyLocked()
	c.mu.Unlock()
	c.persistAsync(seq)
}
