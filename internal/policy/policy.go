package policy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type Action string

const (
	ActionIdle Action = "idle"
	ActionWait Action = "wait"
	ActionRun  Action = "run"
)

type Trigger string

const (
	TriggerWatch      Trigger = "watch"
	TriggerManual     Trigger = "manual"
	TriggerBatchRetry Trigger = "batch_retry"
)

type Reason string

const (
	ReasonVerificationPending Reason = "verification_pending"
	ReasonClosed              Reason = "closed"
	ReasonAccessBlocked       Reason = "access_blocked"
	ReasonHeld                Reason = "held"
	ReasonPartialDiscovery    Reason = "partial_discovery"
	ReasonPersistenceFailed   Reason = "persistence_failed"
	ReasonScanUnverified      Reason = "scan_unverified"
	ReasonNotWatched          Reason = "not_watched"
	ReasonIdentityUnknown     Reason = "identity_unknown"
	ReasonReviewersUnknown    Reason = "reviewers_unknown"
	ReasonWhoMismatch         Reason = "who_mismatch"
	ReasonDraftPR             Reason = "draft_pr"
	ReasonAuthorNotAllowed    Reason = "author_not_allowed"
	ReasonRuleReview          Reason = "rule_review"
	ReasonRuleSkip            Reason = "rule_skip"
	ReasonNoRuleMatched       Reason = "no_rule_matched"
	ReasonLockedNoAccess      Reason = "locked_no_access"
	ReasonAlreadyReviewed     Reason = "already_reviewed"
	ReasonFailed              Reason = "failed"
	ReasonCanceled            Reason = "canceled"
	ReasonRetryBackoff        Reason = "retry_backoff"
	ReasonDebounce            Reason = "debounce"
	ReasonChecksUnknown       Reason = "checks_unknown"
	ReasonChecksPending       Reason = "checks_pending"
	ReasonChecksFailed        Reason = "checks_failed"
	ReasonPaused              Reason = "paused"
	ReasonBreakerOpen         Reason = "breaker_open"
	ReasonQuotaHour           Reason = "quota_hour"
	ReasonQuotaDay            Reason = "quota_day"
	ReasonTokenBudgetGlobal   Reason = "token_budget_global"
	ReasonTokenBudgetOwner    Reason = "token_budget_owner"
	ReasonTokenBudgetRepo     Reason = "token_budget_repo"
	ReasonModelResolveError   Reason = "model_resolve_error"
	ReasonReady               Reason = "ready"
	ReasonManualRequest       Reason = "manual_request"
)

type StopScope string

const (
	StopWatch StopScope = "watch"
	StopAll   StopScope = "all"
)

type ErrorClass string

const (
	ErrClassProviderTransient     ErrorClass = "provider_transient"
	ErrClassProviderQuota         ErrorClass = "provider_quota"
	ErrClassProviderStreamBreaker ErrorClass = "provider_stream_breaker"
	ErrClassGitHubTransient       ErrorClass = "github_transient"
	ErrClassIncompleteRetry       ErrorClass = "incomplete_retry"
	ErrClassProviderRejected      ErrorClass = "provider_rejected"
	ErrClassTimeout               ErrorClass = "timeout"
	ErrClassUnverified            ErrorClass = "pr_unverified"
	ErrClassRefused               ErrorClass = "refused"
	ErrClassTooLarge              ErrorClass = "too_large"
	ErrClassCanceled              ErrorClass = "canceled"
	ErrClassHandoff               ErrorClass = "handoff"
	ErrClassModelCapacity         ErrorClass = "model_capacity"
	ErrClassInternal              ErrorClass = "internal"
)

type RepoScope struct {
	AutoHoldReason string
	Watched        bool
	Blocked        bool
	Hold           bool
	WriteReview    bool
}

type Observation struct {
	BaseRef, BaseSHA   string
	State              string
	Draft, Locked      bool
	Author             string
	AuthorAssociation  string
	ReviewersKnown     bool
	RequestedReviewers []string
	HeadSHA            string
	HeadSeenAt         time.Time
}

type Checks struct {
	State          gh.ChecksState
	Failed         bool      // query failed, not a failed CI conclusion
	At             time.Time // last result or retryable lookup failure
	Failures       int
	FirstFailure   time.Time
	RetryNotBefore time.Time
}

type DocFacts struct {
	Tracked        bool
	HasPostedDraft bool
	ReviewedHeads  map[string]bool
	CoveredHeads   map[string]bool
}

type AttemptSummary struct {
	ID             string
	Head           string
	Trigger        Trigger
	Retry          int
	RetryNotBefore time.Time
	RetryScope     *state.RetryScope
	Model          string
	RequestID      string
	Outcome        string
	UserCanceled   bool
	FreshPending   bool
	ErrorClass     ErrorClass
	StartedAt      time.Time
	FinishedAt     time.Time
	JobTimeout     time.Duration // Actual cap set at start. Zero for legacy journal entries.

	PreflightOnly bool // EvPreflightFailed has no corresponding review start.
}

type TokenBudget struct {
	GlobalUsed int64
	OwnerUsed  int64
	OwnerLimit int64
	RepoUsed   int64
	RepoLimit  int64
}

type Input struct {
	RecheckRetryCI      bool
	VerificationPending bool
	Now                 time.Time
	Settings            store.WatchSettings
	Routes              []store.RouteConfig
	RepoName            string
	AutoPost            bool
	Me                  string
	Paused              bool
	Repo                RepoScope
	Pull                *Observation
	Checks              *Checks
	Doc                 DocFacts
	LastFinishedID      string
	Attempts            []AttemptSummary
	Request             *state.Request

	WatchStarts      []time.Time
	BreakerOpenUntil time.Time
	TargetCandidates []string
	TokenBudget      TokenBudget
}

type Decision struct {
	FailedAttemptID     string // Evidence for failure or a first watch delayed by an explicit failure.
	InterruptedBudgetID string // Exhausted on an interruption with no failed attempt to cite.

	Action           Action
	Reason           Reason
	RuleReason       Reason
	MatchedRuleIndex int // -1 when no review rule matched
	MatchedRuleName  string
	Trigger          Trigger
	Head             string
	RequestID        string
	Params           state.ReviewParams
	Retry            int
	RetryTimeLimit   time.Duration // Remaining execution time when shorter than the job timeout.
	At               time.Time

	NeedChecks   bool
	Tracked      bool
	Eligible     bool
	Stop         StopScope
	ClearRequest bool
}

const MaxRetries = 3
const ChecksPendingLimit = 30 * time.Minute

func EffectiveMaxRetries(settings store.WatchSettings) int {
	if settings.MaxRetriesSet {
		if settings.MaxRetries < 0 {
			return 0
		}
		return settings.MaxRetries
	}
	if settings.MaxRetries > 0 {
		return settings.MaxRetries
	}
	return MaxRetries
}

// CheckInterval keeps even an invalid/zero polling interval from busy-looping.
func CheckInterval(interval time.Duration) time.Duration {
	if interval <= 0 {
		return time.Minute
	}
	return interval
}

// RecordChecks records consecutive failures for one head and identity only.
// An API error never means GitHub confirmed the absence of checks.
func RecordChecks(previous *Checks, result gh.ChecksState, err error, now time.Time) *Checks {
	c := &Checks{State: result, Failed: err != nil, At: now}
	if err == nil && result != gh.ChecksFailed {
		return c
	}
	c.FirstFailure, c.Failures = now, 1
	if previous != nil && previous.Failures > 0 {
		c.FirstFailure, c.Failures = previous.FirstFailure, previous.Failures+1
	}
	var api *gh.APIError
	if errors.As(err, &api) {
		c.RetryNotBefore = api.RetryNotBefore(now)
	}
	return c
}

