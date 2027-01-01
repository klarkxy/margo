package engine

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const triggerRecheck policy.Trigger = "recheck"

type recheckExecutor interface {
	RunRecheck(context.Context, store.Config, Attempt, followup.Recheck) ExecResult
}

type targetJob struct {
	bound   *followup.Recheck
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
	if !e.followupEnabled() {
		return nil
	}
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

func (e *Engine) pendingAuthRecheckFindings(k state.PRKey) map[string]bool {
	if !e.followupEnabled() {
		return nil
	}
	c := e.readClient()
	if c == nil {
		return nil
	}
	viewer := c.ViewerID(e.me)
	if viewer <= 0 {
		return nil
	}
	return followup.PendingCommandFindings(e.store, e.book, c.BaseURL, viewer, k)
}

func (e *Engine) hasPendingAuthRechecks(k state.PRKey) bool {
	return e.monitorsReplies(k.FullName()) && len(e.pendingAuthRecheckFindings(k)) > 0
}

// A newer reply on another head must not mask a draft handoff on this one.
// Filter only the scheduling snapshot. Push reviews still need the full inbox.
func (e *Engine) targetsOnHead(pr *prState, requests []followup.Recheck) []followup.Recheck {
	if pr.obs == nil {
		return nil
	}
	return slices.DeleteFunc(requests, func(q followup.Recheck) bool {
		key := q.Key()
		row, ok := e.book.RecheckTarget(pr.key, key)
		return !ok || !strings.EqualFold(row.RecheckHead(key), pr.obs.HeadSHA)
	})
}

func (e *Engine) dispatchRechecks(keys []state.PRKey, now time.Time) {
	if !e.followupEnabled() {
		return
	}
	if _, ok := e.executor.(recheckExecutor); !ok || e.paused || e.shutdown || e.recoveryFailed {
		return
	}
	if e.recheckCapacityBusy() {
		return
	}
	for _, k := range keys {
		pr := e.prs[k]
		repo := k.FullName()
		if pr == nil || e.replies.isWriting(repo) || pr.ready || pr.running != nil || pr.publishing || len(pr.rechecks) == 0 {
			continue
		}
		// Preflight clears ready while the due review still owns the evidence.
		if pr.decision.Action == policy.ActionWait || pr.decision.Action == policy.ActionRun ||
			(pr.detail != nil && (e.preparing[repo] == pr.detail || e.preparingPriority[k] == pr.detail)) {
			continue
		}
		c := e.readClient()
		if c == nil {
			return
		}
		viewer := c.ViewerID(e.me)
		if !e.tryEnterActorRepo(repo) {
			continue
		}
		pr.rechecks = latestTargets(e.targetsOnHead(pr, pr.rechecks))
		for len(pr.rechecks) > 0 {
			i := len(pr.rechecks) - 1
			q := pr.rechecks[i]
			key := targetKey(q)
			before, ok := e.book.RecheckTarget(k, key)
			if !ok || pr.obs == nil || !strings.EqualFold(pr.obs.HeadSHA, before.RecheckHead(key)) {
				pr.rechecks = pr.rechecks[:i]
				continue
			}
			if e.recheckStatus(q, viewer).Reason != policy.ReasonReady {
				break
			}
			job := &targetJob{request: q, before: before, client: c, viewer: viewer}
			if before.HasRecheckHandoff() && !before.BoundRecheck(key) {
				for _, p := range e.pendingRechecks(k) {
					if before.BoundRecheck(p.Key()) && strings.EqualFold(before.RecheckHead(p.Key()), pr.obs.HeadSHA) {
						job.bound = &p
						break
					}
				}
				if job.bound == nil {
					pr.rechecks = pr.rechecks[:i]
					continue
				}
			}
			target := e.resolveTargetForPR(pr)
			if target.ResolveError != "" || e.breakerProbeBlocksTarget(target, now) {
				break
			}
			lane := e.pool.TryReserveLane(e.admissionEndpointsForTarget(target, now)...)
			if lane == nil {
				break
			}
			pr.rechecks = pr.rechecks[:i]
			if !e.startAttemptWithLane(pr, now, job, lane) {
				e.pool.ReleaseLane(lane)
			}
			break
		}
		e.leaveActorRepo(repo)
	}
}

func (e *Engine) executeTarget(ctx context.Context, cfg store.Config, a Attempt, job *targetJob) {
	ctx = gh.WithReadClass(ctx, gh.ReadFollowup)
	result := e.executor.(recheckExecutor).RunRecheck(ctx, cfg, a, job.request)
	if result.Err == nil {
		live, err := job.client.GetPR(ctx, a.PR.Owner, a.PR.Repo, a.PR.Number)
		if err != nil {
			result.Err = err
		} else if pull := live.Pull(); !live.Matches(a.PR.Owner, a.PR.Repo, a.PR.Number) || !pull.ValidOpen() {
			result.Err = context.Canceled
			result.PRUnverified = true
		} else if !strings.EqualFold(pull.HeadSHA, a.Head) {
			result.Pull = &pull
			result.Err = context.Canceled
		}
	}
	e.send(func() { e.finishAttempt(a.PR, a.ID, result) })
}

func (e *Engine) finishTarget(pr *prState, ra *runningAttempt, result ExecResult, ev *state.AttemptEvent) {
	job := ra.target
	if pull := result.Pull; ra.cause == "" && pull != nil && pull.Number == pr.key.Number && pull.ValidOpen() && !strings.EqualFold(pull.HeadSHA, ra.attempt.Head) {
		ev.Outcome, ev.ErrorClass, ev.Error = state.OutcomeSuperseded, "", ""
		if ra.version == e.pullVersion(pr.key) {
			e.observeOpenPull(pr.key, *pull, ev.At)
		} else if pr.obs != nil && strings.EqualFold(pr.obs.HeadSHA, ra.attempt.Head) {
			pr.requireVerification("execution_unverified")
		}
		return
	}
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
	pending := e.targetsOnHead(pr, e.pendingRechecks(pr.key))
	var included []state.RecheckKey
	if job.bound != nil {
		bound := job.bound.Key()
		if !slices.ContainsFunc(pending, func(current followup.Recheck) bool { return current.Key() == bound }) {
			return
		}
		included = []state.RecheckKey{bound}
	}
	for _, q := range latestTargets(pending) {
		if q.FindingID != key.FindingID {
			continue
		}
		if targetKey(q) != key || len(result.Rechecks) != 1 || result.Rechecks[0].ID != key.FindingID {
			return
		}
		ev.Outcome = state.OutcomeSucceeded
		requests := []followup.Recheck{q}
		if job.bound != nil {
			requests = append(requests, *job.bound)
		}
		var replies []store.Draft
		for _, request := range requests {
			if result.RecheckInput != nil {
				i := slices.IndexFunc(result.RecheckInput, func(p followup.Recheck) bool { return p.Key() == request.Key() })
				if i < 0 {
					ev.Outcome = state.OutcomeSuperseded
					return
				}
				request = result.RecheckInput[i]
			}
			request.Head = ev.Head
			d := newReplyDraft(request, job.before.Finding, result.Rechecks[0], result.Language, e.me, job.viewer, c.BaseURL)
			d.Model, d.LogDir = result.Model, result.LogDir
			if len(result.Warnings) > 0 {
				d.Warnings = slices.Clone(result.Warnings)
				d.Reply.Body = appendReplyWarnings(d.Reply.Body, result.Language, result.Warnings)
			}
			if result.closedRequests[request.ID] {
				d.Reply.LocalReason = "thread_closed"
			}
			replies = append(replies, d)
		}
		ok, err := e.book.ApplyRecheckWithReplies(pr.key, key, job.before, result.Rechecks[0], *ev, replies, included...)
		if err != nil {
			ev.Outcome = state.OutcomeFailed
			ev.ErrorClass = string(policy.ErrClassInternal)
			ev.Error = err.Error()
		} else if ok {
			ev.DraftID = replies[0].ID
		} else {
			ev.Outcome = state.OutcomeSuperseded
		}
		return
	}
}

// Snapshot only after an active writer has checkpointed. The actor never waits
// on the worker, and cancellation releases the worker even during shutdown.
func (e *Engine) refreshPending(ctx context.Context, pr *prState, ra *runningAttempt) ([]followup.Recheck, error) {
	for {
		var pending []followup.Recheck
		var wait chan struct{}
		err := e.call(ctx, func() error {
			if !e.pendingRefreshCurrent(pr, ra) {
				return context.Canceled
			}
			repo := pr.key.FullName()
			if wait = e.enterActorOrWait(repo); wait != nil {
				return nil
			}
			defer e.leaveActorRepo(repo)
			pending = e.pendingRechecks(pr.key)
			ra.attempt.Pending = pending
			return nil
		})
		if err != nil {
			return nil, err
		}
		if wait == nil {
			return pending, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

// Evidence arriving after the model's final input belongs to the next target.
// A draft based on an older snapshot must not close that thread.
func (e *Engine) protectUnread(pr *prState, a Attempt, d *store.Draft, rejected map[state.RecheckKey]bool) ([]state.RecheckKey, map[string]bool) {
	var unread []state.RecheckKey
	// Filter exact inputs before choosing a handoff: an older group can arrive last.
	pending := slices.DeleteFunc(e.pendingRechecks(pr.key), func(q followup.Recheck) bool {
		if rejected[q.Key()] {
			return true
		}
		if !slices.ContainsFunc(d.Rechecks, func(r finding.Recheck) bool { return r.ID == q.FindingID && !r.ExecutionFailed }) {
			return false
		}
		key := q.Key()
		return slices.ContainsFunc(a.Pending, func(p followup.Recheck) bool { return p.Key() == key })
	})
	for _, q := range latestTargets(pending) {
		key := q.Key()
		if slices.ContainsFunc(d.Rechecks, func(r finding.Recheck) bool { return r.ID == q.FindingID && r.ExecutionFailed }) {
			unread = append(unread, key)
			continue
		}
		if !strings.EqualFold(q.Head, d.HeadSHA) {
			row, ok := e.book.RecheckTarget(pr.key, key)
			if !ok || !row.ClosedByRecheck() {
				continue
			}
			unread = append(unread, key)
		}
		// Publication will project the current ledger status instead of replaying
		// a stale decision over the subsequent targeted result.
		for i, r := range d.Rechecks {
			if r.ID == q.FindingID {
				d.Rechecks = slices.Delete(d.Rechecks, i, i+1)
				break
			}
		}
	}
	// Strip findings that already have a discovered /margo recheck command
	// awaiting authorization in the inbox so a whole-PR draft cannot close
	// the thread before CanRecheck completes. Report findings stripped solely
	// due to pending authorization so callers do not consume already-authorized
	// inputs that were not applied.
	var pendingAuthStripped map[string]bool
	if pendingAuth := e.pendingAuthRecheckFindings(pr.key); len(pendingAuth) > 0 {
		d.Rechecks = slices.DeleteFunc(d.Rechecks, func(r finding.Recheck) bool {
			if r.ExecutionFailed || !pendingAuth[r.ID] {
				return false
			}
			if pendingAuthStripped == nil {
				pendingAuthStripped = make(map[string]bool)
			}
			pendingAuthStripped[r.ID] = true
			return true
		})
		for _, q := range latestTargets(a.Pending) {
			if !pendingAuthStripped[q.FindingID] || strings.EqualFold(q.Head, d.HeadSHA) {
				continue
			}
			key := q.Key()
			if row, ok := e.book.RecheckTarget(pr.key, key); ok && row.ClosedByRecheck() {
				unread = append(unread, key)
			}
		}
	}
	return unread, pendingAuthStripped
}

func consumedRechecks(a Attempt, draft store.Draft) []state.RecheckKey {
	var keys []state.RecheckKey
	for _, q := range latestTargets(a.Pending) {
		for _, r := range draft.Rechecks {
			if r.ID == q.FindingID && !r.ExecutionFailed {
				keys = append(keys, targetKey(q))
				break
			}
		}
	}
	return keys
}

func appendReplyWarnings(body, language string, warnings []string) string {
	if len(warnings) == 0 {
		return body
	}
	heading := "Warnings:"
	switch language {
	case "zh", "ja":
		heading = "警告："
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(body, "\n"))
	b.WriteString("\n\n")
	b.WriteString(heading)
	for _, w := range warnings {
		b.WriteString("\n- ")
		b.WriteString(w)
	}
	return b.String()
}

func newReplyDraft(q followup.Recheck, f finding.Finding, r finding.Recheck, language, login string, viewer int64, base string) store.Draft {
	return store.Draft{
		Owner: q.PR.Owner, Repo: q.PR.Repo, Number: q.PR.Number, HeadSHA: q.Head,
		Language: language, Title: f.Title, Rechecks: []finding.Recheck{r},
		Reply: &store.ReplyDraft{
			RequestID: q.ID, RootID: q.RootID, OriginID: q.DraftID, FindingID: q.FindingID,
			Login: login, ViewerID: viewer, BaseURL: base, Triggers: q.Triggers,
			Body: sink.RecheckReply(language, q.Head, f, r),
		},
	}
}

func (e *Engine) reviewReplies(a Attempt, d store.Draft, consumed []state.RecheckKey) []store.Draft {
	var replies []store.Draft
	c := e.readClient()
	if c == nil || c.ViewerID(e.me) <= 0 || c.ViewerID(e.me) != a.replyViewer || e.me != a.replyLogin {
		return nil
	}
	for _, q := range a.Pending {
		if !slices.ContainsFunc(consumed, func(k state.RecheckKey) bool { return k.FindingID == q.FindingID }) {
			continue
		}
		row, ok := e.book.RecheckTarget(q.PR, q.Key())
		if !ok {
			continue
		}
		for _, r := range d.Rechecks {
			if r.ID != q.FindingID || r.ExecutionFailed {
				continue
			}
			q.Head = d.HeadSHA
			reply := newReplyDraft(q, row.Finding, r, d.Language, e.me, c.ViewerID(e.me), c.BaseURL)
			reply.Model, reply.HTMLURL = d.Model, d.HTMLURL
			if a.closedRequests[q.ID] {
				reply.Reply.LocalReason = "thread_closed"
			}
			replies = append(replies, reply)
			break
		}
	}
	return replies
}
