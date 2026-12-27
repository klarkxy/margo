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
	requireStatus(c.RequestHandoff(ctx, HandoffRequest{ID: "old", Revision: "rev"}), 409)
	done := make(chan error, 1)
	go func() { done <- c.do(ctx, http.MethodPost, "/api/example-write", nil, nil) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	requireStatus(c.do(ctx, http.MethodPost, handoffPath, claim, nil), 409)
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