func (c *Checks) retryChecks(d Decision, now time.Time, interval time.Duration) Decision {
	d.Action, d.Reason = ActionWait, ReasonChecksUnknown
	if c.State == gh.ChecksFailed {
		d.Reason = ReasonChecksFailed
	}
	delay := CheckInterval(interval)
	for i := 1; i < c.Failures && delay < time.Hour; i++ {
		delay = min(2*delay, time.Hour)
	}
	due := c.At.Add(delay)
	if c.RetryNotBefore.After(due) {
		due = c.RetryNotBefore
	}
	// Avoid polling a permanently failing head for the lifetime of the PR.
	deadline := c.FirstFailure.Add(24 * time.Hour)
	if !c.FirstFailure.IsZero() && (!now.Before(deadline) || !due.Before(deadline)) {
		d.Action = ActionIdle
		return d
	}
	d.At, d.NeedChecks = due, !now.Before(due)
	return d
}

func effectivePolicyRules(in Input) []store.RouteConfig {
	if in.Routes != nil {
		return in.Routes
	}
	if in.Settings.Routes != nil {
		return in.Settings.Routes
	}
	if in.Settings.Who != "" || in.Settings.Authors != nil {
		if rule, ok := store.LegacyWatchRule(in.Settings.Who, in.Settings.Authors); ok {
			return []store.RouteConfig{rule}
		}
		return []store.RouteConfig{}
	}
	return nil
}

func routeContextFor(in Input) store.RouteContext {
	ctx := store.RouteContext{
		RepoName:       in.RepoName,
		Me:             in.Me,
		HasPostedDraft: in.Doc.Tracked && in.Doc.HasPostedDraft,
	}
	if in.Pull != nil {
		ctx.Author = in.Pull.Author
		ctx.AuthorAssociation = in.Pull.AuthorAssociation
		ctx.ReviewersKnown = in.Pull.ReviewersKnown
		ctx.RequestedReviewers = in.Pull.RequestedReviewers
	}
	return ctx
}

func evaluateRules(in Input) (store.RuleDecision, []store.RouteConfig) {
	rules := effectivePolicyRules(in)
	if in.Pull == nil {
		return store.RuleDecision{State: store.RuleEvalNoMatch, Index: -1}, rules
	}
	return store.EvaluateReviewRules(rules, routeContextFor(in)), rules
}

func ruleAllowsReview(eval store.RuleDecision) bool {
	return eval.State == store.RuleEvalMatched && eval.Action == store.RouteActionReview
}

func applyRuleMeta(d *Decision, eval store.RuleDecision) {
	d.MatchedRuleIndex = -1
	d.MatchedRuleName = ""
	d.RuleReason = ""
	switch eval.State {
	case store.RuleEvalMatched:
		d.MatchedRuleIndex = eval.Index
		d.MatchedRuleName = eval.Route.Name
		if eval.Action == store.RouteActionReview {
			d.RuleReason = ReasonRuleReview
		} else {
			d.RuleReason = ReasonRuleSkip
		}
	case store.RuleEvalNoMatch:
		d.RuleReason = ReasonNoRuleMatched
	}
}

func computeEligible(in Input, eval store.RuleDecision) bool {
	if in.Pull == nil {
		return false
	}
	eligible := ruleAllowsReview(eval) && !in.Pull.Draft
	if eligible && in.Pull.Locked && !in.Repo.WriteReview {
		eligible = false
	}
	return eligible
}

type seqAnalysis struct {
	neutral      bool
	terminal     bool
	outcome      string
	retryPending bool
	nextRetry    int
	due          time.Time
}

func analyzeSequence(seq []AttemptSummary, maxRetries int, targetCandidates []string) seqAnalysis {
	if len(seq) == 0 {
		return seqAnalysis{neutral: true}
	}
	last := seq[len(seq)-1]
	switch last.Outcome {
	case state.OutcomeSucceeded:
		return seqAnalysis{terminal: true, outcome: last.Outcome}
	case state.OutcomeFailed:
		// While verification is pending Decide holds the request. A later
		// open observation must not reset the same head/request's retry budget.
		// too_large and refused are settled per head: the same head is not
		// retried, and a new head is judged again.
		if !last.UserCanceled && (last.resumableModelFailure() || last.ErrorClass == ErrClassGitHubTransient || last.ErrorClass == ErrClassUnverified) && last.Retry < maxRetries {
			next := last.Retry + 1
			return seqAnalysis{retryPending: true, nextRetry: next, due: last.retryDueForCandidates(next, targetCandidates)}
		}
		return seqAnalysis{terminal: true, outcome: last.Outcome}
	case state.OutcomeTimedOut:
		return seqAnalysis{terminal: true, outcome: last.Outcome}
	case state.OutcomeStopped:
		if last.UserCanceled {
			return seqAnalysis{terminal: true, outcome: last.Outcome}
		}
		return seqAnalysis{neutral: true}
	case state.OutcomeSuperseded, state.OutcomeInterrupted:
		return seqAnalysis{neutral: true}
	default:
		return seqAnalysis{neutral: true}
	}
}

func attemptsOnHead(attempts []AttemptSummary, head string, watchOnly bool) []AttemptSummary {
	var out []AttemptSummary
	for _, a := range attempts {
		if !strings.EqualFold(a.Head, head) {
			continue
		}
		if watchOnly && a.Trigger != TriggerWatch {
			continue
		}
		out = append(out, a)
	}
	return out
}

func manualAttempts(attempts []AttemptSummary, req *state.Request) []AttemptSummary {
	var out []AttemptSummary
	for _, a := range attempts {
		if a.Trigger != TriggerManual {
			continue
		}
		if req.ID != "" {
			if a.RequestID == req.ID {
				out = append(out, a)
			}
			continue
		}
		if !a.StartedAt.Before(req.RequestedAt) {
			out = append(out, a)
		}
	}
	return out
}

// A failed preflight consumes a retry without opening a checkpoint. Only
// those retries and explicit handoffs before the first save preserve Fresh.
// A regular review or a missing journal marker permanently ends that chain.
func manualFreshPending(seq []AttemptSummary, requestID string) bool {
	preflights := 0
	for _, a := range seq {
		if a.PreflightOnly {
			preflights++
			continue
		}
		if requestID == "" || a.Retry != preflights || !a.FreshPending ||
			a.Outcome != state.OutcomeInterrupted || a.ErrorClass != ErrClassHandoff {
			return false
		}
	}
	return true
}

func awaitingAccess(attempts []AttemptSummary, req *state.Request) bool {
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		if a.Trigger != TriggerManual {
			continue
		}
		if (req.ID != "" && a.RequestID == req.ID) || (req.ID == "" && !a.StartedAt.Before(req.RequestedAt)) {
			return a.ErrorClass == ErrClassUnverified
		}
	}
	return false
}

