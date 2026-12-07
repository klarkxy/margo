package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

var (
	ErrJobNotFound       = errors.New("job not found")
	ErrJobNotRetryable   = errors.New("job is not retryable")
	ErrJobNotDiscardable = errors.New("job is not discardable")
)

type Pull struct {
	Repo              string     `json:"repo"`
	Number            int        `json:"number"`
	Title             string     `json:"title"`
	Author            string     `json:"author"`
	AuthorAssociation string     `json:"author_association"`
	HTMLURL           string     `json:"html_url"`
	HeadSHA           string     `json:"head_sha"`
	HeadSeenAt        *time.Time `json:"head_seen_at,omitempty"`
	Draft             bool       `json:"draft"`
	Tracked           bool       `json:"tracked"`
	Eligible          bool       `json:"eligible"`
	State             string     `json:"state"`
	UpdatedAt         *time.Time `json:"updated_at,omitempty"`
}

const pullColumns = `repo, number, title, author, author_association, html_url, head_sha, head_seen_at, draft, tracked, eligible, state, updated_at`

func scanPull(row interface{ Scan(dest ...any) error }) (Pull, error) {
	var pull Pull
	var title, author, association, htmlURL, headSHA, state sql.NullString
	var headSeenAt, updatedAt sql.NullInt64
	var draft, tracked, eligible int
	err := row.Scan(&pull.Repo, &pull.Number, &title, &author, &association, &htmlURL, &headSHA, &headSeenAt, &draft, &tracked, &eligible, &state, &updatedAt)
	if err != nil {
		return Pull{}, err
	}
	pull.Title = nullStringValue(title)
	pull.Author = nullStringValue(author)
	pull.AuthorAssociation = nullStringValue(association)
	pull.HTMLURL = nullStringValue(htmlURL)
	pull.HeadSHA = nullStringValue(headSHA)
	pull.State = nullStringValue(state)
	pull.HeadSeenAt = optionalTime(headSeenAt)
	pull.UpdatedAt = optionalTime(updatedAt)
	pull.Draft = draft != 0
	pull.Tracked = tracked != 0
	pull.Eligible = eligible != 0
	return pull, nil
}

func unixMillisPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (db *DB) UpsertPull(pull Pull) error {
	_, err := db.sql.Exec(`INSERT INTO pulls(`+pullColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, number) DO UPDATE SET title=excluded.title, author=excluded.author, author_association=excluded.author_association,
		html_url=excluded.html_url, head_sha=excluded.head_sha, head_seen_at=excluded.head_seen_at, draft=excluded.draft,
		tracked=excluded.tracked, eligible=excluded.eligible, state=excluded.state, updated_at=excluded.updated_at`,
		strings.ToLower(pull.Repo), pull.Number, pull.Title, pull.Author, pull.AuthorAssociation, pull.HTMLURL, pull.HeadSHA, unixMillisPtr(pull.HeadSeenAt), boolInt(pull.Draft), boolInt(pull.Tracked), boolInt(pull.Eligible), pull.State, unixMillisPtr(pull.UpdatedAt))
	return err
}

func (db *DB) GetPull(repo string, number int) (Pull, error) {
	pull, err := scanPull(db.sql.QueryRow(`SELECT `+pullColumns+` FROM pulls WHERE repo = ? AND number = ?`, strings.ToLower(repo), number))
	if errors.Is(err, sql.ErrNoRows) {
		return Pull{}, fmt.Errorf("pull %s#%d not found: %w", repo, number, sql.ErrNoRows)
	}
	return pull, err
}

func scanPulls(rows *sql.Rows) []Pull {
	defer rows.Close()
	var out []Pull
	for rows.Next() {
		pull, err := scanPull(rows)
		if err == nil {
			out = append(out, pull)
		}
	}
	return out
}

func (db *DB) ListPulls() []Pull {
	rows, err := db.sql.Query(`SELECT ` + pullColumns + ` FROM pulls ORDER BY repo, number`)
	if err != nil {
		return nil
	}
	return scanPulls(rows)
}

func (db *DB) OpenTrackedPulls() ([]Pull, error) {
	rows, err := db.sql.Query(`SELECT ` + pullColumns + ` FROM pulls WHERE tracked = 1 AND state = 'open' ORDER BY repo, number`)
	if err != nil {
		return nil, err
	}
	return scanCompletePulls(rows)
}

func scanCompletePulls(rows *sql.Rows) ([]Pull, error) {
	defer rows.Close()
	var out []Pull
	for rows.Next() {
		pull, err := scanPull(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, pull)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (db *DB) AllOpenPulls() ([]Pull, error) {
	rows, err := db.sql.Query(`SELECT ` + pullColumns + ` FROM pulls WHERE state = 'open' ORDER BY repo, number`)
	if err != nil {
		return nil, err
	}
	return scanCompletePulls(rows)
}

type OwnerWatchSnapshot struct {
	Private      []string             `json:"private"`
	UnknownUntil map[string]time.Time `json:"unknown_until,omitempty"`
}

func (db *DB) LoadOwnerWatchSnapshot(owner string) (*OwnerWatchSnapshot, error) {
	var value string
	err := db.sql.QueryRow(`SELECT value FROM service_state WHERE key = ?`, "owner_watch:"+strings.ToLower(owner)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snapshot OwnerWatchSnapshot
	if err := json.Unmarshal([]byte(value), &snapshot); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (db *DB) SaveOwnerWatchSnapshot(owner string, snapshot OwnerWatchSnapshot) error {
	value, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	_, err = db.sql.Exec(`INSERT INTO service_state(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		"owner_watch:"+strings.ToLower(owner), string(value))
	return err
}

