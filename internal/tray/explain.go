package tray

import (
	"context"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

type suggestion string

const (
	suggestNone       suggestion = ""
	suggestRetry      suggestion = "retry"
	suggestReviewNow  suggestion = "reviewNow"
	suggestRepos      suggestion = "repos"
	suggestLimits     suggestion = "limits"
	suggestResume     suggestion = "resume"
	suggestModel      suggestion = "model"
	suggestReview     suggestion = "review"
	suggestPublish    suggestion = "publish"
	suggestCreateRule suggestion = "createRule"
)

type explanation struct {
	key               string
	primary           suggestion
	secondary         suggestion
	secondaryLabelKey string
}

var reasonExplanations = map[policy.Reason]explanation{
	policy.ReasonVerificationPending: {key: "reason_verification_pending", primary: suggestNone},

	policy.ReasonClosed:            {key: "reason_closed", primary: suggestNone},
	policy.ReasonAccessBlocked:     {key: "reason_access_blocked", primary: suggestRepos},
	policy.ReasonHeld:              {key: "reason_held", primary: suggestReviewNow},
	policy.ReasonPartialDiscovery:  {key: "reason_partial_discovery", primary: suggestReviewNow},
	policy.ReasonPersistenceFailed: {key: "reason_persistence_failed", primary: suggestReviewNow},
	policy.ReasonScanUnverified:    {key: "reason_scan_unverified", primary: suggestReviewNow},
	policy.ReasonNotWatched:        {key: "reason_not_watched", primary: suggestRepos},
	policy.ReasonIdentityUnknown:   {key: "reason_identity_unknown", primary: suggestNone},
	policy.ReasonReviewersUnknown:  {key: "reason_reviewers_unknown"},
	policy.ReasonWhoMismatch:       {key: "reason_who_mismatch", primary: suggestReviewNow, secondary: suggestCreateRule},
	policy.ReasonDraftPR:           {key: "reason_draft_pr", primary: suggestReviewNow},
	policy.ReasonAuthorNotAllowed:  {key: "reason_author_not_allowed", primary: suggestReviewNow, secondary: suggestCreateRule},
	policy.ReasonRuleReview:        {key: "reason_rule_review", primary: suggestNone},
	policy.ReasonRuleSkip:          {key: "reason_rule_skip", primary: suggestReviewNow, secondary: suggestCreateRule},
	policy.ReasonNoRuleMatched:     {key: "reason_no_rule_matched", primary: suggestReviewNow, secondary: suggestCreateRule},
	policy.ReasonLockedNoAccess:    {key: "reason_locked_no_access", primary: suggestNone},
	policy.ReasonAlreadyReviewed:   {key: "reason_already_reviewed", primary: suggestNone},
	policy.ReasonFailed:            {key: "reason_failed", primary: suggestRetry},
	policy.ReasonCanceled:          {key: "reason_canceled", primary: suggestReviewNow},
	policy.ReasonRetryBackoff:      {key: "reason_retry_backoff", primary: suggestNone},
	policy.ReasonDebounce:          {key: "reason_debounce", primary: suggestNone},
	policy.ReasonChecksUnknown:     {key: "reason_checks_unknown", primary: suggestNone},
	policy.ReasonChecksPending:     {key: "reason_checks_pending", primary: suggestNone},
	policy.ReasonChecksFailed:      {key: "reason_checks_failed", primary: suggestReviewNow},
	policy.ReasonPaused:            {key: "reason_paused", primary: suggestResume},
	policy.ReasonBreakerOpen:       {key: "reason_breaker_open", primary: suggestModel},
	policy.ReasonQuotaHour:         {key: "reason_quota_hour", primary: suggestLimits},
	policy.ReasonQuotaDay:          {key: "reason_quota_day", primary: suggestLimits},
	policy.ReasonTokenBudgetGlobal: {key: "reason_token_budget_global", primary: suggestLimits},
	policy.ReasonTokenBudgetRepo:   {key: "reason_token_budget_repo", primary: suggestRepos},
}

var errorExplanations = map[policy.ErrorClass]explanation{
	policy.ErrClassProviderTransient:     {key: "errClass_provider_transient", primary: suggestRetry},
	policy.ErrClassProviderStreamBreaker: {key: "errClass_provider_stream_breaker", primary: suggestModel, secondary: suggestRetry},
	policy.ErrClassGitHubTransient:       {key: "errClass_github_transient", primary: suggestRetry},
	policy.ErrClassIncompleteRetry:       {key: "errClass_incomplete_retry", primary: suggestNone},
	policy.ErrClassProviderRejected:      {key: "errClass_provider_rejected", primary: suggestModel, secondary: suggestRetry},
	policy.ErrClassTimeout:               {key: "errClass_timeout", primary: suggestRetry, secondary: suggestReview, secondaryLabelKey: "suggestTimeout"},
	policy.ErrClassUnverified:            {key: "errClass_pr_unverified", primary: suggestNone},
	policy.ErrClassRefused:               {key: "errClass_refused", primary: suggestNone},
	policy.ErrClassTooLarge:              {key: "errClass_too_large", primary: suggestNone},
	policy.ErrClassCanceled:              {key: "errClass_canceled", primary: suggestReviewNow},
	policy.ErrClassInternal:              {key: "errClass_internal", primary: suggestRetry},
}

func explainPR(view engine.PRView) (explanation, bool) {
	if view.Running != nil {
		return explanation{}, false
	}
	if verifyingPR(view) && view.Reason != policy.ReasonAccessBlocked {
		return reasonExplanations[policy.ReasonVerificationPending], true
	}
	switch view.Reason {
	case "", policy.ReasonReady, policy.ReasonManualRequest:
		return explanation{}, false
	}
	ex, ok := reasonExplanations[view.Reason]
	return ex, ok
}

// attemptErrorText renders the raw attempt error. A too_large error keeps its
// numbers and is localized, so the UI reads "N lines, over the M line limit".
func (m *Model) attemptErrorText(a engine.AttemptView) string {
	if a.ErrorClass == policy.ErrClassTooLarge {
		if lines, limit, ok := policy.ParseTooLarge(a.Error); ok {
			return fmt.Sprintf(m.Text("errTooLargeDetail"), lines, limit)
		}
	}
	return a.Error
}

// publicationReasonKeys maps the engine-side publication reason codes that
// policy does not name to their localized keys.
var publicationReasonKeys = map[string]string{
	engine.ReasonShutdown:          "pubReason_shutdown",
	engine.ReasonHeadChanged:       "pubReason_head_changed",
	engine.ReasonDraftHandled:      "pubReason_draft_handled",
	engine.ReasonDraftUnavailable:  "pubReason_draft_unavailable",
	engine.ReasonDraftIncomplete:   "pubReason_draft_incomplete",
	engine.ReasonAutoPostDisabled:  "pubReason_auto_post_disabled",
	engine.ReasonScopeChanged:      "pubReason_scope_changed",
	engine.ReasonCanceledHead:      "pubReason_canceled_head",
	engine.ReasonAccountChanged:    "pubReason_account_changed",
	engine.ReasonAccountUnverified: "pubReason_account_unverified",
	engine.ReasonDraftBusy:         "pubReason_draft_busy",
	engine.ReasonRepoMoved:         "pubReason_repo_moved",
}

// publicationReadReasonKeys localizes the github_read_<kind> codes a
// temporary read hold produces. A kind neither layer knows still renders the
// generic wait text instead of an unknown code.
var publicationReadReasonKeys = map[string]string{
	"server":     "pubReason_read_server",
	"rate_limit": "pubReason_read_rate_limit",
	"permit":     "pubReason_read_permit",
	"timeout":    "pubReason_read_timeout",
	"transport":  "pubReason_read_transport",
	"canceled":   "pubReason_read_canceled",
	"permission": "pubReason_read_permission",
}

// publicationReasonText renders the structured reason of a deferred or
// skipped automatic publication. A code unknown to both layers stays
// localized as unknown instead of leaking the raw code.
func (m *Model) publicationReasonText(reason string) string {
	if reason == "" {
		return ""
	}
	if ex, ok := reasonExplanations[policy.Reason(reason)]; ok && ex.key != "" {
		return m.Text(ex.key)
	}
	if key, ok := publicationReasonKeys[reason]; ok {
		return m.Text(key)
	}
	if kind, ok := strings.CutPrefix(reason, "github_read_"); ok {
		if key, known := publicationReadReasonKeys[kind]; known {
			return m.Text(key)
		}
		return m.Text("pubReason_read_wait")
	}
	return m.Text("serviceUnknownVersion")
}

func explainAttemptError(a engine.AttemptView) explanation {
	if !attemptError(a) && publishFailed(a) {
		return explanation{key: "errPublish_failed", primary: suggestNone}
	}
	if a.ErrorClass != "" {
		if ex, ok := errorExplanations[a.ErrorClass]; ok {
			return ex
		}
	} else {
		switch a.Outcome {
		case state.OutcomeTimedOut:
			return errorExplanations[policy.ErrClassTimeout]
		case state.OutcomeInterrupted:
			return explanation{key: "errOutcome_interrupted", primary: suggestRetry}
		}
	}
	return errorExplanations[policy.ErrClassInternal]
}

func (m *Model) suggestionLabel(s suggestion) string {
	switch s {
	case suggestRetry:
		return m.Text("retry")
	case suggestReviewNow:
		return m.Text("manualTrigger")
	case suggestRepos:
		return m.Text("suggestRepos")
	case suggestLimits:
		return m.Text("suggestLimits")
	case suggestResume:
		return m.Text("resume")
	case suggestModel:
		return m.Text("suggestModel")
	case suggestPublish:
		return m.Text("suggestPublish")
	case suggestCreateRule:
		return m.Text("prCreateRuleFrom")
	}
	return ""
}

func (m *Model) matchedRuleText(view engine.PRView) string {
	if view.MatchedRuleIndex != nil {
		num := *view.MatchedRuleIndex + 1
		name := strings.TrimSpace(view.MatchedRuleName)
		isSkip := view.RuleReason == policy.ReasonRuleSkip || view.Reason == policy.ReasonRuleSkip
		if isSkip {
			if name != "" {
				return fmt.Sprintf(m.Text("prMatchedRuleSkip"), num, name)
			}
			return fmt.Sprintf(m.Text("prMatchedRuleSkipUnnamed"), num)
		}
		if name != "" {
			return fmt.Sprintf(m.Text("prMatchedRule"), num, name)
		}
		return fmt.Sprintf(m.Text("prMatchedRuleUnnamed"), num)
	}
	if view.RuleReason == policy.ReasonNoRuleMatched || view.Reason == policy.ReasonNoRuleMatched {
		return m.Text("prNoRuleMatched")
	}
	return ""
}

func (m *Model) explanationSuggestionLabel(ex explanation, s suggestion) string {
	if s == ex.secondary && ex.secondaryLabelKey != "" {
		return m.Text(ex.secondaryLabelKey)
	}
	return m.suggestionLabel(s)
}

func (m *Model) validSuggestion(s suggestion, view engine.PRView) suggestion {
	switch s {
	case suggestRetry:
		if prIsClosed(view) || verifyingPR(view) {
			return suggestNone
		}
		if canRetryPR(view) {
			return suggestRetry
		}
		return suggestReviewNow
	case suggestReviewNow:
		if prIsClosed(view) || verifyingPR(view) {
			return suggestNone
		}
	case suggestResume:
		status, _, _, _, _, _, _ := m.refreshSnapshot()
		if !status.Paused {
			return suggestNone
		}
	}
	return s
}

func (m *Model) visibleSuggestions(ex explanation, view engine.PRView) (primary, secondary suggestion) {
	primary = m.validSuggestion(ex.primary, view)
	secondary = m.validSuggestion(ex.secondary, view)
	if secondary == primary {
		secondary = suggestNone
	}
	return primary, secondary
}

func (m *Model) runSuggestion(s suggestion, repo string, number int) {
	switch s {
	case suggestRetry:
		m.runRetry(repo, number, "")
	case suggestReviewNow:
		m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, repo, number, "") })
	case suggestRepos:
		m.openRepoList("")
		if m.Redraw != nil {
			m.Redraw()
		}
	case suggestLimits:
		m.JumpToLimits()
	case suggestResume:
		m.Run(m.Resume)
	case suggestModel:
		m.JumpToModelSettings()
	case suggestReview:
		m.JumpToReviewSettings()
	case suggestPublish:
		m.JumpToPublishSettings()
	case suggestCreateRule:
		author, assoc := "", ""
		m.mu.Lock()
		for _, pv := range m.prs {
			if strings.EqualFold(pv.Key.FullName(), repo) && pv.Key.Number == number {
				author, assoc = pv.Author, pv.AuthorAssociation
				break
			}
		}
		m.mu.Unlock()
		m.createRuleFromPR(repo, author, assoc)
	}
}

func (m *Model) runRetry(repo string, number int, attemptID string) {
	m.Run(func(ctx context.Context) error { return m.Retry(ctx, repo, number, attemptID) })
}
