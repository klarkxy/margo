// Package policy is the pure decision layer of the watch runtime: given one
// PR's observation, durable facts, and attempt history, Decide says what the
// engine should do next. It performs no IO and holds no state.
package policy

import (
	"context"
	"errors"
	"strings"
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
	TriggerWatch  Trigger = "watch"
	TriggerManual Trigger = "manual"
)

type Reason string

const (
	ReasonClosed           Reason = "closed"
	ReasonAccessBlocked    Reason = "access_blocked"
	ReasonHeld             Reason = "held"
	ReasonNotWatched       Reason = "not_watched"
	ReasonIdentityUnknown  Reason = "identity_unknown"
	ReasonWhoMismatch      Reason = "who_mismatch"
	ReasonDraftPR          Reason = "draft_pr"
	ReasonAuthorNotAllowed Reason = "author_not_allowed"
	ReasonLockedNoAccess   Reason = "locked_no_access"
	ReasonAlreadyReviewed  Reason = "already_reviewed"
	ReasonFailed           Reason = "failed"
	ReasonCanceled         Reason = "canceled"
	ReasonRetryBackoff     Reason = "retry_backoff"
	ReasonDebounce         Reason = "debounce"
	ReasonChecksUnknown    Reason = "checks_unknown"
	ReasonChecksPending    Reason = "checks_pending"
	ReasonChecksFailed     Reason = "checks_failed"
	ReasonPaused           Reason = "paused"
	ReasonBreakerOpen      Reason = "breaker_open"
	ReasonQuotaHour        Reason = "quota_hour"
	ReasonQuotaDay         Reason = "quota_day"
	ReasonReady            Reason = "ready"
	ReasonManualRequest    Reason = "manual_request"
)

type StopScope string

const (
	StopNone  StopScope = ""
	StopWatch StopScope = "watch"
	StopAll   StopScope = "all"
)

type ErrorClass string

const (
	ErrClassProviderTransient ErrorClass = "provider_transient"
	ErrClassGitHubTransient   ErrorClass = "github_transient"
	ErrClassProviderRejected  ErrorClass = "provider_rejected"
	ErrClassTimeout           ErrorClass = "timeout"
	ErrClassRefused           ErrorClass = "refused"
	ErrClassCanceled          ErrorClass = "canceled"
	ErrClassInternal          ErrorClass = "internal"
)

type RepoScope struct {
	Watched     bool
	Blocked     bool
	Hold        bool
	WriteReview bool
}

type Observation struct {
	State              string
	Draft, Locked      bool
	Author             string
	AuthorAssociation  string
	RequestedReviewers []string
	HeadSHA            string
	HeadSeenAt         time.Time
}

type Checks struct {
	State  gh.ChecksState
	Failed bool
}

type DocFacts struct {
	Tracked        bool
	HasPostedDraft bool
	ReviewedHeads  map[string]bool
}

type AttemptSummary struct {
	ID           string
	Head         string
	Trigger      Trigger
	Retry        int
	RequestID    string
	Outcome      string
	UserCanceled bool
	ErrorClass   ErrorClass
	StartedAt    time.Time
	FinishedAt   time.Time
}

type Input struct {
	Now      time.Time
	Settings store.WatchSettings
	AutoPost bool
	Me       string
	Paused   bool
	Repo     RepoScope
	Pull     *Observation
	Checks   *Checks
	Doc      DocFacts
	Attempts []AttemptSummary
	Request  *state.Request

	WatchStarts      []time.Time
	BreakerOpenUntil time.Time
}

type Decision struct {
	Action    Action
	Reason    Reason
	Trigger   Trigger
	Head      string
	RequestID string
	Params    state.ReviewParams
	Retry     int
	At        time.Time

	NeedChecks   bool
	Tracked      bool
	Eligible     bool
	Stop         StopScope
	ClearRequest bool
}

const MaxRetries = 3
const ChecksPendingLimit = 30 * time.Minute

func matchesWho(in Input) bool {
	if in.Pull == nil {
		return false
	}
	who := in.Settings.Who
	match := false
	switch who {
	case "mine":
		match = in.Me != "" && strings.EqualFold(in.Pull.Author, in.Me)
	case "requested":
		if in.Me != "" {
			for _, reviewer := range in.Pull.RequestedReviewers {
				if strings.EqualFold(reviewer, in.Me) {
					match = true
					break
				}
			}
		}
	case "all":
		match = true
	}
	if !match && who == "requested" && in.Doc.Tracked && in.Doc.HasPostedDraft {
		// GitHub drops the review request once our review is submitted.
		match = true
	}
	return match
}

func whoNeedsIdentity(who string) bool {
	return who != "all"
}

func authorAllowed(authors []string, association string) bool {
	for _, author := range authors {
		if strings.EqualFold(author, association) {
			return true
		}
	}
	return false
}

func computeEligible(in Input) bool {
	if in.Pull == nil {
		return false
	}
	eligible := matchesWho(in) && !in.Pull.Draft && authorAllowed(in.Settings.Authors, in.Pull.AuthorAssociation)
	if eligible && in.Pull.Locked && !in.Repo.WriteReview {
		eligible = false
	}
	return eligible
}

