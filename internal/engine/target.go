package engine

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const triggerRecheck policy.Trigger = "recheck"

type recheckExecutor interface {
	RunRecheck(context.Context, store.Config, Attempt, followup.Recheck) ExecResult
}

type targetJob struct {
	request followup.Recheck
	before  state.FindingEntry
	client  *gh.Client
	viewer  int64
}

func targetKey(q followup.Recheck) state.RecheckKey {
	return q.Key()
}

// Keep all groups for push evidence, but only the latest eligible version per
// finding can run or commit a standalone result.
func latestTargets(requests []followup.Recheck) []followup.Recheck {
	latest := make(map[string]int)
	var out []followup.Recheck
	for _, q := range requests {
		if i, ok := latest[q.FindingID]; ok {
			if q.Key().CompareVersion(out[i].Key()) > 0 {
				out[i] = q
			}
		} else {
			latest[q.FindingID] = len(out)
			out = append(out, q)
		}
	}
	slices.SortFunc(out, func(a, b followup.Recheck) int { return a.Key().CompareVersion(b.Key()) })
	return out
}

// Read the durable inbox again on normal dispatch and completion. Either may
// race a poll whose actor callback has not run yet.
func (e *Engine) pendingRechecks(k state.PRKey) []followup.Recheck {
	c := e.readClient()
	if c == nil || c.ViewerID(e.me) <= 0 {
		return nil
	}
	b, err := followup.LoadInbox(e.store, c.BaseURL, c.ViewerID(e.me), k.FullName())
	if err != nil {
		return nil
	}
	var out []followup.Recheck
	for _, q := range b.Rechecks {
		if q.PR != k || len(q.Triggers) == 0 {
			continue
		}
		if _, ok := e.book.RecheckTarget(k, targetKey(q)); ok {
			out = append(out, q)
		}
	}
	return out
}

func (e *Engine) dispatchRechecks(keys []state.PRKey, now time.Time) {
	if _, ok := e.executor.(recheckExecutor); !ok || e.paused || e.shutdown || e.recoveryFailed {
		return
	}
	for _, k := range keys {
		pr := e.prs[k]
		if pr == nil || e.replies.writing == k.FullName() || pr.ready || pr.running != nil || pr.publishing || len(pr.rechecks) == 0 {
			continue
		}
		// Preflight clears ready while the due review still owns the evidence.
		if pr.decision.Action == policy.ActionWait || pr.decision.Action == policy.ActionRun ||
			(pr.detail != nil && e.preparing[k.FullName()] == pr.detail) {
			continue
		}
		c := e.readClient()
		if c == nil {
			return
		}
		viewer := c.ViewerID(e.me)
		pr.rechecks = latestTargets(pr.rechecks)
		for len(pr.rechecks) > 0 {
			i := len(pr.rechecks) - 1
			q := pr.rechecks[i]
			if pr.obs == nil || !strings.EqualFold(pr.obs.HeadSHA, q.Head) {
				pr.rechecks = pr.rechecks[:i]
				continue
			}
			before, ok := e.book.RecheckTarget(k, targetKey(q))
			if !ok {
				pr.rechecks = pr.rechecks[:i]
				continue
			}
			if e.recheckStatus(q, viewer).Reason != policy.ReasonReady {
				break
			}
			pr.rechecks = pr.rechecks[:i]
			e.startAttempt(pr, now, &targetJob{request: q, before: before, client: c, viewer: viewer})
			break
		}
	}
}

func (e *Engine) executeTarget(ctx context.Context, cfg store.Config, a Attempt, job *targetJob) {
	ctx = gh.WithReadClass(ctx, gh.ReadFollowup)
	result := e.executor.(recheckExecutor).RunRecheck(ctx, cfg, a, job.request)
	if result.Err == nil {
		live, err := job.client.GetPR(ctx, a.PR.Owner, a.PR.Repo, a.PR.Number)
		if err != nil {
			result.Err = err
		} else if live.State != "open" || !live.Matches(a.PR.Owner, a.PR.Repo, a.PR.Number) || !strings.EqualFold(live.HeadSHA, a.Head) {
			result.Err = context.Canceled
			result.PRUnverified = true
		}
	}
	e.send(func() { e.finishAttempt(a.PR, a.ID, result) })
}

func (e *Engine) finishTarget(pr *prState, ra *runningAttempt, result ExecResult, ev *state.AttemptEvent) {
	job := ra.target
	if result.PRUnverified && ra.cause == "" {
		pr.requireVerification("execution_unverified")
	}
	if ev.Outcome != state.OutcomeSucceeded {
		return
	}
	ev.Outcome = state.OutcomeSuperseded
	c := e.readClient()
	if e.shutdown || e.paused || ra.causeCtx.Err() != nil || ra.cause != "" || ra.version.scope != e.scopeRevision {
		return
	}
	if pr.verificationPending || pr.obs == nil || pr.obs.State != "open" || !strings.EqualFold(pr.obs.HeadSHA, ra.attempt.Head) {
		return
	}
	if c == nil || c.BaseURL != job.client.BaseURL || c.ViewerID(e.me) != job.viewer || !e.monitorsReplies(pr.key.FullName()) {
		return
	}
	key := targetKey(job.request)
	for _, q := range latestTargets(e.pendingRechecks(pr.key)) {
		if q.FindingID != key.FindingID {
			continue
		}
		if targetKey(q) != key || len(result.Rechecks) != 1 || result.Rechecks[0].ID != key.FindingID {
			return
		}
		ev.Outcome = state.OutcomeSucceeded
		ok, err := e.book.ApplyRecheck(pr.key, key, job.before, result.Rechecks[0], *ev)
		if err != nil {
			ev.Outcome = state.OutcomeFailed
			ev.ErrorClass = string(policy.ErrClassInternal)
			ev.Error = err.Error()
		} else if !ok {
			ev.Outcome = state.OutcomeSuperseded
		}
		return
	}
}

func consumedRechecks(a Attempt, draft store.Draft) []state.RecheckKey {
	var keys []state.RecheckKey
	for _, q := range latestTargets(a.Pending) {
		for _, r := range draft.Rechecks {
			if r.ID == q.FindingID {
				keys = append(keys, targetKey(q))
				break
			}
		}
	}
	return keys
}
