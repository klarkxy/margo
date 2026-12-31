package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

const (
	oldReviewID = "0000000000001aaaaaaaa"
	newReviewID = "0000000000002bbbbbbbb"
	requestPath = "/api/reviews/requests/" + receiptID
)

func transferProgress(status string) engine.ReviewProgress {
	a := manualAttempt(oldReviewID, state.OutcomeInterrupted, time.Now().Add(-time.Minute))
	a.ErrorClass = "handoff"
	return requestProgress(status, &a)
}

func completedProgress() engine.ReviewProgress {
	a := manualAttempt(newReviewID, state.OutcomeSucceeded, time.Now().Add(-time.Second))
	a.DraftID = "d1"
	return requestProgress("finished", &a)
}

// The initial connection is supplied exactly once. Every replacement must
// come from the isolated state directory using a fresh per-service token.
type receiptServices struct {
	readiness                                        string
	dir                                              string
	starts, submitted, cancels, blind, reads, drafts atomic.Int32
	reused                                           bool
}

func receiptSetup(t *testing.T) *receiptServices {
	t.Helper()
	store.IsolateUserDirsForTest(t)
	writeCLIConfig(t, `{"model":"m"}`)
	dir, err := store.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	original, poll := ensureService, prPollInterval
	prPollInterval = 2 * time.Millisecond
	t.Cleanup(func() { ensureService, prPollInterval = original, poll })
	return &receiptServices{dir: dir}
}