func (db *DB) TrackedPulls(repo string) []Pull {
	rows, err := db.sql.Query(`SELECT `+pullColumns+` FROM pulls WHERE repo = ? AND tracked = 1`, strings.ToLower(repo))
	if err != nil {
		return nil
	}
	return scanPulls(rows)
}

func (db *DB) GetPullsCache(repo string) (string, error) {
	var cache string
	err := db.sql.QueryRow(`SELECT cache FROM etags WHERE repo = ?`, strings.ToLower(repo)).Scan(&cache)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return cache, err
}

func (db *DB) SavePullsCache(repo, cache string) error {
	_, err := db.sql.Exec(`INSERT INTO etags(repo, cache) VALUES (?, ?) ON CONFLICT(repo) DO UPDATE SET cache = excluded.cache`, strings.ToLower(repo), cache)
	return err
}

func (db *DB) TableVersion(key string) (string, bool) {
	var value string
	if err := db.sql.QueryRow(`SELECT value FROM service_state WHERE key = ?`, key).Scan(&value); err != nil || value == "" {
		return "", false
	}
	return value, true
}

func (db *DB) JobStatusSummary(now time.Time) (map[string]int, map[string]int, int, int, error) {
	counts := map[string]int{}
	publishCounts := map[string]int{}
	rows, err := db.sql.Query(`SELECT status, publish_status, COUNT(1) FROM jobs GROUP BY status, publish_status`)
	if err != nil {
		return counts, publishCounts, 0, 0, err
	}
	for rows.Next() {
		var status, publishStatus string
		var count int
		if err := rows.Scan(&status, &publishStatus, &count); err != nil {
			_ = rows.Close()
			return counts, publishCounts, 0, 0, err
		}
		counts[status] += count
		publishCounts[publishStatus] += count
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return counts, publishCounts, 0, 0, err
	}
	_ = rows.Close()

	var watchHour, watchDay int
	hourCutoff := now.Add(-time.Hour).UnixMilli()
	dayCutoff := now.Add(-24 * time.Hour).UnixMilli()
	err = db.sql.QueryRow(
		`SELECT COALESCE(SUM(CASE WHEN started_at > ? THEN 1 ELSE 0 END), 0), COUNT(1) FROM jobs WHERE kind = ? AND started_at IS NOT NULL AND started_at > ?`,
		hourCutoff, JobKindWatch, dayCutoff,
	).Scan(&watchHour, &watchDay)
	if err != nil {
		return counts, publishCounts, 0, 0, err
	}
	return counts, publishCounts, watchHour, watchDay, nil
}

