package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestQueuedReviewReceiptThroughService(t *testing.T) {
	f := newCLIServiceFixture(t, nil, func(c *store.Config) { c.Concurrency = 1 })
	h := f.harness
	queue := func(pr string) engine.ReviewReceipt {
		t.Helper()
		var code int
		out, stderr := captureOutput(t, func() { code = runPR([]string{pr, "--queue", "--json"}) })
		var r engine.ReviewReceipt
		if code != 0 || json.Unmarshal([]byte(out), &r) != nil || !state.ValidRequestID(r.RequestID) ||
			r.PR.String() != pr || !strings.Contains(out, "\"attempt_id\"") {
			t.Fatalf("queue %s: exit %d, %s %s", pr, code, out, stderr)
		}
		return r
	}
	first := queue("o/r#1")
	if a := h.AwaitStarted(); a.ID != first.AttemptID || a.RequestID != first.RequestID {
		t.Fatalf("running receipt %+v for %+v", first, a)
	}
	queued := queue("o/r#7")
	if queued.AttemptID != "" || queued.Reused || queued.RequestID == first.RequestID {
		t.Fatalf("queued %+v", queued)
	}
	if same := queue("o/r#7"); !same.Reused || same.RequestID != queued.RequestID || same.AttemptID != "" {
		t.Fatalf("duplicate submitted a new request: %+v", same)
	}
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{queued.RequestID, "--json"}) })
	var p engine.ReviewProgress
	if code != 0 || json.Unmarshal([]byte(out), &p) != nil || p.State != "queued" || p.RequestedAt.IsZero() || p.RequestID != queued.RequestID || p.Attempt != nil {
		t.Fatalf("jobs status %d %s", code, out)
	}
	out, _ = captureOutput(t, func() { code = runJobs([]string{"wait", queued.RequestID, "--timeout", "30ms", "--json"}) })
	if code != 4 || !strings.Contains(out, "timeout") {
		t.Fatalf("wait %d %s", code, out)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stop := time.AfterFunc(30*time.Millisecond, cancel)
	defer stop.Stop()
	defer cancel()
	out, _ = captureOutput(t, func() { code = runJobsActionContext(ctx, "wait", []string{queued.RequestID, "--json"}) })
	if code != 3 || !strings.Contains(out, "interrupted") {
		t.Fatalf("interrupt %d %s", code, out)
	}
	h.FinishAndWait(first.AttemptID, engine.ExecResult{})
	a := h.AwaitStarted()
	if same := queue("o/r#7"); !same.Reused || same.RequestID != queued.RequestID || same.AttemptID != a.ID || a.RequestID != queued.RequestID {
		t.Fatalf("running duplicate %+v for %+v", same, a)
	}
	// The explicit retry queues behind the running second PR. Repeating
	// the same retry must return that receipt, not replace the pending job.
	var retryID string
	for _, reused := range []bool{false, true} {
		out, stderr := captureOutput(t, func() { code = runJobs([]string{"retry", first.AttemptID, "--json"}) })
		var r engine.ReviewReceipt
		if code != 0 || json.Unmarshal([]byte(out), &r) != nil || !state.ValidRequestID(r.RequestID) || r.AttemptID != "" ||
			r.RequestID == first.RequestID || r.PR != first.PR || r.Reused != reused || reused && retryID != r.RequestID {
			t.Fatalf("queued retry %d %s %s", code, out, stderr)
		}
		retryID = r.RequestID
	}
	h.FinishAndWait(a.ID, engine.ExecResult{Draft: &store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "abc", Title: "review"}})
	retry := h.AwaitStarted()
	if retry.RequestID != retryID || retry.PR != first.PR {
		t.Fatalf("retry %+v", retry)
	}
	h.FinishAndWait(retry.ID, engine.ExecResult{})
	out, stderr := captureOutput(t, func() { code = runJobs([]string{"wait", queued.RequestID, "--timeout", "2s", "--json"}) })
	var result engine.AttemptView
	if code != 0 || json.Unmarshal([]byte(out), &result) != nil || result.ID != a.ID || result.RequestID != queued.RequestID ||
		result.DraftID == "" || !strings.Contains(out, "margo drafts ") {
		t.Fatalf("finished %d %s %s", code, out, stderr)
	}
}

func TestPRRefusesUnrelatedSuccess(t *testing.T) {
	for _, mode := range []string{"no_id", "legacy_attempt", "legacy_pr", "new_request", "other_pr", "other_account", "watch", "not_finished", "wrong_draft"} {
		t.Run(mode, func(t *testing.T) {
			svc := newPRStubService(t)
			a := manualAttempt("0000000000001aaaaaaaa", state.OutcomeSucceeded, time.Now())
			a.DraftID = "d1"
			svc.view.Last = &a
			svc.requestID = receiptID
			p := requestProgress("finished", &a)
			switch mode {
			case "no_id":
				svc.requestID = ""
			case "legacy_attempt":
				svc.requestID = ""
				svc.attemptID = "0000000000002aaaaaaaa"
				svc.attempt = a
			case "legacy_pr":
				svc.requestID = ""
				svc.attemptID = a.ID
				svc.attempt = a
				svc.attempt.PR = "o/r#8"
			case "new_request":
				p.Attempt.RequestID = "0000000000002bbbbbbbbbbbbbbbb"
			case "other_pr":
				p.PR.Number = 8
				p.Attempt.PR = p.PR.String()
			case "other_account":
				p.Account = "other"
			case "watch":
				p.Attempt.Trigger = "watch"
			case "not_finished":
				p.Attempt.FinishedAt = time.Time{}
			case "wrong_draft":
				p.Attempt.Head = "different"
			}
			svc.progress = func(int32) engine.ReviewProgress { return p }
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var code int
			out, stderr := captureOutput(t, func() { code = runPRContext(ctx, []string{"o/r#7", "--json"}) })
			if code != 3 || out != "" || svc.reviewCalls.Load() != 1 || svc.pullCalls.Load() != 0 || svc.cancelled.Load() != 0 || svc.targeted.Load() != 0 {
				t.Fatalf("exit %d, %s %s, pulls=%d", code, out, stderr, svc.pullCalls.Load())
			}
		})
	}
}

func TestJobsRetryOldServiceDoesNotResubmit(t *testing.T) {
	svc := newPRStubService(t)
	svc.attempt = manualAttempt("0000000000001aaaaaaaa", state.OutcomeFailed, time.Now())
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{"retry", svc.attempt.ID, "--json"}) })
	if code == 0 || !json.Valid([]byte(out)) || !strings.Contains(out, "upgrade margo serve") || svc.reviewCalls.Load() != 0 || svc.attemptCalls.Load() != 1 {
		t.Fatalf("unsafe retry fallback: %d %s", code, out)
	}
}
