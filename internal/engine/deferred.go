package engine

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// PublicationDeferred marks a completed watch review whose automatic
// publication is waiting behind a hold that can still clear.
const PublicationDeferred = "deferred"

// Engine-side reason codes for an automatic publication that policy does not
// name. They travel in Publication.Reason next to the policy.Reason codes.
const (
	ReasonRecheckPending    = "recheck_pending"
	ReasonShutdown          = "shutdown"
	ReasonHeadChanged       = "head_changed"
	ReasonDraftHandled      = "draft_handled"
	ReasonDraftUnavailable  = "draft_unavailable"
	ReasonDraftIncomplete   = "draft_incomplete"
	ReasonAutoPostDisabled  = "auto_post_disabled"
	ReasonScopeChanged      = "scope_changed"
	ReasonCanceledHead      = "canceled_head"
	ReasonAccountChanged    = "account_changed"
	ReasonAccountUnverified = "account_unverified"
	ReasonDraftBusy         = "draft_busy"
	ReasonRepoMoved         = "repo_moved"
)

// deferredPublication is a succeeded watch review whose auto-post was blocked
// by a temporary hold. It stays pending until the hold clears or a terminal
// change makes the draft unpublishable.
type deferredPublication struct {
	key     state.PRKey
	draftID string
	head    string
	trigger policy.Trigger
	// account is the GitHub login that may publish this draft. An empty
	// value means the producing account cannot be confirmed.
	account string
}

// publishingAccount is the login that produced one attempt's draft. The
// attempt's own journal entry wins; the polled identity covers attempts
// recorded before the login was journaled.
func (e *Engine) publishingAccount(attemptID string) string {
	if view := e.attempts[attemptID]; view != nil && view.login != "" {
		return view.login
	}
	return e.publishAccount()
}

// publishAccount is the GitHub login that may publish a deferred draft. The
// polled identity wins; before the first poll the configured account stands in.
func (e *Engine) publishAccount() string {
	if me := strings.TrimSpace(e.me); me != "" {
		return me
	}
	return strings.TrimSpace(e.cfg.GitHub.User)
}

// accountRefusal reports why the verified identity may not publish a draft
// produced by account. Only the polled login decides: a configured name can
// lag behind the token, so it must not end a draft by itself. An empty expected
// account skips the check; an unestablished identity keeps the publication
// waiting instead of guessing.
func (e *Engine) accountRefusal(account string) policy.Reason {
	if account == "" {
		return ""
	}
	current := strings.TrimSpace(e.me)
	if current == "" {
		return policy.ReasonIdentityUnknown
	}
	if !strings.EqualFold(current, account) {
		return policy.Reason(ReasonAccountChanged)
	}
	return ""
}

// deferrableAutoPostReason reports whether a blocked auto-post can still
// happen once the block clears. Every other answer (auto-post switched off,
// manual trigger, closed PR, unwatched scope, ineligible author, draft PR,
// blocked access, repository hold) is terminal and never becomes eligible by
// waiting.
func deferrableAutoPostReason(reason policy.Reason) bool {
	switch reason {
	case policy.ReasonPaused,
		policy.ReasonScanUnverified,
		policy.ReasonPartialDiscovery,
		policy.ReasonPersistenceFailed,
		policy.ReasonVerificationPending,
		policy.ReasonIdentityUnknown,
		policy.ReasonReviewersUnknown:
		return true
	}
	return false
}

// terminalReadHold reports a read hold that waiting cannot clear: the account
// has to gain access again before the same read can succeed.
func terminalReadHold(reason string) bool { return reason == string(gh.ReadPermission) }

// autoPostReadRefusal maps a blocked pre-publish read onto the publication it
// forces. handled marks a hold that waiting cannot clear; the caller records
// that publication instead of queueing a retry that could never publish.
func autoPostReadRefusal(status policy.GitHubReadStatus) (state.Publication, bool) {
	if !terminalReadHold(status.Reason) {
		return state.Publication{}, false
	}
	return state.Publication{Status: "skipped", Reason: "github_read_" + status.Reason}, true
}

func (e *Engine) deferredDrafts() map[string]deferredPublication {
	if e.deferred == nil {
		e.deferred = make(map[string]deferredPublication)
	}
	return e.deferred
}