func Decide(in Input) Decision {
	d := Decision{MatchedRuleIndex: -1}
	head := ""
	eval, rules := evaluateRules(in)
	if in.Pull != nil {
		head = in.Pull.HeadSHA
		applyRuleMeta(&d, eval)
		allows := ruleAllowsReview(eval)
		d.Tracked = allows || in.Doc.Tracked
		d.Eligible = computeEligible(in, eval)
		// A new manual request or a repository hold must not keep an
		// existing automatic attempt alive after an explicit revocation.
		if store.RoutesUseRequested(rules) && in.Me != "" && in.Pull.ReviewersKnown && !allows &&
			(eval.State == store.RuleEvalMatched || eval.State == store.RuleEvalNoMatch) {
			d.Stop = StopWatch
		}
	}

	if in.Pull != nil && in.Pull.State == "closed" {
		d.Action, d.Reason = ActionIdle, ReasonClosed
		d.Stop = StopAll
		d.ClearRequest = in.Request != nil
		return d
	}
	if in.Repo.Blocked {
		d.Action, d.Reason = ActionWait, ReasonAccessBlocked
		return d
	}
	if req := in.Request; req != nil && req.Via == string(TriggerBatchRetry) {
		if decision, pending := pendingBatch(in, d); pending {
			return decision
		}
		// A completed retry or newer attempt consumes the pinned request.
		d.ClearRequest = true
		in.Request = nil
	}
	if in.VerificationPending && (in.Request == nil || awaitingAccess(in.Attempts, in.Request)) {
		d.Action, d.Reason = ActionWait, ReasonVerificationPending
		if !in.Repo.Watched {
			d.Stop = StopWatch
		}
		return d
	}
	if in.Repo.Hold {
		d.Action, d.Reason = ActionWait, ReasonHeld
		return d
	}

	if in.Request != nil && in.Request.Head != "" && head != "" && !strings.EqualFold(head, in.Request.Head) {
		d.ClearRequest = true
		in.Request = nil
	}
	maxRetries := EffectiveMaxRetries(in.Settings)
	if in.Request != nil {
		manualSeq := manualAttempts(in.Attempts, in.Request)
		seq := analyzeSequence(manualSeq, maxRetries, in.TargetCandidates)
		if !seq.terminal && len(manualSeq) > 0 {
			limit, exhausted := retryTimeLimit(manualSeq, in.Settings.JobTimeout)
			if exhausted {
				d.ClearRequest = true
				d.exhaustRetryTime(manualSeq)
				return d
			}
			d.RetryTimeLimit = limit
		}
		params := in.Request.Params
		params.Fresh = params.Fresh && manualFreshPending(manualSeq, in.Request.ID)
		switch {
		case seq.terminal:
			d.ClearRequest = true
		case seq.retryPending:
			d.Trigger = TriggerManual
			d.RequestID = in.Request.ID
			d.Params = params
			if in.BreakerOpenUntil.After(in.Now) && in.BreakerOpenUntil.After(seq.due) {
				d.Action, d.Reason, d.At = ActionWait, ReasonBreakerOpen, in.BreakerOpenUntil
				d.Retry = seq.nextRetry
				return d
			}
			if in.Now.Before(seq.due) {
				d.Action, d.Reason = ActionWait, ReasonRetryBackoff
				d.At = seq.due
				d.Retry = seq.nextRetry
				return d
			}
			d.Action, d.Reason = ActionRun, ReasonManualRequest
			d.Retry = seq.nextRetry
			d.Head = head
			return d
		default:
			d.Action, d.Reason = ActionRun, ReasonManualRequest
			d.Trigger = TriggerManual
			d.RequestID = in.Request.ID
			d.Params = params
			d.Head = head
			return d
		}
	}

	if in.VerificationPending {
		d.Action, d.Reason = ActionWait, ReasonVerificationPending
		return d
	}
	if in.Pull == nil {
		d.Action, d.Reason = ActionIdle, ReasonNotWatched
		return d
	}
	if !in.Repo.Watched {
		d.Action, d.Reason = ActionIdle, ReasonNotWatched
		d.Stop = StopWatch
		return d
	}
	if eval.State == store.RuleEvalIdentityUnknown {
		d.Action, d.Reason = ActionWait, ReasonIdentityUnknown
		return d
	}
	if eval.State == store.RuleEvalReviewersUnknown {
		d.Action, d.Reason, d.Stop = ActionWait, ReasonReviewersUnknown, StopWatch
		return d
	}
	if !d.Eligible {
		d.Action = ActionIdle
		d.Stop = StopWatch
		switch {
		case eval.State == store.RuleEvalMatched && eval.Action == store.RouteActionSkip:
			d.Reason = ReasonRuleSkip
		case eval.State == store.RuleEvalNoMatch:
			d.Reason = ReasonNoRuleMatched
		case in.Pull.Draft:
			d.Reason = ReasonDraftPR
		default:
			d.Reason = ReasonLockedNoAccess
		}
		return d
	}

	lowerHead := strings.ToLower(head)
	onHead := attemptsOnHead(in.Attempts, head, false)
	watched := attemptsOnHead(onHead, head, true)
	headSeq, watchSeq := analyzeSequence(onHead, maxRetries, in.TargetCandidates), analyzeSequence(watched, maxRetries, in.TargetCandidates)
	var failedID string
	if n := len(onHead); n > 0 {
		last := onHead[n-1]
		failedID = last.ID
		if last.Trigger == TriggerBatchRetry && (last.Outcome == state.OutcomeFailed || last.Outcome == state.OutcomeTimedOut || last.Outcome == state.OutcomeInterrupted) {
			headSeq = watchSeq
			if watchSeq.terminal {
				failedID = watched[len(watched)-1].ID
			}
			if watchSeq.neutral {
				headSeq = seqAnalysis{terminal: true, outcome: last.Outcome}
				if last.Outcome == state.OutcomeInterrupted {
					failedID = latestFailureID(onHead)
				}
			}
		}
	}
	if in.Doc.ReviewedHeads[lowerHead] ||
		in.Doc.CoveredHeads[lowerHead] ||
		(headSeq.terminal && headSeq.outcome == state.OutcomeSucceeded) ||
		(headSeq.neutral && watchSeq.terminal && watchSeq.outcome == state.OutcomeSucceeded) {
		d.Action, d.Reason = ActionIdle, ReasonAlreadyReviewed
		return d
	}
	if seq := exhaustedManualAttempts(onHead, in.Settings.JobTimeout); seq != nil {
		d.exhaustRetryTime(seq)
		return d
	}
	if headSeq.terminal {
		d.Action = ActionIdle
		if headSeq.outcome == state.OutcomeStopped {
			d.Reason = ReasonCanceled
		} else {
			d.Reason = ReasonFailed
			d.FailedAttemptID = failedID
		}
		return d
	}
	if headSeq.neutral && watchSeq.terminal {
		d.Action = ActionIdle
		if watchSeq.outcome == state.OutcomeStopped {
			d.Reason = ReasonCanceled
		} else {
			d.Reason = ReasonFailed
			d.FailedAttemptID = watched[len(watched)-1].ID
		}
		return d
	}
	if len(onHead) > 0 {
		limit, exhausted := retryTimeLimit(onHead, in.Settings.JobTimeout)
		if exhausted {
			d.exhaustRetryTime(onHead)
			return d
		}
		d.RetryTimeLimit = limit
	}

	if in.Paused {
		d.Action, d.Reason = ActionWait, ReasonPaused
		return d
	}
	if in.Repo.AutoHoldReason != "" {
		d.Action, d.Reason = ActionWait, Reason(in.Repo.AutoHoldReason)
		return d
	}
	if (!watchSeq.retryPending || in.RecheckRetryCI) && in.Settings.WaitForChecks {
		switch {
		case in.Checks == nil:
			d.Action, d.Reason, d.NeedChecks = ActionWait, ReasonChecksUnknown, true
		case in.Checks.State == gh.ChecksFailed || in.Checks.Failed:
			d = in.Checks.retryChecks(d, in.Now, in.Settings.Interval)
			if d.Action == ActionIdle {
				return d
			}
		case in.Checks.State == gh.ChecksPending:
			deadline := in.Pull.HeadSeenAt.Add(ChecksPendingLimit)
			if in.Now.Before(deadline) {
				d.Action, d.Reason = ActionWait, ReasonChecksPending
				interval := CheckInterval(in.Settings.Interval)
				d.At = in.Checks.At.Add(interval)
				if !d.At.After(in.Now) {
					d.NeedChecks = true
					d.At = in.Now.Add(interval)
				}
				if deadline.Before(d.At) {
					d.At = deadline
				}
			}
		}
	}

	// A due CI read can wait until all other constraints lift. Its fallback
	// poll time only applies if we actually request the read now.
	waitUntil := func(at time.Time, reason Reason) {
		if at.After(in.Now) && (d.NeedChecks || at.After(d.At)) {
			d.Action, d.Reason, d.At, d.NeedChecks = ActionWait, reason, at, false
		}
	}
	if watchSeq.retryPending {
		d.Trigger, d.Retry = TriggerWatch, watchSeq.nextRetry
		waitUntil(watchSeq.due, ReasonRetryBackoff)
	} else {
		waitUntil(in.Pull.HeadSeenAt.Add(in.Settings.Debounce), ReasonDebounce)
	}
	// A costly explicit failure delays even the first watch after a PR
	// reopens. It does not advance the automatic retry ordinal.
	for _, a := range onHead {
		if a.Trigger != TriggerBatchRetry && a.Trigger != TriggerManual {
			continue
		}
		if a.Outcome != state.OutcomeFailed && a.Outcome != state.OutcomeTimedOut {
			continue
		}
		due := a.explicitFailureDueForCandidates(in.TargetCandidates)
		if !due.IsZero() {
			waitUntil(due, ReasonRetryBackoff)
			if !watchSeq.retryPending && d.Reason == ReasonRetryBackoff && d.At.Equal(due) {
				d.FailedAttemptID = a.ID
			}
		}
	}
	watchLimits(in, waitUntil)
	if d.Action == ActionWait {
		return d
	}
	d.Action, d.Reason = ActionRun, ReasonReady
	d.Trigger = TriggerWatch
	d.Head = head
	return d
}

