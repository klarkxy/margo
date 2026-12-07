package main

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestJobsDetailShowsPersistedQueueTiming(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.EnqueueJob(store.JobKindQueued, "o/r", 1, "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	notBefore := time.Date(2030, 1, 2, 3, 4, 5, 0, time.Local)
	if _, err := db.RequeueJob(id, &notBefore, 2, "transient failure"); err != nil {
		t.Fatal(err)
	}

	arg := strconv.FormatInt(id, 10)
	out := captureStdout(t, func() {
		if code := runJobs([]string{arg}); code != 0 {
			t.Errorf("jobs detail exited %d", code)
		}
	})
	for _, want := range []string{"Status: queued\n", "Attempts: 2\n", "Not before: 2030-01-02 03:04:05\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("jobs detail missing %q in %q", want, out)
		}
	}
}

func TestJobDetailMarksExpiredDirectHeartbeatUnknown(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	heartbeat := now.Add(-3 * time.Minute)
	job := store.Job{Kind: store.JobKindDirect, Status: store.JobStatusRunning, HeartbeatAt: &heartbeat}
	out := captureStdout(t, func() { printJobDetail(job, now) })
	for _, want := range []string{"Status: running\n", "Heartbeat: 2030-01-02 03:01 (expired; execution status unknown)\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("jobs detail missing %q in %q", want, out)
		}
	}
}

func TestJobsShowsPublicationSeparatelyFromReview(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.EnqueueJob(store.JobKindWatch, "o/r", 1, "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	err = db.FinishJobWithPublish(id, store.JobPublication{
		PublishStatus: store.JobPublishFailed, PublishError: "GitHub unavailable",
		PublishWarnings: []string{"Check GitHub before retrying"},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, []string{"PUBLISH", "done", "failed"}},
		{[]string{strconv.FormatInt(id, 10)}, []string{"Status: done", "Publish status: failed", "Publish error: GitHub unavailable", "Publish warning: Check GitHub before retrying"}},
		{[]string{"wait", strconv.FormatInt(id, 10)}, []string{"done", "Publish status: failed", "Publish error: GitHub unavailable", "Publish warning: Check GitHub before retrying"}},
	} {
		var code int
		out := captureStdout(t, func() { code = runJobs(tc.args) })
		if code != 0 {
			t.Fatalf("jobs %v exited %d", tc.args, code)
		}
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Errorf("jobs %v missing %q in %q", tc.args, want, out)
			}
		}
	}
}

func TestJobsShowsStageChange(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.EnqueueJob(store.JobKindQueued, "o/r", 1, "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	stage := "directions 1/2"
	if err := db.UpdateJob(id, store.JobUpdate{Stage: &stage}); err != nil {
		t.Fatal(err)
	}
	job, err := db.GetJob(id)
	if err != nil || job.StageChangedAt == nil {
		t.Fatalf("job stage change = %v, err = %v", job.StageChangedAt, err)
	}
	for _, tc := range []struct {
		args  []string
		label string
	}{
		{nil, "STAGE CHANGED"},
		{[]string{strconv.FormatInt(id, 10)}, "Stage changed:"},
	} {
		var code int
		out := captureStdout(t, func() { code = runJobs(tc.args) })
		if code != 0 || !strings.Contains(out, tc.label) || !strings.Contains(out, stage) || !strings.Contains(out, job.StageChangedAt.Local().Format("2006-01-02 15:04:05")) {
			t.Errorf("jobs %v exited %d: %q", tc.args, code, out)
		}
	}
}

func TestJobsJSONContracts(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.EnqueueJob(store.JobKindQueued, "o/r", 1, "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	draftID := "r-1-abc-1"
	if err := db.UpdateJob(id, store.JobUpdate{DraftID: &draftID}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(id, store.JobStatusError, "worker failure"); err != nil {
		t.Fatal(err)
	}
	arg := strconv.FormatInt(id, 10)

	for _, tc := range []struct {
		args              []string
		code              int
		status, errorText string
	}{
		{[]string{arg}, 0, "error", "worker failure"},
		{[]string{"wait", arg}, 1, "error", "worker failure"},
		{[]string{"retry", arg}, 0, "queued", ""},
		{[]string{"retry", arg}, 3, "", "not retryable"},
		{[]string{"wait", arg, "--timeout", "0s"}, 2, "", "positive duration"},
		{[]string{"wait", arg, "--timeout", "20ms"}, 4, "timeout", "timed out"},
		{[]string{"discard", arg}, 0, "discarded", ""},
		{[]string{"wait", arg}, 3, "discarded", ""},
		{[]string{"discard", arg}, 3, "", "not discardable"},
	} {
		var code int
		out := captureStdout(t, func() { code = runJobs(append(slices.Clone(tc.args), "--json")) })
		var got struct {
			ID            int64
			Status, Error string
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("jobs %v: invalid JSON %q: %v", tc.args, out, err)
		}
		if code != tc.code || got.ID != id || got.Status != tc.status || (tc.errorText == "" && got.Error != "") || !strings.Contains(got.Error, tc.errorText) {
			t.Errorf("jobs %v: got exit %d with %s; want exit %d, status %q, error %q", tc.args, code, out, tc.code, tc.status, tc.errorText)
		}
	}

	if err := db.FinishJob(id, store.JobStatusDone, ""); err != nil {
		t.Fatal(err)
	}
	for _, asJSON := range []bool{false, true} {
		args := []string{"wait", arg}
		if asJSON {
			args = append(args, "--json")
		}
		var code int
		out := captureStdout(t, func() { code = runJobs(args) })
		if code != 0 {
			t.Fatalf("jobs %v exited %d, want 0", args, code)
		}
		wantNext := "margo drafts " + draftID
		if asJSON {
			var got struct {
				store.Job
				NextStep string `json:"next_step"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil || got.ID != id || got.DraftID != draftID || got.NextStep != wantNext {
				t.Errorf("jobs %v: wrong JSON: %q (%v)", args, out, err)
			}
		} else if !strings.Contains(out, "Draft: "+draftID) || !strings.Contains(out, "Next: "+wantNext) {
			t.Errorf("jobs %v: missing draft ID or next step in %q", args, out)
		}
	}
}

func TestJobsWaitNextStepProtectsLeadingDash(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.EnqueueJob(store.JobKindQueued, "o/-r", 1, "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	draftID := "-r-1-abc-1"
	if err := db.UpdateJob(id, store.JobUpdate{DraftID: &draftID}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(id, store.JobStatusDone, ""); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStdout(t, func() {
		code = runJobs([]string{"wait", strconv.FormatInt(id, 10), "--json"})
	})
	var result struct {
		NextStep string `json:"next_step"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || code != 0 || result.NextStep != "margo drafts -- -r-1-abc-1" {
		t.Fatalf("wait returned exit %d, stdout %q, JSON error %v", code, out, err)
	}
}

func TestJobsWaitContextCancellationLeavesJobQueued(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.EnqueueJob(store.JobKindQueued, "o/r", 1, "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(20*time.Millisecond, cancel)
	defer timer.Stop()
	var code int
	out := captureStdout(t, func() {
		code = runJobsActionContext(ctx, "wait", []string{strconv.FormatInt(id, 10), "--timeout", "1s", "--json"})
	})
	if code != 3 || !json.Valid([]byte(out)) || !strings.Contains(out, "interrupted") {
		t.Fatalf("wait returned exit %d, stdout %q", code, out)
	}
	job, err := db.GetJob(id)
	if err != nil || job.Status != store.JobStatusQueued || job.CancelRequested != 0 {
		t.Fatalf("wait changed background job: %+v, error %v", job, err)
	}
}
