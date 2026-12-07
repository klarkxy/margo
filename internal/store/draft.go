package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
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
	CreatedAt            time.Time         `json:"created_at"`
	Findings             []finding.Finding `json:"findings"`
	Excluded             []DraftExcluded   `json:"excluded,omitempty"`
	LogDir               string            `json:"log_dir,omitempty"`
	IncompleteDirections []string          `json:"incomplete_directions,omitempty"`
	Posted               *PostRecord       `json:"posted,omitempty"`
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

func nextDraftIDTx(tx *sql.Tx, d Draft) (string, error) {
	head := d.HeadSHA
	if len(head) > 7 {
		head = head[:7]
	}
	base := fmt.Sprintf("%s-%d-%s", strings.ToLower(d.Repo), d.Number, head)
	for k := 1; ; k++ {
		id := fmt.Sprintf("%s-%d", base, k)
		var existing int
		if err := tx.QueryRow(`SELECT COUNT(1) FROM drafts WHERE id = ?`, id).Scan(&existing); err != nil {
			return "", err
		}
		if existing == 0 {
			return id, nil
		}
	}
}

func markOtherOpenDraftsStaleTx(tx *sql.Tx, d Draft) error {
	owner := strings.ToLower(d.Owner)
	repo := strings.ToLower(d.Repo)
	rows, err := tx.Query(`SELECT id, data FROM drafts WHERE owner = ? AND repo = ? AND number = ? AND status = ? AND id != ?`, owner, repo, d.Number, DraftOpen, d.ID)
	if err != nil {
		return err
	}
	type staleDraft struct {
		id   string
		data string
	}
	var stale []staleDraft
	for rows.Next() {
		var item staleDraft
		if err := rows.Scan(&item.id, &item.data); err != nil {
			_ = rows.Close()
			return err
		}
		stale = append(stale, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range stale {
		old, err := scanDraft(item.id, item.data)
		if err != nil {
			return err
		}
		old.Status = DraftStale
		data, err := draftJSON(&old)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE drafts SET status = ?, data = ? WHERE id = ?`, DraftStale, data, item.id); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) SaveDraft(d *Draft) error {
	if d == nil {
		return fmt.Errorf("draft is nil")
	}
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	saved := *d
	if err := saveDraftTx(tx, &saved); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	*d = saved
	return nil
}

func saveDraftTx(tx *sql.Tx, d *Draft) error {
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	normalizeDraftStatus(d)
	if d.ID != "" {
		if err := validDraftID(d.ID); err != nil {
			return err
		}
	}
	isNew := true
	existingStatus := ""
	existingData := ""
	if d.ID != "" {
		if err := tx.QueryRow(`SELECT status, data FROM drafts WHERE id = ?`, d.ID).Scan(&existingStatus, &existingData); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		} else {
			isNew = false
		}
	}
	if d.ID == "" {
		id, err := nextDraftIDTx(tx, *d)
		if err != nil {
			return err
		}
		d.ID = id
	}
	if !isNew {
		existing, err := scanDraft(d.ID, existingData)
		if err != nil {
			return err
		}
		d.Status = existingStatus
		d.Posted = existing.Posted
	}
	if isNew && d.Status == DraftOpen {
		if err := markOtherOpenDraftsStaleTx(tx, *d); err != nil {
			return err
		}
	}
	data, err := draftJSON(d)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO drafts(id, owner, repo, number, head_sha, status, created_at, data)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			owner = excluded.owner,
			repo = excluded.repo,
			number = excluded.number,
			head_sha = excluded.head_sha,
			created_at = excluded.created_at,
			data = excluded.data`,
		d.ID, strings.ToLower(d.Owner), strings.ToLower(d.Repo), d.Number, d.HeadSHA, d.Status, d.CreatedAt.UnixMilli(), data); err != nil {
		return err
	}
	return nil
}

func (db *DB) LoadDraft(id string) (Draft, error) {
	return loadDraft(db.sql, id)
}

func loadDraft(q interface{ QueryRow(string, ...any) *sql.Row }, id string) (Draft, error) {
	if err := validDraftID(id); err != nil {
		return Draft{}, err
	}
	var data string
	err := q.QueryRow(`SELECT data FROM drafts WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return Draft{}, fmt.Errorf("%w: %s", ErrDraftNotFound, id)
	}
	if err != nil {
		return Draft{}, err
	}
	return scanDraft(id, data)
}

func (db *DB) ListDrafts() ([]Draft, error) {
	rows, err := db.sql.Query(`SELECT id, data FROM drafts ORDER BY created_at DESC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Draft
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		draft, err := scanDraft(id, data)
		if err != nil {
			return nil, err
		}
		out = append(out, draft)
	}
	return out, rows.Err()
}

func writeDraftDataStatusTx(tx *sql.Tx, id, status string) error {
	var data string
	err := tx.QueryRow(`SELECT data FROM drafts WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrDraftNotFound, id)
	}
	if err != nil {
		return err
	}
	draft, err := scanDraft(id, data)
	if err != nil {
		return err
	}
	draft.Status = status
	updated, err := draftJSON(&draft)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE drafts SET data = ? WHERE id = ?`, updated, id)
	return err
}

func (db *DB) DiscardDraft(id string) error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := discardDraftTx(tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

func discardDraftTx(tx *sql.Tx, id string) error {
	if err := validDraftID(id); err != nil {
		return err
	}
	reclaimBefore := time.Now().Add(-5 * time.Minute).UnixMilli()
	result, err := tx.Exec(`UPDATE drafts SET status = ?, posting = 0, posting_at = NULL, posting_token = NULL WHERE id = ? AND status IN (?, ?) AND (posting = 0 OR posting_at < ?)`, DraftDiscarded, id, DraftOpen, DraftStale, reclaimBefore)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 1 {
		return writeDraftDataStatusTx(tx, id, DraftDiscarded)
	}
	var status string
	var posting sql.NullInt64
	err = tx.QueryRow(`SELECT status, posting FROM drafts WHERE id = ?`, id).Scan(&status, &posting)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrDraftNotFound, id)
	}
	if err != nil {
		return err
	}
	if status == DraftPosted {
		return fmt.Errorf("%w: %s", ErrDraftPosted, id)
	}
	if posting.Valid && posting.Int64 != 0 {
		return fmt.Errorf("%w: %s", ErrDraftBusy, id)
	}
	if status != DraftOpen && status != DraftStale {
		return fmt.Errorf("%w: %s is %s", ErrDraftNotOpen, id, status)
	}
	return fmt.Errorf("%w: %s", ErrDraftBusy, id)
}

func newPostingToken() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(token[:]), nil
}

