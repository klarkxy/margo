package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpgradeBackfillsOnlyKnownWatchStarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	db := &DB{sql: raw}
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE schema_version(version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, migrate := range migrations[:SchemaVersion-1] {
		if err := migrate(tx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO schema_version(version) VALUES (?)`, SchemaVersion-1); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := tx.Exec(`INSERT INTO jobs(kind, repo, number, status, created_at, started_at) VALUES
		('watch', 'o/r', 1, 'done', ?, ?), ('watch', 'o/r', 2, 'queued', ?, NULL), ('queued', 'o/r', 3, 'done', ?, ?)`,
		now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.migrate(); err != nil {
		t.Fatal(err)
	}
	if err := db.migrate(); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := raw.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("schema version: %d, %v", version, err)
	}
	if hour, day, err := db.WatchStartCounts(now); err != nil || hour != 1 || day != 1 {
		t.Fatalf("backfill counts: hour=%d day=%d error=%v", hour, day, err)
	}
}

func execTransitionSQL(t *testing.T, db *DB, query string) {
	t.Helper()
	if _, err := db.sql.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func enqueueTransitionJob(t *testing.T, db *DB, kind string, number int) int64 {
	t.Helper()
	id, err := db.EnqueueJob(kind, "o/r", number, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func claimTransitionJob(t *testing.T, db *DB, id int64, now time.Time) {
	t.Helper()
	if job, ok, err := db.ClaimNextJob(now, true); err != nil || !ok || job.ID != id {
		t.Fatalf("claim %d: %#v, %t, %v", id, job, ok, err)
	}
}

func TestObservePullRollsBackAndReplaysReplacement(t *testing.T) {
	db, _ := openTestDB(t)
	now := time.Now().Truncate(time.Millisecond)
	prev := Pull{Repo: "o/r", Number: 1, HeadSHA: "aaa", State: "open", Eligible: true, HeadSeenAt: &now}
	if err := db.UpsertPull(prev); err != nil {
		t.Fatal(err)
	}
	failed := enqueueTransitionJob(t, db, JobKindWatch, 1)
	if err := db.FinishJob(failed, JobStatusError, "failure"); err != nil {
		t.Fatal(err)
	}
	running := enqueueTransitionJob(t, db, JobKindWatch, 1)
	claimTransitionJob(t, db, running, now)
	queued := enqueueTransitionJob(t, db, JobKindWatch, 1)
	execTransitionSQL(t, db, `CREATE TRIGGER fail_discard BEFORE UPDATE OF status ON jobs WHEN NEW.status = 'discarded'
		BEGIN SELECT RAISE(ABORT, 'injected discard failure'); END`)
	next := prev
	next.HeadSHA = "bbb"
	deadline := now.Add(time.Minute)
	if changed, err := db.ObservePull(&prev, next, deadline); changed || err == nil || !strings.Contains(err.Error(), "injected discard failure") {
		t.Fatalf("observe result: %t, %v", changed, err)
	}
	pull, _ := db.GetPull(prev.Repo, 1)
	old, _ := db.GetJob(failed)
	active, _ := db.GetJob(running)
	pending, _ := db.GetJob(queued)
	if pull.HeadSHA != "aaa" || old.Status != JobStatusError || active.CancelRequested != 0 || pending.HeadSHA != "aaa" || pending.NotBefore != nil {
		t.Fatalf("partial transition: pull=%#v failed=%#v running=%#v queued=%#v", pull, old, active, pending)
	}
	execTransitionSQL(t, db, `DROP TRIGGER fail_discard`)
	if changed, err := db.ObservePull(&prev, next, deadline); !changed || err != nil {
		t.Fatalf("replay: %t, %v", changed, err)
	}
	pull, _ = db.GetPull(prev.Repo, 1)
	old, _ = db.GetJob(failed)
	active, _ = db.GetJob(running)
	pending, _ = db.GetJob(queued)
	if pull.HeadSHA != "bbb" || old.Status != JobStatusDiscarded || active.CancelRequested != CancelRestart ||
		pending.HeadSHA != "bbb" || pending.NotBefore == nil || !pending.NotBefore.Equal(deadline) {
		t.Fatalf("replayed transition: pull=%#v failed=%#v running=%#v queued=%#v", pull, old, active, pending)
	}
	if _, err := db.ObservePull(&prev, prev, now); !errors.Is(err, ErrPullChanged) {
		t.Fatalf("accepted stale observation: %v", err)
	}
}

func TestResolveJobDraftAndTerminalStateAreAtomic(t *testing.T) {
	for _, kind := range []string{JobKindQueued, JobKindDirect} {
		t.Run(kind, func(t *testing.T) {
			db, _ := openTestDB(t)
			var id int64
			if kind == JobKindDirect {
				var err error
				id, err = db.StartDirectJob("o/r", 1, "")
				if err != nil {
					t.Fatal(err)
				}
			} else {
				id = enqueueTransitionJob(t, db, kind, 1)
				claimTransitionJob(t, db, id, time.Now())
			}
			resolve := func(o JobOutcome) error {
				if kind == JobKindDirect {
					return db.ResolveDirectJob(id, o)
				}
				_, err := db.ResolveServiceJob(id, o, 0)
				return err
			}
			previous := Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "old"}
			if err := db.SaveDraft(&previous); err != nil {
				t.Fatal(err)
			}
			draft := Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "new"}
			outcome := JobOutcome{Status: JobStatusDone, Draft: &draft}
			jobsVersion, jobsOK := db.TableVersion("jobs_version")
			draftsVersion, draftsOK := db.TableVersion("drafts_version")
			if !jobsOK || !draftsOK {
				t.Fatal("missing jobs or drafts version")
			}
			execTransitionSQL(t, db, `CREATE TRIGGER fail_finish BEFORE UPDATE OF status ON jobs WHEN NEW.status = 'done'
				BEGIN SELECT RAISE(ABORT, 'injected finish failure'); END`)
			if err := resolve(outcome); err == nil || !strings.Contains(err.Error(), "injected finish failure") {
				t.Fatalf("resolve error: %v", err)
			}
			if got, ok := db.TableVersion("jobs_version"); !ok || got != jobsVersion {
				t.Fatalf("failed transition changed jobs version: %q (was %q)", got, jobsVersion)
			}
			if got, ok := db.TableVersion("drafts_version"); !ok || got != draftsVersion {
				t.Fatalf("failed transition changed drafts version: %q (was %q)", got, draftsVersion)
			}
			drafts, err := db.ListDrafts()
			job, jerr := db.GetJob(id)
			if err != nil || jerr != nil || len(drafts) != 1 || drafts[0].Status != DraftOpen || draft.ID != "" || job.Status != JobStatusRunning || job.DraftID != "" {
				t.Fatalf("partial result: job=%#v %v, drafts=%#v %v, caller draft=%#v", job, jerr, drafts, err, draft)
			}
			execTransitionSQL(t, db, `DROP TRIGGER fail_finish`)
			if err := resolve(outcome); err != nil {
				t.Fatal(err)
			}
			if got, ok := db.TableVersion("jobs_version"); !ok || got == jobsVersion {
				t.Fatalf("committed transition did not advance jobs version: %q", got)
			}
			if got, ok := db.TableVersion("drafts_version"); !ok || got == draftsVersion {
				t.Fatalf("committed transition did not advance drafts version: %q", got)
			}
			job, err = db.GetJob(id)
			if err != nil || job.Status != JobStatusDone || draft.ID == "" || job.DraftID != draft.ID || job.HeadSHA != draft.HeadSHA {
				t.Fatalf("committed job %#v: %v, draft %#v", job, err, draft)
			}
			if err := resolve(JobOutcome{Status: JobStatusError}); !errors.Is(err, ErrJobNotRunning) {
				t.Fatalf("accepted second finish: %v", err)
			}
		})
	}
}

func TestResolveServiceRestartRollsBackAndRecoveryReplaysIt(t *testing.T) {
	db, _ := openTestDB(t)
	now := time.Now().Truncate(time.Millisecond)
	pull := Pull{Repo: "o/r", Number: 1, HeadSHA: "bbb", State: "open", Eligible: true, HeadSeenAt: &now}
	if err := db.UpsertPull(pull); err != nil {
		t.Fatal(err)
	}
	id := enqueueTransitionJob(t, db, JobKindWatch, 1)
	claimTransitionJob(t, db, id, now)
	if err := db.RequestCancel("o/r", 1, CancelRestart); err != nil {
		t.Fatal(err)
	}
	execTransitionSQL(t, db, `CREATE TRIGGER fail_restart BEFORE INSERT ON jobs
		BEGIN SELECT RAISE(ABORT, 'injected restart failure'); END`)
	draft := Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa"}
	if _, err := db.ResolveServiceJob(id, JobOutcome{Status: JobStatusDone, Draft: &draft}, time.Minute); err == nil || !strings.Contains(err.Error(), "injected restart failure") {
		t.Fatalf("resolve: %v", err)
	}
	job, _ := db.GetJob(id)
	if job.Status != JobStatusRunning || job.CancelRequested != CancelRestart || draft.ID != "" {
		t.Fatalf("partial restart: job=%#v draft=%#v", job, draft)
	}
	execTransitionSQL(t, db, `DROP TRIGGER fail_restart`)
	if err := db.RecoverRunningServiceJobs(time.Minute); err != nil {
		t.Fatal(err)
	}
	jobs, err := db.ListJobs(0)
	if err != nil || len(jobs) != 2 || jobs[1].Status != JobStatusCanceled || jobs[0].Status != JobStatusQueued ||
		jobs[0].HeadSHA != "bbb" || jobs[0].NotBefore == nil || !jobs[0].NotBefore.Equal(now.Add(time.Minute)) {
		t.Fatalf("restart not recovered: %#v %v", jobs, err)
	}
	if drafts, err := db.ListDrafts(); err != nil || len(drafts) != 0 {
		t.Fatalf("canceled success saved a draft: %#v %v", drafts, err)
	}
}

func TestObservePullKeepsSuccessfulReviewOfCurrentHead(t *testing.T) {
	for _, tc := range []struct {
		name, runningHead, draftHead string
		stop                         bool
		wantCancel                   int
		wantStatus                   string
	}{
		{"known current head", "bbb", "bbb", false, 0, JobStatusDone},
		{"head learned from draft", "", "BBB", false, CancelRestart, JobStatusDone},
		{"stale result", "aaa", "aaa", false, CancelRestart, JobStatusCanceled},
		{"stop still wins", "bbb", "bbb", true, CancelStop, JobStatusCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openTestDB(t)
			now := time.Now()
			prev := Pull{Repo: "o/r", Number: 1, HeadSHA: "aaa", State: "open", Eligible: true, HeadSeenAt: &now}
			if err := db.UpsertPull(prev); err != nil {
				t.Fatal(err)
			}
			id, err := db.EnqueueJob(JobKindQueued, prev.Repo, prev.Number, tc.runningHead, "")
			if err != nil {
				t.Fatal(err)
			}
			claimTransitionJob(t, db, id, now)
			if tc.stop {
				if err := db.RequestCancel(prev.Repo, prev.Number, CancelStop); err != nil {
					t.Fatal(err)
				}
			}
			next := prev
			next.HeadSHA = "bbb"
			if _, err := db.ObservePull(&prev, next, now); err != nil {
				t.Fatal(err)
			}
			job, err := db.GetJob(id)
			if err != nil || job.CancelRequested != tc.wantCancel {
				t.Errorf("cancellation: got %d, want %d (error: %v)", job.CancelRequested, tc.wantCancel, err)
			}
			draft := Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: tc.draftHead}
			status, err := db.ResolveServiceJob(id, JobOutcome{Status: JobStatusDone, Draft: &draft}, 0)
			if err != nil || status != tc.wantStatus {
				t.Errorf("resolve: got %q, want %q (error: %v)", status, tc.wantStatus, err)
			}
			jobs, err := db.ListJobs(0)
			wantJobs := 1
			if tc.name == "stale result" {
				wantJobs = 2
			}
			if err != nil || len(jobs) != wantJobs || (draft.ID != "") != (tc.wantStatus == JobStatusDone) {
				t.Fatalf("jobs=%#v draft=%#v error=%v", jobs, draft, err)
			}
		})
	}
}

func TestObservePullDiscardsOldJobWithoutDiscardingBusyDraft(t *testing.T) {
	db, _ := openTestDB(t)
	now := time.Now()
	prev := Pull{Repo: "o/r", Number: 1, HeadSHA: "aaa", State: "open"}
	if err := db.UpsertPull(prev); err != nil {
		t.Fatal(err)
	}
	id := enqueueTransitionJob(t, db, JobKindWatch, 1)
	draft := Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa"}
	if err := db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateJob(id, JobUpdate{DraftID: &draft.ID}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(id, JobStatusError, "old failure"); err != nil {
		t.Fatal(err)
	}
	_, token, err := db.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardJob(id); !errors.Is(err, ErrDraftBusy) {
		t.Fatalf("explicit discard: %v", err)
	}
	next := prev
	next.HeadSHA = "bbb"
	if changed, err := db.ObservePull(&prev, next, now); err != nil || !changed {
		t.Fatalf("observe with busy draft: %t, %v", changed, err)
	}
	job, err := db.GetJob(id)
	if err != nil || job.Status != JobStatusDiscarded {
		t.Fatalf("discarded job: %#v, %v", job, err)
	}
	pull, err := db.GetPull(prev.Repo, prev.Number)
	if err != nil || pull.HeadSHA != next.HeadSHA {
		t.Fatalf("updated pull: %#v, %v", pull, err)
	}
	if err := db.RenewClaim(draft.ID, token); err != nil {
		t.Fatalf("busy lease was changed: %v", err)
	}
}

func TestWatchStartsSurviveRetryAndRecoveryAndEnforceLimits(t *testing.T) {
	db, _ := openTestDB(t)
	now := time.Now()
	id := enqueueTransitionJob(t, db, JobKindWatch, 1)
	claimTransitionJob(t, db, id, now)
	if _, err := db.ResolveServiceJob(id, JobOutcome{Retry: true, Attempts: 1}, 0); err != nil {
		t.Fatal(err)
	}
	claimTransitionJob(t, db, id, now.Add(time.Minute))
	if err := db.RecoverRunningServiceJobs(0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		elapsed time.Duration
		hour    int
	}{{2 * time.Minute, 2}, {2 * time.Hour, 0}} {
		_, _, hour, day, err := db.JobStatusSummary(now.Add(tc.elapsed))
		if err != nil || hour != tc.hour || day != 2 {
			t.Fatalf("watch quota after retry and recovery at %s: hour=%d day=%d error=%v", tc.elapsed, hour, day, err)
		}
	}
	settings := WatchSettings{PerHour: 2, PerDay: 2}
	for _, at := range []time.Time{now.Add(2 * time.Minute), now.Add(2 * time.Hour)} {
		if job, ok, err := db.ClaimServiceJob(at, settings); err != nil || ok {
			t.Fatalf("over limit at %s: %#v %t %v", at, job, ok, err)
		}
	}
	manual := enqueueTransitionJob(t, db, JobKindQueued, 2)
	if job, ok, err := db.ClaimServiceJob(now.Add(2*time.Minute), settings); err != nil || !ok || job.ID != manual {
		t.Fatalf("watch limits blocked manual claim: %#v %t %v", job, ok, err)
	}
	if job, ok, err := db.ClaimServiceJob(now.Add(25*time.Hour), settings); err != nil || !ok || job.ID != id {
		t.Fatalf("past quota window: %#v %t %v", job, ok, err)
	}
}

func TestRecoverServiceAutoPostUsesSavedReceiptWithoutRequeueing(t *testing.T) {
	for _, posted := range []bool{false, true} {
		name, wantStatus := "no receipt", JobStatusError
		if posted {
			name, wantStatus = "posted", JobStatusDone
		}
		t.Run(name, func(t *testing.T) {
			db, _ := openTestDB(t)
			id := enqueueTransitionJob(t, db, JobKindWatch, 1)
			claimTransitionJob(t, db, id, time.Now())
			draft := Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa"}
			status, err := db.ResolveServiceJob(id, JobOutcome{Status: JobStatusDone, Draft: &draft, AutoPost: true}, 0)
			if err != nil || status != JobStatusRunning || draft.ID == "" {
				t.Fatalf("stage auto-post: %q, %v, draft=%#v", status, err, draft)
			}
			if _, _, err := db.ClaimServiceAutoPostDraft(id, draft.ID); err != nil {
				t.Fatal(err)
			}
			if posted {
				if err := db.MarkDraftPosted(draft.ID, PostRecord{ReviewID: 123, PostedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.RecoverRunningServiceJobs(time.Minute); err != nil {
				t.Fatal(err)
			}
			jobs, err := db.ListJobs(0)
			if err != nil || len(jobs) != 1 || jobs[0].Status != wantStatus || jobs[0].DraftID != draft.ID {
				t.Fatalf("recovered jobs: %#v, %v", jobs, err)
			}
			if !posted && !strings.Contains(jobs[0].Error, "verify the review on GitHub") {
				t.Fatalf("missing interruption diagnostic: %#v", jobs[0])
			}
			saved, err := db.LoadDraft(draft.ID)
			if err != nil || (saved.Posted != nil) != posted {
				t.Fatalf("saved draft: %#v, %v", saved, err)
			}
			if !posted {
				_, token, err := db.ClaimDraft(draft.ID)
				if err != nil {
					t.Fatalf("orphaned lease was not cleared: %v", err)
				}
				if err := db.ReleaseDraft(draft.ID, token); err != nil {
					t.Fatal(err)
				}
				if err := db.DiscardDraft(draft.ID); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRecoverServiceAutoPostPreservesManualClaim(t *testing.T) {
	for _, name := range []string{"manual claimed first", "manual reclaimed expired auto-post"} {
		t.Run(name, func(t *testing.T) {
			db, _ := openTestDB(t)
			id := enqueueTransitionJob(t, db, JobKindWatch, 1)
			claimTransitionJob(t, db, id, time.Now())
			draft := Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa"}
			status, err := db.ResolveServiceJob(id, JobOutcome{Status: JobStatusDone, Draft: &draft, AutoPost: true}, 0)
			if err != nil || status != JobStatusRunning {
				t.Fatalf("stage auto-post: %q, %v", status, err)
			}
			if name == "manual reclaimed expired auto-post" {
				if _, _, err := db.ClaimServiceAutoPostDraft(id, draft.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := db.sql.Exec(`UPDATE drafts SET posting_at = ? WHERE id = ?`, time.Now().Add(-6*time.Minute).UnixMilli(), draft.ID); err != nil {
					t.Fatal(err)
				}
			}
			_, token, err := db.ClaimDraft(draft.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := db.ClaimServiceAutoPostDraft(id, draft.ID); !errors.Is(err, ErrDraftBusy) {
				t.Fatalf("auto-post should not take manual lease: %v", err)
			}
			if err := db.RecoverRunningServiceJobs(0); err != nil {
				t.Fatal(err)
			}
			job, err := db.GetJob(id)
			if err != nil || job.Status != JobStatusError {
				t.Fatalf("interrupted auto-post job: %#v, %v", job, err)
			}
			var posting int
			var persistedToken sql.NullString
			if err := db.sql.QueryRow(`SELECT posting, posting_token FROM drafts WHERE id = ?`, draft.ID).Scan(&posting, &persistedToken); err != nil ||
				posting != 1 || !persistedToken.Valid || persistedToken.String != token {
				t.Fatalf("manual lease changed: posting=%d tokenMatches=%t err=%v", posting, persistedToken.String == token, err)
			}
			if _, _, err := db.ClaimDraft(draft.ID); !errors.Is(err, ErrDraftBusy) {
				t.Fatalf("another publisher could claim the draft: %v", err)
			}
		})
	}
}

func TestRecoverServiceAutoPostWithMissingDraft(t *testing.T) {
	for _, draftID := range []string{"", "missing-draft"} {
		t.Run(draftID, func(t *testing.T) {
			db, _ := openTestDB(t)
			now := time.Now()
			id := enqueueTransitionJob(t, db, JobKindWatch, 1)
			claimTransitionJob(t, db, id, now)
			stage := autoPostStage
			if err := db.UpdateJob(id, JobUpdate{Stage: &stage, DraftID: &draftID}); err != nil {
				t.Fatal(err)
			}
			other := enqueueTransitionJob(t, db, JobKindQueued, 2)
			claimTransitionJob(t, db, other, now)
			if err := db.RecoverRunningServiceJobs(time.Minute); err != nil {
				t.Fatal(err)
			}
			job, err := db.GetJob(id)
			if err != nil || job.Status != JobStatusError || !strings.Contains(job.Error, "saved draft is missing") {
				t.Fatalf("missing-draft job: %#v, %v", job, err)
			}
			job, err = db.GetJob(other)
			if err != nil || job.Status != JobStatusQueued {
				t.Fatalf("other job did not recover: %#v, %v", job, err)
			}
		})
	}
}

func TestFinishServiceAutoPostRestartsForNewHead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		posted   bool
		sameHead bool
	}{
		{name: "unposted old head"},
		{name: "posted old head", posted: true},
		{name: "posted current head", posted: true, sameHead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openTestDB(t)
			now := time.Now().Truncate(time.Millisecond)
			prev := Pull{Repo: "o/r", Number: 1, HeadSHA: "aaa", State: "open", Eligible: true, HeadSeenAt: &now}
			if err := db.UpsertPull(prev); err != nil {
				t.Fatal(err)
			}
			kind := JobKindWatch
			if tc.sameHead {
				kind = JobKindQueued
			}
			id := enqueueTransitionJob(t, db, kind, 1)
			claimTransitionJob(t, db, id, now)
			draft := Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa"}
			if _, err := db.ResolveServiceJob(id, JobOutcome{Status: JobStatusDone, Draft: &draft, AutoPost: true}, 0); err != nil {
				t.Fatal(err)
			}
			next := prev
			next.HeadSHA = "bbb"
			deadline := now.Add(time.Minute)
			if tc.sameHead {
				if err := db.RequestCancel(prev.Repo, prev.Number, CancelRestart); err != nil {
					t.Fatal(err)
				}
			} else if _, err := db.ObservePull(&prev, next, deadline); err != nil {
				t.Fatal(err)
			}
			if tc.posted {
				if _, _, err := db.ClaimServiceAutoPostDraft(id, draft.ID); err != nil {
					t.Fatal(err)
				}
				if err := db.MarkDraftPosted(draft.ID, PostRecord{ReviewID: 123, PostedAt: now}); err != nil {
					t.Fatal(err)
				}
			} else if err := db.MarkDraftStale(draft.ID); err != nil {
				t.Fatal(err)
			}
			if err := db.FinishServiceAutoPost(id, false, JobPublication{}, time.Minute); err != nil {
				t.Fatal(err)
			}
			jobs, err := db.ListJobs(0)
			if tc.sameHead {
				if err != nil || len(jobs) != 1 || jobs[0].Status != JobStatusDone || jobs[0].CancelRequested != 0 {
					t.Fatalf("current head should not restart: %#v, %v", jobs, err)
				}
				return
			}
			if err != nil || len(jobs) != 2 || jobs[1].Status != JobStatusCanceled || jobs[1].CancelRequested != 0 ||
				jobs[0].Status != JobStatusQueued || jobs[0].HeadSHA != "bbb" || jobs[0].NotBefore == nil || !jobs[0].NotBefore.Equal(deadline) {
				t.Fatalf("replacement jobs: %#v, %v", jobs, err)
			}
		})
	}
}

func TestIdleWatchSchedulingAndClaimDoNotNeedWriteLock(t *testing.T) {
	db, _ := openTestDB(t)
	now := time.Now()
	pull := Pull{Repo: "o/r", Number: 1, HeadSHA: "aaa", State: "open", Eligible: true, HeadSeenAt: &now}
	if err := db.UpsertPull(pull); err != nil {
		t.Fatal(err)
	}
	id := enqueueTransitionJob(t, db, JobKindWatch, 1)
	claimTransitionJob(t, db, id, now)
	enqueueTransitionJob(t, db, JobKindWatch, 1)
	writer, err := db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if scheduled, err := db.ScheduleWatch(pull, "o", "r", now, 0); err != nil || scheduled {
		t.Fatalf("already-handled watch scheduling: %t, %v", scheduled, err)
	}
	if job, claimed, err := db.ClaimServiceJob(now, WatchSettings{PerHour: 2, PerDay: 2}); err != nil || claimed {
		t.Fatalf("claim blocked by running job: %#v, %t, %v", job, claimed, err)
	}
}

func TestConcurrentWatchClaimsShareQuota(t *testing.T) {
	db, _ := openTestDB(t)
	enqueueTransitionJob(t, db, JobKindWatch, 1)
	enqueueTransitionJob(t, db, JobKindWatch, 2)
	now := time.Now()
	type result struct {
		claimed bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			_, claimed, err := db.ClaimServiceJob(now, WatchSettings{PerHour: 1, PerDay: 1})
			results <- result{claimed, err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.claimed == b.claimed {
		t.Fatalf("expected exactly one successful claim: %+v %+v", a, b)
	}
}
