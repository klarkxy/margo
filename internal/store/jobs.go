package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	JobStatusQueued    = "queued"
	JobStatusRunning   = "running"
	JobStatusDone      = "done"
	JobStatusError     = "error"
	JobStatusCanceled  = "canceled"
	JobStatusDiscarded = "discarded"
)

const (
	JobKindDirect = "direct"
	JobKindQueued = "queued"
	JobKindWatch  = "watch"
)

const DirectJobHeartbeatTimeout = 2 * time.Minute

const (
	JobPublishNone   = "none"
	JobPublishPosted = "posted"
	JobPublishFailed = "failed"
)

type JobPublication struct {
	PublishStatus   string   `json:"publish_status"`
	PublishError    string   `json:"publish_error,omitempty"`
	PublishWarnings []string `json:"publish_warnings,omitempty"`
}

type Job struct {
	ID              int64      `json:"id"`
	Kind            string     `json:"kind"`
	Repo            string     `json:"repo"`
	Number          int        `json:"number"`
	HeadSHA         string     `json:"head_sha,omitempty"`
	Status          string     `json:"status"`
	Stage           string     `json:"stage,omitempty"`
	StageChangedAt  *time.Time `json:"stage_changed_at,omitempty"`
	Attempts        int        `json:"attempts"`
	NotBefore       *time.Time `json:"not_before,omitempty"`
	CancelRequested int        `json:"cancel_requested"`
	PID             int        `json:"pid,omitempty"`
	HeartbeatAt     *time.Time `json:"heartbeat_at,omitempty"`
	Model           string     `json:"model,omitempty"`
	ModelSource     string     `json:"model_source,omitempty"`
	Error           string     `json:"error,omitempty"`
	DraftID         string     `json:"draft_id,omitempty"`
	LogDir          string     `json:"log_dir,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	Request         string     `json:"request,omitempty"`
	JobPublication
}

type JobUpdate struct {
	HeadSHA     *string
	Stage       *string
	Model       *string
	ModelSource *string
	DraftID     *string
	LogDir      *string
}

func (job Job) QueuedNotBefore() *time.Time {
	if job.Status != JobStatusQueued {
		return nil
	}
	return job.NotBefore
}

func (job Job) DirectExecutionUnknown(now time.Time) bool {
	return job.Kind == JobKindDirect && job.Status == JobStatusRunning &&
		(job.HeartbeatAt == nil || job.HeartbeatAt.UnixMilli() < now.Add(-DirectJobHeartbeatTimeout).UnixMilli())
}

func timeFromMilli(ms int64) time.Time {
	return time.UnixMilli(ms)
}

func optionalTime(ms sql.NullInt64) *time.Time {
	if !ms.Valid {
		return nil
	}
	t := timeFromMilli(ms.Int64)
	return &t
}

func nullStringValue(ns sql.NullString) string {
	if !ns.Valid {
		return ""
	}
	return ns.String
}

const (
	CancelStop    = 1
	CancelRestart = 2
)

const jobColumns = `id, kind, repo, number, head_sha, status, stage, stage_changed_at, attempts, not_before, cancel_requested, pid, heartbeat_at, model, model_source, error, draft_id, log_dir, created_at, started_at, finished_at, request, publish_status, publish_error, publish_warnings`

func scanJob(row interface{ Scan(dest ...any) error }) (Job, error) {
	var job Job
	var headSHA, stage, model, modelSource, errText, draftID, logDir sql.NullString
	var stageChangedAt, notBefore, heartbeatAt, startedAt, finishedAt sql.NullInt64
	var cancelRequested, pid sql.NullInt64
	var createdAt int64
	var request sql.NullString
	var publishWarnings string
	err := row.Scan(&job.ID, &job.Kind, &job.Repo, &job.Number, &headSHA, &job.Status, &stage, &stageChangedAt, &job.Attempts, &notBefore, &cancelRequested, &pid, &heartbeatAt, &model, &modelSource, &errText, &draftID, &logDir, &createdAt, &startedAt, &finishedAt, &request, &job.PublishStatus, &job.PublishError, &publishWarnings)
	if err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal([]byte(publishWarnings), &job.PublishWarnings); err != nil {
		return Job{}, fmt.Errorf("decode job publish warnings: %w", err)
	}
	job.HeadSHA = nullStringValue(headSHA)
	job.Stage = nullStringValue(stage)
	job.StageChangedAt = optionalTime(stageChangedAt)
	job.Model = nullStringValue(model)
	job.ModelSource = nullStringValue(modelSource)
	job.Error = nullStringValue(errText)
	job.DraftID = nullStringValue(draftID)
	job.LogDir = nullStringValue(logDir)
	job.NotBefore = optionalTime(notBefore)
	job.CancelRequested = int(cancelRequested.Int64)
	if pid.Valid {
		job.PID = int(pid.Int64)
	}
	job.HeartbeatAt = optionalTime(heartbeatAt)
	job.CreatedAt = timeFromMilli(createdAt)
	job.StartedAt = optionalTime(startedAt)
	job.FinishedAt = optionalTime(finishedAt)
	job.Request = nullStringValue(request)
	return job, nil
}

func (db *DB) StartDirectJob(repo string, number int, request string) (int64, error) {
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
	if _, err := tx.Exec(`UPDATE jobs SET status = ?, finished_at = ?, error = ? WHERE repo = ? AND number = ? AND kind != ? AND status = ?`,
		JobStatusCanceled, now, "superseded by a direct run", repo, number, JobKindDirect, JobStatusQueued); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE jobs SET cancel_requested = 1 WHERE repo = ? AND number = ? AND kind != ? AND status = ?`,
		repo, number, JobKindDirect, JobStatusRunning); err != nil {
		return 0, err
	}
	result, err := tx.Exec(`INSERT INTO jobs(kind, repo, number, status, pid, heartbeat_at, created_at, started_at, request) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		JobKindDirect, repo, number, JobStatusRunning, os.Getpid(), now, now, now, request)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	return id, nil
}

func (db *DB) UpdateJob(id int64, u JobUpdate) error {
	return updateJob(db.sql, id, u)
}

func updateJob(w serviceWriter, id int64, u JobUpdate) error {
	sets := []string{}
	args := []any{}
	add := func(column string, value *string) {
		if value == nil {
			return
		}
		sets = append(sets, column+" = ?")
		args = append(args, *value)
	}
	add("head_sha", u.HeadSHA)
	if u.Stage != nil {
		sets = append(sets, "stage_changed_at = CASE WHEN ? = '' THEN NULL WHEN stage IS NOT ? THEN ? ELSE stage_changed_at END")
		args = append(args, *u.Stage, *u.Stage, time.Now().UnixMilli())
	}
	add("stage", u.Stage)
	add("model", u.Model)
	add("model_source", u.ModelSource)
	add("draft_id", u.DraftID)
	add("log_dir", u.LogDir)
	if len(sets) == 0 {
		return nil
	}
	args = append(args, id)
	result, err := w.Exec(`UPDATE jobs SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("job %d not found", id)
	}
	return nil
}

