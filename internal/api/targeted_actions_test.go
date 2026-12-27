package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func requireTargetStatus(t *testing.T, err error, status int) {
	t.Helper()
	var failure *Error
	if !errors.As(err, &failure) || failure.Status != status {
		t.Fatalf("want HTTP %d, got %v", status, err)
	}
}

func TestTargetedReviewActionsHTTP(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{Config: func(c *store.Config) {
		c.Watch.Debounce = "1ms"
		c.Watch.MaxRetries = new(int)
	}}, stubRepoInfo{})
	h := f.harness
	observePull(t, f, 1, "abc")
	h.Clock.Advance(time.Second)
	first := h.AwaitStarted()
	c := NewClient("http://"+f.addr, f.token)
	ctx := t.Context()
	status, err := c.Status(ctx)
	if err != nil || !status.TargetedActions {
		t.Fatalf("no capability: %v", err)
	}
	for _, path := range []string{retryReviewPath, retryAttemptPath, cancelTargetPath} {
		requireTargetStatus(t, c.do(ctx, http.MethodPost, path, map[string]string{"pr": "o/r#1"}, nil), 400)
	}
	requireTargetStatus(t, c.do(ctx, http.MethodGet, requestProgressPath+first.ID, nil, nil), 400)
	_, err = c.ReviewRequest(ctx, "0000000000001aaaaaaaaaaaaaaaa")
	requireTargetStatus(t, err, 409)
	ref := first.PR.String()
	target := engine.ReviewTarget{Head: first.Head, AttemptID: first.ID, Account: "me"}
	h.FinishAndWait(first.ID, engine.ExecResult{Err: errors.New("terminal failure")})
	requireTargetStatus(t, c.CancelReviewTarget(ctx, ref, target), 409)
	if h.Book.CanceledHead(first.PR) != "" {
		t.Fatal("cancel of finished attempt wrote a tombstone")
	}
	_, _, err = c.RetryReview(ctx, ref, state.ReviewParams{Intensity: "bogus"}, target)
	requireTargetStatus(t, err, 400)
	params := state.ReviewParams{Model: "m", Full: true, Fresh: true, Intensity: "light"}
	key, id, err := c.RetryReview(ctx, ref, params, target)
	if err != nil || key != first.PR {
		t.Fatalf("retry: %v, %v", key, err)
	}
	active := h.AwaitStarted()
	if id != active.ID || active.Params != params || active.Trigger != policy.TriggerManual || active.ExpectedHead != "abc" {
		t.Fatalf("retry lost target: %+v", active)
	}
	_, _, err = c.RetryReview(ctx, ref, state.ReviewParams{}, target)
	requireTargetStatus(t, err, 409)
	requireTargetStatus(t, c.CancelReviewTarget(ctx, ref, target), 409)
	if r := h.Book.Request(key); r == nil || r.ID != active.RequestID || r.Head != "abc" {
		t.Fatalf("active request lost: %+v", r)
	}
	p, err := c.ReviewRequest(ctx, active.RequestID)
	if err != nil || p.Attempt == nil || p.Attempt.RequestID != active.RequestID || p.Target == nil || p.Target.AttemptID != active.ID {
		t.Fatalf("targeted review receipt: %+v %v", p, err)
	}
	target.RequestID, target.AttemptID = active.RequestID, active.ID
	if err := c.CancelReviewTarget(ctx, ref, target); err != nil {
		t.Fatal(err)
	}
	got := h.FinishAndWait(active.ID, engine.ExecResult{Err: context.Canceled})
	if got.Outcome != state.OutcomeStopped || h.Book.CanceledHead(key) != "abc" {
		t.Fatalf("cancel: %+v", got)
	}
}

