package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/finding"
)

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

func scanPRFinding(row interface{ Scan(dest ...any) error }) (PRFinding, error) {
	var out PRFinding
	var data, status, draft, head sql.NullString
	var comment sql.NullInt64
	err := row.Scan(&out.Repo, &out.Number, &out.Finding.ID, &data, &status, &comment, &draft, &head)
	if err != nil {
		return PRFinding{}, err
	}
	if err := json.Unmarshal([]byte(nullStringValue(data)), &out.Finding); err != nil {
		return PRFinding{}, err
	}
	out.Status = nullStringValue(status)
	out.CommentID = comment.Int64
	out.PostedDraftID = nullStringValue(draft)
	out.LastCheckedHead = nullStringValue(head)
	return out, nil
}

func (db *DB) PRFindings(repo string, number int) ([]PRFinding, error) {
	rows, err := db.sql.Query(`SELECT repo, number, finding_id, finding, status, comment_id, posted_draft_id, last_checked_head FROM pr_findings WHERE repo = ? AND number = ? ORDER BY finding_id`, strings.ToLower(repo), number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PRFinding{}
	for rows.Next() {
		row, err := scanPRFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// UpsertPRFindings inserts or replaces finding records; comment_id is always overwritten.
func (db *DB) UpsertPRFindings(entries []PRFinding) error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := upsertPRFindingsTx(tx, entries, time.Now().UnixMilli(), 0); err != nil {
		return err
	}
	return tx.Commit()
}

func upsertPRFindingsTx(tx *sql.Tx, entries []PRFinding, updatedAt, reviewID int64) error {
	for _, entry := range entries {
		data, err := json.Marshal(entry.Finding)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO pr_findings(repo, number, finding_id, finding, status, comment_id, posted_draft_id, last_checked_head, updated_at, last_review_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(repo, number, finding_id) DO UPDATE SET finding=excluded.finding, status=excluded.status,
			comment_id=excluded.comment_id,
			posted_draft_id=excluded.posted_draft_id, last_checked_head=excluded.last_checked_head,
			updated_at=MAX(pr_findings.updated_at, excluded.updated_at),
			last_review_id=CASE WHEN excluded.last_review_id = 0 AND excluded.updated_at <= pr_findings.updated_at
				THEN pr_findings.last_review_id ELSE excluded.last_review_id END
			WHERE excluded.last_review_id = 0 OR
				(pr_findings.updated_at, pr_findings.last_review_id) <= (excluded.updated_at, excluded.last_review_id)`,
			strings.ToLower(entry.Repo), entry.Number, entry.Finding.ID, string(data), entry.Status, entry.CommentID, entry.PostedDraftID, entry.LastCheckedHead, updatedAt, reviewID)
		if err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) SetPRFindingStatus(repo string, number int, findingID, status, head string) error {
	return setPRFindingStatus(db.sql, repo, number, findingID, status, head, time.Now().UnixMilli(), 0)
}

func setPRFindingStatus(db interface {
	Exec(string, ...any) (sql.Result, error)
}, repo string, number int, findingID, status, head string, updatedAt, reviewID int64) error {
	_, err := db.Exec(`UPDATE pr_findings SET status = ?1, last_checked_head = ?2, updated_at = MAX(updated_at, ?3),
		last_review_id = CASE WHEN ?4 = 0 AND ?3 <= updated_at THEN last_review_id ELSE ?4 END
		WHERE repo = ?5 AND number = ?6 AND finding_id = ?7 AND (?4 = 0 OR (updated_at, last_review_id) <= (?3, ?4))`,
		status, head, updatedAt, reviewID, strings.ToLower(repo), number, findingID)
	return err
}

func (db *DB) LatestPostedDraft(owner, repo string, number int) (Draft, bool, error) {
	rows, err := db.sql.Query(
		`SELECT data FROM drafts WHERE owner = ? AND repo = ? AND number = ? AND status = ? ORDER BY created_at DESC`,
		strings.ToLower(owner), strings.ToLower(repo), number, DraftPosted,
	)
	if err != nil {
		return Draft{}, false, err
	}
	defer rows.Close()
	var best Draft
	found := false
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return Draft{}, false, err
		}
		var draft Draft
		if err := json.Unmarshal([]byte(raw), &draft); err != nil {
			return Draft{}, false, err
		}
		if draft.Posted == nil {
			continue
		}
		if !found || draft.Posted.PostedAt.After(best.Posted.PostedAt) ||
			(draft.Posted.PostedAt.Equal(best.Posted.PostedAt) && draft.Posted.ReviewID > best.Posted.ReviewID) {
			best = draft
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return Draft{}, false, err
	}
	return best, found, nil
}
