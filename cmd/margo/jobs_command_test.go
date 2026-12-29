package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func seedAttemptEvents(t *testing.T, h *enginetest.Harness, attempt engine.AttemptView) {
	t.Helper()
	started := attempt.StartedAt
	if started.IsZero() {
		started = h.Clock.Now().Add(-time.Minute)
	}
	if err := h.Store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvStarted, ID: attempt.ID, At: started, PR: attempt.PR, Head: attempt.Head,
		Login: "me", RequestID: attempt.RequestID,
		Trigger: string(attempt.Trigger), Retry: attempt.Retry, Params: attempt.Params,
	}); err != nil {
		t.Fatal(err)
	}
	if attempt.Outcome == "" {
		return
	}
	finished := attempt.FinishedAt
	if finished.IsZero() {
		finished = started.Add(time.Second)
	}
	if err := h.Store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvFinished, ID: attempt.ID, At: finished, Outcome: attempt.Outcome,
		ErrorClass: string(attempt.ErrorClass), Error: attempt.Error, Stage: attempt.Stage,
		Model: attempt.Model, ModelSource: attempt.ModelSource, DraftID: attempt.DraftID,
		LogDir: attempt.LogDir, Usage: attempt.Usage,
	}); err != nil {
		t.Fatal(err)
	}
	if attempt.Publish != nil {
		if err := h.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvPublished, ID: attempt.ID, At: finished, DraftID: attempt.DraftID, Publish: attempt.Publish,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func seedJobFixture(t *testing.T, attempt engine.AttemptView) *cliServiceFixture {
	t.Helper()
	f := newCLIServiceFixtureSeeded(t, nil, nil, func(h *enginetest.Harness) {
		h.Watcher.Results = []watch.Result{{Me: "me"}}
		seedAttemptEvents(t, h, attempt)
	})
	f.harness.ReleasePoll()
	return f
}

func TestJobsLegacyIDRachesServiceAndShowsPublicationSeparately(t *testing.T) {
	attempt := engine.AttemptView{
		ID: "legacy-12", PR: "o/r#1", Head: "abc", Trigger: "watch",
		StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now(), Outcome: state.OutcomeSucceeded,
		Publish: &state.Publication{Status: "failed", Error: "GitHub unavailable", Warnings: []string{"Check GitHub before retrying"}},
	}
	fixture := seedJobFixture(t, attempt)
	_ = fixture
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{"legacy-12"}) })
	if code != 0 {
		t.Fatalf("jobs legacy-12 exit %d", code)
	}
	for _, want := range []string{"Outcome: succeeded", "Publish status: failed", "Publish error: GitHub unavailable", "Publish warning: Check GitHub before retrying"} {
		if !strings.Contains(out, want) {
			t.Errorf("detail missing %q in %q", want, out)
		}
	}
	out, _ = captureOutput(t, func() { code = runJobs(nil) })
	if code != 0 || !strings.Contains(out, "legacy-12") || !strings.Contains(out, "succeeded") {
		t.Fatalf("list exit=%d out=%q", code, out)
	}
}

func TestJobsShowsStructuredPublicationReason(t *testing.T) {
	deferred := engine.AttemptView{
		ID: "0000000000005aaaaaaaa", PR: "o/r#1", Head: "abc", Trigger: "watch",
		StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now(), Outcome: state.OutcomeSucceeded,
		DraftID: "o-r-1-abc-1",
		Publish: &state.Publication{Status: engine.PublicationDeferred, Reason: "scan_unverified"},
	}
	abandoned := deferred
	abandoned.ID = "0000000000006aaaaaaaa"
	abandoned.Publish = &state.Publication{Status: "skipped", Reason: engine.ReasonHeadChanged}
	seeded := newCLIServiceFixtureSeeded(t, nil, nil, func(h *enginetest.Harness) {
		seedAttemptEvents(t, h, deferred)
		seedAttemptEvents(t, h, abandoned)
	})
	_ = seeded
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{deferred.ID}) })
	if code != 0 {
		t.Fatalf("deferred detail exit=%d out=%q", code, out)
	}
	for _, want := range []string{"Publish status: deferred", "Publish reason: scan_unverified"} {
		if !strings.Contains(out, want) {
			t.Errorf("deferred detail missing %q in %q", want, out)
		}
	}
	out, _ = captureOutput(t, func() { code = runJobs([]string{abandoned.ID}) })
	if code != 0 {
		t.Fatalf("abandoned detail exit=%d out=%q", code, out)
	}
	for _, want := range []string{"Publish status: skipped", "Publish reason: head_changed"} {
		if !strings.Contains(out, want) {
			t.Errorf("abandoned detail missing %q in %q", want, out)
		}
	}
	out, _ = captureOutput(t, func() { code = runJobs([]string{deferred.ID, "--json"}) })
	var detail engine.AttemptView
	if err := json.Unmarshal([]byte(out), &detail); err != nil || detail.Publish == nil || detail.Publish.Reason != "scan_unverified" {
		t.Fatalf("deferred json lost the reason: %q err=%v", out, err)
	}
}

