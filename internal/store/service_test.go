package store

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestResolveWatchDefaultsAndValidation(t *testing.T) {
	settings, err := ResolveWatch(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if settings.Interval != 2*time.Minute || settings.Who != "mine" || settings.Debounce != 5*time.Minute || settings.MaxJobs != 2 || settings.JobTimeout != 45*time.Minute || settings.PerHour != 3 || settings.PerDay != 20 || settings.KeepDays != 14 {
		t.Fatalf("defaults %#v", settings)
	}
	if len(settings.Authors) != 3 || settings.Authors[0] != "OWNER" {
		t.Fatalf("authors %#v", settings.Authors)
	}
	bad := Config{}
	bad.Watch.Who = "everyone"
	if _, err := ResolveWatch(bad); err == nil {
		t.Fatal("invalid who accepted")
	}
	bad = Config{}
	bad.Watch.Interval = "never"
	if _, err := ResolveWatch(bad); err == nil {
		t.Fatal("invalid interval accepted")
	}
}

func TestPullCacheAndPauseStore(t *testing.T) {
	db, _ := openTestDB(t)
	now := time.Now()
	pull := Pull{Repo: "OWNER/Repo", Number: 7, Title: "t", Author: "me", AuthorAssociation: "OWNER", HeadSHA: "abc", HeadSeenAt: &now, Tracked: true, Eligible: true, State: "open", UpdatedAt: &now}
	if err := db.UpsertPull(pull); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetPull("owner/repo", 7)
	if err != nil || got.Repo != "owner/repo" || !got.Tracked || !got.Eligible || got.HeadSHA != "abc" {
		t.Fatalf("pull %#v err %v", got, err)
	}
	if len(db.TrackedPulls("owner/repo")) != 1 || len(db.ListPulls()) != 1 {
		t.Fatal("pull lists")
	}
	if err := db.SavePullsCache("owner/repo", `{"version":1}`); err != nil {
		t.Fatal(err)
	}
	cache, err := db.GetPullsCache("owner/repo")
	if err != nil || cache != `{"version":1}` {
		t.Fatalf("cache %q %v", cache, err)
	}
	if db.Paused() {
		t.Fatal("paused default")
	}
	if err := db.SetPaused(true); err != nil || !db.Paused() {
		t.Fatal("pause")
	}
}

func TestServiceJobQueueMethods(t *testing.T) {
	db, _ := openTestDB(t)
	now := time.Now()
	id1, err := db.EnqueueJob(JobKindWatch, "owner/repo", 7, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	id2, err := db.EnqueueJob(JobKindQueued, "owner/repo", 7, "bbb", `{"model":"m"}`)
	if err != nil || id2 != id1 {
		t.Fatalf("reuse ids %d %d err %v", id1, id2, err)
	}
	job, err := db.GetJob(id1)
	if err != nil || job.Kind != JobKindQueued || job.HeadSHA != "bbb" || job.Request == "" {
		t.Fatalf("merged job %#v", job)
	}
	claimed, ok, err := db.ClaimNextJob(now, true)
	if err != nil || !ok || claimed.ID != id1 {
		t.Fatalf("claim %#v %v %v", claimed, ok, err)
	}
	if err := db.RequestCancel("owner/repo", 7, CancelStop); err != nil || db.CancelRequested(id1) != CancelStop {
		t.Fatal("cancel request")
	}
	stage := "prepare"
	if err := db.UpdateJob(id1, JobUpdate{Stage: &stage}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RequeueJob(id1, nil, 2, "retry"); err != nil {
		t.Fatal(err)
	}
	job, _ = db.GetJob(id1)
	if job.Status != JobStatusQueued || job.Attempts != 2 || job.Error != "retry" {
		t.Fatalf("requeued %#v", job)
	}
	if job.Stage != "" || job.StageChangedAt != nil {
		t.Fatalf("requeue retained progress: %#v", job)
	}
}

func TestRetryDiscardRecoverAndExpiry(t *testing.T) {
	db, _ := openTestDB(t)
	id, _ := db.EnqueueJob(JobKindWatch, "owner/repo", 7, "aaa", "")
	if err := db.RetryJob(id); !errors.Is(err, ErrJobNotRetryable) {
		t.Fatalf("retry queued err %v", err)
	}
	job, _, _ := db.ClaimNextJob(time.Now(), true)
	if job.ID != id {
		t.Fatal("claim")
	}
	if err := db.RecoverRunningServiceJobs(0); err != nil {
		t.Fatal(err)
	}
	job, _ = db.GetJob(id)
	if job.Status != JobStatusQueued {
		t.Fatalf("recovered %#v", job)
	}
	if err := db.DiscardJob(id); err != nil {
		t.Fatal(err)
	}
	job, _ = db.GetJob(id)
	if job.Status != JobStatusDiscarded {
		t.Fatalf("discarded %#v", job)
	}
	direct, err := db.StartDirectJob("owner/repo", 7, "")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Minute).UnixMilli()
	if _, err := db.sql.Exec(`UPDATE jobs SET heartbeat_at = ? WHERE id = ?`, old, direct); err != nil {
		t.Fatal(err)
	}
	if err := db.ExpireDirectJobs(time.Now().Add(-2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	job, _ = db.GetJob(direct)
	if job.Status != JobStatusError || job.Error != "process exited" {
		t.Fatalf("expired %#v", job)
	}
	if err := db.RetryJob(direct); err != nil {
		t.Fatal(err)
	}
	job, _ = db.GetJob(direct)
	if job.Status != JobStatusQueued || job.Attempts != 0 || job.Error != "" {
		t.Fatalf("retried %#v", job)
	}
}

func TestServiceStoreReworkMethods(t *testing.T) {
	db, _ := openTestDB(t)
	id, err := db.EnqueueJob(JobKindQueued, "owner/repo", 7, "aaa", `{"model":"m"}`)
	if err != nil {
		t.Fatal(err)
	}
	again, err := db.EnqueueJob(JobKindWatch, "owner/repo", 7, "bbb", "")
	if err != nil || again != id {
		t.Fatalf("merge %d %v", again, err)
	}
	job, _ := db.GetJob(id)
	if job.Kind != JobKindQueued || job.HeadSHA != "bbb" || job.Request != `{"model":"m"}` {
		t.Fatalf("merged %#v", job)
	}
	notBefore := time.Now().Add(3 * time.Minute).UTC().Truncate(time.Millisecond)
	prev := Pull{Repo: "owner/repo", Number: 7, HeadSHA: "aaa", State: "open"}
	if err := db.UpsertPull(prev); err != nil {
		t.Fatal(err)
	}
	next := prev
	next.HeadSHA = "bbb"
	if _, err := db.ObservePull(&prev, next, notBefore); err != nil {
		t.Fatal(err)
	}
	job, _ = db.GetJob(id)
	// watch-kind rows only are delayed; this explicit row must remain immediate.
	if job.NotBefore != nil {
		t.Fatalf("explicit job delayed %#v", job)
	}
	if handled, err := headHandled(db.sql, "owner/repo", 7, "BBB"); err != nil || !handled {
		t.Fatal("HeadHandled queued")
	}
	if err := db.CancelQueuedJobs("owner/repo", 7); err != nil {
		t.Fatal(err)
	}
	job, _ = db.GetJob(id)
	if job.Status != JobStatusCanceled {
		t.Fatalf("canceled %#v", job)
	}
	if handled, err := headHandled(db.sql, "owner/repo", 7, "bbb"); err != nil || handled {
		t.Fatal("canceled counts as handled")
	}
	errID, err := db.EnqueueJob(JobKindWatch, "owner/repo", 8, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(errID, JobStatusError, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueJob(JobKindWatch, "owner/repo", 8, "aaa", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.RetryJob(errID); !errors.Is(err, ErrJobNotRetryable) || !strings.Contains(err.Error(), "queued service job") {
		t.Fatalf("retry conflict %v", err)
	}
}

func TestObservePullUpdatesQueuedHead(t *testing.T) {
	db, _ := openTestDB(t)
	id, _ := db.EnqueueJob(JobKindWatch, "owner/repo", 7, "aaa", "")
	prev := Pull{Repo: "owner/repo", Number: 7, HeadSHA: "aaa", State: "open"}
	if err := db.UpsertPull(prev); err != nil {
		t.Fatal(err)
	}
	next := prev
	next.HeadSHA = "bbb"
	if _, err := db.ObservePull(&prev, next, time.Now()); err != nil {
		t.Fatal(err)
	}
	job, _ := db.GetJob(id)
	if job.HeadSHA != "bbb" {
		t.Fatalf("head %#v", job)
	}
}

func TestRequeueAndRecoverSupersedeConflictingQueued(t *testing.T) {
	db, _ := openTestDB(t)
	runningID, _ := db.EnqueueJob(JobKindWatch, "owner/repo", 7, "a", "")
	job, ok, err := db.ClaimNextJob(time.Now(), true)
	if err != nil || !ok || job.ID != runningID {
		t.Fatalf("claim %v %v", ok, err)
	}
	queuedID, err := db.EnqueueJob(JobKindWatch, "owner/repo", 7, "b", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RecoverRunningServiceJobs(0); err != nil {
		t.Fatal(err)
	}
	running, _ := db.GetJob(runningID)
	queued, _ := db.GetJob(queuedID)
	if running.Status != JobStatusCanceled || running.Error != "superseded by job "+strconv.FormatInt(queuedID, 10) || queued.Status != JobStatusQueued {
		t.Fatalf("running %#v queued %#v", running, queued)
	}
	if err := db.FinishJob(queuedID, JobStatusDone, ""); err != nil {
		t.Fatal(err)
	}
	// RequeueJob follows the same rule.
	runningID, _ = db.EnqueueJob(JobKindWatch, "owner/repo", 8, "a", "")
	job, ok, _ = db.ClaimNextJob(time.Now(), true)
	if !ok {
		t.Fatal("claim second")
	}
	queuedID, _ = db.EnqueueJob(JobKindWatch, "owner/repo", 8, "b", "")
	superseded, err := db.RequeueJob(job.ID, nil, 1, "x")
	if err != nil || !superseded {
		t.Fatalf("requeue %v %v", superseded, err)
	}
	running, _ = db.GetJob(runningID)
	if running.Status != JobStatusCanceled {
		t.Fatalf("requeue conflict %#v", running)
	}
}

func TestRetryDirectBecomesQueuedAndExplicitResetsBackoff(t *testing.T) {
	db, _ := openTestDB(t)
	id, err := db.StartDirectJob("owner/repo", 7, "")
	if err != nil {
		t.Fatal(err)
	}
	stage := "prepare"
	if _, err := db.sql.Exec(`UPDATE jobs SET stage = ?, stage_changed_at = 1 WHERE id = ?`, stage, id); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(id, JobStatusError, "x"); err != nil {
		t.Fatal(err)
	}
	if err := db.RetryJob(id); err != nil {
		t.Fatal(err)
	}
	job, _ := db.GetJob(id)
	if job.Kind != JobKindQueued || job.Status != JobStatusQueued || job.CancelRequested != 0 {
		t.Fatalf("retried direct %#v", job)
	}
	if job.Stage != "" || job.StageChangedAt != nil {
		t.Fatalf("retry retained progress: %#v", job)
	}
	if _, ok, err := db.ClaimNextJob(time.Now(), false); err != nil || !ok {
		t.Fatalf("claim retry: ok=%t err=%v", ok, err)
	}
	if err := db.UpdateJob(id, JobUpdate{Stage: &stage}); err != nil {
		t.Fatal(err)
	}
	job, err = db.GetJob(id)
	if err != nil || job.Stage != stage || job.StageChangedAt == nil || job.StageChangedAt.UnixMilli() <= 1 {
		t.Fatalf("new attempt: job=%#v err=%v", job, err)
	}
	// Explicit enqueue clears watch debounce/backoff state on the merged row.
	id2, _ := db.EnqueueJob(JobKindWatch, "owner/repo", 8, "a", "")
	future := time.Now().Add(time.Hour)
	if _, err := db.sql.Exec(`UPDATE jobs SET not_before = ?, attempts = 2 WHERE id = ?`, future.UnixMilli(), id2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueJob(JobKindQueued, "owner/repo", 8, "b", `{"model":"m"}`); err != nil {
		t.Fatal(err)
	}
	job, _ = db.GetJob(id2)
	if job.Kind != JobKindQueued || job.NotBefore != nil || job.Attempts != 0 {
		t.Fatalf("explicit merge %#v", job)
	}
}

func TestHeadHandledEmptyActiveHead(t *testing.T) {
	db, _ := openTestDB(t)
	if _, err := db.StartDirectJob("owner/repo", 7, ""); err != nil {
		t.Fatal(err)
	}
	if handled, err := headHandled(db.sql, "owner/repo", 7, "abc"); err != nil || !handled {
		t.Fatal("empty running direct head not handled")
	}
}

func TestJobStageChangesIndependentlyOfHeartbeat(t *testing.T) {
	db, _ := openTestDB(t)
	id, err := db.StartDirectJob("o/r", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	get := func() Job {
		t.Helper()
		job, err := db.GetJob(id)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	setStage := func(stage string) {
		t.Helper()
		if err := db.UpdateJob(id, JobUpdate{Stage: &stage}); err != nil {
			t.Fatal(err)
		}
	}
	if job := get(); job.StageChangedAt != nil || job.HeartbeatAt == nil {
		t.Fatalf("new job stage change = %v, heartbeat = %v", job.StageChangedAt, job.HeartbeatAt)
	}
	setStage("groups 0/2")
	job := get()
	if job.Stage != "groups 0/2" || job.StageChangedAt == nil {
		t.Fatalf("initial stage = %q, changed at %v", job.Stage, job.StageChangedAt)
	}

	old := time.Unix(1, 0)
	if _, err := db.sql.Exec(`UPDATE jobs SET stage_changed_at = ?, heartbeat_at = ? WHERE id = ?`, old.UnixMilli(), old.UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	if err := db.HeartbeatJob(id); err != nil {
		t.Fatal(err)
	}
	setStage("groups 0/2")
	job = get()
	if job.StageChangedAt == nil || !job.StageChangedAt.Equal(old) || !job.HeartbeatAt.After(old) {
		t.Fatalf("duplicate stage change = %v, heartbeat = %v", job.StageChangedAt, job.HeartbeatAt)
	}
	setStage("groups 1/2")
	next := get()
	if next.Stage != "groups 1/2" || next.StageChangedAt == nil || !next.StageChangedAt.After(old) || !next.HeartbeatAt.Equal(*job.HeartbeatAt) {
		t.Fatalf("next stage = %q, changed at %v, heartbeat %v", next.Stage, next.StageChangedAt, next.HeartbeatAt)
	}
}

func TestEnqueueRestartJobUpgradesWatchAndPreservesExplicit(t *testing.T) {
	db, _ := openTestDB(t)

	// 1. Existing watch placeholder (even carrying stale fields from a retried/requeued run)
	// gets upgraded cleanly by explicit restart with all prior run metadata cleared.
	nb := time.Now().Add(5 * time.Minute)
	watchID, inserted, err := db.EnqueueRestartJob(JobKindWatch, "o/r", 1, "bbb", "", &nb)
	if err != nil || !inserted {
		t.Fatalf("seed watch job failed: id=%d inserted=%v err=%v", watchID, inserted, err)
	}
	staleNow := time.Now().Add(-time.Minute).UnixMilli()
	if _, err := db.sql.Exec(`UPDATE jobs SET stage = 'agents', stage_changed_at = ?, model = 'gpt-old', model_source = 'config', error = 'old err', draft_id = 'd1', log_dir = '/tmp/old', started_at = ?, finished_at = ?, pid = 123, heartbeat_at = ?, attempts = 2 WHERE id = ?`, staleNow, staleNow, staleNow, staleNow, watchID); err != nil {
		t.Fatal(err)
	}
	id, updated, err := db.EnqueueRestartJob(JobKindQueued, "o/r", 1, "", `{"model":"custom","full":true}`, nil)
	if err != nil || !updated || id != watchID {
		t.Fatalf("upgrade watch->queued failed: id=%d updated=%v err=%v (want id=%d)", id, updated, err, watchID)
	}
	got, err := db.GetJob(watchID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != JobKindQueued || got.Request != `{"model":"custom","full":true}` || got.NotBefore != nil || got.HeadSHA != "bbb" || got.Attempts != 0 ||
		got.Stage != "" || got.StageChangedAt != nil || got.Model != "" || got.ModelSource != "" || got.Error != "" || got.DraftID != "" || got.LogDir != "" ||
		got.StartedAt != nil || got.FinishedAt != nil || got.PID != 0 || got.HeartbeatAt != nil || got.CancelRequested != 0 {
		t.Fatalf("unexpected upgraded job with stale fields: %+v", got)
	}

	// 2. Subsequent explicit restart does NOT overwrite a newer explicit queued job's request.
	id2, updated2, err := db.EnqueueRestartJob(JobKindQueued, "o/r", 1, "", `{"model":"older"}`, nil)
	if err != nil || updated2 || id2 != watchID {
		t.Fatalf("expected existing explicit queued job to be preserved: id=%d updated=%v err=%v", id2, updated2, err)
	}
	got2, err := db.GetJob(watchID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Request != `{"model":"custom","full":true}` {
		t.Fatalf("explicit queued request overwritten: got %q", got2.Request)
	}
}
