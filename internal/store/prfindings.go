package store

import "github.com/klarkxy/margo/internal/finding"

const (
	PRFindingOpen      = "open"
	PRFindingResolved  = "resolved"
	PRFindingUnclear   = "unclear"
	PRFindingDismissed = "dismissed"
	PRFindingRebutted  = finding.RecheckRebutted
)

type PRFinding struct {
	Repo            string          `json:"repo"`
	Number          int             `json:"number"`
	Finding         finding.Finding `json:"finding"`
	Status          string          `json:"status"`
	CommentID       int64           `json:"comment_id,omitempty"`
	PostedDraftID   string          `json:"posted_draft_id,omitempty"`
	LastCheckedHead string          `json:"last_checked_head,omitempty"`
}
