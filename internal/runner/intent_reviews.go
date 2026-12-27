package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
)

type intentReviews struct {
	primary     gh.PullReview
	parts       []gh.PullReview
	unsubmitted []gh.PullReview
	visible     map[int64]bool // All listed IDs, true only for verified pending reviews.
}

// A missing pending review is a durable cleanup obligation, but the older
// observation cannot authorize a DELETE. Persist the receipt before waiting.
type reviewReceipt struct {
	store.PostRecord
	cleanupErr error
}

// mergeEarlier keeps submitted parts from either read. Pending reviews need
// current evidence; distinguish a missing ID from a visible ineligible one.
func (latest *intentReviews) mergeEarlier(first intentReviews) (missing []int64) {
	for _, id := range first.cleanupIDs(nil) {
		if _, seen := latest.visible[id]; !seen {
			missing = append(missing, id)
		}
	}
	for id, eligible := range first.visible {
		if !eligible {
			latest.visible[id] = false
		}
	}
	parts := first.parts
	for _, part := range latest.parts {
		if !slices.ContainsFunc(parts, func(p gh.PullReview) bool { return p.ID == part.ID }) {
			parts = append(parts, part)
		}
	}
	latest.parts = parts
	return missing
}

// Never expand the cleanup set saved with a primary, even when refreshing
// the list to discover additional batches for comment repair.
func (found intentReviews) cleanupIDs(saved *store.PostRecord) []int64 {
	var ids []int64
	for _, r := range found.unsubmitted {
		if !found.visible[r.ID] {
			continue
		}
		if saved != nil && (!slices.Contains(saved.PendingReviewIDs, r.ID) ||
			saved.ReviewID == r.ID || slices.Contains(saved.ReviewIDs, r.ID)) {
			continue
		}
		ids = append(ids, r.ID)
	}
	return ids
}

// If a follow-up read fails, preserve earlier IDs that are still absent.
func (found intentReviews) pendingObservations(previous []int64) []int64 {
	ids := found.cleanupIDs(nil)
	for _, id := range previous {
		if _, seen := found.visible[id]; !seen {
			ids = append(ids, id)
		}
	}
	return ids
}

// recheckPending returns the remaining obligations even on a lookup error.
// The receipt must still record parts confirmed by this read so a later stale
// list cannot make them eligible for deletion again.
func (found intentReviews) recheckPending(ctx context.Context, client *gh.Client, draft store.Draft, missing []int64) ([]int64, error) {
	record := draft.Posted
	if record == nil {
		record = &store.PostRecord{ReviewIDs: draft.PublishIntent.PartReviewIDs, PendingReviewIDs: draft.PublishIntent.PendingReviewIDs}
	}
	ids := found.cleanupIDs(draft.Posted)
	for _, id := range record.PendingReviewIDs {
		if _, seen := found.visible[id]; !seen && id != record.ReviewID && !slices.Contains(record.ReviewIDs, id) && !slices.Contains(missing, id) {
			missing = append(missing, id)
		}
	}
	// A list gap is not evidence of a successful DELETE. Require a verified
	// review from the saved receipt before interpreting a detail 404.
	receiptVisible := found.primary.ID > 0 && found.primary.ID == record.ReviewID ||
		slices.ContainsFunc(found.parts, func(p gh.PullReview) bool { return slices.Contains(record.ReviewIDs, p.ID) })
	for i, id := range missing {
		if !receiptVisible {
			return append(ids, missing[i:]...), fmt.Errorf("cannot verify the publisher of missing pending review %d", id)
		}
		deleted, err := client.PullReviewDeleted(ctx, draft.Owner, draft.Repo, draft.Number, id)
		if err != nil {
			return append(ids, missing[i:]...), fmt.Errorf("check missing pending review %d: %w", id, err)
		}
		if !deleted {
			return append(ids, missing[i:]...), fmt.Errorf("pending review %d still exists but is missing from the review list", id)
		}
	}
	return ids, nil
}

