package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestCanceledRecheckCannotReopen(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	stopped := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done(); close(stopped) }))
	defer srv.Close()
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	key := state.NewPRKey("o", "r", 1)
	if err := h.engine.call(h.ctx, func() error { return h.engine.closePull(key) }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.engine.RecheckClosed(ctx, key, &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("missing recheck")
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP still active")
	}
	h.barrier()
	assertNoClaim(t, h)
}

func TestRestartHeldRetryKeepsOrdinal(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.Debounce = "1ms"
			now := h.clock.Now()
			key := state.NewPRKey("o", "r", 1)
			ev := state.AttemptEvent{Ev: state.EvStarted, ID: "0000000000001aaaa", At: now, PR: key.String(), Head: "abc", Trigger: "watch", Retry: 2}
			if manual {
				ev.Trigger = "manual"
				ev.RequestID = "existing"
				if err := h.book.SetRequest(key, state.Request{ID: ev.RequestID, RequestedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.store.AppendAttempt(ev); err != nil {
				t.Fatal(err)
			}
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(time.Millisecond)
			first := h.awaitStarted()
			if first.Retry != 2 {
				t.Fatal(first)
			}
			h.finishAndWait(first.ID, ExecResult{Err: gh.ErrReadHeld})
			h.advance(time.Second)
			resumed := h.awaitStarted()
			if resumed.Retry != 2 || resumed.RequestID != ev.RequestID || resumed.Head != "abc" {
				t.Fatalf("resumed %+v", resumed)
			}
			h.finishAndWait(resumed.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 503}})
			if v := h.engine.Snapshot().PRs[0]; !v.At.Equal(h.clock.Now().Add(policy.Backoff(3))) {
				t.Fatalf("next deadline %+v", v)
			}
		})
	}
}

func TestHeldExecutorPreservesRetry(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.Debounce = "1ms"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "180")
				http.Error(w, "limited", http.StatusTooManyRequests)
			}))
			defer server.Close()
			client := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
			h.engine.watcher = localReads{h.watcher, client}
			key := state.NewPRKey("o", "r", 1)
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			if manual {
				if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
					t.Fatal(err)
				}
			} else {
				h.advance(time.Millisecond)
			}
			first := h.awaitStarted()
			h.finishAndWait(first.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 503}})
			h.advance(policy.Backoff(1))
			retry := h.awaitStarted()
			if retry.Retry != 1 {
				t.Fatal(retry)
			}
			ctx := gh.WithReadLimits(h.engine.readContext(h.ctx), time.Minute, h.clock.Now)
			if _, err := client.GetPR(ctx, "o", "r", 2); err == nil {
				t.Fatal("expected rate limit")
			}
			view := h.finishAndWait(retry.ID, ExecResult{Err: fmt.Errorf("get PR: %w", gh.ErrReadHeld)})
			if view.Outcome != state.OutcomeInterrupted || h.engine.Snapshot().Running != 0 || h.engine.Snapshot().PRs[0].Reason != "github_read_rate_limit" {
				t.Fatalf("held: %+v %+v", view, h.engine.Snapshot().PRs[0])
			}
			if err := h.engine.call(h.ctx, func() error {
				if !manual && len(h.engine.watchStarts) != 1 {
					return fmt.Errorf("starts=%d", len(h.engine.watchStarts))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			host, id := client.ReadIdentity()
			h.engine.reads.Reset(host, id)
			resumed := h.awaitStarted()
			if resumed.RequestID != retry.RequestID || resumed.Retry != retry.Retry || resumed.Trigger != retry.Trigger {
				t.Fatalf("resumed %+v after %+v", resumed, retry)
			}
			h.finishAndWait(resumed.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc")})
		})
	}
}
