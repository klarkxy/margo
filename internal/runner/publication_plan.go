package runner

import (
	"strings"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
)

// ReviewPlan includes writes to existing discussions that are invisible in
// the primary review. The guarded plan also supplies the durable intent.
type ReviewPlan struct {
	gh.ReviewRequest
	ResolutionCommentIDs map[string]int64
	// Keep the complete rendered text in the confirmation when the visible
	// body is shortened. Omitted findings can still affect the local receipt.
	UntruncatedBody string
}

func reviewPlan(d store.Draft, body string, comments []gh.ReviewComment, commentIDs map[string]int64) ReviewPlan {
	id := strings.Repeat("0", store.PublishIDLength)
	var targets map[string]int64
	switch {
	case d.PublishIntent != nil:
		id = d.PublishIntent.ID
		targets = d.PublishIntent.ResolutionCommentIDs
	case d.Posted != nil:
		id = d.Posted.PublishID
	default:
		for _, r := range d.Rechecks {
			if _, requested := d.ReplyRequests[r.ID]; requested || r.ExecutionFailed {
				continue
			}
			if root := commentIDs[r.ID]; r.Status == finding.RecheckResolved && root > 0 {
				if targets == nil {
					targets = make(map[string]int64)
				}
				targets[r.ID] = root
			}
		}
	}
	visible := sink.ReviewBody(body, publishMarker(id))
	plan := ReviewPlan{
		ReviewRequest:        gh.ReviewRequest{CommitID: d.HeadSHA, Body: visible, Comments: comments},
		ResolutionCommentIDs: targets,
	}
	if visible != strings.TrimSpace(body) {
		plan.UntruncatedBody = body
	}
	return plan
}

func PreviewReviewPlan(ledger Ledger, d store.Draft, drop map[string]bool) (ReviewPlan, error) {
	if d.Reply != nil {
		return ReviewPlan{ReviewRequest: gh.ReviewRequest{CommitID: d.HeadSHA, Body: d.Reply.Body}}, nil
	}
	publication, drop, commentIDs, err := previewDraftInputs(ledger, d, drop)
	if err != nil {
		return ReviewPlan{}, err
	}
	body, comments, _, _ := sink.GitHubReview(publication, drop, commentIDs)
	return reviewPlan(d, body, comments, commentIDs), nil
}

func PreviewDraftReview(ledger Ledger, d store.Draft, drop map[string]bool) (gh.ReviewRequest, error) {
	plan, err := PreviewReviewPlan(ledger, d, drop)
	return plan.ReviewRequest, err
}

func PreviewDraft(ledger Ledger, d store.Draft, drop map[string]bool) (string, error) {
	preview, _, err := PreviewDraftDetails(ledger, d, drop)
	return preview, err
}

// PreviewDraftDetails uses one read of the previous findings for both the
// local preview and the set of unavailable choices.
func PreviewDraftDetails(ledger Ledger, d store.Draft, drop map[string]bool) (string, []string, error) {
	if d.Reply != nil {
		return d.Reply.Body, nil, nil
	}
	publication, drop, commentIDs, err := previewDraftInputs(ledger, d, drop)
	if err != nil {
		return "", nil, err
	}
	preview := sink.DraftPreview(publication, drop, commentIDs)
	if d.FullReason != "" {
		preview = "Full review: " + d.FullReason + "\n" + preview
	}
	return preview, sink.PreviouslyPosted(publication, commentIDs), nil
}