func (found intentReviews) submittedIDs(record store.PostRecord) []int64 {
	ids := make([]int64, 0, len(record.ReviewIDs)+len(found.parts)+1)
	seen := map[int64]bool{record.ReviewID: true}
	add := func(id int64) {
		if id > 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, id := range record.ReviewIDs {
		add(id)
	}
	for _, part := range found.parts {
		add(part.ID)
	}
	if record.ReviewID > 0 {
		ids = append(ids, record.ReviewID)
	}
	return ids
}

func saveUnconfirmedReviews(ledger Ledger, draft store.Draft, token string, parts, pending []int64) error {
	intent := draft.PublishIntent
	if slices.Equal(intent.PartReviewIDs, parts) && slices.Equal(intent.PendingReviewIDs, pending) {
		return nil
	}
	if err := ledger.SaveUnconfirmedReviews(draft.ID, token, intent.ID, parts, pending); err != nil {
		return fmt.Errorf("save partial review evidence: %w", err)
	}
	intent.PartReviewIDs, intent.PendingReviewIDs = parts, pending
	return nil
}

func needsCommentRepair(record store.PostRecord, comments []gh.ReviewComment) bool {
	for _, comment := range comments {
		id, ok := sink.ParseFindingMetadata(comment.Body)
		if ok && record.RootCommentIDs[id] == 0 && !slices.Contains(record.Quarantined, id) {
			return true
		}
	}
	return false
}

func findIntentReviews(ctx context.Context, client *gh.Client, draft store.Draft) (intentReviews, error) {
	intent := draft.PublishIntent
	reviews, err := client.ListReviews(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		return intentReviews{}, err
	}
	login, err := client.VerifyIdentity(ctx)
	checkViewer := false
	if err != nil {
		var apiErr *gh.APIError
		if client.User != "" || !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || apiErr.RateLimited {
			return intentReviews{}, err
		}
		checkViewer = true
	}
	if login == "" && !checkViewer {
		return intentReviews{}, errors.New("could not determine the authenticated GitHub review author")
	}
	primaryMarker := publishMarker(intent.ID)
	partMarker := publishPartMarker(intent.ID)
	out := intentReviews{visible: make(map[int64]bool, len(reviews))}
	var wrongPendingHead error
	var foreignMarker *gh.PullReview
	unsubmittedIDs := map[int64]bool{}
	seenParts := map[int64]bool{}
	for _, review := range reviews {
		// Overlapping pages can contain incompatible snapshots of the same
		// ID. Only allow deletion if every occurrence was verified pending.
		wasPending, seen := out.visible[review.ID]
		out.visible[review.ID] = false
		submitted := review.State != "PENDING" && !review.SubmittedAt.IsZero()
		pendingWithoutCommit := review.State == "PENDING" && review.SubmittedAt.IsZero() && review.CommitID == ""
		matchesCommit := strings.EqualFold(review.CommitID, draft.HeadSHA)
		body := strings.TrimSpace(review.Body)
		lastLine := body[strings.LastIndexByte(body, '\n')+1:]
		isPrimary := lastLine == primaryMarker
		isPart := lastLine == partMarker
		if !isPrimary && !isPart {
			continue
		}
		pending := review.ID > 0 && review.State == "PENDING" && review.SubmittedAt.IsZero() && (matchesCommit || pendingWithoutCommit)
		eligible := intent.Rejected422 || intent.RateLimited || (review.ID > 0 && submitted && matchesCommit) || (pending && (!checkViewer || review.NodeID != ""))
		authored := strings.EqualFold(review.User.Login, login)
		if checkViewer {
			if !eligible && review.NodeID == "" {
				continue
			}
			authored, err = client.ReviewAuthoredByViewer(ctx, review.NodeID)
			if err != nil {
				return intentReviews{}, err
			}
		}
		if !authored {
			foreignMarker = &review
			continue
		}
		if !eligible {
			continue
		}
		if !matchesCommit && !pendingWithoutCommit {
			mismatch := fmt.Errorf("GitHub review %d matching the publish intent has a missing or different commit; check the PR before retrying", review.ID)
			if review.State != "PENDING" {
				return intentReviews{}, mismatch
			}
			wrongPendingHead = mismatch
			continue
		}
		if review.ID <= 0 {
			return intentReviews{}, errors.New("GitHub review matching the publish intent has no ID")
		}
		if !submitted {
			out.visible[review.ID] = pending && (!seen || wasPending)
			if !unsubmittedIDs[review.ID] {
				unsubmittedIDs[review.ID] = true
				out.unsubmitted = append(out.unsubmitted, review)
			}
			continue
		}
		if isPart {
			if !seenParts[review.ID] {
				seenParts[review.ID] = true
				out.parts = append(out.parts, review)
			}
			continue
		}
		if out.primary.ID != 0 && out.primary.ID != review.ID {
			return intentReviews{}, errors.New("multiple GitHub reviews match the publish intent")
		}
		out.primary = review
	}
	// A later stale snapshot cannot undo a submission observed before a
	// crash, even if the primary has not been confirmed yet.
	if draft.Posted == nil {
		for _, id := range intent.PartReviewIDs {
			out.visible[id] = false
		}
	}
	// A different head cannot authorize cleanup. Without a confirmed
	// primary it must still block resubmission after a rejection.
	if wrongPendingHead != nil && out.primary.ID == 0 && draft.Posted == nil {
		return intentReviews{}, wrongPendingHead
	}
	if out.primary.ID > 0 || len(out.parts) > 0 {
		return out, nil
	}
	if len(unsubmittedIDs) > 1 {
		return intentReviews{}, errors.New("multiple GitHub reviews match the publish intent")
	}
	if len(out.unsubmitted) == 0 && foreignMarker != nil {
		return intentReviews{}, fmt.Errorf("GitHub review %d has the publish marker but is not verified as yours; reconcile using the original publishing account", foreignMarker.ID)
	}
	return out, nil
}

func (found intentReviews) deletePending(ctx context.Context, client *gh.Client, draft store.Draft, submitted []int64) error {
	for _, r := range found.unsubmitted {
		if r.State != "PENDING" || !r.SubmittedAt.IsZero() {
			return fmt.Errorf("GitHub review %d matching the publish intent is not pending", r.ID)
		}
	}
	for _, id := range found.cleanupIDs(draft.Posted) {
		if slices.Contains(submitted, id) {
			continue
		}
		if err := client.DeletePendingReview(ctx, draft.Owner, draft.Repo, draft.Number, id); err != nil {
			return err
		}
	}
	return nil
}

func findReviewsForCleanup(ctx context.Context, client *gh.Client, draft store.Draft, intent store.PublishIntent) (intentReviews, error) {
	intent.Rejected422 = true
	draft.PublishIntent = &intent
	return findIntentReviews(ctx, client, draft)
}

func cleanupPendingIntentReviews(ctx context.Context, client *gh.Client, draft store.Draft, intent store.PublishIntent, submitted []int64) error {
	found, err := findReviewsForCleanup(ctx, client, draft, intent)
	if err != nil {
		return err
	}
	return found.deletePending(ctx, client, draft, submitted)
}
