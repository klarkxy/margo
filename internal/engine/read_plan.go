package engine

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

var errReadHeld = gh.ErrReadHeld

type heldRead struct{ key policy.GitHubReadKey }

func (*heldRead) Error() string { return errReadHeld.Error() }
func (*heldRead) Unwrap() error { return errReadHeld }

// Check on the actor for planning, acquire again after rate scheduling on the wire.
func (e *Engine) readContext(ctx context.Context) context.Context {
	return gh.WithReadAdmission(ctx, func(ctx context.Context, host, identity, repo, operation string) (func(error), error) {
		key := policy.GitHubReadKey{Host: host, Identity: identity, Repo: repo, Operation: operation}
		permit, status := e.reads.Acquire(ctx, key)
		if permit == nil {
			return nil, &heldRead{key: key}
		}
		return func(err error) {
			permit.Record(err)
			if failure, ok := gh.ReadFailureOf(err); ok && (failure.Kind == gh.ReadRateLimit || failure.Kind == gh.ReadServer) || status.Probe {
				e.send(func() {
					if !e.shutdown {
						e.watchRead(e.reads.Check(key))
						e.decideAndDispatch(nil)
					}
				})
			}
		}, nil
	})
}

func (e *Engine) readClient() *gh.Client {
	if w, ok := e.watcher.(interface{ GitHub() *gh.Client }); ok {
		return w.GitHub()
	}
	return e.preflightClient()
}

func (e *Engine) readStatus(repo, operation string) policy.GitHubReadStatus {
	c := e.readClient()
	if c == nil {
		return policy.GitHubReadStatus{Allowed: true}
	}
	host, id := c.ReadIdentity()
	s := e.reads.Check(policy.GitHubReadKey{Host: host, Identity: id, Repo: strings.ToLower(repo), Operation: operation})
	if reset := c.ReadBlockedUntil("core"); reset.After(e.clock.Now()) && reset.After(s.Until) {
		s.Allowed, s.Probe, s.Reason, s.Until = false, false, "rate_limit", reset
	}
	return s
}

// One clock wake for all blocked reads. Gate changes release waiters after a probe.
func (e *Engine) watchRead(s policy.GitHubReadStatus) {
	if s.Allowed || e.shutdown {
		return
	}
	if s.Changed != nil {
		e.readChanged = s.Changed
	}
	if !s.Until.After(e.clock.Now()) || e.readStop != nil && !s.Until.Before(e.readAt) {
		return
	}
	if e.readStop != nil {
		e.readStop()
	}
	e.readEpoch++
	epoch := e.readEpoch
	e.readAt = s.Until
	e.readStop = e.clock.AfterFunc(s.Until.Sub(e.clock.Now()), func() {
		e.send(func() {
			if epoch != e.readEpoch || e.shutdown {
				return
			}
			e.readStop = nil
			e.wakeReads()
			if !e.paused && e.readProbe == nil {
				e.kickPoll(e.bgCtx)
			}
		})
	})
}

func (e *Engine) wakeReads() {
	e.readChanged = nil
	if !e.shutdown {
		e.decideAndDispatch(nil)
	}
}

func isReadWait(r policy.Reason) bool { return strings.HasPrefix(string(r), "github_read_") }

