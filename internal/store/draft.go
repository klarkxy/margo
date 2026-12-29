package store

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/repopath"
)

const (
	DraftOpen      = "open"
	DraftPosted    = "posted"
	DraftDiscarded = "discarded"
	DraftStale     = "stale"
)

var (
	ErrInvalidDraftID = errors.New("invalid draft id")
	ErrDraftNotFound  = errors.New("draft not found")
	ErrDraftPosted    = errors.New("draft already posted")
	ErrDraftNotOpen   = errors.New("draft is not open")
	ErrDraftBusy      = errors.New("draft is being posted")
	ErrRecheckPending = errors.New("draft is waiting for rechecks")
)

type DraftExcluded struct {
	Path   string               `json:"path"`
	Reason diff.ExclusionReason `json:"reason"`
}

type PostRecord struct {
	ReplyIDs       map[int64]int64  `json:"reply_ids,omitempty"` // reply ID to root comment ID
	PublisherID    int64            `json:"publisher_id,omitempty"`
	RootCommentIDs map[string]int64 `json:"root_comment_ids,omitempty"`
	ReviewID       int64            `json:"review_id"`
	ReviewIDs      []int64          `json:"review_ids,omitempty"`
	// Only a direct submission can confirm that every batch ID was seen.
	// Older receipts and receipts reconstructed from a list may omit parts.
	ReviewIDsComplete bool              `json:"review_ids_complete,omitempty"`
	PendingReviewIDs  []int64           `json:"pending_review_ids,omitempty"` // Verified leftovers awaiting cleanup, never submitted IDs.
	Quarantined       []string          `json:"quarantined,omitempty"`
	Partial           bool              `json:"partial,omitempty"`
	HTMLURL           string            `json:"html_url"`
	PostedAt          time.Time         `json:"posted_at"`
	Dropped           []string          `json:"dropped,omitempty"`
	Verdict           string            `json:"verdict,omitempty"`
	Rechecks          []finding.Recheck `json:"rechecks,omitempty"`
	RecheckCommentIDs map[string]int64  `json:"recheck_comment_ids,omitempty"`
	PublishID         string            `json:"publish_id,omitempty"`
	InlineMinSeverity string            `json:"inline_min_severity,omitempty"`
}

// PublishIDLength is the number of hex characters in a new ledger intent ID.
// Review previews reserve this space for the reconciliation marker.
const PublishIDLength = 32

type PublishIntent struct {
	// Verified observations retained across interruptions before the primary
	// receipt exists. Pending IDs always require fresh verification.
	PartReviewIDs    []int64 `json:"part_review_ids,omitempty"`
	PendingReviewIDs []int64 `json:"pending_review_ids,omitempty"`

	AutoReplies           bool              `json:"auto_replies,omitempty"`
	ID                    string            `json:"id"`
	StartedAt             time.Time         `json:"started_at,omitzero"`
	Dropped               []string          `json:"dropped,omitempty"`
	Verdict               string            `json:"verdict,omitempty"`
	Rechecks              []finding.Recheck `json:"rechecks"`
	RecheckCommentIDs     map[string]int64  `json:"recheck_comment_ids,omitempty"`
	ResolutionCommentIDs  map[string]int64  `json:"resolution_comment_ids,omitempty"`
	LabelsSynced          bool              `json:"labels_synced,omitempty"`
	Rejected422           bool              `json:"rejected_422,omitempty"`
	RejectedWithoutReview bool              `json:"rejected_without_review,omitempty"`
	RateLimited           bool              `json:"rate_limited,omitempty"`
	InlineMinSeverity     string            `json:"inline_min_severity,omitempty"`
}

type ReplyTrigger struct {
	CommentID, AuthorID int64
	UpdatedAt           time.Time
	Body, Reason        string
}

type ReplyDraft struct {
	ParentID                                  string    `json:"parent_id,omitempty"`
	AutoPending                               bool      `json:"auto_pending,omitempty"`
	RetryAt                                   time.Time `json:"retry_at,omitzero"`
	LocalReason                               string    `json:"local_reason,omitempty"`
	RequestID, RootID, ViewerID               int64
	Login, BaseURL, Body, OriginID, FindingID string
	Triggers                                  []ReplyTrigger
}

