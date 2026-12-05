package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrJobNotRunning = errors.New("job is not running")

type JobOutcome struct {
	Status    string
	Error     string
	Retry     bool
	NotBefore *time.Time
	Attempts  int
	Update    JobUpdate
	Draft     *Draft
}

// ResolveServiceJob resolves a running attempt. A persisted cancellation
// takes precedence over the worker's proposed outcome, even on success.
func (db *DB) ResolveServiceJob(id int64, outcome JobOutcome, debounce time.Duration) (string, error) {
	tx, err := db.sql.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	job, err := getJob(tx, id)
	if err != nil {
		return "", err
	}
	if job.Kind == JobKindDirect || job.Status != JobStatusRunning {
		return "", fmt.Errorf("%w: service job %d (%s, %s)", ErrJobNotRunning, id, job.Kind, job.Status)
	}
	status, draft, err := resolveServiceJobTx(tx, job, outcome, debounce)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if draft != nil {
		*outcome.Draft = *draft
	}
	return status, nil
}

func resolveServiceJobTx(tx *sql.Tx, job Job, outcome JobOutcome, debounce time.Duration) (string, *Draft, error) {
	if err := updateJob(tx, job.ID, outcome.Update); err != nil {
		return "", nil, err
	}
	if job.CancelRequested == CancelRestart && outcome.Status == JobStatusDone && outcome.Draft != nil && outcome.Draft.HeadSHA != "" {
		pull, err := getPull(tx, job.Repo, job.Number)
		if err != nil && !errors.Is(err, ErrPullNotFound) {
			return "", nil, err
		}
		if err == nil && pull.State == "open" && strings.EqualFold(pull.HeadSHA, outcome.Draft.HeadSHA) {
			if _, err := tx.Exec(`UPDATE jobs SET cancel_requested = 0 WHERE id = ?`, job.ID); err != nil {
				return "", nil, err
			}
			job.CancelRequested = 0
		}
	}
	switch job.CancelRequested {
	case CancelStop, CancelRestart:
		if err := finishJob(tx, job.ID, JobStatusCanceled, outcome.Error); err != nil {
			return "", nil, err
		}
		if job.CancelRequested == CancelRestart {
			if err := replaceServiceJobTx(tx, job, debounce); err != nil {
				return "", nil, err
			}
		}
		return JobStatusCanceled, nil, nil
	case 0:
	default:
		return "", nil, fmt.Errorf("job %d: invalid cancellation reason %d", job.ID, job.CancelRequested)
	}
	if outcome.Retry {
		superseded, err := requeueServiceJobTx(tx, job.ID, outcome.NotBefore, outcome.Attempts, outcome.Error)
		if superseded {
			return JobStatusCanceled, nil, err
		}
		return JobStatusQueued, nil, err
	}
	draft, err := saveJobResultTx(tx, job, outcome)
	return outcome.Status, draft, err
}

func replaceServiceJobTx(tx *sql.Tx, job Job, debounce time.Duration) error {
	if job.Kind == JobKindQueued {
		_, _, err := enqueueRestartJobTx(tx, job.Kind, job.Repo, job.Number, "", job.Request, nil)
		return err
	}
	pull, err := getPull(tx, job.Repo, job.Number)
	if errors.Is(err, ErrPullNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pull.State != "open" || !pull.Eligible || pull.HeadSHA == "" {
		return nil
	}
	var notBefore *time.Time
	if pull.HeadSeenAt != nil && debounce > 0 {
		deadline := pull.HeadSeenAt.Add(debounce)
		notBefore = &deadline
	}
	_, _, err = enqueueRestartJobTx(tx, job.Kind, job.Repo, job.Number, pull.HeadSHA, "", notBefore)
	return err
}

func (db *DB) ResolveDirectJob(id int64, outcome JobOutcome) error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	job, err := getJob(tx, id)
	if err != nil {
		return err
	}
	if job.Kind != JobKindDirect || job.Status != JobStatusRunning {
		return fmt.Errorf("%w: direct job %d (%s, %s)", ErrJobNotRunning, id, job.Kind, job.Status)
	}
	if err := updateJob(tx, id, outcome.Update); err != nil {
		return err
	}
	draft, err := saveJobResultTx(tx, job, outcome)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if draft != nil {
		*outcome.Draft = *draft
	}
	return nil
}

func saveJobResultTx(tx *sql.Tx, job Job, outcome JobOutcome) (*Draft, error) {
	var saved *Draft
	if outcome.Draft != nil {
		draft := *outcome.Draft
		if outcome.Status != JobStatusDone || !strings.EqualFold(draft.Owner+"/"+draft.Repo, job.Repo) || draft.Number != job.Number {
			return nil, fmt.Errorf("draft does not match successful job %d", job.ID)
		}
		if err := saveDraftTx(tx, &draft); err != nil {
			return nil, err
		}
		if err := updateJob(tx, job.ID, JobUpdate{DraftID: &draft.ID, HeadSHA: &draft.HeadSHA}); err != nil {
			return nil, err
		}
		saved = &draft
	}
	return saved, finishJob(tx, job.ID, outcome.Status, outcome.Error)
}
