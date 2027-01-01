package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestStartupReconcileSharesReadCooldown(t *testing.T) {
	for _, mode := range []string{"actor", "http", "client_reserve"} {
		t.Run(mode, func(t *testing.T) { testReconcileCooldown(t, mode) })
	}
}

func testReconcileCooldown(t *testing.T, mode string) {
	h := newHarness(t)
	var calls, lists, users atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(405)
			return
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "3600")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		switch r.URL.Path {
		case "/user":
			users.Add(1)
			fmt.Fprint(w, `{"login":"me"}`)
		case "/repos/o/r/pulls/1/reviews", "/repos/o/r/pulls/2/reviews":
			lists.Add(1)
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected GET %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if mode == "actor" {
		h.engine.watcher = localReads{h.watcher, client}
	}
	h.engine.publisher = RunnerPublisher{Book: h.book, GitHub: client, LoadForPost: func() (store.Config, error) { return h.cfg, nil }}
	for n := 1; n <= 2; n++ {
		draft := store.Draft{Owner: "o", Repo: "r", Number: n, HeadSHA: "abc"}
		if err := h.book.SaveDraft(&draft); err != nil {
			t.Fatal(err)
		}
		_, token, err := h.book.ClaimDraft(draft.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.book.BeginPublish(draft.ID, token, store.PublishIntent{}); err != nil {
			t.Fatal(err)
		}
		if err := h.book.ReleaseDraft(draft.ID, token); err != nil {
			t.Fatal(err)
		}
	}
	ctx := gh.WithReadLimits(h.engine.readContext(h.ctx), time.Minute, h.clock.Now)
	// A separate client isolates the shared gate from client-local quota caches.
	seed := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if mode == "client_reserve" {
		seed = client
		ctx = gh.WithReadLimits(h.ctx, time.Minute, h.clock.Now)
	}
	if _, err := seed.GetPR(ctx, "o", "r", 3); err == nil {
		t.Fatal("expected 429")
	}
	h.start()
	defer h.stop()
	// Hold discovery so its missing-PR probes cannot consume the recovery permit.
	h.awaitPollStarted()
	waitIdle := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			idle, err := callActor(h.engine, h.ctx, func() (bool, error) { return h.engine.inFlightPubs == 0, nil })
			if err != nil {
				t.Fatal(err)
			}
			if idle {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("reconciliation did not settle")
	}
	waitIdle()
	h.advance(time.Hour - time.Nanosecond)
	waitIdle()
	if got := calls.Load(); got != 1 {
		t.Fatalf("HTTP calls=%d, want 1 during cooldown", got)
	}
	if len(h.book.PendingIntents()) != 2 {
		t.Fatal("lost pending intent")
	}
	assertNoClaim(t, h)
	h.advance(time.Nanosecond)
	waitIdle()
	if lists.Load() != 2 || users.Load() != 2 || calls.Load() != 5 {
		t.Fatalf("after wake: HTTP=%d lists=%d identity=%d", calls.Load(), lists.Load(), users.Load())
	}
	t.Logf("2 pending intents, 1 HTTP including initial 429 through +1h-1ns, after wake lists=%d identity=%d", lists.Load(), users.Load())
}

func TestStartupReconcileRetriesAfterAmbiguousPublishGrace(t *testing.T) {
	h := newHarness(t)
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/repos/o/r/pulls/1/reviews":
			lists.Add(1)
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	h.engine.publisher = RunnerPublisher{
		Book:        h.book,
		GitHub:      client,
		LoadForPost: func() (store.Config, error) { return h.cfg, nil },
		Now:         h.clock.Now,
	}
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "abc"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	_, token, err := h.book.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.book.BeginPublish(draft.ID, token, store.PublishIntent{StartedAt: h.clock.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := h.book.ReleaseDraft(draft.ID, token); err != nil {
		t.Fatal(err)
	}

	h.start()
	defer h.stop()
	h.awaitPollStarted()

	waitIdle := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			idle, err := callActor(h.engine, h.ctx, func() (bool, error) { return h.engine.inFlightPubs == 0, nil })
			if err != nil {
				t.Fatal(err)
			}
			if idle {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("reconciliation did not settle")
	}
	waitIdle()
	// First attempt inside the 2m grace window keeps the intent pending and re-queues for the deadline.
	if lists.Load() != 1 || len(h.book.PendingIntents()) != 1 {
		t.Fatalf("during grace: lists=%d pending=%d, want 1 and 1", lists.Load(), len(h.book.PendingIntents()))
	}
	// Still before deadline: must not run early.
	h.advance(time.Minute)
	waitIdle()
	if lists.Load() != 1 || len(h.book.PendingIntents()) != 1 {
		t.Fatalf("at +1m: lists=%d pending=%d, want 1 and 1", lists.Load(), len(h.book.PendingIntents()))
	}
	// Advancing to +2m automatically wakes the re-queued reconcile job and clears the wedged intent.
	h.advance(time.Minute)
	waitIdle()
	if lists.Load() != 2 || len(h.book.PendingIntents()) != 0 {
		t.Fatalf("at +2m: lists=%d pending=%d, want 2 and 0", lists.Load(), len(h.book.PendingIntents()))
	}
}
