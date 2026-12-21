package review

import (
	"context"
	"maps"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
)

// beginPTC is the opt-in companion to agentHooks. Use the returned accept
// function instead of the ordinary checkpoint callback for this turn.
// Permissions is a stable host identity for the effective read scope.
func (c *checkpointCoordinator) beginPTC(name string, base int, endpoint, permissions string, turn int) (*agent.PTCTurn, func(context.Context, agent.TurnCheckpoint) error, error) {
	if c == nil {
		return nil, nil, agent.ErrPTCTurn
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, nil, agent.ErrPTCTurn
	}
	endpoint = strings.TrimSpace(endpoint)
	prior := c.cp.InProgressAgents[name]
	var resume *agent.TurnCheckpoint
	// Only the initial turn follows the durable cursor. A live agent may be ahead.
	next := 1
	if prior.ValidFor(endpoint, base) {
		resume = &prior
		next = prior.CompletedTurns + 1
	}
	if turn == 0 {
		turn = next
	} else if turn < next {
		return nil, nil, agent.ErrPTCTurn
	}
	tx, err := agent.BeginPTCTurn(c.cp.Key, name, endpoint, permissions, turn, resume)
	if err != nil {
		return nil, nil, err
	}
	accept := func(ctx context.Context, next agent.TurnCheckpoint) error {
		snapshot, err := tx.Seal(ctx, next.CompletedTurns)
		if err != nil {
			return err
		}
		if next.Model != endpoint || !next.ValidFor(endpoint, base) {
			return agent.ErrPTCTurn
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		current := c.cp.InProgressAgents[name]
		if c.closed || current.PTC != prior.PTC || current.CompletedTurns != prior.CompletedTurns || current.Model != prior.Model {
			return agent.ErrPTCTurn
		}
		keys, size := snapshot.Size()
		for branch, other := range c.cp.InProgressAgents {
			if branch != name {
				k, n := other.PTC.Size()
				keys += k
				size += n
			}
		}
		if keys > agent.MaxReviewKeys || size > agent.MaxReviewBytes {
			return agent.ErrPTCQuota
		}
		next.PTC = snapshot
		candidate := c.cp
		candidate.InProgressAgents = maps.Clone(c.cp.InProgressAgents)
		candidate.InProgressAgents[name] = next
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.saveLocked(ctx, &candidate); err != nil {
			return err
		}
		c.cp = candidate
		return nil
	}
	return tx, accept, nil
}