func TestJobsFormatsAttemptTimesInLocalZone(t *testing.T) {
	oldLoc := jobsLocation
	jobsLocation = time.FixedZone("MARGO-TEST+8", 8*60*60)
	t.Cleanup(func() { jobsLocation = oldLoc })

	attempt := engine.AttemptView{
		ID: "0000000000004aaaaaaaa", PR: "o/r#1", Head: "abc", Trigger: "watch",
		StartedAt:  time.Date(2026, 12, 8, 11, 44, 0, 0, time.UTC),
		FinishedAt: time.Date(2026, 12, 8, 11, 45, 0, 0, time.UTC),
		Outcome:    state.OutcomeSucceeded,
	}
	seedJobFixture(t, attempt)
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{attempt.ID}) })
	if code != 0 {
		t.Fatalf("detail exit=%d out=%q", code, out)
	}
	if !strings.Contains(out, "Started: 2026-12-08 19:44") || !strings.Contains(out, "Finished: 2026-12-08 19:45") {
		t.Fatalf("times were not converted to the fixed local zone: %q", out)
	}
	if strings.Contains(out, "Started: 2026-12-08 11:44") {
		t.Fatalf("UTC timestamp leaked into human output: %q", out)
	}
	listOut, _ := captureOutput(t, func() { code = runJobs(nil) })
	if code != 0 || !strings.Contains(listOut, "2026-12-08 19:44") || strings.Contains(listOut, "2026-12-08 11:44") {
		t.Fatalf("list exit=%d out=%q", code, listOut)
	}
}

func TestJobsShowsStageAndJSONContracts(t *testing.T) {
	attempt := engine.AttemptView{
		ID: "0000000000001aaaaaaaa", PR: "o/r#1", Head: "abc", Trigger: "manual",
		StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now(), Outcome: state.OutcomeFailed,
		Error: "worker failure", Stage: "directions 1/2", Model: "m", DraftID: "draft-1",
	}
	seedJobFixture(t, attempt)
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{attempt.ID}) })
	if code != 0 || !strings.Contains(out, "Stage: directions 1/2") || !strings.Contains(out, "worker failure") {
		t.Fatalf("detail exit=%d out=%q", code, out)
	}
	out, _ = captureOutput(t, func() { code = runJobs([]string{attempt.ID, "--json"}) })
	var detail engine.AttemptView
	if err := json.Unmarshal([]byte(out), &detail); err != nil || detail.ID != attempt.ID || detail.Outcome != state.OutcomeFailed || detail.Error != "worker failure" {
		t.Fatalf("detail json exit=%d out=%q err=%v", code, out, err)
	}
	for _, want := range []string{`"id"`, `"pr"`, `"started_at"`, `"finished_at"`, `"outcome"`, `"draft_id"`} {
		if !strings.Contains(out, want) {
			t.Errorf("detail json missing snake_case key %s: %q", want, out)
		}
	}
	for _, unwanted := range []string{`"ID"`, `"PR"`, `"StartedAt"`, `"FinishedAt"`, `"Outcome"`, `"DraftID"`} {
		if strings.Contains(out, unwanted) {
			t.Errorf("detail json contains Go key %s: %q", unwanted, out)
		}
	}
	out, _ = captureOutput(t, func() { code = runJobs([]string{"--json"}) })
	var list []engine.AttemptView
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 1 || list[0].ID != attempt.ID {
		t.Fatalf("list json exit=%d out=%q err=%v", code, out, err)
	}
	out, _ = captureOutput(t, func() { code = runJobs([]string{"missing", "--json"}) })
	var failure struct{ Error string }
	if err := json.Unmarshal([]byte(out), &failure); err != nil || code != 2 || !strings.Contains(failure.Error, "invalid attempt ID or request ID") {
		t.Fatalf("usage json exit=%d out=%q err=%v", code, out, err)
	}
	out, _ = captureOutput(t, func() { code = runJobs([]string{"wait", "missing", "--json"}) })
	failure.Error = ""
	if err := json.Unmarshal([]byte(out), &failure); err != nil || code != 2 || !strings.Contains(failure.Error, "invalid attempt ID or request ID") {
		t.Fatalf("wait usage json exit=%d out=%q err=%v", code, out, err)
	}
	for _, badRetry := range []string{"missing", receiptID} {
		out, _ = captureOutput(t, func() { code = runJobs([]string{"retry", badRetry, "--json"}) })
		failure.Error = ""
		if err := json.Unmarshal([]byte(out), &failure); err != nil || code != 2 || !strings.Contains(failure.Error, "invalid attempt ID") || strings.Contains(failure.Error, "request ID") {
			t.Fatalf("retry %q usage json exit=%d out=%q err=%v", badRetry, code, out, err)
		}
	}
}