type Draft struct {
	ReplyDraftIDs        []string            `json:"reply_draft_ids,omitempty"`
	Reply                *ReplyDraft         `json:"reply,omitempty"`
	ReplyRequests        map[string]int64    `json:"reply_requests,omitempty"`
	ID                   string              `json:"id"`
	Owner                string              `json:"owner"`
	Repo                 string              `json:"repo"`
	Number               int                 `json:"number"`
	Title                string              `json:"title"`
	HTMLURL              string              `json:"html_url"`
	BaseSHA              string              `json:"base_sha"`
	HeadSHA              string              `json:"head_sha"`
	Model                string              `json:"model"`
	Effort               string              `json:"effort"`
	Plan                 string              `json:"plan"`
	Intensity            string              `json:"intensity,omitempty"`
	Language             string              `json:"language"`
	Status               string              `json:"status"`
	Posting              bool                `json:"-"`
	CreatedAt            time.Time           `json:"created_at"`
	Assessment           *finding.Assessment `json:"assessment,omitempty"`
	Findings             []finding.Finding   `json:"findings"`
	Excluded             []DraftExcluded     `json:"excluded,omitempty"`
	LogDir               string              `json:"log_dir,omitempty"`
	ReviewDirections     []string            `json:"review_directions,omitempty"`
	IncompleteDirections []string            `json:"incomplete_directions,omitempty"`
	Coverage             *CoverageSummary    `json:"coverage,omitempty"`
	Warnings             []string            `json:"warnings,omitempty"`
	Posted               *PostRecord         `json:"posted,omitempty"`
	PublishIntent        *PublishIntent      `json:"publish_intent,omitempty"`
	RetryDrops           []string            `json:"retry_drops"`
	Since                string              `json:"since,omitempty"`
	FullReason           string              `json:"full_reason,omitempty"`
	Rechecks             []finding.Recheck   `json:"rechecks,omitempty"`
	PendingRechecks      []string            `json:"pending_rechecks,omitempty"`
	// AnchorSizeExcluded retains pending full patches across partial reviews
	// and temporary exclusions. A NUL prefix marks a Go-quoted Git path
	// whose original bytes cannot be distinguished after JSON conversion.
	// Persist [] for known empty coverage. A missing list on an incremental
	// draft predates this tracking and cannot certify coverage.
	AnchorSizeExcluded []string `json:"anchor_size_excluded,omitzero"`
	// Only a successful handoff may undo this coverage-based downgrade.
	RecheckApprovalWithheld bool `json:"recheck_approval_withheld,omitempty"`
	// InlineMinSeverity is the resolved threshold used when rendering this
	// draft. It is derived per read and is not persisted on the draft itself.
	InlineMinSeverity string `json:"-"`
	// PreviouslyPosted identifies findings the publisher will skip because
	// they already have inline comments. Derived only for draft previews.
	PreviouslyPosted []string `json:"-"`
}

// HasReviewFailures excludes newly queued requests that have not run yet.
// They block publishing without changing the completed workers' outcome.
func (d Draft) HasReviewFailures() bool {
	return d.Coverage.HasFailures() || len(d.IncompleteDirections) > 0 || len(d.FailedPaths()) > 0 ||
		slices.ContainsFunc(d.Rechecks, func(r finding.Recheck) bool { return r.ExecutionFailed })
}

// ForReport also guards older drafts that record failures without coverage.
// Keep recovery details private to the ledger and preserve historical receipts.
func (d Draft) ForReport() Draft {
	d.Assessment = reportAssessment(d.Assessment, d.Coverage.IsIncomplete() || d.HasReviewFailures())
	d.RecheckApprovalWithheld = false
	if intent := d.PublishIntent; intent != nil && (len(intent.PartReviewIDs) > 0 || len(intent.PendingReviewIDs) > 0) {
		public := *intent
		public.PartReviewIDs, public.PendingReviewIDs = nil, nil
		d.PublishIntent = &public
	}
	return d
}

func (d Draft) IsIncomplete() bool {
	return len(d.PendingRechecks) > 0 || d.HasReviewFailures()
}

// BlocksAutoPost keeps failed work and ambiguous partial summaries local.
// An explicit scope limit may leave files unselected without a failed agent.
func (d Draft) BlocksAutoPost() bool {
	if d.IsIncomplete() {
		return true
	}
	c := d.Coverage
	if !c.IsIncomplete() {
		return false
	}
	return c.SkippedFiles == 0 || c.ReviewedFiles()+c.SkippedFiles != c.SelectedFiles ||
		c.ReviewedDirections() != c.SelectedDirections
}