func (db *DB) Paused() bool {
	var value string
	if err := db.sql.QueryRow(`SELECT value FROM service_state WHERE key = 'paused'`).Scan(&value); err != nil {
		return false
	}
	return value == "1" || value == "true"
}

func (db *DB) SetPaused(paused bool) error {
	value := "0"
	if paused {
		value = "1"
	}
	_, err := db.sql.Exec(`INSERT INTO service_state(key, value) VALUES ('paused', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, value)
	return err
}

func isConstraintError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "constraint failed")
}

func (db *DB) EnqueueJob(kind, repo string, number int, head, request string) (int64, error) {
	now := time.Now().UnixMilli()
	repo = strings.ToLower(repo)
	tx, err := db.sql.Begin()
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var id int64
	var existingKind string
	err = tx.QueryRow(`SELECT id, kind FROM jobs WHERE repo = ? AND number = ? AND kind != ? AND status = ?`, repo, number, JobKindDirect, JobStatusQueued).Scan(&id, &existingKind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil {
		explicit := kind == JobKindQueued
		if existingKind == JobKindQueued || kind == JobKindQueued {
			kind = JobKindQueued
		} else {
			kind = existingKind
		}
		if explicit {
			_, err = tx.Exec(`UPDATE jobs SET kind = ?, head_sha = ?, request = ?, not_before = NULL, attempts = 0 WHERE id = ?`, kind, head, request, id)
		} else {
			_, err = tx.Exec(`UPDATE jobs SET kind = ?, head_sha = ? WHERE id = ?`, kind, head, id)
		}
		if err != nil {
			return 0, err
		}
	} else {
		result, err := tx.Exec(`INSERT INTO jobs(kind, repo, number, head_sha, status, request, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, kind, repo, number, head, JobStatusQueued, request, now)
		if err != nil {
			return 0, err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	return id, nil
}

func (db *DB) hasClaimableCandidate(filter string, args []any) (bool, error) {
	var one int
	err := db.sql.QueryRow(`SELECT 1 FROM jobs WHERE `+filter+` LIMIT 1`, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (db *DB) ClaimNextJob(now time.Time, allowWatch bool, blockedRepos ...string) (Job, bool, error) {
	nowMillis := now.UnixMilli()
	filter := `status = ? AND kind != ? AND (not_before IS NULL OR not_before <= ?) AND (kind = ? OR (kind = ? AND ?))`
	args := []any{JobStatusQueued, JobKindDirect, nowMillis, JobKindQueued, JobKindWatch, allowWatch}
	if len(blockedRepos) > 0 {
		repos, err := json.Marshal(blockedRepos)
		if err != nil {
			return Job{}, false, err
		}
		filter += ` AND repo NOT IN (SELECT value FROM json_each(?))`
		args = append(args, string(repos))
	}
	hasCandidate, err := db.hasClaimableCandidate(filter, args)
	if err != nil || !hasCandidate {
		return Job{}, false, err
	}
	tx, err := db.sql.Begin()
	if err != nil {
		return Job{}, false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	query := `SELECT ` + jobColumns + ` FROM jobs WHERE ` + filter + ` ORDER BY CASE kind WHEN ? THEN 0 ELSE 1 END, id ASC`
	rows, err := tx.Query(query, append(args, JobKindQueued)...)
	if err != nil {
		return Job{}, false, err
	}
	var candidates []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			_ = rows.Close()
			return Job{}, false, err
		}
		candidates = append(candidates, job)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return Job{}, false, err
	}
	if err := rows.Close(); err != nil {
		return Job{}, false, err
	}
	for _, job := range candidates {
		var running int
		if err := tx.QueryRow(`SELECT COUNT(1) FROM jobs WHERE repo = ? AND number = ? AND kind != ? AND status = ?`, job.Repo, job.Number, JobKindDirect, JobStatusRunning).Scan(&running); err != nil {
			return Job{}, false, err
		}
		if running != 0 {
			continue
		}
		millis := nowMillis
		if _, err := tx.Exec(`UPDATE jobs SET status = ?, started_at = ?, heartbeat_at = ?, pid = ? WHERE id = ? AND status = ?`, JobStatusRunning, millis, millis, os.Getpid(), job.ID, JobStatusQueued); err != nil {
			return Job{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return Job{}, false, err
		}
		committed = true
		job.Status = JobStatusRunning
		job.StartedAt = &now
		job.HeartbeatAt = &now
		job.PID = os.Getpid()
		return job, true, nil
	}
	return Job{}, false, nil
}

func requeueServiceJobTx(tx *sql.Tx, id int64, notBefore *time.Time, attempts int, errText string) (bool, error) {
	var repo string
	var number int
	if err := tx.QueryRow(`SELECT repo, number FROM jobs WHERE id = ?`, id).Scan(&repo, &number); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("%w: %d", ErrJobNotFound, id)
		}
		return false, err
	}
	var other int64
	err := tx.QueryRow(`SELECT id FROM jobs WHERE repo = ? AND number = ? AND kind != ? AND status = ? AND id != ? LIMIT 1`, repo, number, JobKindDirect, JobStatusQueued, id).Scan(&other)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	now := time.Now().UnixMilli()
	if err == nil {
		message := fmt.Sprintf("superseded by job %d", other)
		_, err = tx.Exec(`UPDATE jobs SET status = ?, error = ?, finished_at = ?, pid = NULL, heartbeat_at = NULL, cancel_requested = 0 WHERE id = ?`, JobStatusCanceled, message, now, id)
		return true, err
	}
	var notBeforeMillis any
	if notBefore != nil {
		notBeforeMillis = notBefore.UnixMilli()
	}
	_, err = tx.Exec(`UPDATE jobs SET status = ?, not_before = ?, attempts = ?, error = ?, cancel_requested = 0, pid = NULL, heartbeat_at = NULL, started_at = NULL, finished_at = NULL, stage = NULL, stage_changed_at = NULL WHERE id = ?`, JobStatusQueued, notBeforeMillis, attempts, errText, id)
	return false, err
}

func (db *DB) RequeueJob(id int64, notBefore *time.Time, attempts int, errText string) (bool, error) {
	tx, err := db.sql.Begin()
	if err != nil {
		return false, err
	}
	superseded, err := requeueServiceJobTx(tx, id, notBefore, attempts, errText)
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	return superseded, tx.Commit()
}

func (db *DB) RequestCancel(repo string, number int, reason int) error {
	if reason == CancelRestart {
		// Never downgrade a stronger CancelStop request into CancelRestart.
		_, err := db.sql.Exec(`UPDATE jobs SET cancel_requested = ? WHERE repo = ? AND number = ? AND kind != ? AND status = ? AND cancel_requested != ?`, reason, strings.ToLower(repo), number, JobKindDirect, JobStatusRunning, CancelStop)
		return err
	}
	_, err := db.sql.Exec(`UPDATE jobs SET cancel_requested = ? WHERE repo = ? AND number = ? AND kind != ? AND status = ?`, reason, strings.ToLower(repo), number, JobKindDirect, JobStatusRunning)
	return err
}

func (db *DB) RequestCancelWatch(repo string, number int, reason int) error {
	if reason == CancelRestart {
		_, err := db.sql.Exec(`UPDATE jobs SET cancel_requested = ? WHERE repo = ? AND number = ? AND kind = ? AND status = ? AND cancel_requested != ?`, reason, strings.ToLower(repo), number, JobKindWatch, JobStatusRunning, CancelStop)
		return err
	}
	_, err := db.sql.Exec(`UPDATE jobs SET cancel_requested = ? WHERE repo = ? AND number = ? AND kind = ? AND status = ?`, reason, strings.ToLower(repo), number, JobKindWatch, JobStatusRunning)
	return err
}

func (db *DB) CancelUnstartedJob(id int64, reason string) error {
	_, err := db.sql.Exec(
		`UPDATE jobs SET status = ?, error = ?, started_at = NULL, heartbeat_at = NULL, pid = NULL, cancel_requested = 0, finished_at = ? WHERE id = ? AND status = ?`,
		JobStatusCanceled, reason, time.Now().UnixMilli(), id, JobStatusRunning,
	)
	return err
}

func (db *DB) CancelRequested(id int64) int {
	var value int
	if err := db.sql.QueryRow(`SELECT cancel_requested FROM jobs WHERE id = ?`, id).Scan(&value); err != nil {
		return 0
	}
	return value
}

func (db *DB) RetryJob(id int64) error {
	job, err := db.GetJob(id)
	if err != nil {
		return err
	}
	kind := job.Kind
	if kind == JobKindDirect {
		kind = JobKindQueued
	}
	now := time.Now().UnixMilli()
	result, err := db.sql.Exec(`UPDATE jobs SET kind = ?, status = ?, attempts = 0, not_before = NULL, error = NULL, cancel_requested = 0, finished_at = NULL, stage = NULL, stage_changed_at = NULL, created_at = ? WHERE id = ? AND status = ?`, kind, JobStatusQueued, now, id, JobStatusError)
	if err != nil {
		if isConstraintError(err) {
			return fmt.Errorf("%w: %d already has a queued service job", ErrJobNotRetryable, job.Number)
		}
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		job, err = db.GetJob(id)
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: %d is %s", ErrJobNotRetryable, id, job.Status)
	}
	return nil
}

func (db *DB) DiscardJob(id int64) error {
	job, err := db.GetJob(id)
	if err != nil {
		return err
	}
	result, err := db.sql.Exec(`UPDATE jobs SET status = ?, finished_at = ? WHERE id = ? AND status IN (?, ?)`, JobStatusDiscarded, time.Now().UnixMilli(), id, JobStatusError, JobStatusQueued)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		job, err = db.GetJob(id)
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: %d is %s", ErrJobNotDiscardable, id, job.Status)
	}
	if job.DraftID == "" {
		return nil
	}
	draft, err := db.LoadDraft(job.DraftID)
	if err != nil {
		if errors.Is(err, ErrDraftNotFound) {
			return nil
		}
		return err
	}
	if draft.Status != DraftOpen && draft.Status != DraftStale {
		return nil
	}
	return db.DiscardDraft(job.DraftID)
}

func (db *DB) RecoverRunningServiceJobs() error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id, attempts FROM jobs WHERE status = ? AND kind != ?`, JobStatusRunning, JobKindDirect)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	var ids []int64
	attemptsByID := map[int64]int{}
	for rows.Next() {
		var id int64
		var attempts int
		if err := rows.Scan(&id, &attempts); err != nil {
			_ = rows.Close()
			_ = tx.Rollback()
			return err
		}
		ids = append(ids, id)
		attemptsByID[id] = attempts
	}
	_ = rows.Close()
	for _, id := range ids {
		if _, err := requeueServiceJobTx(tx, id, nil, attemptsByID[id], ""); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (db *DB) ExpireDirectJobs(olderThan time.Time) error {
	cutoff := olderThan.UnixMilli()
	var stale int
	err := db.sql.QueryRow(`SELECT 1 FROM jobs WHERE status = ? AND kind = ? AND heartbeat_at < ? LIMIT 1`, JobStatusRunning, JobKindDirect, cutoff).Scan(&stale)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = db.sql.Exec(`UPDATE jobs SET status = ?, error = ?, finished_at = ? WHERE status = ? AND kind = ? AND heartbeat_at < ?`, JobStatusError, "process exited", time.Now().UnixMilli(), JobStatusRunning, JobKindDirect, cutoff)
	return err
}

func (db *DB) CountWatchStartedSince(t time.Time) int {
	var count int
	if err := db.sql.QueryRow(`SELECT COUNT(1) FROM jobs WHERE kind = ? AND started_at IS NOT NULL AND started_at >= ?`, JobKindWatch, t.UnixMilli()).Scan(&count); err != nil {
		return 0
	}
	return count
}

func (db *DB) HasDraftForHead(owner, repo string, number int, head string) bool {
	var count int
	if err := db.sql.QueryRow(`SELECT COUNT(1) FROM drafts WHERE owner = ? AND repo = ? AND number = ? AND head_sha = ? AND status IN (?, ?)`, strings.ToLower(owner), strings.ToLower(repo), number, head, DraftOpen, DraftPosted).Scan(&count); err != nil {
		return false
	}
	return count != 0
}

func (db *DB) ErrorJobs(repo string, number int) []Job {
	rows, err := db.sql.Query(`SELECT `+jobColumns+` FROM jobs WHERE repo = ? AND number = ? AND kind != ? AND status = ? ORDER BY id`, strings.ToLower(repo), number, JobKindDirect, JobStatusError)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err == nil {
			out = append(out, job)
		}
	}
	return out
}

func (db *DB) SetQueuedNotBefore(repo string, number int, notBefore time.Time) error {
	_, err := db.sql.Exec(`UPDATE jobs SET not_before = ? WHERE repo = ? AND number = ? AND kind = ? AND status = ?`, notBefore.UnixMilli(), strings.ToLower(repo), number, JobKindWatch, JobStatusQueued)
	return err
}

// EnqueueRestartJob atomically re-enqueues a job after CancelRestart without
// overwriting a newer queued service job and with notBefore set in the same
// transaction so concurrent workers cannot claim a watch job before debounce.
func (db *DB) EnqueueRestartJob(kind, repo string, number int, head, request string, notBefore *time.Time) (int64, bool, error) {
	now := time.Now().UnixMilli()
	repo = strings.ToLower(repo)
	tx, err := db.sql.Begin()
	if err != nil {
		return 0, false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var existingID int64
	var existingKind string
	err = tx.QueryRow(`SELECT id, kind FROM jobs WHERE repo = ? AND number = ? AND kind != ? AND status = ? LIMIT 1`, repo, number, JobKindDirect, JobStatusQueued).Scan(&existingID, &existingKind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	if err == nil {
		if kind == JobKindQueued && existingKind == JobKindWatch {
			// Upgrade an existing watch placeholder to an explicit queued job so
			// manual review parameters (model/full/etc.) and priority are preserved.
			if head != "" {
				_, err = tx.Exec(`UPDATE jobs SET kind = ?, head_sha = ?, request = ?, not_before = NULL, attempts = 0, stage = NULL, stage_changed_at = NULL, model = NULL, model_source = NULL, error = NULL, draft_id = NULL, log_dir = NULL, started_at = NULL, finished_at = NULL, pid = NULL, heartbeat_at = NULL, cancel_requested = 0 WHERE id = ?`, JobKindQueued, head, request, existingID)
			} else {
				_, err = tx.Exec(`UPDATE jobs SET kind = ?, request = ?, not_before = NULL, attempts = 0, stage = NULL, stage_changed_at = NULL, model = NULL, model_source = NULL, error = NULL, draft_id = NULL, log_dir = NULL, started_at = NULL, finished_at = NULL, pid = NULL, heartbeat_at = NULL, cancel_requested = 0 WHERE id = ?`, JobKindQueued, request, existingID)
			}
			if err != nil {
				return 0, false, err
			}
			if err := tx.Commit(); err != nil {
				return 0, false, err
			}
			committed = true
			return existingID, true, nil
		}
		// A newer queued job already exists for this PR; do not overwrite it.
		return existingID, false, nil
	}
	var nbMillis any
	if notBefore != nil {
		nbMillis = notBefore.UnixMilli()
	}
	result, err := tx.Exec(`INSERT INTO jobs(kind, repo, number, head_sha, status, request, not_before, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, kind, repo, number, head, JobStatusQueued, request, nbMillis, now)
	if err != nil {
		return 0, false, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	committed = true
	return id, true, nil
}

func (db *DB) UpdateQueuedHead(repo string, number int, head string) error {
	_, err := db.sql.Exec(`UPDATE jobs SET head_sha = ? WHERE repo = ? AND number = ? AND kind != ? AND status = ?`, head, strings.ToLower(repo), number, JobKindDirect, JobStatusQueued)
	return err
}

func (db *DB) CancelQueuedJobs(repo string, number int) error {
	_, err := db.sql.Exec(`UPDATE jobs SET status = ?, finished_at = ? WHERE repo = ? AND number = ? AND kind != ? AND status = ?`, JobStatusCanceled, time.Now().UnixMilli(), strings.ToLower(repo), number, JobKindDirect, JobStatusQueued)
	return err
}

func (db *DB) CancelQueuedWatchJobs(repo string, number int) error {
	_, err := db.sql.Exec(`UPDATE jobs SET status = ?, finished_at = ? WHERE repo = ? AND number = ? AND kind = ? AND status = ?`, JobStatusCanceled, time.Now().UnixMilli(), strings.ToLower(repo), number, JobKindWatch, JobStatusQueued)
	return err
}

func (db *DB) DiscardErrorJobs(repo string, number int) error {
	_, err := db.sql.Exec(`UPDATE jobs SET status = ?, finished_at = ? WHERE repo = ? AND number = ? AND kind != ? AND status = ?`, JobStatusDiscarded, time.Now().UnixMilli(), strings.ToLower(repo), number, JobKindDirect, JobStatusError)
	return err
}

func (db *DB) DiscardErrorWatchJobs(repo string, number int) error {
	_, err := db.sql.Exec(`UPDATE jobs SET status = ?, finished_at = ? WHERE repo = ? AND number = ? AND kind = ? AND status = ?`, JobStatusDiscarded, time.Now().UnixMilli(), strings.ToLower(repo), number, JobKindWatch, JobStatusError)
	return err
}

func (db *DB) HeadHandled(repo string, number int, head string) bool {
	var count int
	if err := db.sql.QueryRow(`SELECT COUNT(1) FROM jobs WHERE repo = ? AND number = ? AND ((lower(COALESCE(head_sha, '')) = lower(?) AND status IN (?, ?, ?, ?, ?)) OR (COALESCE(head_sha, '') = '' AND status IN (?, ?)))`, strings.ToLower(repo), number, head, JobStatusQueued, JobStatusRunning, JobStatusDone, JobStatusError, JobStatusDiscarded, JobStatusQueued, JobStatusRunning).Scan(&count); err != nil {
		return false
	}
	return count != 0
}

func (db *DB) OpenPulls(repo string) []Pull {
	rows, err := db.sql.Query(`SELECT `+pullColumns+` FROM pulls WHERE repo = ? AND state = 'open'`, strings.ToLower(repo))
	if err != nil {
		return nil
	}
	return scanPulls(rows)
}

func (db *DB) MarkPRDraftsStale(owner, repo string, number int) error {
	owner = strings.ToLower(owner)
	repo = strings.ToLower(repo)
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	rows, err := tx.Query(`SELECT id, data FROM drafts WHERE owner = ? AND repo = ? AND number = ? AND status = ?
		AND json_extract(data, '$.publish_intent.id') IS NULL`, owner, repo, number, DraftOpen)
	if err != nil {
		return err
	}
	type item struct {
		id   string
		data string
	}
	var drafts []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.data); err != nil {
			_ = rows.Close()
			return err
		}
		drafts = append(drafts, it)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, it := range drafts {
		draft, err := scanDraft(it.id, it.data)
		if err != nil {
			return err
		}
		draft.Status = DraftStale
		data, err := draftJSON(&draft)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE drafts SET status = ?, data = ? WHERE id = ?`, DraftStale, data, it.id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}
