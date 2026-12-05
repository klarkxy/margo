package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

var ErrPublishPending = errors.New("draft publication needs reconciliation")

func (db *DB) BeginPublish(id, token string, drops []string) (PublishIntent, error) {
	intentID, err := newPostingToken()
	if err != nil {
		return PublishIntent{}, err
	}
	intent := PublishIntent{ID: intentID, Dropped: append([]string(nil), drops...)}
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
		return PublishIntent{}, ErrPublishPending
	}
	if draft.Status != DraftOpen || draft.Posted != nil {
		return PublishIntent{}, ErrDraftNotOpen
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

func (db *DB) CancelPublish(id, token, publishID string) error {
	result, err := db.sql.Exec(`UPDATE drafts SET data = json_remove(data, '$.publish_intent')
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

func (db *DB) FinishPublish(id, token string, record PostRecord, entries []PRFinding, missingComments bool) error {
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
	} else {
		if draft.Posted.ReviewID != record.ReviewID || missingComments {
			return fmt.Errorf("cannot repair findings for review %d", record.ReviewID)
		}
		for _, entry := range entries {
			if entry.CommentID == 0 {
				continue
			}
			if _, err := tx.Exec(`UPDATE pr_findings SET comment_id = ? WHERE repo = ? AND number = ? AND finding_id = ? AND posted_draft_id = ?`,
				entry.CommentID, strings.ToLower(entry.Repo), entry.Number, entry.Finding.ID, draft.ID); err != nil {
				return err
			}
		}
	}
	draft.Status = DraftPosted
	if !missingComments {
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