func TestJobsWaitTimeoutNextStepAndOutcomeCodes(t *testing.T) {
	succeeded := engine.AttemptView{
		ID: "0000000000001aaaaaaaa", PR: "o/-r#1", Head: "abc", Trigger: "manual",
		StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now(), Outcome: state.OutcomeSucceeded,
		DraftID: "-r-1-abc-1",
	}
	failed := succeeded
	failed.ID = "0000000000002aaaaaaaa"
	failed.Outcome = state.OutcomeFailed
	failed.Error = "worker failure"
	refused := succeeded
	refused.ID = "0000000000003aaaaaaaa"
	refused.Outcome = state.OutcomeStopped
	seeded := newCLIServiceFixtureSeeded(t, nil, nil, func(h *enginetest.Harness) {
		seedAttemptEvents(t, h, succeeded)
		seedAttemptEvents(t, h, failed)
		seedAttemptEvents(t, h, refused)
	})
	_ = seeded
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{"wait", succeeded.ID, "--json"}) })
	var waitResult struct {
		engine.AttemptView
		NextStep string `json:"next_step"`
	}
	if err := json.Unmarshal([]byte(out), &waitResult); err != nil || code != 0 || waitResult.NextStep != "margo drafts -- -r-1-abc-1" {
		t.Fatalf("success wait exit=%d out=%q err=%v", code, out, err)
	}
	_, _ = captureOutput(t, func() { code = runJobs([]string{"wait", failed.ID}) })
	if code != 1 {
		t.Fatalf("failed wait exit=%d want 1", code)
	}
	_, _ = captureOutput(t, func() { code = runJobs([]string{"wait", refused.ID}) })
	if code != 3 {
		t.Fatalf("refused/stopped wait exit=%d want 3", code)
	}

	_, runningID, err := seeded.client.RequestReview(context.Background(), "o/r#2", state.ReviewParams{}, "test")
	if err != nil || runningID == "" {
		t.Fatalf("start running attempt: id=%q err=%v", runningID, err)
	}
	_, _ = captureOutput(t, func() { code = runJobs([]string{"wait", runningID, "--timeout", "20ms", "--json"}) })
	if code != 4 {
		t.Fatalf("timeout wait exit=%d want 4", code)
	}
}