func (e *Engine) nextAction(pr *prState, d policy.Decision, now time.Time) policy.Decision {
	if e.shutdown || e.recoveryFailed || d.Reason == policy.ReasonClosed {
		return d
	}
	if pr.requestOrigin != nil && e.me != "" {
		e.bindRequestAccount(pr)
	}
	if pr.obs != nil && pr.obs.HeadSHA != "" && strings.EqualFold(e.book.CanceledHead(pr.key), pr.obs.HeadSHA) {
		d.Action, d.Reason, d.At, d.NeedChecks = policy.ActionIdle, policy.ReasonCanceled, time.Time{}, false
		return d
	}
	if pr.running != nil || d.Action == policy.ActionIdle || d.Action == policy.ActionWait && !d.NeedChecks && d.At.IsZero() && d.Reason != policy.ReasonVerificationPending {
		return d
	}
	if (d.Trigger == policy.TriggerManual || d.Trigger == policy.TriggerBatchRetry) && d.Action == policy.ActionRun {
		// An account-bound request can outlive a queue wait or daemon restart.
		req := e.book.Request(pr.key)
		if req != nil && req.ID == d.RequestID && req.AwaitingAccount && !e.matchesRequestOwner(pr, req) {
			d.Action, d.Reason, d.ClearRequest = policy.ActionIdle, policy.ReasonCanceled, true
			return d
		}
		if owner := confirmedReviewAccount(req); owner != "" && req.ID == d.RequestID {
			if login := e.requestLogin(req); login == "" {
				d.Action, d.Reason, d.At = policy.ActionWait, policy.ReasonIdentityUnknown, time.Time{}
				return d
			} else if !strings.EqualFold(owner, login) {
				d.Action, d.Reason, d.ClearRequest = policy.ActionIdle, policy.ReasonCanceled, true
				return d
			}
		}
	}
	if w, ok := e.watcher.(interface{ GitHub() *gh.Client }); ok && w.GitHub() == nil {
		d.Action, d.Reason, d.At, d.NeedChecks = policy.ActionWait, policy.ReasonIdentityUnknown, time.Time{}, false
		return d
	}
	op := "get_pr"
	switch d.Reason {
	case policy.ReasonChecksUnknown, policy.ReasonChecksPending, policy.ReasonChecksFailed:
		op = "get"
	}
	status := e.readStatus(pr.key.FullName(), op)
	// At the pending limit policy stops needing CI. Recheck the next operation
	// then, even when a check read would still be blocked.
	if d.Reason == policy.ReasonChecksPending && (!status.Allowed || status.Probe && e.readProbe != nil) {
		deadline := pr.obs.HeadSeenAt.Add(policy.ChecksPendingLimit)
		if !status.Until.After(now) || !status.Until.Before(deadline) {
			e.watchRead(status)
			d.At, d.NeedChecks = deadline, false
			return d
		}
	}
	if pr.verificationPending && (d.Action == policy.ActionRun || d.Reason == policy.ReasonVerificationPending) {
		if due := e.probeDue(pr); due.After(now) && due.After(status.Until) {
			d.Action, d.Reason, d.At, d.NeedChecks = policy.ActionWait, policy.ReasonVerificationPending, due, false
			return d
		}
	}
	if status.Probe && e.readProbe != nil {
		d.Action, d.Reason, d.At, d.NeedChecks = policy.ActionWait, "github_read_permit", time.Time{}, false
		return d
	}
	if !status.Allowed {
		if op == "get_pr" && pr.checks != nil && e.preflightClient() != nil {
			pr.refreshChecks = true
		}
		e.watchRead(status)
		if d.NeedChecks || !d.At.After(status.Until) || !status.Until.After(now) {
			d.Action, d.Reason, d.At, d.NeedChecks = policy.ActionWait, policy.Reason("github_read_"+status.Reason), status.Until, false
			if !d.At.After(now) {
				d.At = time.Time{}
			}
		}
		return d
	}
	if d.Action != policy.ActionRun && !(status.Probe && d.Reason == policy.ReasonVerificationPending && !e.paused) {
		return d
	}
	if d.Trigger == policy.TriggerBatchRetry {
		// Schedule even the first recovery probe through the rate-limited queue.
		if e.preflightClient() == nil || e.preflightClient() != e.readClient() || pr.detail != nil || e.probeActive(pr.key) {
			d.Action, d.Reason = policy.ActionWait, policy.ReasonVerificationPending
		}
		return d
	}
	if pr.detail != nil || e.probeActive(pr.key) || status.Probe || (pr.obs == nil || pr.verificationPending) && e.readClient() != nil && e.preflightClient() == nil {
		d.Action, d.Reason = policy.ActionWait, policy.ReasonVerificationPending
		if pr.detail == nil && !e.probeActive(pr.key) && e.readClient() != nil {
			if status.Probe {
				e.readProbe = pr
			}
			e.startDetail(pr, e.readClient(), false)
		}
	}
	return d
}

type detailRead struct {
	batch        bool
	priority     bool
	refreshing   bool
	endpoints    []string
	updatedTitle string
	waiters      []context.Context
	stops        []func() bool
	cancel       context.CancelFunc
	canceled     bool
	done         chan struct{}
	err          error
}

func (r *detailRead) wanted() bool {
	for _, ctx := range r.waiters {
		if ctx.Err() == nil {
			return true
		}
	}
	return len(r.waiters) == 0
}