func (s *receiptServices) server(t *testing.T, original bool, progress func(http.ResponseWriter, *http.Request)) *httptest.Server {
	t.Helper()
	token := "new-test-token"
	if original {
		token = "old-test-token"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("stale service authorization")
			w.WriteHeader(401)
			return
		}
		enc := json.NewEncoder(w)
		switch r.Method + " " + r.URL.Path {
		case "GET /api/status":
			ready := api.DaemonReady
			if !original && s.readiness != "" {
				ready = s.readiness
			}
			_ = enc.Encode(api.Status{Readiness: ready})
		case "POST /api/reviews":
			if !original {
				t.Error("resubmitted a review after restart")
			}
			s.submitted.Add(1)
			_ = enc.Encode(engine.ReviewReceipt{PR: state.NewPRKey("o", "r", 7), RequestID: receiptID, Account: "me", Reused: s.reused})
		case "GET " + requestPath:
			s.reads.Add(1)
			progress(w, r)
		case "GET /api/attempts/" + oldReviewID:
			_ = enc.Encode(map[string]any{"attempt": transferProgress("finished").Attempt})
		case "GET /api/drafts/d1":
			if original {
				restarting(w, r)
				return
			}
			s.drafts.Add(1)
			_ = enc.Encode(map[string]any{"draft": store.Draft{ID: "d1", Owner: "o", Repo: "r", Number: 7, HeadSHA: "head", Status: store.DraftOpen}, "preview": "complete review"})
		case "POST /api/reviews/cancel-target":
			var body struct {
				PR     string
				Target engine.ReviewTarget
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || original || body.PR != "o/r#7" || body.Target != (engine.ReviewTarget{Account: "me", RequestID: receiptID, AttemptID: newReviewID, Head: "head"}) {
				t.Errorf("wrong cancel target %+v %v", body, err)
			}
			s.cancels.Add(1)
			_ = enc.Encode(map[string]bool{"ok": true})
		default:
			s.blind.Add(1)
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	if original {
		ensureService = func(context.Context, string, time.Duration) (*api.Client, error) {
			if s.starts.Add(1) > 1 {
				t.Error("reconnection tried to start a daemon")
				return nil, api.ErrNotRunning
			}
			return api.NewClient(srv.URL, token), nil
		}
	} else {
		data, _ := json.Marshal(map[string]any{"addr": strings.TrimPrefix(srv.URL, "http://"), "token": token, "pid": 42})
		if err := os.WriteFile(filepath.Join(s.dir, "serve.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return srv
}

func restarting(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(503)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": api.DaemonRestarting, "error": "service is restarting"})
}

func stopping(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": api.DaemonStopping, "error": "service is stopping"})
}

func TestReceiptWaitFollowsReplacement(t *testing.T) {
	for _, mode := range []string{"restart", "disconnect", "handoff", "retry", "draining", "lost-draft"} {
		t.Run(mode, func(t *testing.T) {
			s := receiptSetup(t)
			var n atomic.Int32
			s.server(t, true, func(w http.ResponseWriter, r *http.Request) {
				enc := json.NewEncoder(w)
				if n.Add(1) == 1 {
					_ = enc.Encode(requestProgress("queued", nil))
					return
				}
				switch mode {
				case "restart":
					restarting(w, r)
				case "disconnect":
					panic(http.ErrAbortHandler)
				case "handoff":
					_ = enc.Encode(transferProgress("finished"))
				case "retry":
					_ = enc.Encode(transferProgress("retry"))
				case "draining":
					w.WriteHeader(500)
					_ = enc.Encode(map[string]string{"error": engine.ErrStopped.Error()})
				case "lost-draft":
					_ = enc.Encode(completedProgress())
				}
			})
			var reads atomic.Int32
			s.server(t, false, func(w http.ResponseWriter, r *http.Request) {
				if mode != "lost-draft" {
					switch reads.Add(1) {
					case 1:
						restarting(w, r)
						return
					case 2:
						_ = json.NewEncoder(w).Encode(transferProgress("retry"))
						return
					case 3:
						a := manualAttempt(newReviewID, "", time.Now())
						_ = json.NewEncoder(w).Encode(requestProgress("running", &a))
						return
					}
				}
				_ = json.NewEncoder(w).Encode(completedProgress())
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var code int
			out, stderr := captureOutput(t, func() { code = runPRContext(ctx, []string{"o/r#7", "--json"}) })
			if code != 0 || !json.Valid([]byte(out)) || !strings.Contains(out, newReviewID) || !strings.Contains(out, receiptID) || s.submitted.Load() != 1 || s.drafts.Load() != 1 || s.cancels.Load()+s.blind.Load() != 0 {
				t.Fatalf("exit %d submitted=%d drafts=%d stdout=%s stderr=%s", code, s.submitted.Load(), s.drafts.Load(), out, stderr)
			}
		})
	}
}

func TestReceiptJobsWaitAndHistory(t *testing.T) {
	for _, mode := range []string{"receipt", "history", "mismatch", "missing-account", "wrong-request", "wrong-pr", "old-success", "not-found", "conflict", "timeout", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			s := receiptSetup(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.server(t, true, func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(transferProgress("finished"))
			})
			var reads atomic.Int32
			s.server(t, false, func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				p := completedProgress()
				switch mode {
				case "mismatch":
					p.Account = "bob"
				case "missing-account":
					p.Account = ""
				case "wrong-request":
					p.Attempt.RequestID = "0000000000002bbbbbbbbbbbbbbbb"
				case "wrong-pr":
					p.PR.Number = 99
					p.Attempt.PR = p.PR.String()
				case "old-success":
					p.Attempt.ID = oldReviewID
				case "not-found":
					http.NotFound(w, r)
					return
				case "conflict":
					w.WriteHeader(409)
					return
				case "timeout":
					restarting(w, r)
					return
				case "interrupted":
					cancel()
					restarting(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(p)
			})
			id, limit, want := receiptID, "2s", 3
			switch mode {
			case "receipt":
				want = 0
			case "history":
				id = oldReviewID
			case "not-found":
				want = 1
			case "timeout":
				limit = "100ms"
				want = 4
			}
			var code int
			out, stderr := captureOutput(t, func() { code = runJobsActionContext(ctx, "wait", []string{id, "--json", "--timeout", limit}) })
			if code != want || !json.Valid([]byte(out)) || s.cancels.Load()+s.submitted.Load()+s.blind.Load()+s.drafts.Load() != 0 {
				t.Fatalf("exit %d expected %d: %s %s", code, want, out, stderr)
			}
			if mode == "history" {
				if reads.Load() != 0 || s.reads.Load() != 0 || !strings.Contains(out, oldReviewID) || !strings.Contains(out, "handoff") {
					t.Fatalf("explicit ID followed successor: %s", out)
				}
			} else if mode == "receipt" {
				if !strings.Contains(out, newReviewID) || !strings.Contains(out, receiptID) {
					t.Fatal(out)
				}
			} else if strings.Contains(out, "succeeded") || strings.Contains(out, "next_step") || reads.Load() == 0 {
				t.Fatalf("accepted unrelated or stale progress: %s", out)
			}
		})
	}
}

func TestReceiptInterruptAfterReconnect(t *testing.T) {
	for _, mode := range []string{"owned", "reused", "replaced", "offline"} {
		t.Run(mode, func(t *testing.T) {
			s := receiptSetup(t)
			s.reused = mode == "reused"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.server(t, true, restarting)
			var n atomic.Int32
			s.server(t, false, func(w http.ResponseWriter, r *http.Request) {
				count := n.Add(1)
				if mode == "offline" {
					cancel()
					restarting(w, r)
					return
				}
				a := manualAttempt(newReviewID, "", time.Now())
				p := requestProgress("running", &a)
				p.Target = &engine.ReviewTarget{Head: "head", AttemptID: a.ID, RequestID: receiptID, Account: "me"}
				if count == 2 {
					cancel()
				}
				if mode == "replaced" && count > 2 {
					p.RequestID = "0000000000002bbbbbbbbbbbbbbbb"
				}
				_ = json.NewEncoder(w).Encode(p)
			})
			var code int
			out, stderr := captureOutput(t, func() { code = runPRContext(ctx, []string{"o/r#7", "--json"}) })
			want := int32(0)
			if mode == "owned" {
				want = 1
			}
			if code != 3 || out != "" || s.submitted.Load() != 1 || s.cancels.Load() != want || s.blind.Load() != 0 || strings.Contains(stderr, "Canceled review request.") != (want == 1) {
				t.Fatalf("exit=%d canceled=%d output=%s %s", code, s.cancels.Load(), out, stderr)
			}
		})
	}
}

func TestReceiptReconnectAcceptsRetryOnlyWhenUntargetedIdentityMatches(t *testing.T) {
	for _, mode := range []string{"matching", "wrong-request", "wrong-account"} {
		t.Run(mode, func(t *testing.T) {
			s := receiptSetup(t)
			var calls atomic.Int32
			s.server(t, false, func(w http.ResponseWriter, r *http.Request) {
				p := transferProgress("retry")
				p.Target = nil
				if mode == "wrong-request" {
					p.RequestID = "0000000000002bbbbbbbbbbbbbbbb"
				}
				if mode == "wrong-account" {
					p.Account = "other"
				}
				calls.Add(1)
				_ = json.NewEncoder(w).Encode(p)
			})
			w := reviewWait{receipt: engine.ReviewReceipt{PR: state.NewPRKey("o", "r", 7), RequestID: receiptID, Account: "me"}}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := w.reconnect(ctx)
			if mode == "matching" {
				if err != nil || w.client == nil || calls.Load() != 1 {
					t.Fatalf("valid retry was not adopted: %v", err)
				}
				return
			}
			if !errors.Is(err, engine.ErrRequestGone) || w.client != nil || calls.Load() != 1 {
				t.Fatalf("mismatched receipt not rejected immediately: %v calls=%d", err, calls.Load())
			}
		})
	}
}

func TestReceiptReconnectServeFileGap(t *testing.T) {
	s := receiptSetup(t)
	var n atomic.Int32
	s.server(t, false, func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		switch n.Add(1) {
		case 1:
			w.WriteHeader(503)
			_ = enc.Encode(map[string]string{"code": "identity_pending"})
		case 2:
			p := transferProgress("retry")
			// The replacement has the matching request but cannot cancel it yet.
			p.Target = nil
			_ = enc.Encode(p)
		default:
			_ = enc.Encode(completedProgress())
		}
	})
	// Publish an incomplete file, then the replacement's address and token
	// after the original HTTP listener has actually disappeared.
	path := filepath.Join(s.dir, "serve.json")
	next, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	old := s.server(t, true, restarting)
	old.Close()
	w := reviewWait{client: api.NewClient(old.URL, "old-test-token"), receipt: engine.ReviewReceipt{PR: state.NewPRKey("o", "r", 7), RequestID: receiptID, Account: "me"}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	written := make(chan error, 1)
	timer := time.AfterFunc(25*time.Millisecond, func() { written <- os.WriteFile(path, next, 0600) })
	defer timer.Stop()
	p, err := w.reconnect(ctx)
	if writeErr := <-written; writeErr != nil {
		t.Fatal(writeErr)
	}
	if err != nil || p.State != "retry" || w.client == nil || n.Load() != 2 {
		t.Fatalf("did not resume waiting on confirmed queue: %+v %v", p, err)
	}
	a, err := w.wait(ctx, func(string) {})
	if err != nil || a.ID != newReviewID || s.starts.Load()+s.submitted.Load()+s.cancels.Load()+s.blind.Load() != 0 {
		t.Fatalf("resumed %+v %v", a, err)
	}
}

func TestReceiptReconnectBound(t *testing.T) {
	for _, mode := range []string{"no-service", "old-handoff", "restarting", "identity", "starting", "stopping", "stopping-read", "recovery-failed", "unauthorized", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			s := receiptSetup(t)
			old := reviewReconnectTimeout
			reviewReconnectTimeout = 120 * time.Millisecond
			t.Cleanup(func() { reviewReconnectTimeout = old })
			s.server(t, true, restarting)
			if mode != "no-service" {
				if mode == "starting" {
					s.readiness = api.DaemonStarting
				}
				if mode == "stopping" {
					s.readiness = api.DaemonStopping
				}
				if mode == "recovery-failed" {
					s.readiness = api.DaemonRecoveryFailed
				}
				s.server(t, false, func(w http.ResponseWriter, r *http.Request) {
					switch mode {
					case "old-handoff":
						_ = json.NewEncoder(w).Encode(transferProgress("finished"))
					case "restarting":
						restarting(w, r)
					case "stopping-read":
						stopping(w, r)
					case "identity":
						w.WriteHeader(503)
						_ = json.NewEncoder(w).Encode(map[string]string{"code": "identity_pending"})
					case "unauthorized":
						w.WriteHeader(401)
					case "legacy":
						http.NotFound(w, r)
					default:
						t.Error("read partial journal during non-ready service state")
					}
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var code int
			out, stderr := captureOutput(t, func() { code = runPRContext(ctx, []string{"o/r#7", "--json"}) })
			if code != 1 || ctx.Err() != nil || out != "" || s.submitted.Load() != 1 || s.cancels.Load()+s.blind.Load()+s.drafts.Load() != 0 || strings.Contains(stderr, "new-test-token") {
				t.Fatalf("exit %d out=%q stderr=%q", code, out, stderr)
			}
			switch mode {
			case "unauthorized", "legacy", "stopping-read":
				if s.reads.Load() != 2 {
					t.Fatalf("retried fatal response %d times", s.reads.Load()-1)
				}
				if mode == "stopping-read" && !strings.Contains(stderr, "service is stopping") {
					t.Fatalf("missing stopping error: %s", stderr)
				}
			case "stopping":
				if s.reads.Load() != 1 || !strings.Contains(stderr, api.DaemonStopping) {
					t.Fatalf("stopping state reads=%d stderr=%q", s.reads.Load(), stderr)
				}
			case "recovery-failed":
				if !strings.Contains(stderr, "recovery_failed") {
					t.Fatalf("missing refusal: %s", stderr)
				}
			default:
				if !strings.Contains(stderr, "jobs wait "+receiptID) {
					t.Fatalf("lost tracking hint: %s", stderr)
				}
			}
		})
	}
}

func TestReceiptWaitStopsOnDaemonStopping(t *testing.T) {
	t.Run("pr-wait", func(t *testing.T) {
		s := receiptSetup(t)
		var n atomic.Int32
		s.server(t, true, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(requestProgress("queued", nil))
				return
			}
			stopping(w, r)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		var code int
		out, stderr := captureOutput(t, func() { code = runPRContext(ctx, []string{"o/r#7", "--json"}) })
		if code != 1 || ctx.Err() != nil || out != "" || s.reads.Load() != 2 || !strings.Contains(stderr, "service is stopping") || s.cancels.Load()+s.blind.Load() != 0 {
			t.Fatalf("pr-wait stopping: exit=%d reads=%d out=%q stderr=%q", code, s.reads.Load(), out, stderr)
		}
	})

	t.Run("jobs-wait", func(t *testing.T) {
		s := receiptSetup(t)
		s.server(t, true, stopping)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		var code int
		out, stderr := captureOutput(t, func() {
			code = runJobsActionContext(ctx, "wait", []string{receiptID, "--json", "--timeout", "2s"})
		})
		if code != 1 || ctx.Err() != nil || !json.Valid([]byte(out)) || s.reads.Load() != 1 || !strings.Contains(out, "service is stopping") || s.cancels.Load()+s.blind.Load() != 0 {
			t.Fatalf("jobs-wait stopping: exit=%d reads=%d out=%q stderr=%q", code, s.reads.Load(), out, stderr)
		}
	})

	t.Run("draft-fetch", func(t *testing.T) {
		receiptSetup(t)
		var drafts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/drafts/d1" {
				drafts.Add(1)
				stopping(w, r)
				return
			}
			t.Errorf("unexpected request during stopping draft fetch: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)
		w := reviewWait{
			client:  api.NewClient(srv.URL, "old-test-token"),
			receipt: engine.ReviewReceipt{PR: state.NewPRKey("o", "r", 7), RequestID: receiptID, AttemptID: newReviewID, Account: "me"},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, _, err := w.Draft(ctx, "d1")
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable || apiErr.Code != api.DaemonStopping || drafts.Load() != 1 {
			t.Fatalf("draft stopping: drafts=%d err=%v", drafts.Load(), err)
		}
	})
}

func TestReceiptReopenInterruptedManual(t *testing.T) {
	f := newCLIServiceFixtureSeeded(t, nil, nil, func(h *enginetest.Harness) {
		h.Watcher.Results = []watch.Result{{Me: "me"}}
		key := state.NewPRKey("o", "r", 7)
		now := h.Clock.Now()
		if err := h.Book.SetRequest(key, state.Request{ID: receiptID, Via: "cli", RequestedAt: now.Add(-time.Minute), Account: "me"}); err != nil {
			t.Fatal(err)
		}
		a := *transferProgress("retry").Attempt
		a.StartedAt, a.FinishedAt = now.Add(-time.Minute), now.Add(-time.Second)
		seedAttemptEvents(t, h, a)
	})
	f.harness.ReleasePoll()
	next := f.harness.AwaitStarted()
	if next.RequestID != receiptID || next.ID == oldReviewID || next.PR.String() != "o/r#7" {
		t.Fatalf("wrong restarted attempt %+v", next)
	}
	p, err := f.client.ReviewRequest(t.Context(), receiptID)
	if err != nil || p.State != "running" || p.Target == nil || p.Target.AttemptID != next.ID || p.Target.Account != "me" {
		t.Fatalf("lost exact cancel target %+v %v", p, err)
	}
	f.harness.FinishAndWait(next.ID, engine.ExecResult{Draft: &store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "head"}})
	// Start on a draining endpoint. Re-discover the fixture that replayed
	// the real journal and kept the pending request, without a second POST.
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != requestPath {
			t.Errorf("wrote to predecessor: %s %s", r.Method, r.URL.Path)
		}
		restarting(w, r)
	}))
	defer old.Close()
	var starts atomic.Int32
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) {
		starts.Add(1)
		return api.NewClient(old.URL, "synthetic"), nil
	}
	var code int
	out, stderr := captureOutput(t, func() { code = runJobs([]string{"wait", receiptID, "--timeout", "3s", "--json"}) })
	var got engine.AttemptView
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got.RequestID != receiptID || got.ID != next.ID || got.Outcome != state.OutcomeSucceeded || starts.Load() != 1 {
		t.Fatalf("exit %d: %s %s", code, out, stderr)
	}
	if a, err := f.client.Attempt(t.Context(), oldReviewID); err != nil || a.Outcome != state.OutcomeInterrupted || a.ErrorClass != "handoff" {
		t.Fatalf("rewrote earlier attempt %+v %v", a, err)
	}
}

func TestReceiptStartupIdentity(t *testing.T) {
	f := newCLIServiceFixtureSeeded(t, nil, nil, func(h *enginetest.Harness) {
		h.Watcher.Results = []watch.Result{{Me: "me"}}
		a := completedProgress().Attempt
		seedAttemptEvents(t, h, *a)
	})
	_, err := f.client.ReviewRequest(t.Context(), receiptID)
	var response *api.Error
	if !errors.As(err, &response) || response.Status != 503 || response.Code != "identity_pending" {
		t.Fatalf("startup mistaken for replacement: %v", err)
	}
	f.harness.ReleasePoll()
	p, err := f.client.ReviewRequest(t.Context(), receiptID)
	if err != nil || p.Account != "me" || p.Attempt == nil || p.Attempt.ID != newReviewID {
		t.Fatalf("after discovery: %+v %v", p, err)
	}
}