// seqAnalysis is the retry state of one attempt sequence; the last attempt
// decides.
type seqAnalysis struct {
	neutral      bool // empty, or stopped / superseded / interrupted
	terminal     bool
	outcome      string
	retryPending bool
	nextRetry    int
	due          time.Time
}

func analyzeSequence(seq []AttemptSummary) seqAnalysis {
	if len(seq) == 0 {
		return seqAnalysis{neutral: true}
	}
	last := seq[len(seq)-1]
	switch last.Outcome {
	case state.OutcomeSucceeded:
		return seqAnalysis{terminal: true, outcome: last.Outcome}
	case state.OutcomeFailed:
		if Transient(last.ErrorClass) && last.Retry < MaxRetries {
			next := last.Retry + 1
			return seqAnalysis{retryPending: true, nextRetry: next, due: last.FinishedAt.Add(Backoff(next))}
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

// Decide computes the next action for one PR. The rules run in the order
// documented on the package; see the runtime design for details.
func Decide(in Input) Decision {
	var d Decision
	head := ""
	if in.Pull != nil {
		head = in.Pull.HeadSHA
		d.Tracked = matchesWho(in) || in.Doc.Tracked
		d.Eligible = computeEligible(in)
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
	if in.Repo.Hold {
		d.Action, d.Reason = ActionWait, ReasonHeld
		return d
	}

	if in.Request != nil {
		seq := analyzeSequence(manualAttempts(in.Attempts, in.Request))
		switch {
		case seq.terminal:
			d.ClearRequest = true
			// fall through to the watch rules
		case seq.retryPending:
			d.Trigger = TriggerManual
			d.RequestID = in.Request.ID
			d.Params = in.Request.Params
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
			d.Params = in.Request.Params
			d.Head = head
			return d
		}
	}

	// watch rules
	if in.Pull == nil {
		d.Action, d.Reason = ActionIdle, ReasonNotWatched
		return d
	}
	if !in.Repo.Watched {
		d.Action, d.Reason = ActionIdle, ReasonNotWatched
		d.Stop = StopWatch
		return d
	}
	if in.Me == "" && whoNeedsIdentity(in.Settings.Who) {
		d.Action, d.Reason = ActionWait, ReasonIdentityUnknown
		return d
	}
	if !d.Eligible {
		d.Action = ActionIdle
		d.Stop = StopWatch
		switch {
		case !matchesWho(in):
			d.Reason = ReasonWhoMismatch
		case in.Pull.Draft:
			d.Reason = ReasonDraftPR
		case !authorAllowed(in.Settings.Authors, in.Pull.AuthorAssociation):
			d.Reason = ReasonAuthorNotAllowed
		default:
			d.Reason = ReasonLockedNoAccess
		}
		return d
	}

	lowerHead := strings.ToLower(head)
	headSeq := analyzeSequence(attemptsOnHead(in.Attempts, head, false))
	watchSeq := analyzeSequence(attemptsOnHead(in.Attempts, head, true))
	if in.Doc.ReviewedHeads[lowerHead] ||
		(headSeq.terminal && headSeq.outcome == state.OutcomeSucceeded) ||
		(headSeq.neutral && watchSeq.terminal && watchSeq.outcome == state.OutcomeSucceeded) {
		d.Action, d.Reason = ActionIdle, ReasonAlreadyReviewed
		return d
	}
	if headSeq.terminal {
		d.Action = ActionIdle
		if headSeq.outcome == state.OutcomeStopped {
			d.Reason = ReasonCanceled
		} else {
			d.Reason = ReasonFailed
		}
		return d
	}
	if headSeq.neutral && watchSeq.terminal {
		d.Action = ActionIdle
		if watchSeq.outcome == state.OutcomeStopped {
			d.Reason = ReasonCanceled
		} else {
			d.Reason = ReasonFailed
		}
		return d
	}

	retry := 0
	if watchSeq.retryPending {
		if in.Now.Before(watchSeq.due) {
			d.Action, d.Reason = ActionWait, ReasonRetryBackoff
			d.Trigger = TriggerWatch
			d.Retry = watchSeq.nextRetry
			d.At = watchSeq.due
			return d
		}
		retry = watchSeq.nextRetry
	}
	if retry == 0 {
		if in.Now.Before(in.Pull.HeadSeenAt.Add(in.Settings.Debounce)) {
			d.Action, d.Reason = ActionWait, ReasonDebounce
			d.At = in.Pull.HeadSeenAt.Add(in.Settings.Debounce)
			return d
		}
		if in.Settings.WaitForChecks {
			switch {
			case in.Checks == nil:
				d.Action, d.Reason = ActionWait, ReasonChecksUnknown
				d.NeedChecks = true
				return d
			case in.Checks.Failed:
				// a checks API failure never blocks reviews
			case in.Checks.State == gh.ChecksFailed:
				d.Action, d.Reason = ActionIdle, ReasonChecksFailed
				return d
			case in.Checks.State == gh.ChecksPending:
				if in.Now.Sub(in.Pull.HeadSeenAt) < ChecksPendingLimit {
					d.Action, d.Reason = ActionWait, ReasonChecksPending
					d.NeedChecks = true
					deadline := in.Pull.HeadSeenAt.Add(ChecksPendingLimit)
					if in.Settings.Interval > 0 {
						interval := in.Now.Add(in.Settings.Interval)
						if interval.Before(deadline) {
							d.At = interval
						} else {
							d.At = deadline
						}
					} else {
						d.At = deadline
					}
					return d
				}
			}
		}
	}
	if in.Paused {
		d.Action, d.Reason = ActionWait, ReasonPaused
		return d
	}
	if in.BreakerOpenUntil.After(in.Now) {
		d.Action, d.Reason = ActionWait, ReasonBreakerOpen
		d.At = in.BreakerOpenUntil
		return d
	}
	if at, ok := quotaWait(in.WatchStarts, in.Now, time.Hour, in.Settings.PerHour); ok {
		d.Action, d.Reason = ActionWait, ReasonQuotaHour
		d.At = at
		return d
	}
	if at, ok := quotaWait(in.WatchStarts, in.Now, 24*time.Hour, in.Settings.PerDay); ok {
		d.Action, d.Reason = ActionWait, ReasonQuotaDay
		d.At = at
		return d
	}
	d.Action, d.Reason = ActionRun, ReasonReady
	d.Trigger = TriggerWatch
	d.Head = head
	d.Retry = retry
	return d
}

// quotaWait reports the time the earliest start inside the half-open window
// (now-window, now] leaves it, when the window holds limit or more starts.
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
	if count > 0 && count >= limit {
		return earliest.Add(window), true
	}
	return time.Time{}, false
}

// ShouldAutoPost reports whether a finished watch attempt's draft may be
// auto-posted. Head equality is not checked: runner.Post refuses stale heads.
func ShouldAutoPost(in Input, trigger Trigger) (bool, Reason) {
	if trigger != TriggerWatch {
		return false, ReasonManualRequest
	}
	if !in.AutoPost {
		return false, ""
	}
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
	if in.Me == "" && whoNeedsIdentity(in.Settings.Who) {
		return false, ReasonIdentityUnknown
	}
	if !computeEligible(in) {
		switch {
		case !matchesWho(in):
			return false, ReasonWhoMismatch
		case in.Pull.Draft:
			return false, ReasonDraftPR
		case !authorAllowed(in.Settings.Authors, in.Pull.AuthorAssociation):
			return false, ReasonAuthorNotAllowed
		default:
			return false, ReasonLockedNoAccess
		}
	}
	return true, ReasonReady
}

// ClassifyError maps an attempt error to its class. Canceled, deadline and
// review timeouts are checked first and are never transient.
func ClassifyError(err error) ErrorClass {
	if errors.Is(err, context.Canceled) {
		return ErrClassCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, review.ErrReviewTimeout) {
		return ErrClassTimeout
	}
	if errors.Is(err, runner.ErrRefused) || errors.Is(err, runner.ErrUsage) {
		return ErrClassRefused
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.Retryable() {
			return ErrClassProviderTransient
		}
		return ErrClassProviderRejected
	}
	var closed *llm.StreamClosedError
	if errors.As(err, &closed) {
		return ErrClassProviderTransient
	}
	var idle *llm.StreamIdleError
	if errors.As(err, &idle) {
		return ErrClassProviderTransient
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

// Transient reports whether an error class is worth an automatic retry.
func Transient(c ErrorClass) bool {
	return c == ErrClassProviderTransient || c == ErrClassGitHubTransient
}

// Backoff is the delay before retry number retry (1-based).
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

// Breaker stops watch runs while the provider keeps failing transiently.
type Breaker struct {
	Threshold int
	Window    time.Duration
	Cooldown  time.Duration

	failures    []time.Time
	lastFailure time.Time
	open        bool
}

func NewBreaker() *Breaker {
	return &Breaker{Threshold: 3, Window: 10 * time.Minute, Cooldown: 5 * time.Minute}
}

// Record notes one finished attempt outcome. An empty class (success) resets
// the count and closes the breaker; only provider_transient failures count.
func (b *Breaker) Record(class ErrorClass, at time.Time) {
	if class == "" {
		b.failures = nil
		b.open = false
		return
	}
	if class != ErrClassProviderTransient {
		return
	}
	b.failures = append(b.failures, at)
	b.lastFailure = at
	cutoff := at.Add(-b.Window)
	kept := b.failures[:0]
	for _, f := range b.failures {
		if !f.Before(cutoff) {
			kept = append(kept, f)
		}
	}
	b.failures = kept
	b.open = b.Threshold > 0 && len(b.failures) >= b.Threshold
}

// OpenUntil returns the time the breaker closes again, or zero when closed.
func (b *Breaker) OpenUntil(now time.Time) time.Time {
	if !b.open {
		return time.Time{}
	}
	until := b.lastFailure.Add(b.Cooldown)
	if now.Before(until) {
		return until
	}
	return time.Time{}
}
