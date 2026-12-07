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
	PublishID         string            `json:"publish_id,omitempty"`
}

type PublishIntent struct {
	ID                    string            `json:"id"`
	Dropped               []string          `json:"dropped,omitempty"`
	Verdict               string            `json:"verdict,omitempty"`
	Rechecks              []finding.Recheck `json:"rechecks"`
	RecheckCommentIDs     map[string]int64  `json:"recheck_comment_ids,omitempty"`
	ResolutionCommentIDs  map[string]int64  `json:"resolution_comment_ids,omitempty"`
	LabelsSynced          bool              `json:"labels_synced,omitempty"`
	Rejected422           bool              `json:"rejected_422,omitempty"`
	RejectedWithoutReview bool              `json:"rejected_without_review,omitempty"`
	RateLimited           bool              `json:"rate_limited,omitempty"`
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
	Posting              bool              `json:"-"`
	CreatedAt            time.Time         `json:"created_at"`
	Findings             []finding.Finding `json:"findings"`
	Excluded             []DraftExcluded   `json:"excluded,omitempty"`
	LogDir               string            `json:"log_dir,omitempty"`
	IncompleteDirections []string          `json:"incomplete_directions,omitempty"`
	Posted               *PostRecord       `json:"posted,omitempty"`
	PublishIntent        *PublishIntent    `json:"publish_intent,omitempty"`
	RetryDrops           []string          `json:"retry_drops"`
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
	rows, err := tx.Query(`SELECT id, data FROM drafts WHERE owner = ? AND repo = ? AND number = ? AND status = ? AND id != ?
		AND json_extract(data, '$.publish_intent.id') IS NULL`, owner, repo, d.Number, DraftOpen, d.ID)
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
		if existing.PublishIntent != nil {
			return fmt.Errorf("%w: %s", ErrPublishPending, d.ID)
		}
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

const activePostingLeaseSQL = `posting != 0 AND COALESCE(posting_at >= ?, 1)`

func (db *DB) LoadDraft(id string) (Draft, error) {
	return loadDraft(db.sql, id)
}

func loadDraft(q interface{ QueryRow(string, ...any) *sql.Row }, id string) (Draft, error) {
	if err := validDraftID(id); err != nil {
		return Draft{}, err
	}
	var data string
	var posting bool
	err := q.QueryRow(`SELECT data, `+activePostingLeaseSQL+` FROM drafts WHERE id = ?`,
		time.Now().Add(-draftPostingLease).UnixMilli(), id).Scan(&data, &posting)
	if errors.Is(err, sql.ErrNoRows) {
		return Draft{}, fmt.Errorf("%w: %s", ErrDraftNotFound, id)
	}
	if err != nil {
		return Draft{}, err
	}
	draft, err := scanDraft(id, data)
	draft.Posting = posting
	return draft, err
}

func (db *DB) ListDrafts() ([]Draft, error) {
	return db.ListDraftsLimit(0)
}

// DraftSummary is the bounded list representation of a draft: every field
// the tray list, inbox and notification paths read, without finding bodies.
type DraftSummary struct {
	ID               string         `json:"id"`
	Owner            string         `json:"owner"`
	Repo             string         `json:"repo"`
	Number           int            `json:"number"`
	Title            string         `json:"title"`
	HTMLURL          string         `json:"html_url"`
	BaseSHA          string         `json:"base_sha"`
	HeadSHA          string         `json:"head_sha"`
	Status           string         `json:"status"`
	Posting          bool           `json:"posting"`
	CreatedAt        time.Time      `json:"created_at"`
	PostableCount    int            `json:"postable_count"`
	FindingCounts    map[string]int `json:"finding_counts,omitempty"`
	ExcludedCount    int            `json:"excluded_count,omitempty"`
	PostedReviewID   int64          `json:"posted_review_id,omitempty"`
	PostedHTMLURL    string         `json:"posted_html_url,omitempty"`
	PublishIntentID  string         `json:"publish_intent_id,omitempty"`
	HasPublishIntent bool           `json:"has_publish_intent,omitempty"`
	RetryDrops       []string       `json:"retry_drops,omitempty"`
	FullReason       string         `json:"full_reason,omitempty"`
}

// SummarizeDraft reduces a full draft to its list representation.
func SummarizeDraft(draft Draft, posting bool) DraftSummary {
	sum := DraftSummary{
		ID:            draft.ID,
		Owner:         draft.Owner,
		Repo:          draft.Repo,
		Number:        draft.Number,
		Title:         draft.Title,
		HTMLURL:       draft.HTMLURL,
		BaseSHA:       draft.BaseSHA,
		HeadSHA:       draft.HeadSHA,
		Status:        draft.Status,
		Posting:       posting,
		CreatedAt:     draft.CreatedAt,
		ExcludedCount: len(draft.Excluded),
		RetryDrops:    draft.RetryDrops,
		FullReason:    draft.FullReason,
	}
	for _, f := range draft.Findings {
		if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
			sum.PostableCount++
		}
		sev := string(f.Severity)
		if sev == "" {
			sev = "unknown"
		}
		if sum.FindingCounts == nil {
			sum.FindingCounts = map[string]int{}
		}
		sum.FindingCounts[sev]++
	}
	if draft.Posted != nil {
		sum.PostedReviewID = draft.Posted.ReviewID
		sum.PostedHTMLURL = draft.Posted.HTMLURL
	}
	if draft.PublishIntent != nil {
		sum.HasPublishIntent = true
		sum.PublishIntentID = draft.PublishIntent.ID
	}
	return sum
}