func (db *DB) HeartbeatJob(id int64) error {
	result, err := db.sql.Exec(`UPDATE jobs SET heartbeat_at = ? WHERE id = ?`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("job %d not found", id)
	}
	return nil
}

func (db *DB) FinishJob(id int64, status, errText string) error {
	return finishJob(db.sql, id, status, errText, JobPublication{PublishStatus: JobPublishNone})
}

func (db *DB) FinishJobWithPublish(id int64, publication JobPublication) error {
	return finishJob(db.sql, id, JobStatusDone, "", publication)
}

func finishJob(w serviceWriter, id int64, status, errText string, publication JobPublication) error {
	switch status {
	case JobStatusDone, JobStatusError, JobStatusCanceled:
	default:
		return fmt.Errorf("invalid terminal job status %q", status)
	}
	warnings, err := json.Marshal(publication.PublishWarnings)
	if err != nil {
		return err
	}
	result, err := w.Exec(`UPDATE jobs SET status = ?, error = ?, finished_at = ?, publish_status = ?, publish_error = ?, publish_warnings = ? WHERE id = ?`,
		status, errText, time.Now().UnixMilli(), publication.PublishStatus, publication.PublishError, string(warnings), id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("%w or missing: %d", ErrJobNotRunning, id)
	}
	return nil
}

func getJob(q interface{ QueryRow(string, ...any) *sql.Row }, id int64) (Job, error) {
	job, err := scanJob(q.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, fmt.Errorf("%w: %d", ErrJobNotFound, id)
	}
	return job, err
}

func (db *DB) GetJob(id int64) (Job, error) {
	return db.GetJobContext(context.Background(), id)
}

func (db *DB) GetJobContext(ctx context.Context, id int64) (Job, error) {
	job, err := scanJob(db.sql.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, fmt.Errorf("%w: %d", ErrJobNotFound, id)
	}
	return job, err
}

func (db *DB) ListJobs(limit int) ([]Job, error) {
	return db.ListJobsBefore(int64(limit), 0)
}

// ListJobsBefore returns jobs newest first, bounded to limit (0 means no
// limit) and restricted to rows older than before when before > 0.
func (db *DB) ListJobsBefore(limit, before int64) ([]Job, error) {
	query := `SELECT ` + jobColumns + ` FROM jobs`
	args := []any{}
	if before > 0 {
		query += ` WHERE id < ?`
		args = append(args, before)
	}
	query += ` ORDER BY id DESC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := db.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}