func (db *DB) ClaimDraft(id string) (Draft, string, error) {
	return claimDraft(db.sql, id, "")
}

func claimDraft(q interface {
	serviceWriter
	QueryRow(string, ...any) *sql.Row
}, id, tokenPrefix string) (Draft, string, error) {
	if err := validDraftID(id); err != nil {
		return Draft{}, "", err
	}
	token, err := newPostingToken()
	if err != nil {
		return Draft{}, "", err
	}
	token = tokenPrefix + token
	now := time.Now().UnixMilli()
	reclaimBefore := now - int64(5*time.Minute/time.Millisecond)
	result, err := q.Exec(`UPDATE drafts SET posting = 1, posting_at = ?, posting_token = ? WHERE id = ? AND status = ? AND (posting = 0 OR posting_at < ?)`, now, token, id, DraftOpen, reclaimBefore)
	if err != nil {
		return Draft{}, "", err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Draft{}, "", err
	}
	if affected == 1 {
		draft, err := loadDraft(q, id)
		return draft, token, err
	}
	draft, err := loadDraft(q, id)
	if err != nil {
		return Draft{}, "", err
	}
	if draft.Status == DraftPosted || draft.Posted != nil {
		return Draft{}, "", fmt.Errorf("%w: %s", ErrDraftPosted, id)
	}
	if draft.Status != DraftOpen {
		return Draft{}, "", fmt.Errorf("%w: %s is %s", ErrDraftNotOpen, id, draft.Status)
	}
	return Draft{}, "", fmt.Errorf("%w: %s", ErrDraftBusy, id)
}

func (db *DB) RenewClaim(id, token string) error {
	if err := validDraftID(id); err != nil {
		return err
	}
	result, err := db.sql.Exec(`UPDATE drafts SET posting_at = ? WHERE id = ? AND posting_token = ?`, time.Now().UnixMilli(), id, token)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		if _, err := db.LoadDraft(id); err != nil {
			return err
		}
		return fmt.Errorf("draft claim is not held: %s", id)
	}
	return nil
}

func (db *DB) ReleaseDraft(id, token string) error {
	if err := validDraftID(id); err != nil {
		return err
	}
	_, err := db.sql.Exec(`UPDATE drafts SET posting = 0, posting_at = NULL, posting_token = NULL WHERE id = ? AND posting_token = ?`, id, token)
	return err
}

func (db *DB) MarkDraftStale(id string) error {
	if err := validDraftID(id); err != nil {
		return err
	}
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	result, err := tx.Exec(`UPDATE drafts SET status = ? WHERE id = ? AND status = ?`, DraftStale, id, DraftOpen)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if affected == 1 {
		if err := writeDraftDataStatusTx(tx, id, DraftStale); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	}
	_ = tx.Rollback()
	_, err = db.LoadDraft(id)
	return err
}

func (db *DB) MarkDraftPosted(id string, record PostRecord) error {
	if err := validDraftID(id); err != nil {
		return err
	}
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	var data string
	err = tx.QueryRow(`SELECT data FROM drafts WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return fmt.Errorf("%w: %s", ErrDraftNotFound, id)
	}
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	draft, err := scanDraft(id, data)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	draft.Posted = &record
	draft.Status = DraftPosted
	updated, err := draftJSON(&draft)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`UPDATE drafts SET status = ?, posting = 0, posting_at = NULL, posting_token = NULL, data = ? WHERE id = ?`, DraftPosted, updated, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