// ListDraftSummaries returns bounded draft summaries newest first. Rows
// before the (beforeCreatedAt, beforeID) cursor in the list order are
// returned when beforeCreatedAt > 0.
func (db *DB) ListDraftSummaries(limit int, beforeCreatedAt int64, beforeID string) ([]DraftSummary, error) {
	query := `SELECT id, data, ` + activePostingLeaseSQL + ` FROM drafts`
	args := []any{time.Now().Add(-draftPostingLease).UnixMilli()}
	if beforeCreatedAt > 0 {
		query += ` WHERE created_at < ? OR (created_at = ? AND id > ?)`
		args = append(args, beforeCreatedAt, beforeCreatedAt, beforeID)
	}
	query += ` ORDER BY created_at DESC, id ASC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := db.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DraftSummary
	for rows.Next() {
		var id, data string
		var posting bool
		if err := rows.Scan(&id, &data, &posting); err != nil {
			return nil, err
		}
		draft, err := scanDraft(id, data)
		if err != nil {
			return nil, err
		}
		out = append(out, SummarizeDraft(draft, posting))
	}
	return out, rows.Err()
}

// ListDraftsLimit returns drafts newest first, bounded to limit rows when
// limit > 0.
func (db *DB) ListDraftsLimit(limit int) ([]Draft, error) {
	query := `SELECT id, data, ` + activePostingLeaseSQL + ` FROM drafts ORDER BY created_at DESC, id ASC`
	args := []any{time.Now().Add(-draftPostingLease).UnixMilli()}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := db.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Draft
	for rows.Next() {
		var id, data string
		var posting bool
		if err := rows.Scan(&id, &data, &posting); err != nil {
			return nil, err
		}
		draft, err := scanDraft(id, data)
		if err != nil {
			return nil, err
		}
		draft.Posting = posting
		out = append(out, draft)
	}
	return out, rows.Err()
}

func (db *DB) DraftsVersion() (string, bool) {
	var version string
	var activeCount int
	err := db.sql.QueryRow(`SELECT value, (SELECT count(*) FROM drafts WHERE `+activePostingLeaseSQL+`)
		FROM service_state WHERE key = 'drafts_version'`, time.Now().Add(-draftPostingLease).UnixMilli()).Scan(&version, &activeCount)
	if err != nil || version == "" {
		return "", false
	}
	return fmt.Sprintf("%s-%d", version, activeCount), true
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
	reclaimBefore := time.Now().Add(-draftPostingLease).UnixMilli()
	result, err := tx.Exec(`UPDATE drafts SET status = ?, posting = 0, posting_at = NULL, posting_token = NULL WHERE id = ? AND status IN (?, ?) AND (posting = 0 OR posting_at < ?) AND json_extract(data, '$.publish_intent.id') IS NULL`, DraftDiscarded, id, DraftOpen, DraftStale, reclaimBefore)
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
	var posting bool
	var pending sql.NullString
	err = tx.QueryRow(`SELECT status, (`+activePostingLeaseSQL+`), json_extract(data, '$.publish_intent.id') FROM drafts WHERE id = ?`, reclaimBefore, id).Scan(&status, &posting, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrDraftNotFound, id)
	}
	if err != nil {
		return err
	}
	if posting {
		return fmt.Errorf("%w: %s", ErrDraftBusy, id)
	}
	if pending.Valid {
		return fmt.Errorf("%w: %s; run margo post %s --reconcile", ErrPublishPending, id, id)
	}
	if status == DraftPosted {
		return fmt.Errorf("%w: %s", ErrDraftPosted, id)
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

const draftPostingLease = 5 * time.Minute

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
	reclaimBefore := now - draftPostingLease.Milliseconds()
	result, err := q.Exec(`UPDATE drafts SET posting = 1, posting_at = ?, posting_token = ? WHERE id = ? AND (status = ? OR json_extract(data, '$.publish_intent.id') IS NOT NULL) AND (posting = 0 OR posting_at < ?)`, now, token, id, DraftOpen, reclaimBefore)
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
	if draft.PublishIntent != nil {
		return Draft{}, "", fmt.Errorf("%w: %s", ErrDraftBusy, id)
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
	result, err := tx.Exec(`UPDATE drafts SET status = ? WHERE id = ? AND status = ?
		AND json_extract(data, '$.publish_intent.id') IS NULL`, DraftStale, id, DraftOpen)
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
