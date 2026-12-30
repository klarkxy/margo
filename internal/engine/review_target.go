package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
)

// ViaCLIRetry preserves the direct manual lane for jobs retry while enforcing
// the same review scope as other retries, including after a daemon restart.
const ViaCLIRetry = "cli_retry"

// ReviewTarget describes the operation the user actually saw. On cancellation
// an absent ID also matters: a new request must not follow an old attempt.
type ReviewTarget struct {
	Head          string `json:"head"`
	RequestID     string `json:"request_id,omitempty"`
	AttemptID     string `json:"attempt_id,omitempty"`
	LastAttemptID string `json:"last_attempt_id,omitempty"` // Only differs after a failed batch retry.
	Account       string `json:"account,omitempty"`
}

var ErrReviewChanged = fmt.Errorf("%w: review target changed; refresh the pull request", runner.ErrRefused)

// CancelTarget and RetryFailed check the target on the same actor turn as the
// mutation. An HTTP handler's snapshot is already too old for that purpose.
func (e *Engine) CancelTarget(ctx context.Context, k state.PRKey, target ReviewTarget) error {
	return e.cancelReview(ctx, k, &target)
}

func (e *Engine) RetryFailed(ctx context.Context, k state.PRKey, p state.ReviewParams, target ReviewTarget) (string, error) {
	receipt, err := e.RequestReceipt(ctx, k, p, "tray", &target)
	return receipt.AttemptID, err
}

func confirmedReviewAccount(req *state.Request) string {
	if req == nil {
		return ""
	}
	if req.Via == string(policy.TriggerBatchRetry) {
		return req.BatchAccount
	}
	return req.ReviewAccount()
}

func (e *Engine) matchesCancel(k state.PRKey, t ReviewTarget, head string) bool {
	pr := e.prs[k]
	if pr == nil || pr.publishing || e.recoveryFailed || !strings.EqualFold(t.Head, head) ||
		(t.RequestID == "" && t.AttemptID == "") || !e.receiptAccountMatches(t.Account) {
		return false
	}
	req := e.book.Request(k)
	if req == nil && t.RequestID != "" || req != nil && (req.ID == "" || req.ID != t.RequestID || !e.matchesRequestOwner(pr, req)) {
		return false
	}
	if t.Account != "" && e.me != "" && e.retryLogin() == "" {
		return false
	}
	if req != nil {
		retryAccount := req.RetryAccount
		if req.Via == string(policy.TriggerBatchRetry) {
			retryAccount = req.BatchAccount
		}
		if retryAccount != "" && !strings.EqualFold(retryAccount, e.retryLogin()) {
			return false
		}
	}
	running := pr.running
	if running == nil {
		return t.AttemptID == ""
	}
	if running.attempt.ID != t.AttemptID {
		return false
	}
	if running.cause == causeSuperseded {
		// The user saw both the replacement and its draining predecessor.
		return req != nil && running.attempt.RequestID != req.ID
	}
	return running.cause == "" && (req == nil || running.attempt.RequestID == req.ID)
}

// Account selection replaces the watcher client before the next accepted
// poll updates e.me. Do not admit a retry during that gap.
func (e *Engine) retryLogin() string {
	if w, ok := e.watcher.(interface {
		DiscoveryLogin() string
		DiscoveryIdentityExpired() bool
	}); ok && (w.DiscoveryIdentityExpired() || !strings.EqualFold(w.DiscoveryLogin(), e.me)) {
		return ""
	}
	if c := e.readClient(); c != nil && c.User != "" && !strings.EqualFold(c.User, e.me) {
		return ""
	}
	return e.me
}

// A failed batch can leave the earlier watch failure authoritative. Both
// the displayed failure and the latest result must belong to this account.
func (e *Engine) retryEligible(pr *prState, v *PRView) bool {
	if v.State != "open" || v.Head == "" || v.Request != nil || v.Running != nil || v.Publishing || pr.ready || e.recoveryFailed {
		return false
	}
	valid := func(a *AttemptView) bool {
		return a != nil && strings.EqualFold(a.Head, v.Head) && e.currentOwner(pr, a) &&
			(a.Outcome == state.OutcomeFailed || a.Outcome == state.OutcomeTimedOut) && a.ErrorClass != policy.ErrClassTooLarge
	}
	failure := v.Current.LastFailure
	return valid(failure) && v.Last != nil && (v.Last.ID == failure.ID || v.Last.Trigger == policy.TriggerBatchRetry && valid(v.Last))
}

func (e *Engine) matchesFailure(k state.PRKey, t ReviewTarget) bool {
	// Older clients confirm a single, latest failure.
	lastID := t.LastAttemptID
	if lastID == "" {
		lastID = t.AttemptID
	}
	pr := e.prs[k]
	if e.recoveryFailed || t.RequestID != "" || t.AttemptID == "" || t.Head == "" ||
		t.Account == "" || !strings.EqualFold(t.Account, e.retryLogin()) ||
		pr == nil || pr.obs == nil || !strings.EqualFold(pr.obs.HeadSHA, t.Head) || pr.lastFinishedID != lastID ||
		strings.EqualFold(e.book.CanceledHead(k), t.Head) {
		return false
	}
	deferred := e.deferredAttempts()
	if deferred[t.AttemptID] || deferred[lastID] {
		return false
	}
	// A scheduled automatic retry, a changed policy or a newer run can make
	// the last failure historical even before another attempt starts.
	current := e.buildPRView(pr).Current
	return current.RetryEligible != nil && *current.RetryEligible && current.LastFailure.ID == t.AttemptID
}