func TestJobsWaitCancellationLeavesAttemptRunning(t *testing.T) {
	fixture := newCLIServiceFixture(t, nil, nil)
	_, runningID, err := fixture.client.RequestReview(context.Background(), "o/r#2", state.ReviewParams{}, "test")
	if err != nil || runningID == "" {
		t.Fatalf("start running attempt: id=%q err=%v", runningID, err)
	}
	running := engine.AttemptView{ID: runningID}
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(20*time.Millisecond, cancel)
	defer timer.Stop()
	var code int
	out, _ := captureOutput(t, func() {
		code = runJobsActionContext(ctx, "wait", []string{running.ID, "--timeout", "1s", "--json"})
	})
	if code != 3 || !json.Valid([]byte(out)) || !strings.Contains(out, "interrupted") {
		t.Fatalf("cancel wait exit=%d out=%q", code, out)
	}
	view, ok := fixture.harness.Engine.Attempt(running.ID)
	if !ok || view.Outcome != "" {
		t.Fatalf("wait changed the running attempt: %+v ok=%v", view, ok)
	}
}

func TestJobsRetryRefusesServiceWithoutLineLimitSupport(t *testing.T) {
	const id = "0000000000005aaaaaaaa"
	var posts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]bool{"workbench": true})
	})
	mux.HandleFunc("GET /api/attempts/"+id, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"attempt": engine.AttemptView{ID: id, PR: "o/r#1", Outcome: state.OutcomeFailed}})
	})
	mux.HandleFunc("POST /api/reviews", func(w http.ResponseWriter, _ *http.Request) { posts.Add(1) })
	server := httptest.NewServer(mux)
	defer server.Close()
	previous := ensureService
	t.Cleanup(func() { ensureService = previous })
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) {
		return api.NewClient(server.URL, "fake"), nil
	}
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{"retry", id, "--json"}) })
	if code != 3 || posts.Load() != 0 || !json.Valid([]byte(out)) || !strings.Contains(out, "max_lines") || !strings.Contains(out, "restart") {
		t.Fatalf("legacy retry: exit=%d writes=%d out=%s", code, posts.Load(), out)
	}
}

func TestJobsRetryDoesNotOverrideTooLarge(t *testing.T) {
	a := engine.AttemptView{ID: "0000000000005aaaaaaaa", PR: "o/r#3", Head: "abc", Trigger: policy.TriggerWatch, Outcome: state.OutcomeFailed, ErrorClass: policy.ErrClassTooLarge, Error: "too_large: 8000 lines, over the 5000 line limit"}
	f := seedJobFixture(t, a)
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{"retry", a.ID, "--fresh", "--json"}) })
	var result struct {
		Status string `json:"status"`
	}
	if code != 3 || json.Unmarshal([]byte(out), &result) != nil || result.Status != "too_large" {
		t.Fatalf("retry exit=%d out=%s", code, out)
	}
	if len(f.harness.Engine.Attempts("", 0)) != 1 || f.harness.Book.Request(state.NewPRKey("o", "r", 3)) != nil {
		t.Fatal("oversize retry submitted")
	}
}

func TestJobsRetryPreservesParamsAndRefusesRunningAttempt(t *testing.T) {
	origParams := state.ReviewParams{Model: "m", Effort: "high", Full: true, Intensity: "heavy"}
	finished := engine.AttemptView{
		ID: "0000000000005aaaaaaaa", RequestID: receiptID, PR: "o/r#3", Head: "abc", Trigger: "manual",
		StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now(), Outcome: state.OutcomeFailed,
		Params: &origParams,
	}
	fixture := seedJobFixture(t, finished)

	var code int
	out, stderr := captureOutput(t, func() { code = runJobs([]string{"retry", finished.ID, "--json"}) })
	if code != 0 {
		t.Fatalf("retry finished exit=%d out=%q stderr=%q", code, out, stderr)
	}
	var retried struct {
		PR        string `json:"pr"`
		RequestID string `json:"request_id"`
		AttemptID string `json:"attempt_id"`
	}
	if err := json.Unmarshal([]byte(out), &retried); err != nil || retried.PR != "o/r#3" || !state.ValidRequestID(retried.RequestID) || retried.RequestID == finished.RequestID || retried.AttemptID == "" {
		t.Fatalf("retry json = %q err=%v", out, err)
	}
	if r := fixture.harness.Book.Request(state.NewPRKey("o", "r", 3)); r == nil || r.Via != engine.ViaCLIRetry || r.ID != retried.RequestID || r.RetryAttemptID != finished.ID {
		t.Fatalf("retry not identified: %+v", r)
	}
	newAttempt, ok := fixture.harness.Engine.Attempt(retried.AttemptID)
	if !ok || newAttempt.RequestID != retried.RequestID || newAttempt.Params == nil || *newAttempt.Params != origParams {
		t.Fatalf("retried attempt params = %+v (ok=%v), want %+v", newAttempt.Params, ok, origParams)
	}

	out, _ = captureOutput(t, func() { code = runJobs([]string{"retry", retried.AttemptID, "--json"}) })
	var errOut struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	if code != 3 || json.Unmarshal([]byte(out), &errOut) != nil || !strings.Contains(errOut.Error, "still running") {
		t.Fatalf("retry running exit=%d out=%q", code, out)
	}
}