// CanWaitForRechecks allows a publication hold only when the bound requests
// could actually complete the draft. Never assume an unbound failure will heal.
func (d Draft) CanWaitForRechecks() bool {
	if len(d.PendingRechecks) == 0 {
		return false
	}
	repair := false
	for _, r := range d.Rechecks {
		if r.ExecutionFailed {
			if !slices.Contains(d.PendingRechecks, r.ID) {
				return false
			}
			repair = true
		}
	}
	d.Rechecks, d.PendingRechecks = nil, nil
	if repair {
		d.ClearRecheckFailure()
	}
	return !d.BlocksAutoPost()
}

const RecheckIncompleteWarning = "Recheck incomplete. Failed decisions were not applied."

// ClearRecheckFailure updates only the draft after a failed item
// has been replaced. Leave the run artifact and independent failures intact.
func (d *Draft) ClearRecheckFailure() {
	c := d.Coverage
	if c == nil || c.RunFailure == nil || !c.RunFailure.RecheckOnly || c.Status != CoverageFailed ||
		slices.ContainsFunc(d.Rechecks, func(r finding.Recheck) bool { return r.ExecutionFailed }) ||
		c.ReviewedFiles() != c.SelectedFiles || c.ReviewedDirections() != c.SelectedDirections ||
		c.SkippedFiles != 0 || len(c.UnreviewedFiles) != 0 || len(c.SkipReasons) != 0 {
		return
	}
	clean := *c
	clean.RunFailure = nil
	clean.Status = CoverageComplete
	if clean.SelectedFiles == 0 {
		clean.Status = CoverageSkipped
	}
	if clean.HasFailures() || len(d.IncompleteDirections) > 0 || len(d.FailedPaths()) > 0 {
		return
	}
	d.Coverage = &clean
	if d.RecheckApprovalWithheld && d.Assessment != nil && d.Assessment.Verdict == finding.AssessmentNeedsDecision {
		d.Assessment = finding.CloneAssessment(d.Assessment)
		d.Assessment.Verdict = finding.AssessmentApproved
	}
	d.RecheckApprovalWithheld = false
	d.Warnings = slices.DeleteFunc(slices.Clone(d.Warnings), func(w string) bool {
		return w == RecheckIncompleteWarning ||
			strings.HasPrefix(w, "recheck stopped at ") && strings.HasSuffix(w, " before completing; review coverage may be incomplete.")
	})
}

// FailedPaths lists files left unreviewed because their review agent failed,
// timed out, or stopped early due to a limit. Size and group limits are scope
// choices, not failures.
func (d Draft) FailedPaths() []string {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || seen[p] || repopath.Denied(p) {
			return
		}
		seen[p] = true
		paths = append(paths, p)
	}
	for _, item := range d.Excluded {
		if item.Reason == diff.ExclusionAgentFailed || item.Reason == diff.ExclusionTimedOut {
			add(item.Path)
		}
	}
	if d.Coverage != nil {
		addedFromFailures := false
		for _, f := range d.Coverage.Failures {
			if f.Path != "" {
				add(f.Path)
				addedFromFailures = true
			}
		}
		if !addedFromFailures && d.Coverage.FailedFiles > 0 && d.Coverage.SkippedFiles == 0 {
			for _, p := range d.Coverage.UnreviewedFiles {
				add(p)
			}
		}
	}
	return paths
}

// DraftKind is derived from the stored draft, including drafts created before
// the API exposed a kind. No change to the on-disk draft is required.
type DraftKind string

const (
	DraftKindReview DraftKind = "review"
	DraftKindReply  DraftKind = "reply"
)

func (d *Draft) Kind() DraftKind {
	if d.Reply != nil {
		return DraftKindReply
	}
	return DraftKindReview
}

// ReviewRechecks returns the saved publication decisions when available.
// A legacy receipt may only have the original draft's rechecks.
func (d Draft) ReviewRechecks() []finding.Recheck {
	if d.Posted != nil && len(d.Posted.Rechecks) > 0 {
		return d.Posted.Rechecks
	}
	if d.Posted == nil && d.PublishIntent != nil && d.PublishIntent.Rechecks != nil {
		return d.PublishIntent.Rechecks
	}
	return d.Rechecks
}