func watchLimits(in Input, waitUntil func(time.Time, Reason)) {
	waitUntil(in.BreakerOpenUntil, ReasonBreakerOpen)
	if at, ok := quotaWait(in.WatchStarts, in.Now, time.Hour, in.Settings.PerHour); ok {
		waitUntil(at, ReasonQuotaHour)
	}
	if at, ok := quotaWait(in.WatchStarts, in.Now, 24*time.Hour, in.Settings.PerDay); ok {
		waitUntil(at, ReasonQuotaDay)
	}
	_, nextDay := DayWindow(in.Now)
	if in.Settings.TokensPerDay > 0 && in.TokenBudget.GlobalUsed >= in.Settings.TokensPerDay {
		waitUntil(nextDay, ReasonTokenBudgetGlobal)
	}
	if in.TokenBudget.OwnerLimit > 0 && in.TokenBudget.OwnerUsed >= in.TokenBudget.OwnerLimit {
		waitUntil(nextDay, ReasonTokenBudgetOwner)
	}
	if in.TokenBudget.RepoLimit > 0 && in.TokenBudget.RepoUsed >= in.TokenBudget.RepoLimit {
		waitUntil(nextDay, ReasonTokenBudgetRepo)
	}
}

// RecheckGate shares watch limits, but a previous review of this head does
// not consume an explicit request for one finding.
func RecheckGate(in Input) (Reason, time.Time) {
	if in.VerificationPending {
		return ReasonVerificationPending, time.Time{}
	}
	if ok, reason := watchAccess(in); !ok {
		return reason, time.Time{}
	}
	reason, at := ReasonReady, time.Time{}
	watchLimits(in, func(until time.Time, why Reason) {
		if until.After(in.Now) && until.After(at) {
			reason, at = why, until
		}
	})
	return reason, at
}

func batchRetry(in Input, d Decision) Decision {
	req := in.Request
	d.Trigger, d.RequestID, d.Head, d.Params = TriggerBatchRetry, req.ID, req.Head, req.Params
	d.Params.Fresh = false
	d.Action = ActionWait
	switch {
	case req.ID == "" || req.Head == "" || req.BatchAccount == "" || req.BatchAttemptID == "",
		in.Me != "" && !strings.EqualFold(in.Me, req.BatchAccount),
		in.Pull != nil && in.Pull.HeadSHA != "" && !strings.EqualFold(in.Pull.HeadSHA, req.Head):
		d.Action, d.Reason, d.ClearRequest = ActionIdle, ReasonCanceled, true
	case in.Me == "":
		d.Reason = ReasonIdentityUnknown
	case in.Pull != nil && in.Pull.Locked && !in.Repo.WriteReview:
		d.Action, d.Reason, d.ClearRequest = ActionIdle, ReasonLockedNoAccess, true
	case in.Doc.ReviewedHeads[strings.ToLower(req.Head)]:
		d.Action, d.Reason, d.ClearRequest = ActionIdle, ReasonCanceled, true
	case in.Repo.Hold:
		d.Reason = ReasonHeld
	case in.Paused:
		d.Reason = ReasonPaused
	default:
		watchLimits(in, func(at time.Time, reason Reason) {
			if at.After(in.Now) && at.After(d.At) {
				d.At, d.Reason = at, reason
			}
		})
		if d.At.IsZero() {
			d.Action, d.Reason = ActionRun, ReasonManualRequest
		}
	}
	return d
}

func DayWindow(now time.Time) (start, next time.Time) {
	start = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	next = start.AddDate(0, 0, 1)
	return start, next
}

func quotaWait(starts []time.Time, now time.Time, window time.Duration, limit int) (time.Time, bool) {
	if limit <= 0 {
		return time.Time{}, false
	}
	var earliest time.Time
	count := 0
	for _, start := range starts {
		if start.After(now) || !start.After(now.Add(-window)) {
			continue
		}
		count++
		if earliest.IsZero() || start.Before(earliest) {
			earliest = start
		}
	}
	if count > limit {
		// A lowered quota needs multiple starts to expire before another fits.
		active := make([]time.Time, 0, count)
		for _, start := range starts {
			if !start.After(now) && start.After(now.Add(-window)) {
				active = append(active, start)
			}
		}
		slices.SortFunc(active, time.Time.Compare)
		return active[count-limit].Add(window), true
	}
	if count == limit {
		return earliest.Add(window), true
	}
	return time.Time{}, false
}

func ShouldAutoPost(in Input, trigger Trigger) (bool, Reason) {
	if trigger != TriggerWatch && trigger != TriggerBatchRetry {
		return false, ReasonManualRequest
	}
	if in.VerificationPending {
		return false, ReasonVerificationPending
	}
	if !in.AutoPost {
		return false, ""
	}
	return watchAccess(in)
}

func watchAccess(in Input) (bool, Reason) {
	if in.Pull == nil {
		return false, ReasonNotWatched
	}
	if in.Pull.State == "closed" {
		return false, ReasonClosed
	}
	if in.Repo.Blocked {
		return false, ReasonAccessBlocked
	}
	if in.Repo.Hold {
		return false, ReasonHeld
	}
	if in.Paused {
		return false, ReasonPaused
	}
	if !in.Repo.Watched {
		return false, ReasonNotWatched
	}
	if in.Repo.AutoHoldReason != "" {
		return false, Reason(in.Repo.AutoHoldReason)
	}
	eval, _ := evaluateRules(in)
	if eval.State == store.RuleEvalIdentityUnknown {
		return false, ReasonIdentityUnknown
	}
	if eval.State == store.RuleEvalReviewersUnknown {
		return false, ReasonReviewersUnknown
	}
	if !computeEligible(in, eval) {
		switch {
		case eval.State == store.RuleEvalMatched && eval.Action == store.RouteActionSkip:
			return false, ReasonRuleSkip
		case eval.State == store.RuleEvalNoMatch:
			return false, ReasonNoRuleMatched
		case in.Pull.Draft:
			return false, ReasonDraftPR
		default:
			return false, ReasonLockedNoAccess
		}
	}
	return true, ReasonReady
}

// Terminal provider failures take precedence over a sibling's timeout or
// retryable failure, regardless of arrival order. Endpoint cooldowns still
// use the individual causes, not the aggregate class.
func classifyJoined(causes []error) ErrorClass {
	priority := map[ErrorClass]int{
		ErrClassProviderQuota: 10, ErrClassProviderRejected: 9, ErrClassProviderStreamBreaker: 8,
		ErrClassCanceled: 7, ErrClassRefused: 6, ErrClassTooLarge: 5,
		ErrClassProviderTransient: 4, ErrClassGitHubTransient: 3, ErrClassIncompleteRetry: 2,
		ErrClassTimeout: 1,
	}
	best := ErrClassInternal
	for _, cause := range causes {
		if class := ClassifyError(cause); priority[class] > priority[best] {
			best = class
		}
	}
	return best
}