func TestTargetedActionsDoNotDowngrade(t *testing.T) {
	var writes atomic.Int32
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/reviews", "/api/reviews/cancel", "/api/watch/invitations/accept":
			writes.Add(1)
			fmt.Fprint(w, `{"pr":"o/r#1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer legacy.Close()
	c := NewClient(legacy.URL, "fake")
	ctx := t.Context()
	target := engine.ReviewTarget{Head: "abc", AttemptID: "old", Account: "me"}
	_, _, err := c.RetryReview(ctx, "o/r#1", state.ReviewParams{}, target)
	requireTargetStatus(t, err, 404)
	requireTargetStatus(t, c.CancelReviewTarget(ctx, "o/r#1", target), 404)
	_, err = c.AcceptRepoInvitationAs(ctx, "o/r", "me")
	requireTargetStatus(t, err, 404)
	if writes.Load() != 0 {
		t.Fatal("targeted operation used an unconditional legacy endpoint")
	}
}

func TestCanceledAccountChangeDoesNotMutateCredentials(t *testing.T) {
	secret.UseMemoryForTest(t)
	f := newAPIFixture(t)
	cfg := store.DefaultConfig()
	cfg.GitHub = store.GitHubConfig{User: "alice", Accounts: []string{"alice"}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := secret.SetGitHub("alice", "fake-token"); err != nil {
		t.Fatal(err)
	}
	h := f.handler()
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodDelete, "/api/github/auth/accounts/alice", ""},
		{http.MethodPost, "/api/github/auth/select", `{"login":""}`},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		req := httptest.NewRequestWithContext(ctx, tc.method, "http://"+f.addr+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+f.token)
		rec := httptest.NewRecorder()
		h.authOpMu.Lock()
		done := make(chan struct{})
		go func() { defer close(done); h.ServeHTTP(rec, req) }()
		cancel()
		h.authOpMu.Unlock()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("canceled operation blocked")
		}
		if rec.Code < 400 {
			t.Fatalf("%s: status %d", tc.path, rec.Code)
		}
		got, err := store.LoadConfig()
		if err != nil || got.GitHub.User != "alice" || len(got.GitHub.Accounts) != 1 {
			t.Fatalf("configuration changed: %v", err)
		}
		if tok, err := secret.GetGitHub("alice"); err != nil || tok != "fake-token" {
			t.Fatal("canceled logout deleted credential")
		}
	}
}

func TestAcceptInvitationBindsVerifiedAccount(t *testing.T) {
	var patches, lists atomic.Int32
	var swap, swapDuringList atomic.Bool
	var handler *Handler
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			if swap.Swap(false) {
				handler.githubMu.Lock()
				old := handler.github
				handler.github = &gh.Client{BaseURL: old.BaseURL, HTTP: old.HTTP, Token: "replacement"}
				handler.githubMu.Unlock()
			}
			fmt.Fprint(w, `{"login":"Alice","id":42}`)
		case "GET /user/repository_invitations":
			lists.Add(1)
			if !handler.authOpMu.TryLock() {
				t.Error("invitation lookup blocked account operations")
			} else {
				if swapDuringList.Swap(false) {
					handler.githubMu.Lock()
					old := handler.github
					handler.github = &gh.Client{BaseURL: old.BaseURL, HTTP: old.HTTP, Token: "new"}
					handler.githubMu.Unlock()
				}
				handler.authOpMu.Unlock()
			}
			fmt.Fprint(w, `[{"id":99,"repository":{"full_name":"o/r"}}]`)
		case "PATCH /user/repository_invitations/99":
			if handler.authOpMu.TryLock() {
				handler.authOpMu.Unlock()
				t.Error("invitation PATCH was not guarded")
			}
			patches.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	f := newAPIFixture(t)
	newClient := func() *gh.Client { return &gh.Client{BaseURL: upstream.URL, HTTP: upstream.Client(), Token: "fake"} }
	f.backend.GitHub = newClient()
	h := f.handler()
	handler = h
	check := func(login string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://"+f.addr+acceptInvitationAsPath, strings.NewReader(fmt.Sprintf(`{"repo":"o/r","expected_login":%q}`, login)))
		req.Header.Set("Authorization", "Bearer "+f.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("expected %d got %d %s", want, rec.Code, rec.Body)
		}
	}
	check("", 400)
	check("bob", 409)
	swap.Store(true)
	check("Alice", 409)
	if lists.Load() != 0 || patches.Load() != 0 {
		t.Fatal("looked up or accepted an invitation after an identity change")
	}
	swapDuringList.Store(true)
	check("alice", 409)
	if patches.Load() != 0 {
		t.Fatal("accepted under a replaced account")
	}
	check("alice", 200)
	if lists.Load() != 2 || patches.Load() != 1 {
		t.Fatalf("lookup %d, acceptance %d", lists.Load(), patches.Load())
	}
}
