package engine

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

// RecheckStatus is a snapshot, not a reservation. The actor must check the
// gate again when taking a worker slot. No whole-PR attempt is created here.
type RecheckStatus struct {
	Result  *finding.Recheck
	Request followup.Recheck
	Reason  policy.Reason
	RetryAt time.Time
}

// RecheckByComment resolves every merged trigger to the same durable request.
func (e *Engine) RecheckByComment(ctx context.Context, key state.PRKey, id int64) (RecheckStatus, error) {
	return callActor(e, ctx, func() (RecheckStatus, error) {
		c := e.readClient()
		if c == nil || c.ViewerID(e.me) <= 0 {
			return RecheckStatus{}, os.ErrNotExist
		}
		viewer := c.ViewerID(e.me)
		b, err := followup.LoadInbox(e.store, c.BaseURL, viewer, key.FullName())
		if err != nil {
			return RecheckStatus{}, err
		}
		q, ok := b.Request(id)
		if !ok || q.PR != key {
			return RecheckStatus{}, os.ErrNotExist
		}
		return e.recheckStatus(q, viewer), nil
	})
}

func (e *Engine) recheckCapacityBusy() bool {
	// Standalone rechecks cannot borrow the express slot or reuse an
	// in-flight review's preflight slot.
	return e.runningCount()+len(e.preparing)+len(e.preparingPriority) >= e.concurrency()
}

func (e *Engine) recheckStatus(q followup.Recheck, viewer int64) RecheckStatus {
	status := RecheckStatus{Request: q, Reason: policy.ReasonNotWatched}
	if len(q.Triggers) > 0 {
		if result, ok := e.book.RecheckResult(q.PR, targetKey(q)); ok {
			status.Result = &result
			status.Reason = "completed"
			return status
		}
	}
	if _, pending := e.book.RecheckTarget(q.PR, q.Key()); !pending {
		if d, err := e.book.LoadDraft(state.ReplyID(q.RootID, q.ID)); err == nil && d.Reply != nil && d.Reply.ViewerID == viewer && len(d.Rechecks) == 1 {
			status.Result = &d.Rechecks[0]
			status.Reason = "completed"
			return status
		}
	}
	pr := e.prs[q.PR]
	if e.shutdown || e.recoveryFailed || pr == nil || pr.obs == nil || pr.obs.State != "open" {
		return status
	}
	if e.paused {
		status.Reason = policy.ReasonPaused
		return status
	}
	c := e.readClient()
	if c == nil || viewer <= 0 || c.ViewerID(e.me) != viewer {
		status.Reason = policy.ReasonIdentityUnknown
		return status
	}
	if !e.monitorsReplies(q.PR.FullName()) {
		return status
	}
	head := q.Head
	if !strings.EqualFold(pr.obs.HeadSHA, head) {
		key := q.Key()
		if row, ok := e.book.RecheckTarget(q.PR, key); ok {
			head = row.RecheckHead(key)
		}
	}
	if !strings.EqualFold(pr.obs.HeadSHA, head) {
		status.Reason = policy.ReasonVerificationPending
		return status
	}
	status.Reason, status.RetryAt = policy.RecheckGate(e.input(pr, e.clock.Now()))
	if status.Reason == policy.ReasonReady && (pr.running != nil || pr.publishing || e.recheckCapacityBusy() || !e.poolCanStartPR(pr)) {
		status.Reason = "busy"
	}
	return status
}

func (e *Engine) monitorsReplies(name string) bool {
	if !e.followupEnabled() {
		return false
	}
	for _, repo := range e.discovery.inventory.Repos {
		if strings.EqualFold(repo.Name, name) {
			return repo.InScope && repo.Scan != "blocked" && repo.ReadPulls == string(gh.AccessAvailable)
		}
	}
	return false
}
