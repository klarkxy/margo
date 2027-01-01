package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestHandoffRejectsLegacySchemaOrUnhealthyOwner(t *testing.T) {
	ready := Status{HandoffID: "expected", APIVersion: APIVersion, FormatVersion: state.FormatVersion, Readiness: DaemonReady}
	for name, change := range map[string]func(*Status){
		"legacy":   func(s *Status) { s.HandoffID = "" },
		"api":      func(s *Status) { s.APIVersion++ },
		"state":    func(s *Status) { s.FormatVersion++ },
		"starting": func(s *Status) { s.Readiness = DaemonStarting },
		"recovery": func(s *Status) { s.Readiness = DaemonRecoveryFailed },
	} {
		t.Run(name, func(t *testing.T) {
			s := ready
			change(&s)
			if _, err := HandoffTarget(s); err == nil {
				t.Fatal("unsafe target accepted")
			}
		})
	}
	if id, err := HandoffTarget(ready); err != nil || id != ready.HandoffID {
		t.Fatalf("target %q %v", id, err)
	}
}

func TestHandoffSerializesMutationAndPinsInstance(t *testing.T) {
	var calls, writes atomic.Int32
	f := newAPIFixture(t)
	var reloads atomic.Int32
	load := f.backend.Config
	f.backend.Config = func() (store.Config, error) {
		reloads.Add(1)
		return load()
	}
	f.backend.BeginHandoff = func(_ context.Context, req HandoffRequest) error {
		if req.Revision != "rev" {
			return errors.New("revision mismatch")
		}
		if calls.Add(1) == 1 {
			return engine.ErrHandoffBusy
		}
		return nil
	}
	h := NewServer(f.backend)
	started := make(chan struct{})
	release := make(chan struct{})
	h.mux.HandleFunc("POST /api/example-write", func(w http.ResponseWriter, r *http.Request) {
		if writes.Add(1) == 1 {
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}
		writeJSON(w, 200, struct{}{})
	})
	addr, stop, err := ListenIn(t.Context(), h, "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	c := NewClient("http://"+addr, h.token)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if h.handoff.id == "" || strings.Contains(h.token, h.handoff.id) {
		t.Fatal("invalid public instance identifier")
	}
	if s, err := c.Status(ctx); err != nil || s.HandoffID != h.handoff.id || !s.TargetedActions {
		t.Fatalf("status lost handoff or targeted actions: id=%q targeted=%t err=%v", s.HandoffID, s.TargetedActions, err)
	}
	requireStatus := func(err error, want int) {
		t.Helper()
		var e *Error
		if !errors.As(err, &e) || e.Status != want {
			t.Fatalf("got %v, want HTTP %d", err, want)
		}
	}
	claim := HandoffRequest{ID: h.handoff.id, Revision: "rev"}
	requireStatus(NewClient("http://"+addr, "").RequestHandoff(ctx, claim), 401)
	requireStatus(NewClient("http://"+addr, "").do(ctx, http.MethodPost, stopPath, claim, nil), 401)
	requireStatus(c.do(ctx, http.MethodPost, stopPath, HandoffRequest{ID: "old"}, nil), 409)
	requireStatus(c.RequestHandoff(ctx, HandoffRequest{ID: "old", Revision: "rev"}), 409)
	done := make(chan error, 1)
	go func() { done <- c.do(ctx, http.MethodPost, "/api/example-write", nil, nil) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	requireStatus(c.do(ctx, http.MethodPost, handoffPath, claim, nil), 409)
	requireStatus(c.do(ctx, http.MethodPost, stopPath, claim, nil), 409)
	if calls.Load() != 0 {
		t.Fatal("handoff began during a write")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := c.RequestHandoff(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if err := c.RequestHandoff(ctx, claim); err != nil {
		t.Fatal(err)
	}
	requireStatus(c.do(ctx, http.MethodPost, "/api/example-write", nil, nil), 503)
	requireStatus(c.do(ctx, http.MethodPost, stopPath, claim, nil), 409)
	before := reloads.Load()
	s, err := c.Status(ctx)
	if err != nil || s.Readiness != DaemonRestarting || reloads.Load() != before {
		t.Fatalf("old status triggered configuration loading during handoff: %s, %v", s.Readiness, err)
	}
	requireStatus(c.do(ctx, http.MethodGet, "/api/config", nil, nil), 503)
	if calls.Load() != 2 || writes.Load() != 1 {
		t.Fatalf("unexpected restarts %d or writes %d", calls.Load(), writes.Load())
	}
}

// Exercise the authenticated handler, including both admission gates. An
// in-flight review must durably finish before the actor accepts the handoff.
func TestHandoffFencesConfirmedManualPublication(t *testing.T) {
	f := newAPIFixture(t)
	f.harness.ReleasePoll()
	book := f.harness.Book
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "abc123", Language: "en"}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{}, 1)
	var calls, posts, claims atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			_, _ = io.WriteString(w, `{"login":"reviewer","id":123}`)
		case "GET /repos/o/r/pulls/7":
			_, _ = io.WriteString(w, `{"number":7,"base":{"repo":{"full_name":"o/r"}},"state":"open","head":{"sha":"abc123"}}`)
		case "POST /repos/o/r/pulls/7/reviews":
			if posts.Add(1) == 1 {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			_, _ = io.WriteString(w, `{"id":41,"html_url":"https://example.test/reviews/41","submitted_at":"2026-01-03T03:04:05Z"}`)
		default:
			t.Errorf("unexpected mock request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	f.backend.GitHub = &gh.Client{BaseURL: remote.URL, HTTP: remote.Client()}
	f.backend.BeginHandoff = func(ctx context.Context, _ HandoffRequest) error {
		claims.Add(1)
		return f.harness.Engine.BeginHandoff(ctx)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := NewServer(f.backend)
	addr, stop, err := ListenIn(ctx, h, "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	defer close(release)
	c := NewClient("http://"+addr, h.token)
	p, err := c.DraftReview(ctx, d.ID, nil)
	if err != nil || p.Digest == "" {
		t.Fatalf("preview: %v", err)
	}
	post := func() error {
		_, err := c.PostDraftConfirmed(ctx, d.ID, nil, "reviewer", d.HeadSHA, p.Digest)
		return err
	}
	done := make(chan error, 1)
	go func() { done <- post() }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("publication did not reach the mock: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	claim := HandoffRequest{ID: h.handoff.id}
	var busy *Error
	err = c.do(ctx, http.MethodPost, handoffPath, claim, nil)
	if !errors.As(err, &busy) || busy.Status != http.StatusConflict || busy.Code != "handoff_busy" || claims.Load() != 0 {
		t.Fatalf("handoff crossed an active post: %v, claims=%d", err, claims.Load())
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := c.RequestHandoff(ctx, claim); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	for _, action := range []func() error{
		post,
		func() error { return c.TakeOverDraft(ctx, d.ID, d.HeadSHA, "reviewer") },
		func() error { _, err := c.ReconcileDraftAs(ctx, d.ID, "old", "reviewer"); return err },
	} {
		var retired *Error
		if err := action(); !errors.As(err, &retired) || retired.Status != http.StatusServiceUnavailable || retired.Code != "restarting" {
			t.Fatalf("retired service admitted a write: %v", err)
		}
	}
	saved, err := book.LoadDraft(d.ID)
	if err != nil || saved.Posting || saved.PublishIntent != nil || saved.Posted == nil || saved.Posted.ReviewID != 41 ||
		saved.Status != store.DraftPosted || posts.Load() != 1 || calls.Load() != before || claims.Load() != 1 {
		t.Fatalf("publication lost or replayed: %v, posted=%+v, posts=%d, claims=%d", err, saved.Posted, posts.Load(), claims.Load())
	}
}

func TestHandoffExcludesLateWebLoginWrites(t *testing.T) {
	f := newAPIFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	var writes atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	f.backend.WebLogin = &gh.WebLoginManager{OnComplete: func(ctx context.Context, _, _ string) error {
		if writes.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}}
	f.backend.BeginHandoff = func(context.Context, HandoffRequest) error { return nil }
	h := NewServer(f.backend)
	h.handoff.id = "owner"
	go func() { done <- h.webLogin.OnComplete(ctx, "account", "stub") }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	request := func() int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, handoffPath, strings.NewReader(`{"handoff_id":"owner","config_revision":"r"}`))
		h.handoff.request(w, r)
		return w.Code
	}
	if got := request(); got != http.StatusConflict {
		t.Fatalf("accepted during asynchronous login: %d", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := request(); got != http.StatusAccepted {
		t.Fatalf("handoff rejected after login: %d", got)
	}
	if err := h.webLogin.OnComplete(ctx, "account", "stub"); err == nil || writes.Load() != 1 {
		t.Fatal("credential write crossed a handoff")
	}
}

func TestHandoffBusyOnlyRetriesWhileWaiting(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, 409, map[string]string{"code": "handoff_busy", "error": "busy"})
		cancel()
	}))
	defer s.Close()
	err := NewClient(s.URL, "test").RequestHandoff(ctx, HandoffRequest{ID: "id", Revision: "rev"})
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Fatalf("calls=%d, err=%v", calls.Load(), err)
	}
}

func TestWaitReplacementRejectsWrongProcessOrGeneration(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	h := &Handler{mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, Status{HandoffID: "current", Readiness: DaemonReady, APIVersion: APIVersion, FormatVersion: state.FormatVersion})
	})
	_, stop, err := Listen(t.Context(), h, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	c, err := DiscoverContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pid int
		id  string
	}{{c.pid, "current"}, {c.pid + 1, "old"}} {
		done := make(chan error, 1)
		done <- io.ErrUnexpectedEOF
		if _, err := waitReplacement(t.Context(), tc.pid, tc.id, done); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("accepted wrong process or generation: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if s, err := waitReplacement(ctx, c.pid, "old", nil); err != nil || s.HandoffID != "current" {
		t.Fatalf("replacement %q %v", s.HandoffID, err)
	}
}
