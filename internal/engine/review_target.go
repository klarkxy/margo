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
	Head      string `json:"head"`
	RequestID string `json:"request_id,omitempty"`
	AttemptID string `json:"attempt_id,omitempty"`
	Account   string `json:"account,omitempty"`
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
	running := pr.running
	if running == nil {
		return t.AttemptID == ""
	}
	return running.cause == "" && running.attempt.ID == t.AttemptID &&
		(req == nil || running.attempt.RequestID == req.ID)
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
	return e.me
}

func (e *Engine) matchesFailure(k state.PRKey, t ReviewTarget) bool {
	pr := e.prs[k]
	if e.recoveryFailed || t.RequestID != "" || t.AttemptID == "" || t.Head == "" ||
		t.Account == "" || !strings.EqualFold(t.Account, e.retryLogin()) ||
		pr == nil || pr.obs == nil || pr.obs.State != "open" || !strings.EqualFold(pr.obs.HeadSHA, t.Head) ||
		pr.running != nil || pr.publishing || pr.ready || pr.lastFinishedID != t.AttemptID ||
		e.book.Request(k) != nil || strings.EqualFold(e.book.CanceledHead(k), t.Head) || e.deferredAttempts()[t.AttemptID] {
		return false
	}
	last := e.attempts[t.AttemptID]
	if last == nil || !strings.EqualFold(last.Head, t.Head) || !e.currentOwner(pr, last) ||
		(last.Outcome != state.OutcomeFailed && last.Outcome != state.OutcomeTimedOut) || last.ErrorClass == policy.ErrClassTooLarge {
		return false
	}
	// A scheduled automatic retry, a changed policy or a newer run can make
	// the last failure historical even before another attempt starts.
	current := e.buildPRView(pr).Current
	return current.State == "failed" && current.LastFailure != nil && current.LastFailure.ID == t.AttemptID
}
