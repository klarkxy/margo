package review

import (
	"context"
	"errors"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

// Version completed decisions separately from the input fingerprint. Earlier
// writers turned omissions into unclear and silently kept the last duplicate.
const recheckValidationVersion = 1

var (
	errIncompleteRecheck = errors.New("recheck did not return one decision per requested finding")
	errTruncatedRecheck  = errors.New("recheck stopped at a review limit")
)

// A checkpoint may predate the final-turn limit checks. A synthetic unclear
// placeholder must never be mistaken for a completed model decision.
func (c *checkpointCoordinator) completedRecheck(prior []source.PriorFinding) ([]finding.Recheck, AgentReport, bool) {
	saved, report, ok := c.recheckState()
	if !ok {
		return nil, AgentReport{}, false
	}
	valid := !report.Failed && !report.Stats.Failed && !isTruncatedStop(report.Stats) && len(saved) == len(prior)
	for i, r := range saved {
		if !valid || r.ExecutionFailed || r.ID != prior[i].Finding.ID {
			valid = false
			break
		}
		switch r.Status {
		case finding.RecheckOpen, finding.RecheckUnclear, finding.RecheckResolved, finding.RecheckRebutted:
		default:
			valid = false
		}
	}
	c.mu.Lock()
	if valid && c.cp.RecheckReport != nil && c.cp.RecheckValidationVersion == recheckValidationVersion {
		c.mu.Unlock()
		return saved, report, true
	}
	c.cp.RecheckValidationVersion = 0
	c.cp.RecheckDone = false
	c.cp.Rechecks, c.cp.RecheckReport = nil, nil
	delete(c.cp.InProgressAgents, "recheck")
	seq := c.markDirtyLocked()
	c.mu.Unlock()
	c.persist(seq)
	return nil, AgentReport{}, false
}

func recheckFailureClass(err error, stats agent.Stats) store.FailureClass {
	if errors.Is(err, errIncompleteRecheck) {
		return store.FailureFormat
	}
	if errors.Is(err, errTruncatedRecheck) {
		return classifyStopReason(stats.StopReason)
	}
	return classifyFailure(err)
}

// Keep a provider interruption resumable, but start over after an unusable
// decision or a terminal limit instead of replaying the exhausted turn.
func resetFailedRecheck(c *checkpointCoordinator, err error, stats agent.Stats) {
	if c == nil {
		return
	}
	interrupted := providerFailure(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrReviewTimeout)
	if interrupted && stats.StopReason != agent.StopReasonContextWindow && stats.StopReason != agent.StopReasonTokens {
		if !stats.LimitReminderFired {
			return
		}
		// An interrupted wrap-up can still have a clean, earlier tool round
		// on disk. Only invalidate a snapshot that carries the limit itself.
		c.mu.Lock()
		limited := c.cp.InProgressAgents["recheck"].LimitReminderFired
		c.mu.Unlock()
		if !limited {
			return
		}
	}
	if isTruncatedStop(stats) {
		c.clearInProgressAgent("recheck")
		return
	}
	switch recheckFailureClass(err, stats) {
	case store.FailureTurnLimit, store.FailureBudget, store.FailureFormat, store.FailureTimeout:
		c.clearInProgressAgent("recheck")
	}
}