// recordPublication journals a publication outcome and keeps the in-memory
// attempt view in step with the event stream.
func (e *Engine) recordPublication(pr *prState, attemptID, draftID string, publication state.Publication) {
	// Linked replies have no independent review attempt. Keep their outcome on the child.
	if attemptID == draftID {
		if err := e.book.RecordAutoReply(draftID, publication); err != nil {
			e.logf("save reply outcome %s: %v", draftID, err)
			e.recoveryFailed = true
		}
		return
	}
	if err := e.appendPublication(attemptID, draftID, publication); err != nil {
		e.logf("publish event %s: %v", attemptID, err)
	}
	e.applyPublication(pr, attemptID, publication)
}

func (e *Engine) appendPublication(attemptID, draftID string, publication state.Publication) error {
	return e.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvPublished, ID: attemptID, At: e.clock.Now(),
		DraftID: draftID, Publish: &publication,
	})
}

func (e *Engine) applyPublication(pr *prState, attemptID string, publication state.Publication) {
	if view, ok := e.attempts[attemptID]; ok {
		pub := publication
		view.Publish = &pub
		e.syncAttemptIndex(view)
		e.draftMetaRev.Add(1)
	}
	if pr != nil {
		pr.dirty = true
		pr.historyRev++
	}
}

// deferAutoPost keeps a completed watch draft queued behind the hold that
// blocked its auto-post, with the structured reason recorded on the attempt.
// Only a watch draft of a repository that still has auto-post enabled may
// wait; anything else ends as a terminal skipped publication.
func (e *Engine) deferAutoPost(pr *prState, attemptID, draftID, head string, trigger policy.Trigger, reason string) {
	pub := state.Publication{Status: PublicationDeferred, Reason: reason}
	if isReadWait(policy.Reason(reason)) {
		pub.RetryAt = e.readStatus(pr.key.FullName(), "get_pr").Until
	}
	e.queueDeferred(pr, attemptID, draftID, head, trigger, pub)
}

func (e *Engine) queueDeferred(pr *prState, attemptID, draftID, head string, trigger policy.Trigger, pub state.Publication) {
	reason := pub.Reason
	if (trigger != policy.TriggerWatch && trigger != policy.TriggerBatchRetry) || !e.effectiveAutoPostForPR(pr) {
		if trigger != policy.TriggerWatch && trigger != policy.TriggerBatchRetry {
			reason = string(policy.ReasonManualRequest)
		} else {
			reason = ReasonAutoPostDisabled
		}
		e.recordPublication(pr, attemptID, draftID, state.Publication{Status: "skipped", Reason: reason})
		e.logf("attempt %s: auto-post skipped (%s)", attemptID, reason)
		return
	}
	// Record which account may resume this draft; a later restart or account
	// switch is judged against it.
	if pub.Account == "" {
		pub.Account = e.publishingAccount(attemptID)
	}
	e.recordPublication(pr, attemptID, draftID, pub)
	e.deferredDrafts()[attemptID] = deferredPublication{
		key: pr.key, draftID: draftID, head: head, trigger: trigger, account: pub.Account,
	}
	e.logf("attempt %s: auto-post deferred (%s)", attemptID, pub.Reason)
}

// Keep the displayed hold in step with policy without shortening a
// previously scheduled backoff or journaling the same decision every tick.
func (e *Engine) updateDeferredHold(pr *prState, id, reason string, retryAt time.Time) {
	view := e.attempts[id]
	if view == nil || view.Publish == nil || view.Publish.Status != PublicationDeferred {
		return
	}
	pub := *view.Publish
	if pub.RetryAt.After(e.clock.Now()) && pub.RetryAt.After(retryAt) {
		return
	}
	if pub.Reason == reason && pub.RetryAt.Equal(retryAt) {
		return
	}
	pub.Reason, pub.RetryAt = reason, retryAt
	e.recordPublication(pr, id, view.DraftID, pub)
}