func ClassifyError(err error) ErrorClass {
	// Inspect the wrapper before its children. errors.As on the whole
	// tree would let the first worker hide a sibling's terminal rejection.
	for current := err; current != nil; current = errors.Unwrap(current) {
		switch e := current.(type) {
		case *review.IncompleteRetryableError:
			switch class := ClassifyError(e.Unwrap()); class {
			case ErrClassInternal, ErrClassTimeout:
				return ErrClassIncompleteRetry
			default:
				return class
			}
		case interface{ Unwrap() []error }:
			return classifyJoined(e.Unwrap())
		}
	}
	if errors.Is(err, context.Canceled) {
		return ErrClassCanceled
	}
	if failure, ok := gh.ReadFailureOf(err); ok && failure.Kind == gh.ReadTimeout {
		return ErrClassGitHubTransient
	}
	if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, review.ErrReviewTimeout) &&
		!errors.As(err, new(*llm.StreamBreakerError)) && (errors.As(err, new(*llm.TransportError)) || errors.As(err, new(*llm.StreamClosedError))) {
		return ErrClassProviderTransient
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, review.ErrReviewTimeout) {
		return ErrClassTimeout
	}
	if errors.Is(err, runner.ErrTooLarge) {
		return ErrClassTooLarge
	}
	if errors.Is(err, review.ErrEndpointProbeBlocked) {
		return ErrClassIncompleteRetry
	}
	if errors.Is(err, review.ErrModelCapacity) {
		return ErrClassModelCapacity
	}
	if errors.Is(err, runner.ErrRefused) || errors.Is(err, runner.ErrUsage) {
		return ErrClassRefused
	}
	if errors.As(err, new(*llm.RequestError)) {
		return ErrClassProviderRejected
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.IsQuotaExhausted() {
			return ErrClassProviderQuota
		}
		if httpErr.Retryable() {
			return ErrClassProviderTransient
		}
		return ErrClassProviderRejected
	}
	var streamBreaker *llm.StreamBreakerError
	if errors.As(err, &streamBreaker) {
		return ErrClassProviderStreamBreaker
	}
	var closed *llm.StreamClosedError
	var protocol *llm.StreamProtocolError
	if errors.As(err, &closed) || errors.As(err, &protocol) {
		return ErrClassProviderTransient
	}
	var idle *llm.StreamIdleError
	if errors.As(err, &idle) {
		return ErrClassProviderTransient
	}
	var turnTimeout *llm.TurnTimeoutError
	if errors.As(err, &turnTimeout) {
		return ErrClassProviderTransient
	}
	var streamErr *llm.StreamError
	if errors.As(err, &streamErr) {
		if streamErr.Retryable() {
			return ErrClassProviderTransient
		}
		return ErrClassProviderRejected
	}
	var transport *llm.TransportError
	if errors.As(err, &transport) {
		return ErrClassProviderTransient
	}
	if gitx.IsTransient(err) {
		return ErrClassGitHubTransient
	}
	if gh.IsTransient(err) {
		return ErrClassGitHubTransient
	}
	return ErrClassInternal
}

var tooLargeText = regexp.MustCompile(`^too_large: (\d+) lines, over the (\d+) line limit`)

// ParseTooLarge reads the review-scope line count and the configured limit
// from a too_large attempt error.
func ParseTooLarge(text string) (lines, limit int, ok bool) {
	m := tooLargeText.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, 0, false
	}
	lines, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, 0, false
	}
	limit, err = strconv.Atoi(m[2])
	if err != nil {
		return 0, 0, false
	}
	return lines, limit, true
}

// tooLargeDetails holds the localized copy for a too_large result. It mirrors
// the tray copy for the same message.
var tooLargeDetails = map[string]string{
	"zh": "%d 行，超过 %d 行上限",
	"en": "%d lines, over the %d line limit",
	"ja": "%d 行、%d 行の上限を超過",
}

// TooLargeDetail renders a too_large attempt error in lang. It reports false
// when text is not a too_large error. An unknown language falls back to zh,
// the default review language.
func TooLargeDetail(text, lang string) (string, bool) {
	lines, limit, ok := ParseTooLarge(text)
	if !ok {
		return "", false
	}
	format, known := tooLargeDetails[strings.ToLower(strings.TrimSpace(lang))]
	if !known {
		format = tooLargeDetails["zh"]
	}
	return fmt.Sprintf(format, lines, limit), true
}

func Transient(c ErrorClass) bool {
	return c == ErrClassProviderTransient || c == ErrClassGitHubTransient || c == ErrClassIncompleteRetry
}

func TripsBreaker(c ErrorClass) bool {
	return c == ErrClassProviderTransient || c == ErrClassProviderQuota || c == ErrClassProviderStreamBreaker
}

func Backoff(retry int) time.Duration {
	switch retry {
	case 1:
		return time.Minute
	case 2:
		return 2 * time.Minute
	default:
		return 4 * time.Minute
	}
}

const (
	DefaultQuotaCooldown     = llm.DefaultQuotaCooldown
	DefaultAuthCooldown      = 2 * time.Minute
	DefaultRateLimitCooldown = 2 * time.Minute
	MinRateLimitCooldown     = 30 * time.Second
	MaxRateLimitCooldown     = 10 * time.Minute
	MaxBreakerCooldown       = 30 * time.Minute
	breakerEscalationReset   = time.Hour
)

type Breaker struct {
	openCause, cooldownCause, authoritativeCause, authCause BreakerCause
	Threshold                                               int
	Window                                                  time.Duration
	Cooldown                                                time.Duration
	MaxCooldown                                             time.Duration
	QuotaCooldown                                           time.Duration
	RateLimitCooldown                                       time.Duration

	failures           []time.Time
	generation         uint64
	authCooldown       time.Duration
	authUntil          time.Time
	lastAuth           time.Time
	lastFailure        time.Time
	open               bool
	openUntil          time.Time
	tripCooldown       time.Duration
	cooldownUntil      time.Time
	authoritativeUntil time.Time
	halfOpen           bool
	authHalfOpen       bool
	probeID            string
	probeGen           uint64

	softSignals   []softSignalEntry
	softGen       uint64
	degradedUntil time.Time
	degradedCause BreakerCause
}

func NewBreaker() *Breaker {
	return &Breaker{
		Threshold:         3,
		Window:            10 * time.Minute,
		Cooldown:          5 * time.Minute,
		MaxCooldown:       MaxBreakerCooldown,
		QuotaCooldown:     DefaultQuotaCooldown,
		RateLimitCooldown: DefaultRateLimitCooldown,
	}
}

func (b *Breaker) resetFailures(now time.Time) {
	b.failures = nil
	b.lastFailure = time.Time{}
	b.open = false
	b.openUntil = time.Time{}
	b.tripCooldown = 0
	if !b.authoritativeUntil.IsZero() && (now.IsZero() || now.Before(b.authoritativeUntil)) {
		b.cooldownUntil = b.authoritativeUntil
		b.cooldownCause = b.authoritativeCause
		b.halfOpen = true
		b.probeID = ""
		b.probeGen = 0
		return
	}
	b.cooldownUntil = time.Time{}
	b.authoritativeUntil = time.Time{}
	b.halfOpen = false
	if !b.authHalfOpen {
		b.probeID = ""
		b.probeGen = 0
	}
}

