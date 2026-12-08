package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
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
)

type DraftExcluded struct {
	Path   string               `json:"path"`
	Reason diff.ExclusionReason `json:"reason"`
}

type PostRecord struct {
	ReviewID          int64             `json:"review_id"`
	HTMLURL           string            `json:"html_url"`
	PostedAt          time.Time         `json:"posted_at"`
	Dropped           []string          `json:"dropped,omitempty"`
	Verdict           string            `json:"verdict,omitempty"`
	Rechecks          []finding.Recheck `json:"rechecks,omitempty"`
	RecheckCommentIDs map[string]int64  `json:"recheck_comment_ids,omitempty"`
	PublishID         string            `json:"publish_id,omitempty"`
}

type PublishIntent struct {
	ID                    string            `json:"id"`
	Dropped               []string          `json:"dropped,omitempty"`
	Verdict               string            `json:"verdict,omitempty"`
	Rechecks              []finding.Recheck `json:"rechecks"`
	RecheckCommentIDs     map[string]int64  `json:"recheck_comment_ids,omitempty"`
	ResolutionCommentIDs  map[string]int64  `json:"resolution_comment_ids,omitempty"`
	LabelsSynced          bool              `json:"labels_synced,omitempty"`
	Rejected422           bool              `json:"rejected_422,omitempty"`
	RejectedWithoutReview bool              `json:"rejected_without_review,omitempty"`
	RateLimited           bool              `json:"rate_limited,omitempty"`
}

type Draft struct {
	ID                   string            `json:"id"`
	Owner                string            `json:"owner"`
	Repo                 string            `json:"repo"`
	Number               int               `json:"number"`
	Title                string            `json:"title"`
	HTMLURL              string            `json:"html_url"`
	BaseSHA              string            `json:"base_sha"`
	HeadSHA              string            `json:"head_sha"`
	Model                string            `json:"model"`
	Effort               string            `json:"effort"`
	Plan                 string            `json:"plan"`
	Intensity            string            `json:"intensity,omitempty"`
	Language             string            `json:"language"`
	Status               string            `json:"status"`
	Posting              bool              `json:"-"`
	CreatedAt            time.Time         `json:"created_at"`
	Findings             []finding.Finding `json:"findings"`
	Excluded             []DraftExcluded   `json:"excluded,omitempty"`
	LogDir               string            `json:"log_dir,omitempty"`
	IncompleteDirections []string          `json:"incomplete_directions,omitempty"`
	Posted               *PostRecord       `json:"posted,omitempty"`
	PublishIntent        *PublishIntent    `json:"publish_intent,omitempty"`
	RetryDrops           []string          `json:"retry_drops"`
	Since                string            `json:"since,omitempty"`
	FullReason           string            `json:"full_reason,omitempty"`
	Rechecks             []finding.Recheck `json:"rechecks,omitempty"`
}

func validDraftID(id string) error {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return fmt.Errorf("%w %q", ErrInvalidDraftID, id)
	}
	return nil
}

func normalizeDraftStatus(d *Draft) {
	if d.Status != "" {
		return
	}
	if d.Posted != nil {
		d.Status = DraftPosted
	} else {
		d.Status = DraftOpen
	}
}

func draftJSON(d *Draft) (string, error) {
	normalizeDraftStatus(d)
	data, err := json.Marshal(d)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func scanDraft(id string, data string) (Draft, error) {
	var draft Draft
	if err := json.Unmarshal([]byte(data), &draft); err != nil {
		return Draft{}, fmt.Errorf("parse draft %s: %w", id, err)
	}
	if draft.ID == "" {
		draft.ID = id
	}
	normalizeDraftStatus(&draft)
	return draft, nil
}

type DraftSummary struct {
	ID               string         `json:"id"`
	Owner            string         `json:"owner"`
	Repo             string         `json:"repo"`
	Number           int            `json:"number"`
	Title            string         `json:"title"`
	HTMLURL          string         `json:"html_url"`
	BaseSHA          string         `json:"base_sha"`
	HeadSHA          string         `json:"head_sha"`
	Status           string         `json:"status"`
	Posting          bool           `json:"posting"`
	CreatedAt        time.Time      `json:"created_at"`
	PostableCount    int            `json:"postable_count"`
	FindingCounts    map[string]int `json:"finding_counts,omitempty"`
	ExcludedCount    int            `json:"excluded_count,omitempty"`
	PostedReviewID   int64          `json:"posted_review_id,omitempty"`
	PostedHTMLURL    string         `json:"posted_html_url,omitempty"`
	PublishIntentID  string         `json:"publish_intent_id,omitempty"`
	HasPublishIntent bool           `json:"has_publish_intent,omitempty"`
	RetryDrops       []string       `json:"retry_drops,omitempty"`
	FullReason       string         `json:"full_reason,omitempty"`
}

// SummarizeDraft reduces a full draft to its list representation.
func SummarizeDraft(draft Draft, posting bool) DraftSummary {
	sum := DraftSummary{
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
		RetryDrops:    draft.RetryDrops,
		FullReason:    draft.FullReason,
	}
	for _, f := range draft.Findings {
		if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
			sum.PostableCount++
		}
		sev := string(f.Severity)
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
		sum.PostedHTMLURL = draft.Posted.HTMLURL
	}
	if draft.PublishIntent != nil {
		sum.HasPublishIntent = true
		sum.PublishIntentID = draft.PublishIntent.ID
	}
	return sum
}

// ListDraftSummaries returns bounded draft summaries newest first. Rows
// before the (beforeCreatedAt, beforeID) cursor in the list order are
// returned when beforeCreatedAt > 0.
