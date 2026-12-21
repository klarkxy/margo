package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
	mu           sync.Mutex
	server       *httptest.Server
	attempt      engine.AttemptView
	attempts     map[string]engine.AttemptView
	view         engine.PRView
	attemptID    string
	params       state.ReviewParams
	onReview     func()
	onPull       func(w http.ResponseWriter) bool
	onAttempt    func(id string, w http.ResponseWriter) bool
	cancelled    atomic.Int32
	reviewCalls  atomic.Int32
	pullCalls    atomic.Int32
	attemptCalls atomic.Int32
	draftPreview string
}

func newPRStubService(t *testing.T) *prStubService {
	t.Helper()
	writeCLIConfig(t, `{"model":"m"}`)
	svc := &prStubService{
		draftPreview: "preview-body\n",
		view:         engine.PRView{Key: state.NewPRKey("o", "r", 7)},
		attempts:     map[string]engine.AttemptView{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/reviews", func(w http.ResponseWriter, r *http.Request) {
		svc.reviewCalls.Add(1)
		svc.mu.Lock()
		if err := json.NewDecoder(r.Body).Decode(&svc.params); err != nil {
			t.Errorf("decode review request: %v", err)
		}
		onReview := svc.onReview
		id := svc.attemptID
		svc.mu.Unlock()
		if onReview != nil {
			onReview()
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"pr": "o/r#7", "attempt_id": id})
	})
	mux.HandleFunc("POST /api/reviews/cancel", func(w http.ResponseWriter, r *http.Request) {
		svc.cancelled.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/pulls/o/r/7", func(w http.ResponseWriter, r *http.Request) {
		svc.pullCalls.Add(1)
		svc.mu.Lock()
		onPull := svc.onPull
		view := svc.view
		svc.mu.Unlock()
		if onPull != nil && onPull(w) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"pull": view})
	})
	mux.HandleFunc("GET /api/attempts/{id}", func(w http.ResponseWriter, r *http.Request) {
		svc.attemptCalls.Add(1)
		id := r.PathValue("id")
		svc.mu.Lock()
		onAttempt := svc.onAttempt
		attempt, ok := svc.attempts[id]
		if !ok {
			attempt = svc.attempt
		}
		svc.mu.Unlock()
		if onAttempt != nil && onAttempt(id, w) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"attempt": attempt})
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
	svc.onReview = func() {
		svc.mu.Lock()
		a := svc.attempt
		svc.view.Last = &a
		svc.mu.Unlock()
	}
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
	for svc.reviewCalls.Load() == 0 || svc.pullCalls.Load() < 2 {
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

func TestPRDoesNotHijackPreExistingFinishedAttempt(t *testing.T) {
	svc := newPRStubService(t)
	now := time.Now()
	prior := manualAttempt("0000000000001aaaaaaaa", state.OutcomeFailed, now.Add(-200*time.Millisecond))
	prior.Error = "prior failure"
	next := manualAttempt("0000000000002aaaaaaaa", state.OutcomeSucceeded, now)
	next.DraftID = "d1"
	svc.view.Last = &prior
	svc.attempts[prior.ID] = prior
	svc.attempts[next.ID] = next
	var polls atomic.Int32
	svc.onReview = func() {
		svc.mu.Lock()
		svc.view.Request = &state.Request{Via: "cli"}
		svc.mu.Unlock()
	}
	svc.onPull = func(w http.ResponseWriter) bool {
		if svc.reviewCalls.Load() == 0 {
			return false
		}
		if polls.Add(1) >= 3 {
			svc.mu.Lock()
			svc.view.Last = &next
			svc.view.Request = nil
			svc.mu.Unlock()
		}
		return false
	}
	var code int
	out, stderr := captureOutput(t, func() { code = runPR([]string{"o/r#7"}) })
	if code != 0 || !strings.Contains(out, "Draft saved: d1") {
		t.Fatalf("hijacked prior attempt or failed: exit=%d out=%q stderr=%q", code, out, stderr)
	}
}

func TestPRSupersededAttemptNoSpamAndStageDeduplicated(t *testing.T) {
	svc := newPRStubService(t)
	now := time.Now()
	superseded := manualAttempt("0000000000001aaaaaaaa", state.OutcomeSuperseded, now)
	running := manualAttempt("0000000000002aaaaaaaa", "", now.Add(time.Millisecond))
	running.Stage = "survey"
	done := manualAttempt("0000000000002aaaaaaaa", state.OutcomeSucceeded, now.Add(time.Millisecond))
	done.Stage = "survey"
	done.DraftID = "d1"

	svc.attemptID = superseded.ID
	svc.attempts[superseded.ID] = superseded
	svc.view.Request = &state.Request{Via: "cli"}
	svc.view.Last = &superseded

	var pollsAfterSupersede atomic.Int32
	var secondAttemptPolls atomic.Int32
	svc.onPull = func(w http.ResponseWriter) bool {
		if svc.attemptCalls.Load() > 0 && pollsAfterSupersede.Add(1) >= 4 {
			svc.mu.Lock()
			r := running
			svc.view.Running = &r
			svc.attempts[running.ID] = running
			svc.mu.Unlock()
		}
		return false
	}
	svc.onAttempt = func(id string, w http.ResponseWriter) bool {
		if id == running.ID && secondAttemptPolls.Add(1) >= 3 {
			svc.mu.Lock()
			svc.attempts[running.ID] = done
			svc.mu.Unlock()
		}
		return false
	}

	var code int
	out, stderr := captureOutput(t, func() { code = runPR([]string{"o/r#7"}) })
	if code != 0 || !strings.Contains(out, "Draft saved: d1") {
		t.Fatalf("exit=%d out=%q stderr=%q", code, out, stderr)
	}
	if got := strings.Count(stderr, "waiting for the next attempt"); got != 1 {
		t.Fatalf("superseded message printed %d times, want 1: %q", got, stderr)
	}
	if got := strings.Count(stderr, "survey"); got != 1 {
		t.Fatalf("stage 'survey' printed %d times, want 1: %q", got, stderr)
	}
}

func TestPRPollErrorsFailFastOnAuthOrNotFoundAndCapTransient(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		svc := newPRStubService(t)
		svc.attemptID = "0000000000001aaaaaaaa"
		svc.onAttempt = func(_ string, w http.ResponseWriter) bool {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "fatal"})
			return true
		}
		var code int
		_, _ = captureOutput(t, func() { code = runPR([]string{"o/r#7"}) })
		if code == 0 || svc.attemptCalls.Load() != 1 {
			t.Fatalf("status %d: exit=%d calls=%d, want non-zero exit after 1 call", status, code, svc.attemptCalls.Load())
		}
	}

	svc := newPRStubService(t)
	svc.attemptID = "0000000000001aaaaaaaa"
	svc.onAttempt = func(_ string, w http.ResponseWriter) bool {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "temporary"})
		return true
	}
	var code int
	_, _ = captureOutput(t, func() { code = runPR([]string{"o/r#7"}) })
	if code == 0 || svc.attemptCalls.Load() != maxPRPollErrors {
		t.Fatalf("transient 500: exit=%d calls=%d, want non-zero exit after %d calls", code, svc.attemptCalls.Load(), maxPRPollErrors)
	}
}

func TestPRFreshFlagForwardedToService(t *testing.T) {
	writeCLIConfig(t, `{"model":"m"}`)
	var gotFresh bool
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/reviews", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Fresh bool `json:"fresh"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotFresh = body.Fresh
		_ = json.NewEncoder(w).Encode(map[string]string{"pr": "o/r#7", "attempt_id": "0000000000009aaaaaaaa"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := api.NewClient(srv.URL, "token")
	old := ensureService
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) { return client, nil }
	defer func() { ensureService = old }()

	var code int
	_, _ = captureOutput(t, func() { code = runPR([]string{"o/r#7", "--fresh", "--queue"}) })
	if code != 0 || !gotFresh {
		t.Fatalf("exit=%d gotFresh=%v, want 0 / true", code, gotFresh)
	}
}