func (b *Breaker) Record(class ErrorClass, at time.Time) {
	if class == "" {
		b.resetFailures(at)
		b.recordAuthSuccess(at)
		return
	}
	if class == ErrClassProviderQuota {
		cd := b.QuotaCooldown
		if cd <= 0 {
			cd = DefaultQuotaCooldown
		}
		b.generation++
		b.lastFailure = at
		b.open = true
		b.halfOpen = true
		b.probeID = ""
		b.probeGen = 0
		if until := at.Add(cd); until.After(b.openUntil) {
			b.openUntil = until
		}
		return
	}
	if class != ErrClassProviderTransient && class != ErrClassProviderStreamBreaker {
		return
	}
	b.recordTransient(at, true)
}

func (b *Breaker) recordTransient(at time.Time, allowEscalation bool) {
	b.generation++
	b.failures = append(b.failures, at)
	b.lastFailure = at
	cutoff := at.Add(-b.Window)
	if !b.openUntil.IsZero() && !at.Before(b.openUntil) && b.openUntil.After(cutoff) {
		cutoff = b.openUntil
	}
	kept := b.failures[:0]
	for _, f := range b.failures {
		if !f.Before(cutoff) {
			kept = append(kept, f)
		}
	}
	b.failures = kept
	base := b.Cooldown
	maxCD := b.MaxCooldown
	if maxCD <= 0 {
		maxCD = max(base, MaxBreakerCooldown)
	} else if maxCD < base {
		maxCD = base
	}
	if b.tripCooldown > 0 && !b.openUntil.IsZero() && at.Sub(b.openUntil) >= breakerEscalationReset {
		b.tripCooldown = 0
	}
	// A transient/stream failure after a prior trip's cooldown expired (without
	// any intervening recovery) immediately re-opens with doubled cooldown up to
	// MaxCooldown when allowEscalation is true. Concurrent failures while still
	// open extend without doubling.
	pastCooldown := b.tripCooldown > 0 && !b.openUntil.IsZero() && !at.Before(b.openUntil)
	reopenAfterCooldown := allowEscalation && pastCooldown
	reachedThreshold := b.Threshold > 0 && len(b.failures) >= b.Threshold
	if reopenAfterCooldown || reachedThreshold {
		switch {
		case reopenAfterCooldown || (pastCooldown && reachedThreshold):
			b.tripCooldown = min(maxCD, max(base, 2*b.tripCooldown))
		case b.tripCooldown == 0:
			b.tripCooldown = base
		}
		b.open = true
		b.halfOpen = true
		b.probeID = ""
		b.probeGen = 0
		if until := at.Add(b.tripCooldown); until.After(b.openUntil) {
			b.openUntil = until
		}
	}
}

func clampRateLimitCooldown(retryAfter, fallback time.Duration) time.Duration {
	cooldown := fallback
	if cooldown <= 0 {
		cooldown = DefaultRateLimitCooldown
	}
	if retryAfter > 0 {
		cooldown = retryAfter
		if cooldown < MinRateLimitCooldown {
			cooldown = MinRateLimitCooldown
		}
		if cooldown > MaxRateLimitCooldown {
			cooldown = MaxRateLimitCooldown
		}
	}
	return cooldown
}

// Inspect all failures for one endpoint. A joined error's first status can
// hide another worker's authentication failure, quota or rate limit.
type providerLimits struct {
	quotaStatus                       int
	auth, undatedQuota, rateLimited   bool
	reportedQuota, reportedRateLimit  bool
	expiredDatedQuota                 bool
	transient                         bool
	rateUntil, quotaUntil, retryUntil time.Time
	authoritativeUntil                time.Time
}

func endpointLimits(err error, at time.Time, defaultCooldown time.Duration, skipReported bool) providerLimits {
	var (
		limits providerLimits
		walk   func(error)
	)
	walk = func(e error) {
		if e == nil {
			return
		}
		if reported, ok := e.(*review.ReportedAuthError); ok {
			if skipReported {
				return // Counted at response time, potentially long before this aggregate.
			}
			walk(reported.Unwrap())
			return
		}
		if reported, ok := e.(*review.ReportedLimitError); ok {
			if skipReported {
				var httpErr *llm.HTTPError
				if errors.As(reported.Unwrap(), &httpErr) {
					if httpErr.IsQuotaExhausted() {
						limits.reportedQuota = true
					} else if httpErr.StatusCode == http.StatusTooManyRequests {
						limits.reportedRateLimit = true
					}
				}
				return // Counted live when observed; do not replay or resurrect on settlement.
			}
			walk(reported.Unwrap())
			return
		}
		if httpErr, ok := e.(*llm.HTTPError); ok && httpErr != nil {
			if httpErr.StatusCode == http.StatusUnauthorized {
				limits.auth = true
				return
			}
			if httpErr.IsQuotaExhausted() {
				limits.quotaStatus = httpErr.StatusCode
				until := httpErr.QuotaResetAt(at)
				if until.IsZero() {
					limits.undatedQuota = true
					return
				}
				// Apply the same floor as ordinary 429s, anchored at receipt.
				if d := httpErr.RetryAfter; d > 0 && d < MinRateLimitCooldown {
					until = until.Add(MinRateLimitCooldown - d)
				}
				if !until.After(at) {
					limits.expiredDatedQuota = true
					return
				}
				if until.After(limits.quotaUntil) {
					limits.quotaUntil = until
				}
				if httpErr.ExplicitReset && until.After(limits.authoritativeUntil) {
					limits.authoritativeUntil = until
				}
				return
			}
			rateLimited := httpErr.StatusCode == http.StatusTooManyRequests
			if !rateLimited && (httpErr.RetryAfter <= 0 || !httpErr.Retryable()) {
				return
			}
			var until time.Time
			var authoritative bool
			if rateLimited {
				if sched := httpErr.ScheduledResetAt(at); !sched.IsZero() {
					until = sched
					if d := httpErr.RetryAfter; d > 0 && d < MinRateLimitCooldown {
						until = until.Add(MinRateLimitCooldown - d)
					}
					authoritative = true
				}
			}
			if until.IsZero() {
				cooldown := clampRateLimitCooldown(httpErr.RetryAfter, defaultCooldown)
				if httpErr.UsageWindowLimited() {
					cooldown = MaxRateLimitCooldown
				}
				origin := at
				if received := httpErr.RetryAfterAt.Add(-httpErr.RetryAfter); !httpErr.RetryAfterAt.IsZero() && httpErr.RetryAfter > 0 && received.Before(at) {
					origin = received
				}
				until = origin.Add(cooldown)
			}
			if rateLimited {
				limits.rateLimited = true
				if until.After(limits.rateUntil) {
					limits.rateUntil = until
				}
				if authoritative && until.After(limits.authoritativeUntil) {
					limits.authoritativeUntil = until
				}
			} else if until.After(limits.retryUntil) {
				limits.retryUntil = until
			}
			return
		}
		if multi, ok := e.(interface{ Unwrap() []error }); ok {
			for _, child := range multi.Unwrap() {
				if _, nestedMulti := child.(interface{ Unwrap() []error }); nestedMulti {
					walk(child)
					continue
				}
				if skipReported && (errors.As(child, new(*review.ReportedLimitError)) || errors.As(child, new(*review.ReportedAuthError))) {
					walk(child)
					continue
				}
				// Quota has its own deadline and can be reported twice, by
				// both the worker and the review. Count independent transient
				// failures at most once per endpoint and attempt.
				if !limits.transient {
					switch ClassifyError(child) {
					case ErrClassProviderTransient, ErrClassProviderStreamBreaker:
						limits.transient = true
					}
				}
				walk(child)
			}
			return
		}
		if single, ok := e.(interface{ Unwrap() error }); ok {
			walk(single.Unwrap())
		}
	}
	walk(err)
	return limits
}

