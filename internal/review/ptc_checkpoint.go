package review

import (
	"context"
	"maps"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
)

type ptcSize struct{ keys, bytes int }

// Count growth above durable snapshots. A shrink only frees space after save,
// since a failed save must still be able to restore the old values.
func (c *checkpointCoordinator) fitsPTCLocked(name string, size ptcSize) bool {
	for branch, other := range c.cp.InProgressAgents {
		if branch != name {
			k, n := other.PTC.Size()
			size.keys += k
			size.bytes += n
		}
	}
	for branch, extra := range c.ptcGrowth {
		if branch != name {
			size.keys += extra.keys
			size.bytes += extra.bytes
		}
	}
	return size.keys <= agent.MaxReviewKeys && size.bytes <= agent.MaxReviewBytes
}

func (c *checkpointCoordinator) reservePTC(name string, keys, bytes int) (func(bool), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, agent.ErrPTCTurn
	}
	if !c.fitsPTCLocked(name, ptcSize{keys, bytes}) {
		return nil, agent.ErrPTCQuota
	}
	oldKeys, oldBytes := c.cp.InProgressAgents[name].PTC.Size()
	prior := c.ptcGrowth[name]
	growth := ptcSize{max(0, keys-oldKeys), max(0, bytes-oldBytes)}
	if c.ptcGrowth == nil {
		c.ptcGrowth = make(map[string]ptcSize)
	}
	// Keep the previous call's reservation until this delivery succeeds.
	c.ptcGrowth[name] = ptcSize{max(prior.keys, growth.keys), max(prior.bytes, growth.bytes)}
	return func(ok bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ok {
			c.ptcGrowth[name] = growth
		} else {
			c.ptcGrowth[name] = prior
		}
	}, nil
}

func (c *checkpointCoordinator) releasePTC(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.ptcGrowth, name)
}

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
		if !c.fitsPTCLocked(name, ptcSize{keys, size}) {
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
		delete(c.ptcGrowth, name)
		c.cp = candidate
		return nil
	}
	return tx, accept, nil
}
