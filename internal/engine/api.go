package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
)

type callResult[T any] struct {
	val T
	err error
}

func callActor[T any](e *Engine, ctx context.Context, fn func() (T, error)) (T, error) {
	return callActorDuringDrain(e, ctx, false, fn)
}

// Only the live revalidation of an already admitted publication may run
// during graceful shutdown. All new requests continue to fail with ErrStopped.
func callActorDuringDrain[T any](e *Engine, ctx context.Context, admitted bool, fn func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	reply := make(chan callResult[T], 1)
	work := func() {
		if err := ctx.Err(); err != nil {
			reply <- callResult[T]{err: err}
			return
		}
		if e.shutdown && (!admitted || e.shutdownGraceExpired) {
			reply <- callResult[T]{err: ErrStopped}
			return
		}
		val, err := fn()
		reply <- callResult[T]{val: val, err: err}
	}
	select {
	case e.events <- work:
	case <-e.loopDone:
		return zero, ErrStopped
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	select {
	case res := <-reply:
		return res.val, res.err
	case <-e.loopDone:
		select {
		case res := <-reply:
			return res.val, res.err
		default:
			return zero, ErrStopped
		}
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (e *Engine) call(ctx context.Context, fn func() error) error {
	_, err := callActor(e, ctx, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

// RecheckClosed issues a live read outside the actor; an old open response
// must not reopen a subsequently closed PR or supersede a new request.
func (e *Engine) RecheckClosed(ctx context.Context, k state.PRKey, client *gh.Client) error {
	r, err := callActor(e, ctx, func() (*detailRead, error) {
		pr := e.prs[k]
		if pr == nil || pr.obs == nil || pr.obs.State != "closed" {
			return nil, runner.ErrRefused
		}
		r := e.startDetail(pr, client, true)
		r.waiters = append(r.waiters, ctx)
		stop := context.AfterFunc(ctx, func() {
			e.send(func() {
				if pr.detail == r && !r.wanted() {
					pr.cancelDetail()
				}
			})
		})
		r.stops = append(r.stops, stop)
		return r, nil
	})
	if err != nil {
		return err
	}
	select {
	case <-r.done:
		if r.err != nil {
			return fmt.Errorf("%w: cannot verify that PR %s is open", runner.ErrRefused, k)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-e.loopDone:
		return ErrStopped
	}
}

func (e *Engine) Request(ctx context.Context, k state.PRKey, p state.ReviewParams, via string) (string, error) {
	receipt, err := e.RequestReceipt(ctx, k, p, via, nil)
	return receipt.AttemptID, err
}

// RequestReceipt returns the ID persisted or reused on this actor turn.
// A later snapshot may already belong to another request for the same PR.
func (e *Engine) RequestReceipt(ctx context.Context, k state.PRKey, p state.ReviewParams, via string, retry *ReviewTarget) (ReviewReceipt, error) {
	if p.FollowAutoPost && (via != "cli" || retry != nil) {
		return ReviewReceipt{}, fmt.Errorf("%w: only new queued CLI reviews may opt into watch publication", runner.ErrUsage)
	}
	if via == string(policy.TriggerBatchRetry) {
		return ReviewReceipt{}, ErrBatchInvalid
	}
	return callActor(e, ctx, func() (ReviewReceipt, error) {
		pr := e.prs[k]
		if pr != nil && pr.obs != nil && pr.obs.State == "closed" {
			return ReviewReceipt{}, fmt.Errorf("%w: PR %s is closed; only open PRs can be reviewed", runner.ErrRefused, k)
		}
		pending := e.book.Request(k)
		cli := via == "cli" || via == ViaCLIRetry
		if cli && !e.receiptAccountMatches("") {
			return ReviewReceipt{}, ErrReviewChanged
		}
		var source string
		if retry != nil {
			if via == ViaCLIRetry {
				if !e.matchesCLIRetry(k, *retry, p) {
					return ReviewReceipt{}, ErrReviewChanged
				}
				source = retry.AttemptID
			} else if !e.matchesFailure(k, *retry) {
				return ReviewReceipt{}, ErrReviewChanged
			}
		}
		if pending != nil && pending.RetryAccount == "" && pending.RetryAttemptID == source &&
			pending.Params == p && pending.Via == via {
			if cli && (!state.ValidRequestID(pending.ID) || !e.matchesRequestOwner(pr, pending)) {
				return ReviewReceipt{}, ErrReviewChanged
			}
			return e.receipt(k, pending.ID, true), nil
		}
		if source != "" && (pending != nil || pr.running != nil || pr.publishing || pr.ready) {
			return ReviewReceipt{}, ErrReviewChanged
		}
		now := e.clock.Now()
		req := state.Request{ID: newRequestID(now), Params: p, RequestedAt: now, Via: via}
		var origin *pullVersion
		if cli {
			req.Account, req.RetryAttemptID = e.displayLogin(), source
			if req.Account == "" {
				v := e.pullVersion(k)
				if v.identity != "" {
					v.requestID = req.ID
					origin, req.AwaitingAccount = &v, true
				}
			}
		}
		if retry != nil {
			req.Head = retry.Head
			if !cli {
				req.RetryAccount = retry.Account
			}
		}
		if err := e.book.SetRequest(k, req); err != nil {
			e.logf("request %s: %v", k, err)
			return ReviewReceipt{}, err
		}
		pr = e.pr(k)
		pr.requestOrigin = origin
		pr.cancelChecks()
		pr.cancelDetail()
		pr.dirty = true
		if pr.running != nil && pr.running.cause == "" {
			pr.running.cause = causeSuperseded
			pr.running.cancel()
		}
		e.decideAndDispatch([]state.PRKey{k})
		return e.receipt(k, req.ID, false), nil
	})
}

// RetryIntent identifies the exact failed attempt selected from a snapshot.
// A repeated selection cannot replace a pending request or reset its backoff.
type RetryIntent struct {
	Key             state.PRKey
	Head, AttemptID string
}

func (e *Engine) RegisterRetries(ctx context.Context, intents []RetryIntent) (int, error) {
	return callActor(e, ctx, func() (int, error) {
		var keys []state.PRKey
		defer func() {
			if len(keys) > 0 {
				e.decideAndDispatch(keys)
			}
		}()
		for _, intent := range intents {
			k := intent.Key
			pr := e.prs[k]
			if pr == nil || pr.running != nil || pr.publishing || pr.obs == nil || pr.obs.State != "open" || !strings.EqualFold(pr.obs.HeadSHA, intent.Head) || pr.lastFinishedID != intent.AttemptID || e.book.Request(k) != nil || strings.EqualFold(e.book.CanceledHead(k), intent.Head) {
				continue
			}
			last := e.attempts[intent.AttemptID]
			if last == nil || last.ErrorClass == policy.ErrClassTooLarge || !strings.EqualFold(last.Head, intent.Head) || (last.Outcome != state.OutcomeFailed && last.Outcome != state.OutcomeTimedOut) {
				continue
			}
			// A scheduled retry already represents this intent.
			d := policy.Decide(e.input(pr, e.clock.Now()))
			if d.Reason != policy.ReasonFailed {
				continue
			}
			now := e.clock.Now()
			req := state.Request{ID: newRequestID(now), Head: pr.obs.HeadSHA, RequestedAt: now, Via: "batch"}
			if last.Params != nil {
				req.Params = *last.Params
				req.Params.Fresh = false
			}
			if err := e.book.SetRequest(k, req); err != nil {
				return len(keys), err
			}
			pr.dirty = true
			keys = append(keys, k)
		}
		return len(keys), nil
	})
}

func (e *Engine) Cancel(ctx context.Context, k state.PRKey) error {
	return e.cancelReview(ctx, k, nil)
}

func (e *Engine) cancelReview(ctx context.Context, k state.PRKey, target *ReviewTarget) error {
	return e.call(ctx, func() error {
		head := ""
		if pr := e.prs[k]; pr != nil && pr.obs != nil {
			head = pr.obs.HeadSHA
		}
		if target != nil && !e.matchesCancel(k, *target, head) {
			return ErrReviewChanged
		}
		if pr := e.prs[k]; pr != nil && pr.running != nil && pr.running.target != nil && pr.running.cause == "" {
			if err := e.book.CancelRecheck(k, targetKey(pr.running.target.request)); err != nil {
				return err
			}
			pr.running.cause = causeUserCanceled
			pr.running.cancel()
			return nil
		}
		if err := e.book.CancelRequest(k, head); err != nil {
			e.logf("cancel %s: %v", k, err)
			return err
		}
		if pr, ok := e.prs[k]; ok {
			pr.dirty = true
			pr.observationSeq++
			pr.cancelChecks()
			pr.cancelDetail()
			// Canceling a replacement must not rewrite the outgoing attempt's outcome.
			if pr.running != nil && pr.running.cause != causeShutdown && !(target != nil && pr.running.cause == causeSuperseded) {
				pr.running.cause = causeUserCanceled
				pr.running.cancel()
			}
		}
		e.decideAndDispatch([]state.PRKey{k})
		return nil
	})
}

func (e *Engine) SetPaused(ctx context.Context, paused bool) error {
	return e.call(ctx, func() error {
		settings, err := e.store.LoadSettings()
		if err != nil {
			e.logf("load settings: %v", err)
			return err
		}
		settings.Paused = paused
		if err := e.store.SaveSettings(settings); err != nil {
			e.logf("save settings: %v", err)
			return err
		}
		if e.paused != paused {
			e.paused = paused
			e.stopReplies()
			e.discovery.pausedGeneration++
			if !paused {
				e.discovery.awaitingCoverage = true
				e.queueDiscovery()
			} else {
				for _, pr := range e.prs {
					pr.cancelChecks()
					pr.cancelDetail()
				}
				e.rebuildInventory(true, false)
				// An in-flight generation already schedules its replacement.
				// Pausing alone must not invalidate discovery caches.
				if !e.polling {
					e.configSchedule()
				}
			}
		}
		e.decideAndDispatch(nil)
		return nil
	})
}

func (e *Engine) ConfigChanged() { e.configChanged(false) }

// GitHubChanged also covers replacing the default client without a
// change to github.user.
func (e *Engine) GitHubChanged() { e.configChanged(true) }

func (e *Engine) configChanged(githubChanged bool) {
	e.send(func() {
		previous := e.cfg.GitHub.User
		e.reloadConfig()
		if githubChanged {
			for _, pr := range e.prs {
				if ra := pr.running; ra != nil && ra.target == nil {
					ra.pendingRevoked = true
				}
			}
		}
		if githubChanged || !strings.EqualFold(previous, e.cfg.GitHub.User) {
			e.recheckReceipts = true
		}
		e.configSchedule()
		e.decideAndDispatch(nil)
	})
}

func (e *Engine) DocChanged(k state.PRKey) {
	e.send(func() {
		if pr, ok := e.prs[k]; ok {
			pr.dirty = true
		}
		e.decideAndDispatch([]state.PRKey{k})
	})
}

func queryActor[T any](e *Engine, fn func() T) T {
	reply := make(chan T, 1)
	select {
	case e.events <- func() {
		reply <- fn()
	}:
	case <-e.loopDone:
		return fn()
	}
	select {
	case out := <-reply:
		return out
	case <-e.loopDone:
		select {
		case out := <-reply:
			return out
		default:
			return fn()
		}
	}
}

func (e *Engine) Attempts(beforeID string, limit int) []AttemptView {
	return queryActor(e, func() []AttemptView {
		return e.attemptsPage(beforeID, limit)
	})
}

func (e *Engine) StatusSummary(now time.Time) StatusSummary {
	return queryActor(e, func() StatusSummary {
		return e.statusSummary(now)
	})
}

func (e *Engine) AttemptsInWindow(since, until time.Time) []AttemptView {
	return queryActor(e, func() []AttemptView {
		return e.attemptsInWindow(since, until)
	})
}

// PRAttempts returns one pull request's attempts from the complete history
// index instead of the newest page.
func (e *Engine) PRAttempts(key state.PRKey, beforeID string, limit int) []AttemptView {
	reply := make(chan []AttemptView, 1)
	select {
	case e.events <- func() {
		reply <- e.prAttemptsPage(key, beforeID, limit)
	}:
	case <-e.loopDone:
		return e.prAttemptsPage(key, beforeID, limit)
	}
	select {
	case out := <-reply:
		return out
	case <-e.loopDone:
		select {
		case out := <-reply:
			return out
		default:
			return e.prAttemptsPage(key, beforeID, limit)
		}
	}
}

type attemptLookup struct {
	view AttemptView
	ok   bool
}

func (e *Engine) Attempt(id string) (AttemptView, bool) {
	reply := make(chan attemptLookup, 1)
	select {
	case e.events <- func() {
		view, ok := e.attemptByID(id)
		reply <- attemptLookup{view: view, ok: ok}
	}:
	case <-e.loopDone:
		return e.attemptByID(id)
	}
	select {
	case res := <-reply:
		return res.view, res.ok
	case <-e.loopDone:
		select {
		case res := <-reply:
			return res.view, res.ok
		default:
			return e.attemptByID(id)
		}
	}
}

type DraftAttempt struct {
	AttemptView
	CanTakeOver bool
}

func (e *Engine) attemptsByDraftIDsLocked(ids []string) map[string]DraftAttempt {
	out := make(map[string]DraftAttempt, len(ids))
	owners := e.deferredOwners()
	for _, draftID := range ids {
		if draftID == "" {
			continue
		}
		attemptID := e.lastByDraft[draftID]
		if attemptID == "" {
			continue
		}
		if view := e.attempts[attemptID]; view != nil {
			item := DraftAttempt{AttemptView: view.displayAttempt()}
			if view.Publish != nil && view.Publish.Status == PublicationDeferred {
				if d, ok := e.takeoverCandidate(draftID, owners[draftID]); ok {
					item.CanTakeOver = e.book.CanTakeOverDraft(draftID, d.key, d.head)
				}
			}
			out[draftID] = item
		}
	}
	return out
}

func (e *Engine) DraftMetaVersion() uint64 {
	return e.draftMetaRev.Load()
}

func (e *Engine) Now() time.Time {
	if e == nil || e.clock == nil {
		return time.Now()
	}
	return e.clock.Now()
}

func (e *Engine) AttemptsByDraftIDs(ctx context.Context, ids []string) map[string]DraftAttempt {
	if len(ids) == 0 {
		return nil
	}
	if snap := e.Snapshot(); snap != nil && snap.Readiness == "starting" {
		return nil
	}
	reply := make(chan map[string]DraftAttempt, 1)
	select {
	case e.events <- func() {
		reply <- e.attemptsByDraftIDsLocked(ids)
	}:
	case <-ctx.Done():
		return nil
	case <-e.loopDone:
		return e.attemptsByDraftIDsLocked(ids)
	}
	select {
	case res := <-reply:
		return res
	case <-ctx.Done():
		return nil
	case <-e.loopDone:
		select {
		case res := <-reply:
			return res
		default:
			return e.attemptsByDraftIDsLocked(ids)
		}
	}
}