// RecordRateLimit puts the endpoint into an immediate short cooldown on HTTP 429
// rather than waiting for 3 consecutive failures, and still counts toward the
// longer breaker threshold (and escalation) if rate limits persist. An already-
// elapsed Retry-After deadline neither re-cools nor escalates the endpoint.
func (b *Breaker) RecordRateLimit(at time.Time, retryAfter time.Duration) {
	cooldown := clampRateLimitCooldown(retryAfter, b.RateLimitCooldown)
	b.recordRateLimitUntil(at, at.Add(cooldown), time.Time{})
}

func (b *Breaker) recordRateLimitUntil(at, until, authUntil time.Time) {
	if !until.After(at) {
		return
	}
	if until.After(b.cooldownUntil) {
		b.cooldownUntil = until
		b.halfOpen = true
		b.probeID = ""
		b.probeGen = 0
	}
	if authUntil.After(at) && authUntil.After(b.authoritativeUntil) {
		b.authoritativeUntil = authUntil
	}
	b.recordTransient(at, false)
}

func (b *Breaker) needsProbe(now time.Time) bool {
	return (b.halfOpen || b.authHalfOpen) && b.OpenUntil(now).IsZero()
}

func (b *Breaker) isAvailableFor(attemptID string, now time.Time) bool {
	if !b.OpenUntil(now).IsZero() {
		return false
	}
	if b.needsProbe(now) && b.probeID != "" && (attemptID == "" || b.probeID != attemptID) {
		return false
	}
	return true
}

func (b *Breaker) OpenUntil(now time.Time) time.Time {
	var until time.Time
	if b.open {
		u := b.openUntil
		if u.IsZero() && !b.lastFailure.IsZero() {
			u = b.lastFailure.Add(b.Cooldown)
		}
		if now.Before(u) {
			until = u
		}
	}
	if now.Before(b.authUntil) && b.authUntil.After(until) {
		until = b.authUntil
	}
	if !b.cooldownUntil.IsZero() && now.Before(b.cooldownUntil) && b.cooldownUntil.After(until) {
		until = b.cooldownUntil
	}
	if !b.authoritativeUntil.IsZero() && now.Before(b.authoritativeUntil) && b.authoritativeUntil.After(until) {
		until = b.authoritativeUntil
	}
	return until
}

type BreakerSet struct {
	mu       sync.Mutex
	breakers map[string]*Breaker
}

func NewBreakerSet() *BreakerSet {
	return &BreakerSet{breakers: map[string]*Breaker{}}
}

func normalizeEndpointKey(endpoint string) string {
	key := strings.TrimSpace(endpoint)
	if key == "" {
		return "(default)"
	}
	return key
}

// Generation returns the current monotonic failure generation for endpoint.
func (s *BreakerSet) Generation(endpoint string) uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.breakers[normalizeEndpointKey(endpoint)]; b != nil {
		return b.generation
	}
	return 0
}

// Generations captures the current monotonic failure generation for each
// candidate endpoint (and every existing breaker entry, in case dynamic route
// resolution settles on a different endpoint) at request admission.
func (s *BreakerSet) Generations(endpoints []string) map[string]uint64 {
	if s == nil {
		return nil
	}
	if len(endpoints) == 0 {
		endpoints = []string{""}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]uint64, len(endpoints)+len(s.breakers))
	for key, b := range s.breakers {
		if b != nil {
			out[key] = b.generation
		}
	}
	for _, ep := range endpoints {
		key := normalizeEndpointKey(ep)
		if _, ok := out[key]; !ok {
			out[key] = 0
		}
	}
	return out
}

// RecordReviewSuccess closes the ordinary breaker. A successful review
// may have reused checkpoints or skipped the model entirely.
func (s *BreakerSet) RecordReviewSuccess(endpoint string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.breakers[normalizeEndpointKey(endpoint)]; b != nil {
		b.resetFailures(time.Time{})
	}
}

// RecordReviewSuccessForGeneration closes the ordinary breaker only if no newer
// failure has advanced the endpoint's generation since request admission. It
// never clears an unexpired authoritative scheduled reset deadline.
func (s *BreakerSet) RecordReviewSuccessForGeneration(endpoint string, admissionGen uint64, now time.Time) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.breakers[normalizeEndpointKey(endpoint)]
	if b == nil {
		return false
	}
	if admissionGen != b.generation {
		return false
	}
	before := b.OpenUntil(now)
	wasHalfOpen := b.halfOpen
	b.resetFailures(now)
	return !before.Equal(b.OpenUntil(now)) || (wasHalfOpen && !b.halfOpen)
}

// RecordValidatedTurnSuccess clears transient failure and half-open probe state
// upon the first live validated model turn, provided no newer failure has
// advanced the endpoint's generation and no authoritative reset deadline remains
// unexpired. It never clears authentication cooldowns.
func (s *BreakerSet) RecordValidatedTurnSuccess(endpoint string, admissionGen uint64, now time.Time) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.breakers[normalizeEndpointKey(endpoint)]
	if b == nil {
		return false
	}
	if admissionGen != b.generation {
		return false
	}
	if !b.authoritativeUntil.IsZero() && (now.IsZero() || now.Before(b.authoritativeUntil)) {
		return false
	}
	beforeOpen := b.OpenUntil(now)
	wasHalfOpen := b.halfOpen
	wasProbing := b.probeID != ""
	b.resetFailures(now)
	return !beforeOpen.Equal(b.OpenUntil(now)) || (wasHalfOpen && !b.halfOpen) || (wasProbing && b.probeID == "")
}

