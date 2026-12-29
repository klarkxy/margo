package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
)

// ReviewReceipt identifies a manual request across admission, retries and
// restarts. AttemptID is empty while the scheduler is waiting for capacity.
type ReviewReceipt struct {
	PR        state.PRKey `json:"pr"`
	RequestID string      `json:"request_id"`
	AttemptID string      `json:"attempt_id"`
	Account   string      `json:"account,omitempty"`
	Reused    bool        `json:"reused,omitempty"`
}

func (e *Engine) receipt(k state.PRKey, id string, reused bool) ReviewReceipt {
	r := ReviewReceipt{PR: k, RequestID: id, Account: e.displayLogin(), Reused: reused}
	if pr := e.prs[k]; pr != nil && pr.running != nil {
		a := pr.running.attempt
		if a.Trigger == policy.TriggerManual && a.RequestID == id {
			r.AttemptID = a.ID
		}
	}
	return r
}

// A new CLI review can start before discovery finishes when startup
// verified the login and the live watcher still owns that identity.
// Replays of a confirmed failure require discovery as before.
func (e *Engine) requestLogin(req *state.Request) string {
	if e.me == "" && req.Account != "" && req.RetryAccount == "" && req.RetryAttemptID == "" &&
		e.initialLogin != "" && e.receiptAccountMatches(req.Account) {
		return e.initialLogin
	}
	return e.retryLogin()
}

func (e *Engine) receiptAccountMatches(account string) bool {
	if account != "" && !strings.EqualFold(account, e.displayLogin()) {
		return false
	}
	// The watcher can replace the client before the actor observes login.
	if e.me != "" {
		return e.retryLogin() != ""
	}
	if w, ok := e.watcher.(interface {
		DiscoveryLogin() string
		DiscoveryIdentityExpired() bool
	}); ok {
		login := w.DiscoveryLogin()
		client := e.readClient()
		return !w.DiscoveryIdentityExpired() && (login == "" || strings.EqualFold(login, e.initialLogin)) &&
			client != nil && (e.initialLogin == "" || strings.EqualFold(client.User, e.initialLogin))
	}
	return true
}

// Before discovery, keep the same opaque host and read identity as preflight.
// Only the pending marker goes to disk. A restart cannot establish ownership
// of an unbound request from a PR number alone.
func (e *Engine) matchesRequestOwner(pr *prState, req *state.Request) bool {
	if pr == nil || !e.receiptAccountMatches(req.ReviewAccount()) {
		return false
	}
	if !req.AwaitingAccount {
		return true
	}
	origin := pr.requestOrigin
	if origin == nil || origin.requestID != req.ID {
		return false
	}
	current := e.pullVersion(pr.key)
	return origin.host == current.host && origin.identity == current.identity
}

func (e *Engine) bindRequestAccount(pr *prState) {
	req := e.book.Request(pr.key)
	if req == nil || !req.AwaitingAccount || req.ID != pr.requestOrigin.requestID {
		pr.requestOrigin = nil
		return
	}
	if !e.matchesRequestOwner(pr, req) {
		return
	}
	req.Account, req.AwaitingAccount = e.me, false
	if err := e.book.SetRequest(pr.key, *req); err != nil {
		e.logf("bind request %s: %v", pr.key, err)
		return
	}
	pr.requestOrigin, pr.dirty = nil, true
}

// CLI retry explicitly selects a historical attempt. Check the source in
// the actor before reusing its parameters, including its request if present.
func (e *Engine) matchesCLIRetry(k state.PRKey, t ReviewTarget, params state.ReviewParams) bool {
	pr, a := e.prs[k], e.attempts[t.AttemptID]
	if e.recoveryFailed || pr == nil || a == nil || a.PR != k.String() || a.RequestID != t.RequestID ||
		a.Outcome == "" || a.ErrorClass == policy.ErrClassTooLarge || !strings.EqualFold(a.Head, t.Head) ||
		!e.receiptAccountMatches(t.Account) {
		return false
	}
	if pr.obs != nil && t.Head != "" && !strings.EqualFold(pr.obs.HeadSHA, t.Head) {
		return false
	}
	var original state.ReviewParams
	if a.Params != nil {
		original = *a.Params
	}
	original.Fresh = params.Fresh
	original.FollowAutoPost = false
	return original == params && e.currentOwner(pr, a)
}