// retryDeferredPublications re-evaluates every deferred auto-post. A cleared
// hold publishes through the normal publisher; a terminal change ends the
// deferral with a skipped publication that records the reason.
func (e *Engine) retryDeferredPublications(now time.Time) {
	if e.shutdown || e.recoveryFailed || len(e.deferred) == 0 {
		return
	}
	for _, id := range slices.Sorted(maps.Keys(e.deferred)) {
		d := e.deferred[id]
		pr := e.prs[d.key]
		if pr == nil || pr.publishing {
			continue
		}
		// A submitted review predates any new head or closure. Only
		// reconciliation may settle its remaining effects.
		draft, err := e.book.LoadDraft(d.draftID)
		if err == nil && draft.Posted != nil {
			if draft.PublishIntent == nil {
				e.recordPostedDeferred(pr, id, d.draftID, *draft.Posted)
			}
			continue
		}
		// For an unsent draft, report a confirmed closure before the
		// stale-draft cleanup it triggers.
		if pr.obs != nil {
			if pr.obs.State == "closed" {
				e.abandonDeferred(pr, id, d, string(policy.ReasonClosed))
				continue
			}
			if d.head != "" && !strings.EqualFold(pr.obs.HeadSHA, d.head) {
				e.abandonDeferred(pr, id, d, ReasonHeadChanged)
				continue
			}
			if pr.obs.Draft {
				e.abandonDeferred(pr, id, d, string(policy.ReasonDraftPR))
				continue
			}
		}
		// A cancel is final for this head: the user already decided the draft
		// must not go out, so a later retry must not revive it.
		if d.head != "" && strings.EqualFold(e.book.CanceledHead(d.key), d.head) {
			e.abandonDeferred(pr, id, d, ReasonCanceledHead)
			continue
		}
		// A hold that waiting cannot clear must not keep a draft queued: older
		// journals may still carry one.
		if view := e.attempts[id]; view != nil && view.Publish != nil && terminalReadHold(strings.TrimPrefix(view.Publish.Reason, "github_read_")) {
			e.abandonDeferred(pr, id, d, view.Publish.Reason)
			continue
		}
		// Local facts need no observation: a manually handled draft or a
		// disabled auto-post switch must end the deferral even while paused or
		// before the first poll, or the draft could be published later.
		switch {
		case err != nil:
			e.abandonDeferred(pr, id, d, ReasonDraftUnavailable)
			continue
		case draft.PublishIntent != nil:
			continue
		case draft.Status != store.DraftOpen:
			e.abandonDeferred(pr, id, d, ReasonDraftHandled)
			continue
		case draft.BlocksAutoPost() && !draft.CanWaitForRechecks():
			// An older journal may have deferred an independent failure.
			// End only the publication hold, leaving the handoff intact.
			delete(e.deferred, id)
			e.recordPublication(pr, id, d.draftID, incompletePublication(d.draftID, len(draft.PendingRechecks) > 0))
			continue
		}
		// An emergency stop or an account switch disables auto-post for
		// good. Queued drafts must not come back when it is re-enabled.
		if !e.cfg.AnyAutoPostEnabled() || (!e.cfg.EffectiveAutoPost(d.key.FullName()) && !e.cfg.HasAnyRouteAutoPostEnabled()) {
			e.abandonDeferred(pr, id, d, ReasonAutoPostDisabled)
			continue
		}
		// A draft may only resume under the account that produced it. An
		// account that cannot be confirmed is terminal; a missing current
		// identity keeps waiting for the first poll.
		if draft.Reply == nil {
			if d.account == "" {
				e.abandonDeferred(pr, id, d, ReasonAccountUnverified)
				continue
			}
			// Only the verified login may end a review draft; wait for the first
			// poll so a configured name cannot decide before identity is known.
			if strings.TrimSpace(e.me) == "" {
				continue
			}
			if reason := e.accountRefusal(d.account); reason != "" {
				e.abandonDeferred(pr, id, d, string(reason))
				continue
			}
		}
		// A cold start has no observation yet. Wait for the first poll
		// instead of reading the missing observation as a lost scope.
		if pr.obs == nil || pr.running != nil {
			continue
		}
		ok, reason := policy.ShouldAutoPost(e.input(pr, now), d.trigger)
		if !ok {
			if deferrableAutoPostReason(reason) {
				if len(draft.PendingRechecks) == 0 {
					e.updateDeferredHold(pr, id, string(reason), time.Time{})
				}
				continue
			}
			abandonReason := string(reason)
			if abandonReason == "" {
				abandonReason = ReasonAutoPostDisabled
			}
			e.abandonDeferred(pr, id, d, abandonReason)
			continue
		}
		if len(draft.PendingRechecks) > 0 || (draft.Reply == nil && e.hasPendingAuthRechecks(d.key)) {
			e.updateDeferredHold(pr, id, ReasonRecheckPending, time.Time{})
			continue
		}
		if id == d.draftID && draft.Reply != nil {
			if !draft.Reply.AutoPending {
				delete(e.deferred, id)
				continue
			}
			if draft.Reply.RetryAt.After(now) {
				e.watchRead(policy.GitHubReadStatus{Until: draft.Reply.RetryAt})
				continue
			}
		}
		if view := e.attempts[id]; view != nil && view.Publish != nil && view.Publish.RetryAt.After(now) {
			e.watchRead(policy.GitHubReadStatus{Until: view.Publish.RetryAt})
			continue
		}
		e.startAutoPost(pr, id, d.draftID, d.head, d.trigger, d.account)
	}
}