func (s *BreakerSet) Record(endpoint string, class ErrorClass, at time.Time) {
	if s == nil {
		return
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.breakers[key]
	if !ok {
		if class == "" || !TripsBreaker(class) {
			return
		}
		b = NewBreaker()
		s.breakers[key] = b
	}
	b.Record(class, at)
}

func (s *BreakerSet) RecordRateLimit(endpoint string, at time.Time, retryAfter time.Duration) {
	if s == nil {
		return
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.breakers[key]
	if !ok {
		b = NewBreaker()
		s.breakers[key] = b
	}
	b.RecordRateLimit(at, retryAfter)
}

// RecordLimit records a live rate-limit or quota observation immediately and
// reports whether endpoint availability changed.
func (s *BreakerSet) RecordLimit(endpoint string, err error, at time.Time) bool {
	return s.RecordLimitForPR(endpoint, err, at, "")
}

func (s *BreakerSet) RecordLimitForPR(endpoint string, err error, at time.Time, pr string) bool {
	if s == nil || err == nil {
		return false
	}
	class := ClassifyError(err)
	if !TripsBreaker(class) {
		return false
	}
	return s.RecordErrorForPR(endpoint, err, class, at, pr)
}

// RecordError cools down a rejected login without scheduling a retry of the
// rejected request. Rate limits keep their response-time anchor when known.
func (s *BreakerSet) RecordError(endpoint string, err error, class ErrorClass, at time.Time) {
	s.RecordErrorForPR(endpoint, err, class, at, "")
}

func (s *BreakerSet) RecordErrorForPR(endpoint string, err error, class ErrorClass, at time.Time, pr string) bool {
	if s == nil {
		return false
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.breakers[key]
	if !ok {
		b = NewBreaker()
		s.breakers[key] = b
	}
	before := b.OpenUntil(at)
	wasHalfOpen := b.halfOpen
	wasProbe := b.probeID != ""
	limits := endpointLimits(err, at, b.RateLimitCooldown, true)
	open, cooldown, authoritative := b.openUntil, b.cooldownUntil, b.authoritativeUntil
	defer func() {
		if b.openUntil.After(open) {
			b.openCause = failureCause(err, class, limits, at, pr)
		}
		if b.cooldownUntil.After(cooldown) {
			b.cooldownCause = limits.cause(b.cooldownUntil, at, pr)
		}
		if b.authoritativeUntil.After(authoritative) {
			b.authoritativeCause = limits.cause(b.authoritativeUntil, at, pr)
		}
	}()
	changed := func() bool {
		return !before.Equal(b.OpenUntil(at)) || wasHalfOpen != b.halfOpen || (wasProbe && b.probeID == "")
	}
	// A delayed report must not restart an elapsed wait or hide another
	// worker's independent rejection on this endpoint.
	if limits.quotaUntil.After(at) {
		b.generation++
		if limits.quotaUntil.After(b.cooldownUntil) {
			b.cooldownUntil = limits.quotaUntil
			b.halfOpen = true
			b.probeID = ""
			b.probeGen = 0
		}
		if limits.authoritativeUntil.After(b.authoritativeUntil) {
			b.authoritativeUntil = limits.authoritativeUntil
		}
	}
	if limits.undatedQuota || (class == ErrClassProviderQuota && limits.quotaUntil.IsZero() && !limits.reportedQuota && !limits.expiredDatedQuota) {
		b.Record(ErrClassProviderQuota, at)
		return changed()
	}
	if limits.auth {
		b.recordAuthFailure(at, pr)
	}
	if limits.rateLimited {
		b.recordRateLimitUntil(at, limits.rateUntil, limits.authoritativeUntil)
		return changed()
	}
	if limits.transient && (class == ErrClassProviderRejected || class == ErrClassProviderQuota || limits.reportedRateLimit || limits.reportedQuota) {
		// A terminal or already-reported job can still have a separate failure on this endpoint.
		b.Record(ErrClassProviderTransient, at)
	} else if limits.quotaUntil.IsZero() && !limits.reportedQuota && !limits.reportedRateLimit && !limits.expiredDatedQuota {
		b.Record(class, at)
	}
	return changed()
}

func (s *BreakerSet) OpenUntil(endpoint string, now time.Time) time.Time {
	if s == nil {
		return time.Time{}
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.breakers[key]
	if !ok {
		return time.Time{}
	}
	return b.OpenUntil(now)
}

func (s *BreakerSet) IsHealthy(endpoint string, now time.Time) bool {
	return s.OpenUntil(endpoint, now).IsZero()
}

// IsAvailableFor reports whether endpoint is closed and not currently gated
// by another attempt's half-open recovery probe.
func (s *BreakerSet) IsAvailableFor(endpoint, attemptID string, now time.Time) bool {
	if s == nil {
		return true
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.breakers[key]
	if !ok {
		return true
	}
	return b.isAvailableFor(attemptID, now)
}

// ProbeBlockedForCandidates reports whether at least one candidate has exited
// cooldown into half-open probing and every non-open candidate is currently
// claimed by an active probe.
func (s *BreakerSet) ProbeBlockedForCandidates(endpoints []string, now time.Time) bool {
	if s == nil {
		return false
	}
	if len(endpoints) == 0 {
		endpoints = []string{""}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	probing := false
	for _, ep := range endpoints {
		b, ok := s.breakers[normalizeEndpointKey(ep)]
		if !ok {
			return false
		}
		if !b.OpenUntil(now).IsZero() {
			continue
		}
		if b.needsProbe(now) && b.probeID != "" {
			probing = true
			continue
		}
		return false
	}
	return probing
}

// ProbeLease identifies an exclusive half-open recovery probe reservation for
// one endpoint at a specific breaker generation.
type ProbeLease struct {
	Endpoint   string
	AttemptID  string
	Generation uint64
}

// Valid reports whether the lease names an endpoint and owning attempt.
func (l ProbeLease) Valid() bool {
	return l.Endpoint != "" && l.AttemptID != ""
}

// EndpointAdmission is the atomic result of checking availability and claiming
// a half-open probe lease (when needed) for one endpoint.
type EndpointAdmission struct {
	Allowed    bool
	Lease      ProbeLease
	Generation uint64
}

// AdmitEndpoint atomically checks whether endpoint is available for attemptID
// and, if the endpoint is in half-open recovery, claims its exclusive probe
// lease scoped to endpoint and the current breaker generation.
func (s *BreakerSet) AdmitEndpoint(endpoint, attemptID string, now time.Time) EndpointAdmission {
	if s == nil {
		return EndpointAdmission{Allowed: true}
	}
	key := normalizeEndpointKey(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admitLocked(key, attemptID, now)
}

func (s *BreakerSet) admitLocked(key, attemptID string, now time.Time) EndpointAdmission {
	b, ok := s.breakers[key]
	if !ok {
		return EndpointAdmission{Allowed: true}
	}
	if !b.OpenUntil(now).IsZero() {
		return EndpointAdmission{Allowed: false, Generation: b.generation}
	}
	if !b.needsProbe(now) {
		return EndpointAdmission{Allowed: true, Generation: b.generation}
	}
	if attemptID == "" {
		if b.probeID != "" {
			return EndpointAdmission{Allowed: false, Generation: b.generation}
		}
		return EndpointAdmission{Allowed: true, Generation: b.generation}
	}
	if b.probeID == "" {
		b.probeID = attemptID
		b.probeGen = b.generation
		return EndpointAdmission{
			Allowed: true,
			Lease: ProbeLease{
				Endpoint:   key,
				AttemptID:  attemptID,
				Generation: b.generation,
			},
			Generation: b.generation,
		}
	}
	if b.probeID == attemptID {
		return EndpointAdmission{
			Allowed: true,
			Lease: ProbeLease{
				Endpoint:   key,
				AttemptID:  attemptID,
				Generation: b.probeGen,
			},
			Generation: b.generation,
		}
	}
	return EndpointAdmission{Allowed: false, Generation: b.generation}
}

// AdmitFirstCandidate atomically admits at most one candidate endpoint in
// preference order. It stops at the first available candidate: if an earlier
// candidate is healthy it claims no probe lease at all, and if it claims a
// half-open candidate it leaves every other half-open candidate unclaimed for
// concurrent attempts.
func (s *BreakerSet) AdmitFirstCandidate(endpoints []string, attemptID string, now time.Time) EndpointAdmission {
	if s == nil {
		return EndpointAdmission{Allowed: true}
	}
	if len(endpoints) == 0 {
		endpoints = []string{""}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ep := range endpoints {
		if adm := s.admitLocked(normalizeEndpointKey(ep), attemptID, now); adm.Allowed {
			return adm
		}
	}
	return EndpointAdmission{Allowed: false}
}

// ReleaseProbeLease releases a half-open probe reservation only when the
// endpoint still holds the exact same attempt and breaker generation. A stale
// release from an older generation is a safe no-op and never clears a newer
// probe reservation or an unexpired authoritative deadline.
func (s *BreakerSet) ReleaseProbeLease(lease ProbeLease) bool {
	if s == nil || !lease.Valid() {
		return false
	}
	key := normalizeEndpointKey(lease.Endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.breakers[key]
	if b == nil {
		return false
	}
	if b.probeID != lease.AttemptID || b.probeGen != lease.Generation {
		return false
	}
	b.probeID = ""
	b.probeGen = 0
	return true
}

// ReleaseProbe releases every half-open probe reservation owned by attemptID.
func (s *BreakerSet) ReleaseProbe(attemptID string) bool {
	if s == nil || attemptID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	released := false
	for _, b := range s.breakers {
		if b.probeID == attemptID {
			b.probeID = ""
			b.probeGen = 0
			released = true
		}
	}
	return released
}

// OpenUntilForCandidates returns zero if at least one candidate endpoint is
// healthy (closed breaker). If every candidate endpoint is currently open, it
// returns the earliest cooldown expiry so scheduling wakes as soon as the
// first candidate recovers.
func (s *BreakerSet) OpenUntilForCandidates(endpoints []string, now time.Time) time.Time {
	if s == nil || len(endpoints) == 0 {
		return s.OpenUntil("", now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliest time.Time
	for _, ep := range endpoints {
		b, ok := s.breakers[normalizeEndpointKey(ep)]
		if !ok {
			return time.Time{}
		}
		until := b.OpenUntil(now)
		if until.IsZero() {
			return time.Time{}
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest
}
