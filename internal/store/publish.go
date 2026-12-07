package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

var ErrPublishPending = errors.New("draft publication needs reconciliation")

type PublishPendingError struct {
	DraftID string
	Cause   error
}

func (e *PublishPendingError) Command() string { return "margo post " + e.DraftID + " --reconcile" }

func (e *PublishPendingError) Error() string {
	message := fmt.Sprintf("%s: %s; run %s to check the original review without reposting", ErrPublishPending, e.DraftID, e.Command())
	if e.Cause != nil {
		message += ": " + e.Cause.Error()
	}
	return message
}

func (e *PublishPendingError) Is(target error) bool { return target == ErrPublishPending }
func (e *PublishPendingError) Unwrap() error        { return e.Cause }

func (db *DB) BeginPublish(id, token string, intent PublishIntent) (PublishIntent, error) {
	intentID, err := newPostingToken()
	if err != nil {
		return PublishIntent{}, err
	}
	intent.ID = intentID
	tx, err := db.sql.Begin()
	if err != nil {
		return PublishIntent{}, err
	}
	defer tx.Rollback()
	draft, err := claimedDraftTx(tx, id, token)
	if err != nil {
		return PublishIntent{}, err
	}
	if draft.PublishIntent != nil {
		return PublishIntent{}, &PublishPendingError{DraftID: id}
	}
	if draft.Status != DraftOpen || draft.Posted != nil {
		return PublishIntent{}, ErrDraftNotOpen
	}
	var pendingID string
	err = tx.QueryRow(`SELECT id FROM drafts WHERE owner = ? AND repo = ? AND number = ? AND lower(head_sha) = lower(?)
		AND id != ? AND json_extract(data, '$.publish_intent.id') IS NOT NULL ORDER BY created_at, id LIMIT 1`,
		strings.ToLower(draft.Owner), strings.ToLower(draft.Repo), draft.Number, draft.HeadSHA, id).Scan(&pendingID)
	if err == nil {
		return PublishIntent{}, &PublishPendingError{DraftID: pendingID, Cause: errors.New("reconcile before publishing this head again")}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return PublishIntent{}, err
	}
	draft.PublishIntent = &intent
	raw, err := draftJSON(&draft)
	if err != nil {
		return PublishIntent{}, err
	}
	if _, err := tx.Exec(`UPDATE drafts SET data = ? WHERE id = ?`, raw, id); err != nil {
		return PublishIntent{}, err
	}
	return intent, tx.Commit()
}

func (db *DB) MarkPublishRejected422(id, token, publishID string) error {
	return db.updateUnconfirmedPublish(id, token, publishID, `json_set(data, '$.publish_intent.rejected_422', json('true'))`)
}

func (db *DB) MarkPublishRejectedWithoutReview(id, token, publishID string) error {
	return db.updateUnconfirmedPublish(id, token, publishID, `json_set(data, '$.publish_intent.rejected_without_review', json('true'))`)
}

func (db *DB) MarkPublishRateLimited(id, token, publishID string) error {
	return db.updateUnconfirmedPublish(id, token, publishID, `json_set(data, '$.publish_intent.rate_limited', json('true'))`)
}

func (db *DB) CancelPublish(id, token, publishID string) error {
	return db.updateUnconfirmedPublish(id, token, publishID, `json_remove(
		CASE WHEN json_extract(data, '$.publish_intent.rejected_422')
			OR json_extract(data, '$.publish_intent.rejected_without_review')
			OR json_extract(data, '$.publish_intent.rate_limited') THEN
			json_set(data, '$.retry_drops', json(COALESCE(json_extract(data, '$.publish_intent.dropped'), '[]')))
		ELSE data END, '$.publish_intent')`)
}