// recordPostedDeferred completes a deferral whose draft already carries a
// posted receipt. The receipt must never be overwritten by a later retry that
// only sees a non-open draft.
func (e *Engine) recordPostedDeferred(pr *prState, id, draftID string, rec store.PostRecord) {
	delete(e.deferred, id)
	if view, ok := e.attempts[id]; ok && view.Publish != nil && view.Publish.Status == "posted" {
		return
	}
	e.recordPublication(pr, id, draftID, state.Publication{
		Status:   "posted",
		ReviewID: rec.ReviewID,
		HTMLURL:  rec.HTMLURL,
	})
	e.logf("attempt %s: deferred auto-post already posted (%d)", id, rec.ReviewID)
}

// abandonDeferred ends a deferral with a terminal skipped publication that
// carries the structured reason.
func (e *Engine) abandonDeferred(pr *prState, id string, d deferredPublication, reason string) {
	delete(e.deferred, id)
	e.recordPublication(pr, id, d.draftID, state.Publication{Status: "skipped", Reason: reason})
	e.markObsoleteDraftStale(d.draftID, reason)
	e.logf("attempt %s: deferred auto-post abandoned (%s)", id, reason)
}

func (e *Engine) markObsoleteDraftStale(draftID, reason string) {
	if draftID == "" || e.book == nil {
		return
	}
	switch reason {
	case ReasonHeadChanged, string(policy.ReasonClosed), ReasonRepoMoved, ReasonCanceledHead:
	default:
		return
	}
	if err := e.book.MarkDraftStale(draftID); err != nil {
		e.logf("stale obsolete draft %s (%s): %v", draftID, reason, err)
	}
}

// Queue priority, quota and retry accounting remain manual. Only delivery
// uses watch eligibility, and only for requests with a persisted opt-in.
func publicationTrigger(trigger policy.Trigger, params *state.ReviewParams) policy.Trigger {
	if trigger == policy.TriggerManual && params != nil && params.FollowAutoPost {
		return policy.TriggerWatch
	}
	return trigger
}

// restoreDeferredPublications rebuilds the pending set from the attempt event
// stream so a restart resumes deferred auto-posts.
func (e *Engine) restoreDeferredPublications() {
	e.enqueueAutoReplies("")
	for _, id := range e.order {
		view := e.attempts[id]
		if view == nil || view.Publish == nil || view.Publish.Status != PublicationDeferred ||
			view.DraftID == "" {
			continue
		}
		delivery := publicationTrigger(view.Trigger, view.Params)
		if delivery != policy.TriggerWatch && delivery != policy.TriggerBatchRetry && delivery != triggerRecheck {
			continue
		}
		key, err := state.ParsePRKey(view.PR)
		if err != nil {
			continue
		}
		// An older journal may carry only the attempt's login.
		account := view.Publish.Account
		if account == "" {
			account = view.login
		}
		if account == "" {
			account = e.publishAccount()
		}
		e.deferredDrafts()[id] = deferredPublication{
			key: key, draftID: view.DraftID, head: view.Head, trigger: delivery, account: account,
		}
	}
}

func (e *Engine) enqueueAutoReplies(parent string) {
	for _, d := range e.book.PendingAutoReplies(parent) {
		k := state.NewPRKey(d.Owner, d.Repo, d.Number)
		account := strings.TrimSpace(e.me)
		if d.Reply != nil && strings.TrimSpace(d.Reply.Login) != "" {
			account = strings.TrimSpace(d.Reply.Login)
		}
		e.deferredDrafts()[d.ID] = deferredPublication{key: k, draftID: d.ID, head: d.HeadSHA, trigger: policy.TriggerWatch, account: account}
	}
}

// autoPostGate is the re-check a publication must pass right before a new
// publish intent starts. It reports why the gate refused.
type autoPostGate struct {
	// changed reports that the scope or observation moved under the attempt.
	// The draft stays eligible once the new scope settles.
	changed bool
	// observed reports that the live pull was recorded, so version carries
	// the pull version that matches the new observation.
	observed bool
	version  pullVersion
	// reason is the policy answer for the current scope.
	reason policy.Reason
	ok     bool
}

