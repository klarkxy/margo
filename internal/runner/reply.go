package runner

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func postReply(ctx context.Context, d Deps, client *gh.Client, draft store.Draft, token string, confirm func(store.Draft, string) bool) (PostResult, error) {
	r := draft.Reply
	if r.BaseURL == "" || strings.TrimSuffix(client.BaseURL, "/") != strings.TrimSuffix(r.BaseURL, "/") || r.ViewerID <= 0 || r.RootID <= 0 || strings.TrimSpace(r.Body) == "" {
		return PostResult{}, refusedErrorf("invalid reply or GitHub host mismatch")
	}
	intent := draft.PublishIntent
	var result PostResult
	if intent == nil {
		if d.SkipDraft && r.ParentID != "" && !r.AutoPending {
			return result, ErrAutoPostSkipped
		}
		if !confirm(draft, r.Body) {
			return result, refusedErrorf("post aborted")
		}
		ctx = client.BindReply(ctx)
		if err := followup.VerifyReply(ctx, client, r.Login, r.ViewerID, followup.DraftRequest(draft)); err != nil {
			if movedErr := markMovedRepoDraftStale(d, draft, err); movedErr != nil {
				return result, movedErr
			}
			return result, err
		}
		pr, err := checkPublishPR(ctx, d, client, draft)
		if err != nil {
			return result, err
		}
		if pr.Locked {
			return result, refusedErrorf("conversation locked")
		}
		if d.CanWriteReview != nil {
			if err := d.CanWriteReview(draft.Owner, draft.Repo); err != nil {
				return result, err
			}
		}
		if d.SkipDraft && (d.AllowAutoPost == nil || !d.AllowAutoPost(pr)) {
			return result, ErrAutoPostSkipped
		}
		started, err := d.Ledger.BeginPublish(draft.ID, token, store.PublishIntent{Rechecks: draft.Rechecks})
		if err != nil {
			return result, claimPostError(draft.ID, err)
		}
		intent = &started
	}
	marked := r.Body + "\n\n" + publishMarker(intent.ID)
	result.ReviewAttempted = true
	var id int64
	var sendErr error
	if draft.PublishIntent == nil {
		id, sendErr = client.ReplyToComment(ctx, draft.Owner, draft.Repo, draft.Number, r.RootID, marked)
	}
	postedAt := time.Now()
	if id <= 0 {
		match, err := findIntentReply(ctx, client, draft, marked)
		if err != nil {
			return result, reconciliationError(draft.ID, errors.Join(sendErr, err))
		}
		id = match.ID
		if !match.CreatedAt.IsZero() {
			postedAt = match.CreatedAt
		}
		result.Reconciled = true
	}
	result.HTMLURL = commentLink(PRRequest{Owner: draft.Owner, Repo: draft.Repo, Number: draft.Number}, draft.HTMLURL, id)
	record := store.PostRecord{PublishID: intent.ID, PublisherID: r.ViewerID, PostedAt: postedAt, HTMLURL: result.HTMLURL, ReplyIDs: map[int64]int64{id: r.RootID}, Rechecks: draft.Rechecks}
	if err := retryPublishWrite(func() error { return finishPublish(d.Ledger, draft.ID, token, record, nil, false) }); err != nil {
		return result, reconciliationError(draft.ID, err)
	}
	return result, nil
}

func findIntentReply(ctx context.Context, client *gh.Client, draft store.Draft, marked string) (gh.PullComment, error) {
	comments, err := client.ListPullComments(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		return gh.PullComment{}, err
	}
	r := draft.Reply
	var match gh.PullComment
	want := strings.ReplaceAll(marked, "\r\n", "\n")
	for _, c := range comments {
		if c.ID <= 0 || c.InReplyToID != r.RootID || c.AuthorID != r.ViewerID || strings.ReplaceAll(c.Body, "\r\n", "\n") != want {
			continue
		}
		if match.ID != 0 && match.ID != c.ID {
			return gh.PullComment{}, errors.New("multiple replies match the publish intent")
		}
		match = c
	}
	if match.ID == 0 {
		return gh.PullComment{}, errors.New("no matching GitHub reply found for the publish intent")
	}
	return match, nil
}
