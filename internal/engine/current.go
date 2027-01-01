package engine

import (
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// RunStatus describes the current decision independently of paged history.
// Attempts includes durable preflight failures and a matching live execution.
type RunStatus struct {
	Retry         int          `json:"retry,omitempty"`
	RetryLimit    int          `json:"retry_limit,omitempty"`
	RetryEligible *bool        `json:"retry_eligible,omitempty"` // Only set for a failed run.
	State         string       `json:"state"`
	Attempts      int          `json:"attempts"`
	LastFailure   *AttemptView `json:"last_failure,omitempty"`
	Latest        *AttemptView `json:"latest,omitempty"`
	NextAt        time.Time    `json:"next_at,omitempty,omitzero"`
	Reason        string       `json:"reason,omitempty"`
}

type runKey struct {
	head, request string
	trigger       policy.Trigger
}

func (attempt *AttemptView) Canceled() bool {
	return attempt != nil && (attempt.Outcome == state.OutcomeStopped || attempt.Outcome == state.OutcomeFailed && attempt.ErrorClass == policy.ErrClassCanceled)
}

type runHistory struct {
	count           int
	latest, failure string
}

// Each PR owns an index over its append-only policy summaries. The identity
// boundary is a start position, so late completions cannot cross it.
type runIndex struct {
	login          string
	client         *gh.Client
	token          string
	first, indexed int
	byRun          map[runKey]runHistory
	byHead         map[string]runKey
}

func (e *Engine) displayLogin() string {
	if e.me != "" {
		return e.me
	}
	return e.initialLogin
}

func (e *Engine) liveClient() (*gh.Client, string) {
	c := e.readClient()
	if c == nil {
		return nil, ""
	}
	return c, c.CurrentToken()
}

func (e *Engine) sameLiveClient(a *AttemptView) bool {
	c, tok := e.liveClient()
	if a.client != c {
		return false
	}
	return a.token == "" || tok == "" || a.token == tok
}

// An untagged event can only be attributed within the current process while
// the active GitHub client and identity boundary remain unchanged.
// Keep all events in policy summaries and history, including legacy records.
func (e *Engine) currentOwner(pr *prState, a *AttemptView) bool {
	if a == nil {
		return false
	}
	pos := e.attemptPositions[a.ID]
	if pos < pr.runs.first {
		return false
	}
	owner := a.login
	if owner == "" {
		owner = a.boundLogin
	}
	if owner == "" {
		if pos < e.replayedAttempts || !e.sameLiveClient(a) {
			return false
		}
		if e.me != "" {
			a.boundLogin = e.me
		}
		return true
	}
	return strings.EqualFold(owner, e.displayLogin())
}

func (e *Engine) bindUntaggedAttempts(login string) {
	if login == "" {
		return
	}
	for _, pr := range e.prs {
		bind := func(id string) {
			a := e.attempts[id]
			if a == nil || a.login != "" || a.boundLogin != "" {
				return
			}
			pos := e.attemptPositions[id]
			if pos < pr.runs.first || pos < e.replayedAttempts || !e.sameLiveClient(a) {
				return
			}
			a.boundLogin = login
		}
		if pr.running != nil {
			bind(pr.running.attempt.ID)
		}
		for _, s := range pr.summaries {
			bind(s.ID)
		}
	}
}

func legacyUntagged(a *AttemptView) bool {
	// A missing journal login can still have an owner bound by discovery
	// or identified by publication. Such evidence is not a legacy fallback.
	return a != nil && a.reviewLogin() == ""
}

func requestTrigger(req *state.Request) policy.Trigger {
	if req.Via == string(policy.TriggerBatchRetry) {
		return policy.TriggerBatchRetry
	}
	return policy.TriggerManual
}

func (e *Engine) runHistory(pr *prState, v *PRView) runHistory {
	idx := &pr.runs
	login := e.displayLogin()
	client, token := e.liveClient()
	if !strings.EqualFold(idx.login, login) || idx.client != client || idx.token != token {
		*idx = runIndex{first: idx.first, login: login, client: client, token: token}
	}
	for _, a := range pr.summaries[idx.indexed:] {
		if !e.currentOwner(pr, e.attempts[a.ID]) {
			continue
		}
		if idx.byRun == nil {
			idx.byRun = make(map[runKey]runHistory)
			idx.byHead = make(map[string]runKey)
		}
		k := runKey{strings.ToLower(a.Head), a.RequestID, a.Trigger}
		// Legacy manual requests have no ID. Only replay can introduce one,
		// and policy uses its creation time as the sequence boundary.
		if req := v.Request; req != nil && req.ID == "" && a.Trigger == policy.TriggerManual && a.StartedAt.Before(req.RequestedAt) {
			continue
		}
		h := idx.byRun[k]
		h.count++
		if h.latest == "" || e.attemptPositions[a.ID] > e.attemptPositions[h.latest] {
			h.latest = a.ID
		}
		if a.Outcome == state.OutcomeFailed || a.Outcome == state.OutcomeTimedOut {
			if h.failure == "" || e.attemptPositions[a.ID] > e.attemptPositions[h.failure] {
				h.failure = a.ID
			}
		}
		prior := idx.byRun[idx.byHead[k.head]].latest
		if prior == "" || e.attemptPositions[a.ID] > e.attemptPositions[prior] {
			idx.byHead[k.head] = k
		}
		idx.byRun[k] = h
	}
	idx.indexed = len(pr.summaries)
	head := strings.ToLower(v.Head)
	if req := v.Request; req != nil {
		if head == "" {
			head = strings.ToLower(req.Head)
		}
		k := runKey{head, req.ID, requestTrigger(req)}
		return idx.byRun[k]
	}
	if head == "" {
		return runHistory{}
	}
	if pr.decision.Trigger == policy.TriggerWatch || v.Running != nil && v.Running.Trigger == policy.TriggerWatch && strings.EqualFold(v.Running.Head, head) {
		return idx.byRun[runKey{head: head, trigger: policy.TriggerWatch}]
	}
	// The controlling failure can predate a newer batch or a shorter
	// manual request. Resolve it only inside this owner's run index.
	if id := pr.decision.FailedAttemptID; (v.Reason == policy.ReasonFailed || v.Reason == policy.ReasonRetryBackoff) &&
		id != "" && idx.byRun[idx.byHead[head]].failure != id {
		for n := len(pr.summaries) - 1; n >= 0; n-- {
			a := pr.summaries[n]
			if a.ID != id {
				continue
			}
			if strings.EqualFold(a.Head, head) && e.currentOwner(pr, e.attempts[id]) {
				h := idx.byRun[runKey{head, a.RequestID, a.Trigger}]
				if h.failure == id {
					return h
				}
			}
			break
		}
	}
	return idx.byRun[idx.byHead[head]]
}

const retryTimeExhausted = "retry_time_exhausted"

func (e *Engine) currentRun(pr *prState, v *PRView) *RunStatus {
	h := e.runHistory(pr, v)
	s := &RunStatus{State: "unknown", Reason: string(v.Reason), Attempts: h.count}
	if a, ok := e.attemptByID(h.latest); ok {
		s.Latest = &a
	}
	if a, ok := e.attemptByID(h.failure); ok {
		s.LastFailure = &a
	}
	if a := v.Running; e.currentOwner(pr, a) &&
		(v.Head == "" || strings.EqualFold(a.Head, v.Head)) &&
		(v.Request == nil || a.Trigger == requestTrigger(v.Request) && pr.running.attempt.RequestID == v.Request.ID && (v.Request.ID != "" || !a.StartedAt.Before(v.Request.RequestedAt))) {
		s.State, s.Reason, s.Latest = "running", "", a
		if a.Retry > 0 {
			s.Retry, s.RetryLimit = a.Retry, policy.EffectiveMaxRetries(e.settings)
		}
		s.Attempts++
		return s
	}
	if v.Action == policy.ActionWait && v.At.After(e.clock.Now()) {
		s.NextAt = v.At
	}
	switch {
	case v.Request == nil && e.publishFailed(s.Latest):
		s.State, s.Reason, s.NextAt = "publish", "publish_failed", time.Time{}
	case isReadWait(v.Reason):
		s.State = "github"
	case v.Reason == policy.ReasonChecksUnknown, v.Reason == policy.ReasonChecksFailed, v.Reason == policy.ReasonChecksPending:
		s.State = "ci"
	case v.Reason == policy.ReasonVerificationPending, v.Reason == policy.ReasonIdentityUnknown,
		v.Reason == policy.ReasonReviewersUnknown, v.Reason == policy.ReasonScanUnverified,
		v.Reason == policy.ReasonPartialDiscovery, v.Reason == policy.ReasonPersistenceFailed,
		v.Reason == policy.ReasonAccessBlocked, v.Reason == policy.ReasonModelResolveError, v.VerificationPending && v.Request == nil:
		s.State = "verify"
	case v.Reason == policy.ReasonFailed:
		if s.Latest != nil && s.Latest.ID == pr.decision.InterruptedBudgetID && s.Latest.Outcome == state.OutcomeInterrupted {
			s.State, s.Reason = "failed", retryTimeExhausted
		} else if s.LastFailure != nil && s.LastFailure.ID == pr.decision.FailedAttemptID && pr.decision.FailedAttemptID != "" {
			s.State = "failed"
		} else if e.me != "" && pr.decision.FailedAttemptID != "" {
			if failed, ok := e.attemptByID(pr.decision.FailedAttemptID); ok && legacyUntagged(&failed) && (failed.Outcome == state.OutcomeFailed || failed.Outcome == state.OutcomeTimedOut) {
				s.State = "failed"
				s.LastFailure = &failed
				if s.Latest == nil {
					s.Latest = &failed
				}
			} else {
				s.Reason = ""
			}
		} else {
			s.Reason = ""
		}
	case v.Reason == policy.ReasonAlreadyReviewed:
		if v.Last == nil || s.Latest != nil && s.Latest.Outcome == state.OutcomeSucceeded ||
			e.me != "" && (legacyUntagged(v.Last) && v.Last.Outcome == state.OutcomeSucceeded ||
				v.Head != "" && (legacyUntagged(v.Last) || e.currentOwner(pr, v.Last)) &&
					(!strings.EqualFold(v.Last.Head, v.Head) || e.book.CoveredHeads(pr.key)[strings.ToLower(v.Head)])) {
			s.State = "done"
		}
	case v.Action == policy.ActionIdle:
		// Clearing a finished manual request restores the watch policy, not the run result.
		if a := s.Latest; v.Reason == policy.ReasonNotWatched && v.Request == nil &&
			a != nil && a.Trigger == policy.TriggerManual && v.Last != nil && v.Last.ID == a.ID {
			switch a.Outcome {
			case state.OutcomeSucceeded:
				s.State, s.Reason = "done", ""
				return s
			case state.OutcomeFailed, state.OutcomeTimedOut:
				s.State, s.Reason = "failed", string(policy.ReasonFailed)
				return s
			case state.OutcomeInterrupted:
				if policy.ManualRetryTimeExhausted(pr.summaries, a.ID, e.settings.JobTimeout) {
					s.State, s.Reason = "failed", retryTimeExhausted
					return s
				}
			}
		}
		if v.Head != "" || v.Reason == policy.ReasonClosed {
			s.State = "filtered"
		}
	case v.Action == policy.ActionRun && pr.detail != nil && !pr.detail.canceled:
		s.State, s.Reason = "verify", string(policy.ReasonVerificationPending)
	case v.Reason == policy.ReasonRetryBackoff || pr.decision.Retry > 0:
		// A replayed failure without a login can delay the first watch,
		// but it cannot establish ownership. Older clients also read Last.
		if e.legacyWatchDelay(pr, v, s.NextAt) {
			v.Last = nil
			if e.retryLogin() != "" {
				return &RunStatus{State: "retry", Reason: s.Reason, NextAt: s.NextAt}
			}
			return &RunStatus{State: "unknown"}
		}
		// Policy retains attempts across identity changes. Only expose a retry
		// when the failure that drove that sequence belongs to this run.
		if s.LastFailure == nil || !retryFromFailure(pr.summaries, v, s.LastFailure.ID, pr.decision.FailedAttemptID) {
			s.Reason, s.NextAt = "", time.Time{}
			break
		}
		s.State = "retry"
		s.Retry, s.RetryLimit = pr.decision.Retry, policy.EffectiveMaxRetries(e.settings)
	case v.Action == policy.ActionRun || v.Action == policy.ActionWait:
		s.State = "candidate"
	}
	return s
}

func (e *Engine) legacyWatchDelay(pr *prState, v *PRView, next time.Time) bool {
	d := pr.decision
	if v.Reason != policy.ReasonRetryBackoff || next.IsZero() || d.Retry != 0 || d.FailedAttemptID == "" ||
		v.Request != nil || v.Running != nil || v.Head == "" {
		return false
	}
	pos, ok := e.attemptPositions[d.FailedAttemptID]
	a := e.attempts[d.FailedAttemptID]
	return ok && pos >= pr.runs.first && pos < e.replayedAttempts && legacyUntagged(a) && a.boundLogin == "" &&
		strings.EqualFold(a.PR, pr.key.String()) && strings.EqualFold(a.Head, v.Head) &&
		(a.Trigger == policy.TriggerManual || a.Trigger == policy.TriggerBatchRetry) &&
		(a.Outcome == state.OutcomeFailed || a.Outcome == state.OutcomeTimedOut)
}

func retryFromFailure(history []policy.AttemptSummary, v *PRView, id, explicitID string) bool {
	// A cleared manual request can delay the first watch. Bind that
	// wait to the same owner's failure rather than a nonexistent watch.
	if explicitID != "" {
		return id == explicitID
	}
	for i := len(history) - 1; i >= 0; i-- {
		a := history[i]
		if req := v.Request; req != nil {
			if a.Trigger != requestTrigger(req) || (req.ID != "" && a.RequestID != req.ID) || (req.ID == "" && a.StartedAt.Before(req.RequestedAt)) {
				continue
			}
		} else if a.Trigger != policy.TriggerWatch || !strings.EqualFold(a.Head, v.Head) {
			continue
		}
		return a.ID == id
	}
	return false
}

func (e *Engine) publishFailed(a *AttemptView) bool {
	if a == nil || a.Publish == nil || a.Publish.Status != "failed" {
		return false
	}
	if a.DraftID == "" {
		return true
	}
	d, err := e.book.LoadDraft(a.DraftID)
	return err != nil || d.Status != store.DraftDiscarded && (d.Status != store.DraftPosted || d.PublishIntent != nil)
}