func (e *Engine) autoPostGate(pr *prState, key state.PRKey, version pullVersion, trigger policy.Trigger, head string, live *gh.PR, current store.Config) autoPostGate {
	if version != e.pullVersion(key) || e.prs[key] != pr {
		return autoPostGate{changed: true, reason: policy.Reason(ReasonScopeChanged)}
	}
	// A cancel recorded while the publication was queued is final for this
	// head, even when the hold that deferred it has just cleared.
	if head != "" && strings.EqualFold(e.book.CanceledHead(key), head) {
		return autoPostGate{reason: policy.Reason(ReasonCanceledHead)}
	}
	if live != nil {
		if !live.Matches(key.Owner, key.Repo, key.Number) {
			return autoPostGate{changed: true, reason: policy.Reason(ReasonScopeChanged)}
		}
		if live.State != "open" {
			return autoPostGate{reason: policy.ReasonClosed}
		}
		// The draft was written for one head. A live head that moved past it
		// can never be published.
		if head != "" && !strings.EqualFold(live.HeadSHA, head) {
			return autoPostGate{reason: policy.Reason(ReasonHeadChanged)}
		}
		if live.Draft {
			return autoPostGate{reason: policy.ReasonDraftPR}
		}
		if pr.obs == nil || !strings.EqualFold(live.HeadSHA, pr.obs.HeadSHA) {
			// The observation is behind the live pull. Record it and let the
			// next round decide with the settled scope.
			return autoPostGate{changed: true, reason: policy.Reason(ReasonScopeChanged)}
		}
		e.observeOpenPull(key, live.Pull(), e.clock.Now())
	}
	in := e.input(pr, e.clock.Now())
	ok, reason := policy.ShouldAutoPost(in, trigger)
	if ok && live != nil {
		// A new configuration may narrow permission before the next poll.
		// Keep the actor's veto above and resolve the same PR against both.
		in.Repo = e.watcher.Scope(current, in.RepoName)
		in.Routes = store.EffectiveRoutes(current)
		ctx := e.routeContextForPR(pr)
		// Poll observations can retain a previous reviewer list on the same
		// head. Only the live response may confirm a new rule's conditions.
		if !live.ReviewersKnown && ctx.ReviewersKnown {
			in.Pull = openObservation(nil, live.Pull(), in.Now)
			ctx.ReviewersKnown, ctx.RequestedReviewers = false, nil
		}
		in.AutoPost, _ = current.EffectiveAutoPostFor(ctx)
		ok, reason = policy.ShouldAutoPost(in, trigger)
		if (ok && !autoPostOverrideKnown(in.Routes, ctx)) || (!ok && deferrableAutoPostReason(reason)) {
			// The old policy would immediately retry this hold. Keep the draft local.
			ok, reason = false, ReasonScopeChanged
		}
	}
	out := autoPostGate{reason: reason, ok: ok}
	if live != nil {
		out.observed, out.version = true, e.pullVersion(key)
	}
	return out
}

// ShouldAutoPost checks the review action. An earlier rule without an
// action may still override auto_post. Never fall through an unknown
// condition to a more permissive repository or global default.
func autoPostOverrideKnown(routes []store.RouteConfig, ctx store.RouteContext) bool {
	if ctx.Me != "" && (ctx.ReviewersKnown || ctx.HasPostedDraft) {
		return true
	}
	for _, r := range routes {
		if r.AutoPost == nil && r.Action == "" {
			continue
		}
		switch store.MatchRouteConditionsState(r, ctx) {
		case store.RouteMatchYes:
			return true // first override or deciding action
		case store.RouteMatchIdentityUnknown, store.RouteMatchReviewersUnknown:
			return false
		}
	}
	return true
}

// settleAutoPost records the outcome of a refused publication gate. A hold
// that can still clear keeps the draft deferred; anything else ends it with a
// terminal skipped publication.
func (e *Engine) settleAutoPost(pr *prState, attemptID, draftID, head string, trigger policy.Trigger, gate autoPostGate, publication state.Publication) {
	if gate.changed || gate.reason == policy.Reason(ReasonShutdown) || deferrableAutoPostReason(gate.reason) {
		e.deferAutoPost(pr, attemptID, draftID, head, trigger, string(gate.reason))
		return
	}
	reason := string(gate.reason)
	if reason == "" {
		// policy names no reason when auto-post is switched off.
		reason = ReasonAutoPostDisabled
	}
	publication.Status = "skipped"
	publication.Reason = reason
	e.recordPublication(pr, attemptID, draftID, publication)
	e.markObsoleteDraftStale(draftID, reason)
	e.logf("attempt %s: auto-post skipped (%s)", attemptID, reason)
}

// gateRefusal turns a gate that could not be evaluated into a shutdown
// deferral. Any other evaluation error leaves the publication untouched.
func gateRefusal(err error) *autoPostGate {
	if errors.Is(err, ErrStopped) || errors.Is(err, context.Canceled) {
		return &autoPostGate{reason: policy.Reason(ReasonShutdown)}
	}
	return nil
}