func TestJobsJSONReportsServiceStartErrorAsJSONWithServeLog(t *testing.T) {
	oldEnsure := ensureService
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) {
		return nil, errors.New("boom")
	}
	t.Cleanup(func() { ensureService = oldEnsure })

	for _, args := range [][]string{
		{"--json"},
		{"retry", "0000000000001aaaaaaaa", "--json"},
	} {
		var code int
		out, stderr := captureOutput(t, func() { code = runJobs(args) })
		var payload struct {
			Error string `json:"error"`
		}
		if code != 1 || stderr != "" || json.Unmarshal([]byte(out), &payload) != nil || !strings.Contains(payload.Error, "serve.log") {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, out, stderr)
		}
	}
}

func TestJobsRetryClearsFreshByDefaultAndHonorsFreshFlag(t *testing.T) {
	origParams := state.ReviewParams{Model: "m", Effort: "high", Full: true, Fresh: true, Intensity: "heavy"}
	finished := engine.AttemptView{
		ID: "0000000000006aaaaaaaa", PR: "o/r#4", Head: "def", Trigger: "manual",
		StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now(), Outcome: state.OutcomeFailed,
		Params: &origParams,
	}
	fixture := seedJobFixture(t, finished)

	var code int
	out, stderr := captureOutput(t, func() { code = runJobs([]string{"retry", finished.ID, "--json"}) })
	if code != 0 {
		t.Fatalf("retry exit=%d out=%q stderr=%q", code, out, stderr)
	}
	var retried struct {
		AttemptID string `json:"attempt_id"`
	}
	if err := json.Unmarshal([]byte(out), &retried); err != nil {
		t.Fatal(err)
	}
	started1 := fixture.harness.AwaitStarted()
	if started1.ID != retried.AttemptID {
		t.Fatalf("started %q, want %q", started1.ID, retried.AttemptID)
	}
	attDefault, ok := fixture.harness.Engine.Attempt(retried.AttemptID)
	if !ok || attDefault.Params == nil || attDefault.Params.Fresh {
		t.Fatalf("expected default jobs retry to clear Fresh=false so checkpoint resumes, got %+v", attDefault.Params)
	}
	fixture.harness.FinishAndWait(retried.AttemptID, engine.ExecResult{Err: errors.New("boom")})

	out2, stderr2 := captureOutput(t, func() { code = runJobs([]string{"retry", finished.ID, "--fresh", "--json"}) })
	if code != 0 {
		t.Fatalf("retry --fresh exit=%d out=%q stderr=%q", code, out2, stderr2)
	}
	var retriedFresh struct {
		AttemptID string `json:"attempt_id"`
	}
	if err := json.Unmarshal([]byte(out2), &retriedFresh); err != nil {
		t.Fatal(err)
	}
	started2 := fixture.harness.AwaitStarted()
	if started2.ID != retriedFresh.AttemptID {
		t.Fatalf("started %q, want %q", started2.ID, retriedFresh.AttemptID)
	}
	attFresh, ok := fixture.harness.Engine.Attempt(retriedFresh.AttemptID)
	if !ok || attFresh.Params == nil || !attFresh.Params.Fresh {
		t.Fatalf("expected jobs retry --fresh to set Fresh=true, got %+v", attFresh.Params)
	}
	fixture.harness.FinishAndWait(retriedFresh.AttemptID, engine.ExecResult{})
}
