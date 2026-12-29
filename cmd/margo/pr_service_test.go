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

const receiptID = "0000000000001aaaaaaaaaaaaaaaa"

type prStubService struct {
	mu            sync.Mutex
	server        *httptest.Server
	attempt       engine.AttemptView
	requestID     string
	reused        bool
	progressCalls atomic.Int32
	progress      func(n int32) engine.ReviewProgress
	targeted      atomic.Int32
	conflict      bool
	view          engine.PRView
	attemptID     string
	params        state.ReviewParams
	onReview      func()
	onAttempt     func(id string, w http.ResponseWriter) bool
	cancelled     atomic.Int32
	reviewCalls   atomic.Int32
	pullCalls     atomic.Int32
	attemptCalls  atomic.Int32
	draftPreview  string
}

func newPRStubService(t *testing.T) *prStubService {
	t.Helper()
	writeCLIConfig(t, `{"model":"m"}`)
	svc := &prStubService{
		draftPreview: "preview-body\n",
		view:         engine.PRView{Key: state.NewPRKey("o", "r", 7)},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/reviews", func(w http.ResponseWriter, r *http.Request) {
		svc.reviewCalls.Add(1)
		svc.mu.Lock()
		if err := json.NewDecoder(r.Body).Decode(&svc.params); err != nil {
			t.Errorf("decode review request: %v", err)
		}
		onReview := svc.onReview
		id, request, reused := svc.attemptID, svc.requestID, svc.reused
		svc.mu.Unlock()
		if onReview != nil {
			onReview()
		}
		if request == "" {
			_ = json.NewEncoder(w).Encode(map[string]string{"pr": "o/r#7", "attempt_id": id})
			return
		}
		_ = json.NewEncoder(w).Encode(engine.ReviewReceipt{PR: state.NewPRKey("o", "r", 7), RequestID: request, AttemptID: id, Reused: reused, Account: "me"})
	})
	mux.HandleFunc("GET /api/reviews/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != receiptID || svc.progress == nil {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(svc.progress(svc.progressCalls.Add(1)))
	})
	mux.HandleFunc("POST /api/reviews/cancel-target", func(w http.ResponseWriter, r *http.Request) {
		svc.targeted.Add(1)
		var body struct {
			PR     string
			Target engine.ReviewTarget
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PR != "o/r#7" ||
			body.Target != (engine.ReviewTarget{RequestID: receiptID, Head: "head", Account: "me"}) {
			t.Errorf("wrong conditional cancellation %+v: %v", body, err)
		}
		if svc.conflict {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "changed"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/reviews/cancel", func(w http.ResponseWriter, r *http.Request) {
		svc.cancelled.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/pulls/o/r/7", func(w http.ResponseWriter, r *http.Request) {
		svc.pullCalls.Add(1)
		svc.mu.Lock()
		view := svc.view
		svc.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"pull": view})
	})
	mux.HandleFunc("GET /api/attempts/{id}", func(w http.ResponseWriter, r *http.Request) {
		svc.attemptCalls.Add(1)
		id := r.PathValue("id")
		svc.mu.Lock()
		onAttempt := svc.onAttempt
		attempt := svc.attempt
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

func TestQueuedCLISelectsWatchDelivery(t *testing.T) {
	for _, local := range []bool{false, true} {
		svc := newPRStubService(t)
		svc.attemptID = "0000000000001aaaaaaaa"
		args := []string{"o/r#7", "--queue", "--json"}
		if local {
			args = append(args, "--draft-only")
		}
		var code int
		captureOutput(t, func() { code = runPR(args) })
		svc.mu.Lock()
		got := svc.params.FollowAutoPost
		svc.mu.Unlock()
		if code != 0 || got == local {
			t.Fatalf("local=%v code=%d follow=%v", local, code, got)
		}
	}
}

func requestProgress(status string, attempt *engine.AttemptView) engine.ReviewProgress {
	p := engine.ReviewProgress{PR: state.NewPRKey("o", "r", 7), Account: "me", RequestID: receiptID, State: status}
	if attempt != nil {
		a := *attempt
		a.RequestID = receiptID
		p.Attempt = &a
	}
	return p
}

func TestPRFastAttemptFoundByReceiptAndPrintsPreview(t *testing.T) {
	svc := newPRStubService(t)
	started := time.Now().Add(-150 * time.Millisecond)
	svc.attempt = manualAttempt("0000000000001aaaaaaaa", state.OutcomeSucceeded, started)
	svc.attempt.DraftID = "d1"
	svc.requestID = receiptID
	svc.progress = func(int32) engine.ReviewProgress { return requestProgress("finished", &svc.attempt) }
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
	for _, mode := range []string{"queued", "reused", "replaced", "conflict", "lost", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			svc := newPRStubService(t)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			svc.requestID = receiptID
			svc.reused, svc.conflict = mode == "reused", mode == "conflict"
			svc.progress = func(n int32) engine.ReviewProgress {
				if n == 1 {
					cancel()
				}
				p := requestProgress("queued", nil)
				p.Target = &engine.ReviewTarget{RequestID: receiptID, Head: "head", Account: "me"}
				if mode == "replaced" {
					p.Target.RequestID = "0000000000002bbbbbbbbbbbbbbbb"
				}
				return p
			}
			switch mode {
			case "lost":
				svc.onReview = func() { cancel(); panic(http.ErrAbortHandler) }
			case "legacy":
				svc.requestID = ""
				svc.attemptID = "0000000000001aaaaaaaa"
				svc.onAttempt = func(string, http.ResponseWriter) bool { cancel(); return true }
			}
			var code int
			_, stderr := captureOutput(t, func() { code = runPRContext(ctx, []string{"o/r#7"}) })
			want := int32(0)
			if mode == "queued" || mode == "conflict" {
				want = 1
			}
			if code != 3 || svc.reviewCalls.Load() != 1 || svc.cancelled.Load() != 0 || svc.targeted.Load() != want ||
				strings.Contains(stderr, "Canceled review request.") != (mode == "queued") {
				t.Fatalf("code=%d reviews=%d blind=%d targeted=%d stderr=%s", code, svc.reviewCalls.Load(), svc.cancelled.Load(), svc.targeted.Load(), stderr)
			}
		})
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
	svc.requestID = receiptID
	svc.progress = func(n int32) engine.ReviewProgress {
		if n < 3 {
			return requestProgress("queued", nil)
		}
		return requestProgress("finished", &next)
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
	svc.requestID = receiptID
	svc.progress = func(n int32) engine.ReviewProgress {
		switch {
		case n < 4:
			return requestProgress("retry", &superseded)
		case n < 7:
			return requestProgress("running", &running)
		default:
			return requestProgress("finished", &done)
		}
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
