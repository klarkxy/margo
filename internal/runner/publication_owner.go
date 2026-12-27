package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

// Installation credentials can lack /user. Only a non-rate-limited 403
// on the default client permits viewerDidAuthor instead.
type reviewViewer struct {
	login        string
	id           int64
	installation bool
}

func verifiedReviewViewer(ctx context.Context, client *gh.Client) (reviewViewer, error) {
	login, err := client.VerifyIdentity(ctx)
	if changed := client.CheckPublicationCredential(ctx); changed != nil {
		return reviewViewer{}, changed
	}
	if err != nil {
		var apiErr *gh.APIError
		if client.User == "" && errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden && !apiErr.RateLimited {
			return reviewViewer{installation: true}, nil
		}
		return reviewViewer{}, err
	}
	if strings.TrimSpace(login) == "" {
		return reviewViewer{}, errors.New("could not determine the authenticated GitHub review author")
	}
	return reviewViewer{login: login, id: client.ViewerID(login)}, nil
}

func (v reviewViewer) authored(ctx context.Context, client *gh.Client, review gh.PullReview) (bool, error) {
	if v.installation {
		return client.ReviewAuthoredByViewer(ctx, review.NodeID)
	}
	if v.id > 0 && review.User.ID > 0 {
		return review.User.ID == v.id, nil
	}
	return strings.EqualFold(review.User.Login, v.login), nil
}

// A saved primary receipt may still have labels or resolution replies to
// send. The receipt alone cannot authorize a different account.
func verifySavedReview(ctx context.Context, client *gh.Client, draft store.Draft, expectedInline []gh.ReviewComment) (reviewReceipt, error) {
	rec := reviewReceipt{PostRecord: *draft.Posted}
	if rec.Partial || rec.ReviewID <= 0 || draft.PublishIntent.ID == "" || rec.PublishID != "" && rec.PublishID != draft.PublishIntent.ID {
		return rec, errors.New("saved review does not match a complete publish intent")
	}
	viewer, err := verifiedReviewViewer(ctx, client)
	if err != nil {
		return rec, fmt.Errorf("could not verify the original publishing account: %w", err)
	}
	if rec.PublisherID > 0 && viewer.id > 0 && rec.PublisherID != viewer.id {
		return rec, errors.New("GitHub account changed; reconcile using the original publishing account")
	}
	known := rec.PublisherID > 0 && rec.PublisherID == viewer.id && rec.PublishID != ""
	repair := len(rec.PendingReviewIDs) != 0 || !rec.ReviewIDsComplete && needsCommentRepair(rec.PostRecord, expectedInline)
	if known && !repair {
		return rec, nil
	}
	// Older receipts may lack the numeric publisher, especially reviews with
	// no inline comments. Require the exact submitted primary, never another
	// review by the same login, a part marker or a pending review.
	found, err := findIntentReviewsAs(ctx, client, draft, viewer)
	if err != nil {
		return rec, fmt.Errorf("could not verify the original publishing account: %w", err)
	}
	primary := found.primary
	// A recorded numeric author must not degrade to a login-only match.
	// Installations instead prove authorship on the exact submitted review.
	unverified := rec.PublisherID > 0 && !viewer.installation && viewer.id == 0 && primary.User.ID == 0
	if primary.ID != 0 && primary.ID != rec.ReviewID {
		return rec, errors.New("could not verify the original publishing account: multiple GitHub reviews match the publish intent")
	}
	if unverified || !known && primary.ID == 0 || rec.PublisherID > 0 && primary.User.ID > 0 && primary.User.ID != rec.PublisherID {
		return rec, errors.New("could not verify the original publishing account for the saved review")
	}
	rec.PublishID = draft.PublishIntent.ID
	if rec.PublisherID == 0 {
		rec.PublisherID = primary.User.ID
	}
	// Reuse the verified snapshot. A known primary may be temporarily
	// absent, but only freshly verified pending reviews may be deleted.
	if repair {
		rec.ReviewIDs = found.submittedIDs(rec.PostRecord)
		rec.PendingReviewIDs, rec.cleanupErr = found.recheckPending(ctx, client, draft, nil)
	}
	return rec, nil
}
