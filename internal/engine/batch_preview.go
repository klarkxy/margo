package engine

import (
	"errors"
	"strings"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func (e *Engine) batchPreview(f BatchFilter) (BatchPreview, error) {
	if !f.From.IsZero() && !f.Until.IsZero() && !f.From.Before(f.Until) {
		return BatchPreview{}, errors.New("invalid batch time range")
	}
	selected := make(map[string]bool, len(f.AttemptIDs))
	for _, id := range f.AttemptIDs {
		selected[id] = true
	}
	type version struct {
		key  state.PRKey
		head string
	}
	reserved := e.deferredAttempts()
	indices := make(map[version]int)
	prs := make(map[state.PRKey]bool)
	p := BatchPreview{Skipped: make(map[string]int), Items: []BatchItem{}}
	// The actor indexes the full history in start order, including replayed events.
	for n := len(e.order) - 1; n >= 0; n-- {
		id := e.order[n]
		if len(selected) > 0 && !selected[id] {
			continue
		}
		v := e.attempts[id]
		if v == nil || v.FinishedAt.IsZero() || v.FinishedAt.Before(f.From) || (!f.Until.IsZero() && !v.FinishedAt.Before(f.Until)) {
			continue
		}
		stage, kind := v.Stage, string(v.ErrorClass)
		if v.Publish != nil && v.Publish.Status == "failed" {
			stage, kind = "publish", "publish_failed"
		} else if v.Outcome != state.OutcomeFailed && v.Outcome != state.OutcomeTimedOut {
			continue
		}
		if (f.Stage != "" && f.Stage != stage) || (f.ErrorType != "" && f.ErrorType != kind) {
			continue
		}
		key, err := state.ParsePRKey(v.PR)
		if err != nil || (f.Repo != "" && !strings.EqualFold(key.FullName(), f.Repo)) {
			continue
		}
		p.Hits++
		prs[key] = true
		k := version{key, strings.ToLower(v.Head)}
		if idx, ok := indices[k]; ok {
			p.Items[idx].Hits++
			continue
		}
		item := BatchItem{Key: key, Head: k.head, AttemptID: id, Hits: 1}
		if v.Params != nil {
			item.Params = *v.Params
			item.Params.Fresh = false
		}
		item.Reason = e.batchReason(item)
		if reserved[id] {
			item.Reason = "queued"
		}
		switch item.Reason {
		case "":
			item.Status = "ready"
			p.Retryable++
		case "verify":
			item.Status = "verify"
			p.Verify++
		default:
			item.Status = "skipped"
			p.Skipped[item.Reason]++
		}
		indices[k] = len(p.Items)
		p.Items = append(p.Items, item)
	}
	p.PRs = len(prs)
	return p, nil
}

// A stopped read hold stays in history to suppress automatic restarts, but
// it did not review the PR. Use the latest other completion in start order.
func (e *Engine) batchBasis(pr *prState) string {
	last := e.attempts[pr.lastFinishedID]
	if last == nil || last.Trigger != policy.TriggerBatchRetry || last.ErrorClass != stoppedHeldClass {
		return pr.lastFinishedID
	}
	var id string
	for _, a := range pr.summaries {
		if a.Trigger == policy.TriggerBatchRetry && a.ErrorClass == stoppedHeldClass {
			continue
		}
		if id == "" || e.attemptPositions[a.ID] > e.attemptPositions[id] {
			id = a.ID
		}
	}
	return id
}

func (e *Engine) batchReason(i BatchItem) string {
	v := e.attempts[i.AttemptID]
	if v == nil || !strings.EqualFold(v.PR, i.Key.String()) || !strings.EqualFold(v.Head, i.Head) {
		return "stale"
	}
	if v.Publish != nil && v.Publish.Status == "failed" {
		return "publish_failed"
	}
	if i.Head == "" {
		return "missing_head"
	}
	pr := e.prs[i.Key]
	if pr == nil {
		return "stale"
	}
	if pr.running != nil {
		return "running"
	}
	if pr.obs != nil {
		if pr.obs.State == "closed" {
			return "closed"
		}
		if pr.obs.HeadSHA != "" && !strings.EqualFold(pr.obs.HeadSHA, i.Head) {
			return "head_changed"
		}
	}
	if strings.EqualFold(e.book.CanceledHead(i.Key), i.Head) || pr.decision.Reason == policy.ReasonCanceled {
		return "canceled"
	}
	if pr.decision.Reason == policy.ReasonRetryBackoff {
		return "retrying"
	}
	if pr.ready || pr.decision.Action == policy.ActionRun || e.book.Request(i.Key) != nil {
		return "queued"
	}
	if id := e.batchBasis(pr); id != i.AttemptID {
		last := e.attempts[id]
		if last != nil && strings.EqualFold(last.Head, i.Head) {
			if last.Outcome == state.OutcomeSucceeded {
				return "succeeded"
			}
			if last.Outcome == state.OutcomeStopped {
				for _, summary := range pr.summaries {
					if summary.ID == last.ID && summary.UserCanceled {
						return "canceled"
					}
				}
			}
		}
		return "stale"
	}
	if v.Outcome != state.OutcomeFailed && v.Outcome != state.OutcomeTimedOut {
		return "stale"
	}
	switch v.ErrorClass {
	case policy.ErrClassRefused, policy.ErrClassTooLarge, policy.ErrClassCanceled:
		return string(v.ErrorClass)
	}
	_, _, reviewed := e.book.Facts(i.Key)
	if pr.publishing || reviewed[strings.ToLower(i.Head)] {
		return "draft"
	}
	if pr.decision.Reason == policy.ReasonAccessBlocked || pr.decision.Reason == policy.ReasonLockedNoAccess {
		return "no_permission"
	}
	if e.watcher != nil {
		scope := e.watcher.Scope(e.cfg, i.Key.FullName())
		if scope.Blocked || (pr.obs != nil && pr.obs.Locked && !scope.WriteReview) {
			return "no_permission"
		}
	}
	if pr.verificationPending || pr.obs == nil || pr.obs.State != "open" || pr.obs.HeadSHA == "" {
		return "verify"
	}
	return ""
}
