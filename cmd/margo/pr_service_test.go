package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type prStubService struct {
	server       *httptest.Server
	attempt      engine.AttemptView
	view         engine.PRView
	attemptID    string
	cancelled    atomic.Int32
	reviewCalls  atomic.Int32
	draftPreview string
}

func newPRStubService(t *testing.T) *prStubService {
	t.Helper()
	writeCLIConfig(t, `{"model":"m"}`)
	svc := &prStubService{draftPreview: "preview-body\n", view: engine.PRView{Key: state.NewPRKey("o", "r", 7)}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/reviews", func(w http.ResponseWriter, r *http.Request) {
		svc.reviewCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{"pr": "o/r#7", "attempt_id": svc.attemptID})
	})
	mux.HandleFunc("POST /api/reviews/cancel", func(w http.ResponseWriter, r *http.Request) {
		svc.cancelled.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/pulls/o/r/7", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"pull": svc.view})
	})
	mux.HandleFunc("GET /api/attempts/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"attempt": svc.attempt})
	})
	mux.HandleFunc("GET /api/drafts/d1", func(w http.ResponseWriter, r *http.Request) {
		d := store.Draft{ID: "d1", Owner: "o", Repo: "r", Number: 7, HeadSHA: "head", Status: store.DraftOpen}
		_ = json.NewEncoder(w).Encode(map[string]any{"draft": d, "preview": svc.draftPreview})
	})
	svc.server = httptest.NewServer(mux)
	t.Cleanup(svc.server.Close)
	client := api.NewClient(svc.server.URL, "token")
	old := ensureService
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) { return client, nil }
	t.Cleanup(func() { ensureService = old })
	oldPoll := prPollInterval
	prPollInterval = time.Millisecond
	t.Cleanup(func() { prPollInterval = oldPoll })
	return svc
}

func manualAttempt(id string, outcome string, started time.Time) engine.AttemptView {
	a := engine.AttemptView{ID: id, PR: "o/r#7", Head: "head", Trigger: policy.TriggerManual, StartedAt: started, Outcome: outcome, Model: "m"}
	if outcome != "" {
		a.FinishedAt = started.Add(100 * time.Millisecond)
	}
	return a
}

func TestPRQueueJSONWithStubService(t *testing.T) {
	svc := newPRStubService(t)
	svc.attemptID = "0000000000001aaaaaaaa"
	var code int
	out, _ := captureOutput(t, func() { code = runPR([]string{"o/r#7", "--queue", "--json"}) })
	if code != 0 || !strings.Contains(out, `"pr": "o/r#7"`) || !strings.Contains(out, `"attempt_id": "0000000000001aaaaaaaa"`) {
		t.Fatalf("exit=%d out=%q", code, out)
	}
}

func TestPRFastAttemptFoundThroughLastAndPrintsPreview(t *testing.T) {
	svc := newPRStubService(t)
	started := time.Now().Add(-150 * time.Millisecond)
	svc.attempt = manualAttempt("0000000000001aaaaaaaa", state.OutcomeSucceeded, started)
	svc.attempt.DraftID = "d1"
	svc.view.Last = &svc.attempt
	var code int
	out, stderr := captureOutput(t, func() { code = runPR([]string{"o/r#7"}) })
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q out=%q", code, stderr, out)
	}
	if strings.Contains(stderr, "cleared before an attempt started") {
		t.Fatalf("fast attempt misreported as cleared: %q", stderr)
	}
	if !strings.Contains(out, "Draft saved: d1") || !strings.Contains(out, "preview-body") || !strings.Contains(out, "Post with: margo post d1") {
		t.Fatalf("success output missing preview/post hint: %q", out)
	}
}

func TestPRExitCodesForFailureAndRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		errorClass policy.ErrorClass
		want       int
	}{
		{"failed", "", 1},
		{"refused", policy.ErrClassRefused, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newPRStubService(t)
			svc.attempt = manualAttempt("0000000000001aaaaaaaa", state.OutcomeFailed, time.Now())
			svc.attempt.ErrorClass = tc.errorClass
			svc.attempt.Error = "failure"
			svc.attemptID = svc.attempt.ID
			var code int
			_, _ = captureOutput(t, func() { code = runPR([]string{"o/r#7"}) })
			if code != tc.want {
				t.Fatalf("exit=%d want %d", code, tc.want)
			}
		})
	}
}

func TestPRCancelCancelsReviewRequest(t *testing.T) {
	svc := newPRStubService(t)
	svc.view.Request = &state.Request{Via: "cli"}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runPRContext(ctx, []string{"o/r#7"}) }()
	for svc.reviewCalls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	code := <-done
	if code != 3 || svc.cancelled.Load() != 1 {
		t.Fatalf("exit=%d cancel calls=%d", code, svc.cancelled.Load())
	}
}

func TestPRInvalidRunOptionsDoNotRequestReview(t *testing.T) {
	svc := newPRStubService(t)
	for _, args := range [][]string{
		{"o/r#7", "--timeout", "bogus"},
		{"o/r#7", "--intensity", "bogus"},
		{"o/r#7", "--plan", "bogus"},
	} {
		var code int
		_, _ = captureOutput(t, func() { code = runPR(args) })
		if code == 0 || svc.reviewCalls.Load() != 0 {
			t.Fatalf("%v: exit=%d review calls=%d", args, code, svc.reviewCalls.Load())
		}
	}
}