// ReviewProgress distinguishes a pending retry from its finished predecessor.
// Target is included only while a conditional cancellation is possible.
type ReviewProgress struct {
	PR          state.PRKey   `json:"pr"`
	RequestID   string        `json:"request_id"`
	Account     string        `json:"account,omitempty"`
	State       string        `json:"state"`
	Reason      policy.Reason `json:"reason,omitempty"`
	RequestedAt time.Time     `json:"requested_at,omitempty,omitzero"`
	NextAt      time.Time     `json:"next_at,omitempty,omitzero"`
	Attempt     *AttemptView  `json:"attempt,omitempty"`
	Target      *ReviewTarget `json:"target,omitempty"`
}

var ErrReviewIdentityPending = errors.New("review account verification pending")

var ErrRequestGone = fmt.Errorf("%w: review request was cleared, replaced or belongs to another account", runner.ErrRefused)

// ReviewRequest reads the durable pending request and the most recently
// started matching attempt together. Never infer ownership from a PR's Last.
func (e *Engine) ReviewRequest(ctx context.Context, id string) (ReviewProgress, error) {
	if !state.ValidRequestID(id) {
		return ReviewProgress{}, ErrRequestGone
	}
	return callActor(e, ctx, func() (ReviewProgress, error) {
		var key state.PRKey
		last := e.attempts[e.lastByRequest[id]]
		if last != nil {
			var err error
			key, err = state.ParsePRKey(last.PR)
			if err != nil || last.RequestID != id || last.Trigger != policy.TriggerManual {
				return ReviewProgress{}, ErrRequestGone
			}
		} else {
			// No start event yet. Only scan current in-memory requests, never the journal
			// or a cloned public snapshot.
			for candidate, pending := range e.prs {
				if req := e.book.Request(candidate); req != nil && req.ID == id && pending != nil {
					key = candidate
					break
				}
			}
		}
		pr := e.prs[key]
		if pr == nil || e.recoveryFailed {
			return ReviewProgress{}, ErrRequestGone
		}
		req := e.book.Request(key)
		// Default credentials may have no verified login yet, even when
		// journal replay is complete. Reveal no work or cancellation target
		// until discovery confirms the owner of this exact receipt.
		if e.displayLogin() == "" && (last != nil && last.login != "" ||
			req != nil && req.ID == id && req.ReviewAccount() != "") {
			return ReviewProgress{}, ErrReviewIdentityPending
		}
		if !e.receiptAccountMatches("") || last != nil && !e.currentOwner(pr, last) {
			return ReviewProgress{}, ErrRequestGone
		}
		out := ReviewProgress{PR: key, RequestID: id, Account: e.displayLogin()}
		if last != nil {
			copy := *last
			out.Attempt = &copy
		}
		// A repository hold can delay clearing an already settled request.
		settled := last != nil && (last.Outcome == state.OutcomeSucceeded || last.Outcome == state.OutcomeTimedOut)
		if req == nil || req.ID != id || settled {
			if last == nil || last.Outcome == "" {
				return ReviewProgress{}, ErrRequestGone
			}
			out.State = "finished"
			return out, nil
		}
		if requestTrigger(req) != policy.TriggerManual || !e.matchesRequestOwner(pr, req) {
			return ReviewProgress{}, ErrRequestGone
		}
		out.RequestedAt = req.RequestedAt
		out.State, out.Reason, out.NextAt = "queued", pr.decision.Reason, pr.decision.At
		target := ReviewTarget{RequestID: id, Account: out.Account}
		if pr.obs != nil {
			target.Head = pr.obs.HeadSHA
		}
		if running := pr.running; running != nil && running.attempt.RequestID == id {
			target.AttemptID = running.attempt.ID
			out.State = "running"
		} else if last != nil {
			out.State = "retry"
		}
		if e.matchesCancel(key, target, target.Head) {
			out.Target = &target
		}
		return out, nil
	})
}