func (pr *prState) cancelDetail() {
	if pr.detail != nil {
		pr.detail.canceled = true
		pr.detail.cancel()
	}
}

func (e *Engine) startDetail(pr *prState, client *gh.Client, reopen bool) *detailRead {
	return e.readDetail(pr, client, reopen, nil)
}

func (e *Engine) readDetail(pr *prState, client *gh.Client, reopen bool, prepare *policy.Decision) *detailRead {
	if pr.detail != nil && !pr.detail.wanted() {
		pr.cancelDetail()
	}
	if pr.detail != nil && !pr.detail.canceled {
		return pr.detail
	}
	key := pr.key
	version := e.pullVersion(key)
	initialTitle := pr.title
	active := e.readClient()
	ctx, cancel := context.WithTimeout(gh.WithReadLimits(e.readContext(e.bgCtx), time.Minute, e.clock.Now), time.Minute)
	r := &detailRead{cancel: cancel, done: make(chan struct{})}
	class := gh.ReadPrepare
	if prepare != nil {
		r.batch = prepare.Trigger == policy.TriggerBatchRetry
		r.priority = e.isPriorityDecision(pr, *prepare)
		if r.priority {
			class = gh.ReadInteractive
		}
	} else if reopen || e.isPriorityPR(pr) {
		class = gh.ReadInteractive
	}
	pr.detail = r
	pr.dirty = true
	var fastNoOpBaseline store.Draft
	var checkFastNoOp bool
	var fastNoOpTargetHead string
	if prepare != nil && prepare.Trigger == policy.TriggerWatch && !reopen && !r.batch && !r.priority &&
		prepare.Head != "" && e.book.Request(key) == nil && len(e.pendingRechecks(key)) == 0 {
		if baseline, ok, bErr := e.book.LatestPostedDraft(key.Owner, key.Repo, key.Number); bErr == nil && ok {
			alreadyChecked := strings.EqualFold(pr.fastNoOpCheckedHead, prepare.Head) && pr.fastNoOpCheckedBaseline == baseline.ID
			if !alreadyChecked {
				if rows, rErr := e.book.PRFindings(key.FullName(), key.Number); rErr == nil &&
					runner.CanTryFastNoOpSync(baseline, ok, rows) {
					fastNoOpBaseline = baseline
					fastNoOpTargetHead = prepare.Head
					checkFastNoOp = true
				}
			}
		}
	}
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		live, err, sent := client.ProbePR(gh.WithReadClass(ctx, class), key.Owner, key.Repo, key.Number)
		receivedAt := time.Now()
		fastNoOp := false
		fastNoOpAttempted := false
		if checkFastNoOp && err == nil && live.Matches(key.Owner, key.Repo, key.Number) &&
			live.State == "open" && !live.Draft && live.HeadSHA != "" &&
			strings.EqualFold(live.HeadSHA, fastNoOpTargetHead) &&
			!strings.EqualFold(live.HeadSHA, fastNoOpBaseline.HeadSHA) {
			// Keep optional preflight compares strictly within the detail's
			// remaining freshness window so slow fallback reads never starve
			// dispatch into a preflight refresh loop.
			const freshnessMargin = 500 * time.Millisecond
			if budget := runner.PreparePRRemaining(receivedAt, time.Now()) - freshnessMargin; budget > 0 {
				fastNoOpAttempted = true
				checkCtx, cancelCheck := context.WithTimeout(gh.WithReadClass(ctx, class), budget)
				fastNoOp = runner.IsFastNoOpSync(checkCtx, client, key.Owner, key.Repo, live, fastNoOpBaseline)
				cancelCheck()
			}
		}
		e.send(func() {
			for _, stop := range r.stops {
				stop()
			}
			defer close(r.done)
			defer cancel()
			if prepare != nil {
				if r.priority {
					if e.preparingPriority[key] == r {
						delete(e.preparingPriority, key)
					}
				} else if e.preparing[key.FullName()] == r {
					delete(e.preparing, key.FullName())
				}
			}
			if pr.detail != r {
				r.err = context.Canceled
				return
			}
			pr.detail = nil
			pr.dirty = true
			probe := e.readProbe == pr
			if probe {
				e.readProbe = nil
				defer e.wakeReads()
			}
			r.err = errReadHeld
			if sent && !e.shutdown && r.wanted() && !errors.Is(ctx.Err(), context.Canceled) && active == e.readClient() && version == e.pullVersion(key) && pr == e.prs[key] {
				pr.lastProbe = e.clock.Now()
				if err == nil && live.Matches(key.Owner, key.Repo, key.Number) && live.State == "open" && live.HeadSHA != "" {
					// Only replace a title that still reflects the pre-poll snapshot.
					if r.updatedTitle != "" && (live.Title == initialTitle || live.Title == "") {
						live.Title = r.updatedTitle
					}
					e.observeOpenPull(key, live.Pull(), e.clock.Now())
					if fastNoOp && e.trySkipNoOpPreflight(pr, live, fastNoOpTargetHead, fastNoOpBaseline) {
						pr.fastNoOpCheckedHead, pr.fastNoOpCheckedBaseline = "", ""
						r.err = nil
					} else {
						if fastNoOpAttempted && !fastNoOp {
							pr.fastNoOpCheckedHead = live.HeadSHA
							pr.fastNoOpCheckedBaseline = fastNoOpBaseline.ID
						}
						if prepare == nil || r.priority || e.runningCount() < e.concurrency() {
							// A normal GET can wait for a worker, including a protected
							// opening. If a running review already took its PR slot,
							// revalidate when the PR budget reopens as before.
							pr.preflight = &preparedPull{version: e.pullVersion(key), detail: &live, receivedAt: receivedAt, batch: r.batch}
							// Only the dispatch triggered by this GET may share its batch slot.
							// Keep the detail cached if capacity is unavailable.
							if r.batch {
								detail := pr.preflight
								defer func() { detail.batch = false }()
							}
						}
					}
					r.err = nil
				} else if !reopen && !errors.Is(err, errReadHeld) {
					if err == nil && live.Matches(key.Owner, key.Repo, key.Number) && live.State == "closed" {
						_ = e.closePull(key)
					} else if prepare != nil {
						e.failPreflight(pr, *prepare, err)
					} else if !probe || e.readStatus(key.FullName(), "get_pr").Allowed {
						e.probeFailed(pr, watch.ClassifyPR(key, live, err).Reason, pr.lastProbe)
					}
				}
			}
			if !e.shutdown {
				e.decideAndDispatch([]state.PRKey{key})
			}
		})
	}()
	return r
}

func shortCommitSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// trySkipNoOpPreflight records a preflight-verified no-op sync head in the
// ledger without creating a review attempt, charging watch quota, or adding
// timeline noise. Any concurrent state or eligibility change falls back to
// the normal scheduling path.
func (e *Engine) trySkipNoOpPreflight(pr *prState, live gh.PR, targetHead string, baseline store.Draft) bool {
	key := pr.key
	if live.Draft || pr.running != nil || e.book.Request(key) != nil {
		return false
	}
	if !strings.EqualFold(live.HeadSHA, targetHead) {
		return false
	}
	if pr.obs == nil || pr.obs.State != "open" || !strings.EqualFold(pr.obs.HeadSHA, live.HeadSHA) {
		return false
	}
	now := e.clock.Now()
	d := policy.Decide(e.input(pr, now))
	if d.Action != policy.ActionRun || d.Trigger != policy.TriggerWatch || !strings.EqualFold(d.Head, live.HeadSHA) {
		return false
	}
	repo := key.FullName()
	if !e.tryEnterActorRepo(repo) {
		return false
	}
	defer e.leaveActorRepo(repo)
	if len(e.pendingRechecks(key)) > 0 {
		return false
	}
	latest, ok, err := e.book.LatestPostedDraft(key.Owner, key.Repo, key.Number)
	if err != nil || !ok || latest.ID != baseline.ID {
		return false
	}
	rows, err := e.book.PRFindings(repo, key.Number)
	if err != nil || !runner.CanTryFastNoOpSync(latest, ok, rows) {
		return false
	}
	if err := e.book.RecordCoveredHead(key, live.HeadSHA); err != nil {
		e.logf("record covered head %s: %v", key, err)
		return false
	}
	if err := e.queueCheckpointCleanup(key, "", live.HeadSHA, true, now); err != nil {
		e.logf("record checkpoint finish %s: %v", key, err)
	}
	e.logf("skipped no-op sync on %s @ %s (matches published review %s)", key, shortCommitSHA(live.HeadSHA), shortCommitSHA(baseline.HeadSHA))
	return true
}