func (db *DB) updateUnconfirmedPublish(id, token, publishID, update string) error {
	result, err := db.sql.Exec(`UPDATE drafts SET data = `+update+`
		WHERE id = ? AND posting_token = ? AND json_extract(data, '$.publish_intent.id') = ?
		AND json_extract(data, '$.posted.review_id') IS NULL`, id, token, publishID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("unconfirmed publish intent is not held: %s", id)
	}
	return nil
}

func claimedDraftTx(tx *sql.Tx, id, token string) (Draft, error) {
	var raw string
	err := tx.QueryRow(`SELECT data FROM drafts WHERE id = ? AND posting_token = ?`, id, token).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Draft{}, fmt.Errorf("%w: draft claim is not held: %s", ErrDraftBusy, id)
	}
	if err != nil {
		return Draft{}, err
	}
	return scanDraft(id, raw)
}

func (db *DB) FinishPublish(id, token string, record PostRecord, entries []PRFinding, keepIntent bool) error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	draft, err := claimedDraftTx(tx, id, token)
	if err != nil {
		return err
	}
	if draft.PublishIntent == nil || draft.PublishIntent.ID != record.PublishID {
		return fmt.Errorf("publish intent does not match receipt: %s", id)
	}
	if draft.Posted == nil {
		publishedAt := record.PostedAt.UnixMilli()
		if err := upsertPRFindingsTx(tx, entries, publishedAt, record.ReviewID); err != nil {
			return err
		}
		for _, recheck := range draft.Rechecks {
			if err := setPRFindingStatus(tx, draft.Owner+"/"+draft.Repo, draft.Number, recheck.ID, recheck.Status, draft.HeadSHA, publishedAt, record.ReviewID); err != nil {
				return err
			}
		}
		draft.Posted = &record
	} else if draft.Posted.ReviewID != record.ReviewID {
		return fmt.Errorf("cannot repair findings for review %d", record.ReviewID)
	}
	for _, entry := range entries {
		if entry.CommentID == 0 {
			continue
		}
		if err := repairPublishComment(tx, id, entry); err != nil {
			return err
		}
	}
	draft.Status = DraftPosted
	draft.RetryDrops = nil
	if !keepIntent {
		draft.PublishIntent = nil
	}
	raw, err := draftJSON(&draft)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE drafts SET status = ?, data = ? WHERE id = ?`, draft.Status, raw, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) SavePublishEffects(id, token, publishID string, labelsSynced bool, pendingReplies map[string]int64, complete bool) error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	draft, err := claimedDraftTx(tx, id, token)
	if err != nil {
		return err
	}
	if draft.Posted == nil || draft.PublishIntent == nil || draft.PublishIntent.ID != publishID {
		return fmt.Errorf("publish intent does not match saved receipt: %s", id)
	}
	if complete {
		draft.PublishIntent = nil
	} else {
		draft.PublishIntent.LabelsSynced = labelsSynced
		draft.PublishIntent.ResolutionCommentIDs = pendingReplies
	}
	raw, err := draftJSON(&draft)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE drafts SET data = ? WHERE id = ?`, raw, id); err != nil {
		return err
	}
	return tx.Commit()
}

func repairPublishComment(tx *sql.Tx, draftID string, entry PRFinding) error {
	repo := strings.ToLower(entry.Repo)
	result, err := tx.Exec(`UPDATE pr_findings SET comment_id = ? WHERE repo = ? AND number = ? AND finding_id = ?
		AND (posted_draft_id = ? OR COALESCE(comment_id, 0) = 0)`,
		entry.CommentID, repo, entry.Number, entry.Finding.ID, draftID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 0 {
		return err
	}
	var hasThread bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pr_findings WHERE repo = ? AND number = ? AND finding_id = ? AND comment_id > 0)`,
		repo, entry.Number, entry.Finding.ID).Scan(&hasThread); err != nil {
		return err
	}
	if !hasThread {
		return fmt.Errorf("cannot save comment %d for finding %s", entry.CommentID, entry.Finding.ID)
	}
	return nil
}
