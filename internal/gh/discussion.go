package gh

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// NormalizeText canonicalizes GitHub prose before excerpting or comparing it.
// GitHub's web editor and API clients can submit different line endings.
func NormalizeText(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// DiscussionReview is one submitted pull request review entry returned by
// GitHub's GET /repos/{owner}/{repo}/pulls/{number}/reviews endpoint.
type DiscussionReview struct {
	ID          int64
	Author      string
	State       string
	Body        string
	CommitID    string
	SubmittedAt string
}

// DiscussionReviewComment is one inline pull request review comment returned by
// GitHub's GET /repos/{owner}/{repo}/pulls/{number}/comments endpoint.
type DiscussionReviewComment struct {
	ID                int64
	ReviewID          int64
	InReplyToID       int64
	Author            string
	Body              string
	Path              string
	Line              int
	StartLine         int
	OriginalLine      int
	OriginalStartLine int
	Side              string
	CommitID          string
	OriginalCommitID  string
	CreatedAt         string
	UpdatedAt         string
}

// ReviewFilterResult holds filtered PR reviews along with separate skip counts
// for empty COMMENTED shells and unpublished PENDING drafts.
type ReviewFilterResult struct {
	Reviews        []DiscussionReview
	SkippedEmpty   int
	SkippedPending int
}

// PullReviewsPage reads one page of up to 20 pull request reviews.
func (c *Client) PullReviewsPage(ctx context.Context, owner, repo string, number, page int) ([]DiscussionReview, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=20&page=%d", url.PathEscape(owner), url.PathEscape(repo), number, page)
	var payload []struct {
		ID          int64  `json:"id"`
		State       string `json:"state"`
		Body        string `json:"body"`
		CommitID    string `json:"commit_id"`
		SubmittedAt string `json:"submitted_at"`
		User        struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return nil, err
	}
	if payload == nil || len(payload) > 20 {
		return nil, fmt.Errorf("invalid GitHub pull reviews page")
	}
	reviews := make([]DiscussionReview, len(payload))
	for i, item := range payload {
		reviews[i] = DiscussionReview{
			ID:          item.ID,
			Author:      item.User.Login,
			State:       item.State,
			Body:        NormalizeText(item.Body),
			CommitID:    item.CommitID,
			SubmittedAt: item.SubmittedAt,
		}
	}
	return reviews, nil
}

// PullReviewCommentsPage reads one page of up to 20 inline pull request review comments.
func (c *Client) PullReviewCommentsPage(ctx context.Context, owner, repo string, number, page int) ([]DiscussionReviewComment, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments?per_page=20&page=%d", url.PathEscape(owner), url.PathEscape(repo), number, page)
	var payload []struct {
		ID                int64  `json:"id"`
		ReviewID          int64  `json:"pull_request_review_id"`
		InReplyToID       int64  `json:"in_reply_to_id"`
		Body              string `json:"body"`
		Path              string `json:"path"`
		Line              int    `json:"line"`
		StartLine         int    `json:"start_line"`
		OriginalLine      int    `json:"original_line"`
		OriginalStartLine int    `json:"original_start_line"`
		Side              string `json:"side"`
		CommitID          string `json:"commit_id"`
		OriginalCommitID  string `json:"original_commit_id"`
		CreatedAt         string `json:"created_at"`
		UpdatedAt         string `json:"updated_at"`
		User              struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return nil, err
	}
	if payload == nil || len(payload) > 20 {
		return nil, fmt.Errorf("invalid GitHub pull review comments page")
	}
	comments := make([]DiscussionReviewComment, len(payload))
	for i, item := range payload {
		comments[i] = DiscussionReviewComment{
			ID:                item.ID,
			ReviewID:          item.ReviewID,
			InReplyToID:       item.InReplyToID,
			Author:            item.User.Login,
			Body:              NormalizeText(item.Body),
			Path:              item.Path,
			Line:              item.Line,
			StartLine:         item.StartLine,
			OriginalLine:      item.OriginalLine,
			OriginalStartLine: item.OriginalStartLine,
			Side:              item.Side,
			CommitID:          item.CommitID,
			OriginalCommitID:  item.OriginalCommitID,
			CreatedAt:         item.CreatedAt,
			UpdatedAt:         item.UpdatedAt,
		}
	}
	return comments, nil
}

// FilterDiscussionReviews drops pending drafts and empty COMMENTED review shells
// (which GitHub creates as wrappers around standalone inline review comments).
func FilterDiscussionReviews(reviews []DiscussionReview) ReviewFilterResult {
	res := ReviewFilterResult{Reviews: make([]DiscussionReview, 0, len(reviews))}
	for _, r := range reviews {
		state := strings.ToUpper(strings.TrimSpace(r.State))
		if state == "PENDING" {
			res.SkippedPending++
			continue
		}
		if (state == "COMMENTED" || state == "") && strings.TrimSpace(r.Body) == "" {
			res.SkippedEmpty++
			continue
		}
		r.State = state
		res.Reviews = append(res.Reviews, r)
	}
	return res
}