type DraftSummary struct {
	Kind             DraftKind        `json:"kind,omitempty"`
	ReviewLogin      string           `json:"review_login,omitempty"` // Optional journal attribution supplied by the service.
	ID               string           `json:"id"`
	Owner            string           `json:"owner"`
	Repo             string           `json:"repo"`
	Number           int              `json:"number"`
	Title            string           `json:"title"`
	HTMLURL          string           `json:"html_url"`
	BaseSHA          string           `json:"base_sha"`
	HeadSHA          string           `json:"head_sha"`
	Status           string           `json:"status"`
	Posting          bool             `json:"posting"`
	CreatedAt        time.Time        `json:"created_at"`
	PostableCount    int              `json:"postable_count"`
	FindingCounts    map[string]int   `json:"finding_counts,omitempty"`
	ExcludedCount    int              `json:"excluded_count,omitempty"`
	Incomplete       bool             `json:"incomplete,omitempty"`
	CoverageStatus   CoverageStatus   `json:"coverage_status,omitempty"`
	Coverage         *CoverageSummary `json:"coverage,omitempty"`
	Warnings         []string         `json:"warnings,omitempty"`
	PostedReviewID   int64            `json:"posted_review_id,omitempty"`
	PostedPartial    bool             `json:"posted_partial,omitempty"`
	PostedHTMLURL    string           `json:"posted_html_url,omitempty"`
	PostedAt         time.Time        `json:"posted_at,omitempty,omitzero"`
	PublishIntentID  string           `json:"publish_intent_id,omitempty"`
	HasPublishIntent bool             `json:"has_publish_intent,omitempty"`
	RetryDrops       []string         `json:"retry_drops,omitempty"`
	FullReason       string           `json:"full_reason,omitempty"`
	Trigger          string           `json:"trigger,omitempty"`
	PublishStatus    string           `json:"publish_status,omitempty"`
	PublishReason    string           `json:"publish_reason,omitempty"`
	PublishError     string           `json:"publish_error,omitempty"`
	PublishWarnings  []string         `json:"publish_warnings,omitempty"`

	PublishRetryAt      time.Time `json:"publish_retry_at,omitzero"`
	CanTakeOver         bool      `json:"can_take_over,omitempty"`
	TakeoverSupported   bool      `json:"takeover_supported,omitempty"`
	PendingRecheckCount int       `json:"pending_recheck_count,omitempty"`
}

// NeedsDraftAttention includes unpublished drafts and any unresolved publish receipt.
func NeedsDraftAttention(status string, hasPublishIntent bool) bool {
	return status == DraftOpen || hasPublishIntent
}

func SummarizeDraft(draft Draft, posting bool) DraftSummary {
	sum := DraftSummary{
		Kind:          draft.Kind(),
		ID:            draft.ID,
		Owner:         draft.Owner,
		Repo:          draft.Repo,
		Number:        draft.Number,
		Title:         draft.Title,
		HTMLURL:       draft.HTMLURL,
		BaseSHA:       draft.BaseSHA,
		HeadSHA:       draft.HeadSHA,
		Status:        draft.Status,
		Posting:       posting,
		CreatedAt:     draft.CreatedAt,
		ExcludedCount: len(draft.Excluded),
		Incomplete:    draft.IsIncomplete(),
		Warnings:      slices.Clone(draft.Warnings),
		RetryDrops:    draft.RetryDrops,
		FullReason:    draft.FullReason,

		PendingRecheckCount: len(draft.PendingRechecks),
	}
	if draft.Coverage != nil {
		cov := draft.Coverage.Sanitized()
		sum.CoverageStatus = cov.Status
		sum.Coverage = cov
	}
	for _, f := range draft.Findings {
		if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
			sum.PostableCount++
		}
		sev := string(f.Severity.Canonical())
		if sev == "" {
			sev = "unknown"
		}
		if sum.FindingCounts == nil {
			sum.FindingCounts = map[string]int{}
		}
		sum.FindingCounts[sev]++
	}
	if draft.Posted != nil {
		sum.PostedReviewID = draft.Posted.ReviewID
		sum.PostedPartial = draft.Posted.Partial
		sum.PostedHTMLURL = draft.Posted.HTMLURL
		sum.PostedAt = draft.Posted.PostedAt
	}
	if draft.PublishIntent != nil {
		sum.HasPublishIntent = true
		sum.PublishIntentID = draft.PublishIntent.ID
	}
	return sum
}
