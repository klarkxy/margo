package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrJobNotRunning = errors.New("job is not running")

const autoPostStage = "auto-post"

type JobOutcome struct {
	Status        string
	Error         string
	Retry         bool
	NotBefore     *time.Time
	Attempts      int
	Update        JobUpdate
	Draft         *Draft
	AutoPost      bool
	Publication   JobPublication
	Usage         JobUsage
	UsageRecorded bool
	Perf          JobPerf
	PerfRecorded  bool
}

// ResolveServiceJob resolves a running attempt. Successful reviews awaiting
// auto-post keep the job running after their drafts are committed.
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
	if job.Kind == JobKindDirect || job.Status != JobStatusRunning || job.Stage == autoPostStage {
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
	if outcome.UsageRecorded {
		if err := recordJobUsageTx(tx, job.ID, outcome.Usage); err != nil {
			return "", nil, err
		}
	}
	if outcome.PerfRecorded {
		if err := recordJobPerfTx(tx, job.ID, outcome.Perf); err != nil {
			return "", nil, err
		}
	}
	if job.CancelRequested == CancelRestart && outcome.Status == JobStatusDone && outcome.Draft != nil && outcome.Draft.HeadSHA != "" {
		current, err := isCurrentOpenHead(tx, job, outcome.Draft.HeadSHA)
		if err != nil {
			return "", nil, err
		}
		if current {
			if _, err := tx.Exec(`UPDATE jobs SET cancel_requested = 0 WHERE id = ?`, job.ID); err != nil {
				return "", nil, err
			}
			job.CancelRequested = 0
		}
	}
	switch job.CancelRequested {
	case CancelStop, CancelRestart:
		if err := finishJob(tx, job.ID, JobStatusCanceled, outcome.Error, JobPublication{}); err != nil {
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
	if err == nil && outcome.AutoPost {
		return JobStatusRunning, draft, nil
	}
	return outcome.Status, draft, err
}

func isCurrentOpenHead(tx *sql.Tx, job Job, head string) (bool, error) {
	pull, err := getPull(tx, job.Repo, job.Number)
	if errors.Is(err, ErrPullNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return pull.State == "open" && strings.EqualFold(pull.HeadSHA, head), nil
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
	if job.Kind == JobKindWatch && job.HeadSHA != "" && strings.EqualFold(pull.HeadSHA, job.HeadSHA) {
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
	if outcome.AutoPost {
		return fmt.Errorf("direct job %d cannot stage auto-post", id)
	}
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
	if outcome.UsageRecorded {
		if err := recordJobUsageTx(tx, id, outcome.Usage); err != nil {
			return err
		}
	}
	if outcome.PerfRecorded {
		if err := recordJobPerfTx(tx, id, outcome.Perf); err != nil {
			return err
		}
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
	if outcome.AutoPost {
		if saved == nil {
			return nil, fmt.Errorf("job %d cannot stage auto-post without a draft", job.ID)
		}
		stage := autoPostStage
		return saved, updateJob(tx, job.ID, JobUpdate{Stage: &stage})
	}
	return saved, finishJob(tx, job.ID, outcome.Status, outcome.Error, outcome.Publication)
}

func autoPostClaimPrefix(jobID int64) string {
	return fmt.Sprintf("job:%d:", jobID)
}

func (db *DB) ClaimServiceAutoPostDraft(jobID int64, draftID string) (Draft, string, error) {
	tx, err := db.sql.Begin()
	if err != nil {
		return Draft{}, "", err
	}
	defer tx.Rollback()
	job, err := getJob(tx, jobID)
	if err != nil {
		return Draft{}, "", err
	}
	if job.Kind == JobKindDirect || job.Status != JobStatusRunning || job.Stage != autoPostStage || job.DraftID != draftID {
		return Draft{}, "", fmt.Errorf("job %d is not awaiting auto-post for draft %q", jobID, draftID)
	}
	draft, token, err := claimDraft(tx, draftID, autoPostClaimPrefix(jobID))
	if err != nil {
		return Draft{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return Draft{}, "", err
	}
	return draft, token, nil
}

func (db *DB) FinishServiceAutoPost(id int64, interrupted bool, publication JobPublication, debounce time.Duration) error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	job, err := getJob(tx, id)
	if err != nil {
		return err
	}
	if err := finishServiceAutoPostTx(tx, job, interrupted, false, publication, debounce); err != nil {
		return err
	}
	return tx.Commit()
}

func finishServiceAutoPostTx(tx *sql.Tx, job Job, interrupted, recovering bool, publication JobPublication, debounce time.Duration) error {
	if job.Kind == JobKindDirect || job.Status != JobStatusRunning || job.Stage != autoPostStage {
		return fmt.Errorf("job %d is not awaiting auto-post", job.ID)
	}
	var draft Draft
	if job.DraftID != "" {
		var err error
		draft, err = loadDraft(tx, job.DraftID)
		if err != nil && !(interrupted && errors.Is(err, ErrDraftNotFound)) {
			return err
		}
	} else if !interrupted {
		return fmt.Errorf("job %d has no auto-post draft", job.ID)
	}
	status, message := JobStatusDone, ""
	if interrupted && draft.Posted == nil {
		status, message = JobStatusError, "auto-post interrupted; verify the review on GitHub before posting the saved draft"
		if draft.ID == "" {
			message = "auto-post interrupted; saved draft is missing"
		}
		if recovering && draft.ID != "" {
			if _, err := tx.Exec(`UPDATE drafts SET posting = 0, posting_at = NULL, posting_token = NULL
				WHERE id = ? AND posting = 1 AND instr(posting_token, ?) = 1`, draft.ID, autoPostClaimPrefix(job.ID)); err != nil {
				return err
			}
		}
	}
	restart := false
	switch job.CancelRequested {
	case CancelStop:
		status = JobStatusCanceled
	case CancelRestart:
		current := false
		if draft.Posted != nil && draft.HeadSHA != "" {
			var err error
			current, err = isCurrentOpenHead(tx, job, draft.HeadSHA)
			if err != nil {
				return err
			}
		}
		if !current {
			status, restart = JobStatusCanceled, true
		}
	case 0:
	default:
		return fmt.Errorf("job %d: invalid cancellation reason %d", job.ID, job.CancelRequested)
	}
	if _, err := tx.Exec(`UPDATE jobs SET stage = 'save', cancel_requested = 0 WHERE id = ?`, job.ID); err != nil {
		return err
	}
	if err := finishJob(tx, job.ID, status, message, publication); err != nil {
		return err
	}
	if restart {
		return replaceServiceJobTx(tx, job, debounce)
	}
	return nil
}
