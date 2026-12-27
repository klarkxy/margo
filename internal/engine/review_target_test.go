package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func startTargetReview(t *testing.T) (*harness, Attempt) {
	t.Helper()
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.MaxRetries = new(int)
	h.cfg.MaxLines = 5000
	h.cfg.Repos = []store.RepoConfig{{Name: "o/r", MaxLines: 800}}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	t.Cleanup(h.stop)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	return h, h.awaitStarted()
}

func TestCancelTargetDoesNotFollowReplacement(t *testing.T) {
	h, first := startTargetReview(t)
	e, k := h.engine, first.PR
	prior := ReviewTarget{Head: first.Head, AttemptID: first.ID, Account: "me"}
	if _, err := e.Request(h.ctx, k, state.ReviewParams{Model: "new"}, "cli"); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, first.ID)
	// The old attempt still exists but a different request now owns the PR.
	if err := e.CancelTarget(h.ctx, k, prior); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("old attempt followed new request: %v", err)
	}
	h.finishAndWait(first.ID, ExecResult{Err: errors.New("superseded")})
	replacement := h.awaitStarted()
	want := ReviewTarget{Head: first.Head, AttemptID: replacement.ID, RequestID: replacement.RequestID, Account: "me"}
	for _, stale := range []ReviewTarget{
		prior, {}, {Head: want.Head, RequestID: want.RequestID},
		{Head: want.Head, AttemptID: first.ID, RequestID: want.RequestID},
		{Head: "changed", AttemptID: want.AttemptID, RequestID: want.RequestID},
		{Head: want.Head, AttemptID: want.AttemptID, RequestID: "older"},
	} {
		if err := e.CancelTarget(h.ctx, k, stale); !errors.Is(err, ErrReviewChanged) {
			t.Fatalf("accepted %+v: %v", stale, err)
		}
		if req := h.book.Request(k); req == nil || req.ID != want.RequestID || h.book.CanceledHead(k) != "" {
			t.Fatalf("replacement mutated: %+v", req)
		}
	}
	if err := e.CancelTarget(h.ctx, k, want); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, replacement.ID)
	h.finishAndWait(replacement.ID, ExecResult{Err: errors.New("canceled")})
	if h.book.Request(k) != nil || h.book.CanceledHead(k) != first.Head {
		t.Fatal("target cancellation was not persisted")
	}
	if err := h.injectOpenPull(k, openPull(1, "me", "new-head")); err != nil {
		t.Fatal(err)
	}
	if err := e.CancelTarget(h.ctx, k, want); !errors.Is(err, ErrReviewChanged) || h.book.CanceledHead(k) == "new-head" {
		t.Fatalf("late cancel marked new head: %v", err)
	}
}

func TestCancelConfirmedReplacementWhilePreviousDrains(t *testing.T) {
	h, a := startTargetReview(t)
	e, k := h.engine, a.PR
	if _, err := e.Request(h.ctx, k, state.ReviewParams{Full: true}, "cli"); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, a.ID)
	v := e.Snapshot().PRs[0]
	if v.Running == nil || v.Running.ID != a.ID || v.Request == nil || v.Request.ID == "" {
		t.Fatal("missing replacement")
	}
	target := ReviewTarget{Head: v.Head, AttemptID: a.ID, RequestID: v.Request.ID, Account: "me"}
	for _, stale := range []ReviewTarget{{Head: v.Head, RequestID: v.Request.ID}, {Head: v.Head, AttemptID: a.ID}, {Head: v.Head, AttemptID: a.ID, RequestID: "older"}} {
		if err := e.CancelTarget(h.ctx, k, stale); !errors.Is(err, ErrReviewChanged) {
			t.Fatalf("stale %+v: %v", stale, err)
		}
	}
	if err := e.call(h.ctx, func() error { e.watcher = &retryIdentityWatcher{fakeWatcher: h.watcher, login: "other"}; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := e.CancelTarget(h.ctx, k, target); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("cancel crossed account switch: %v", err)
	}
	if err := e.call(h.ctx, func() error { e.watcher = h.watcher; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := e.CancelTarget(h.ctx, k, target); err != nil {
		t.Fatal(err)
	}
	if h.book.Request(k) != nil || h.book.CanceledHead(k) != a.Head {
		t.Fatal("replacement still queued")
	}
	if got := h.finishAndWait(a.ID, ExecResult{Err: context.Canceled}); got.Outcome != state.OutcomeSuperseded {
		t.Fatalf("changed predecessor: %+v", got)
	}
	h.expectNoStart()
}

func TestCancelTargetQueuedOnly(t *testing.T) {
	h := newHarness(t)
	h.watcher.scopes["o/r"] = policy.RepoScope{Blocked: true}
	h.start()
	defer h.stop()
	h.releasePoll()
	k := state.NewPRKey("o", "r", 1)
	if _, err := h.engine.Request(h.ctx, k, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	req := h.book.Request(k)
	if req == nil || req.ID == "" {
		t.Fatal("missing queued request")
	}
	if err := h.engine.CancelTarget(h.ctx, k, ReviewTarget{RequestID: req.ID}); err != nil || h.book.Request(k) != nil {
		t.Fatalf("queued cancel: %v", err)
	}
	if err := h.engine.CancelTarget(h.ctx, k, ReviewTarget{RequestID: req.ID}); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("late cancellation: %v", err)
	}
}

func TestRetryFailedPinsManualAttempt(t *testing.T) {
	h, first := startTargetReview(t)
	h.finishAndWait(first.ID, ExecResult{Err: errors.New("review failed")})
	target := ReviewTarget{Head: first.Head, AttemptID: first.ID, Account: "ME"}
	params := state.ReviewParams{Model: "alternate", Full: true, Fresh: true, Effort: "high"}
	id, err := h.engine.RetryFailed(h.ctx, first.PR, params, target)
	if err != nil {
		t.Fatalf("retry: %v, current=%+v", err, h.engine.Snapshot().PRs[0].Current)
	}
	next := h.awaitStarted()
	if id != next.ID || next.Trigger != policy.TriggerManual || next.ExpectedHead != first.Head || next.Params != params || requestMaxLines(h.cfg, next) != 800 {
		t.Fatalf("wrong retry: %+v", next)
	}
	if _, err = h.engine.RetryFailed(h.ctx, first.PR, params, target); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("replayed retry: %v", err)
	}
	if req := h.book.Request(first.PR); req == nil || req.ID != next.RequestID || req.Head != first.Head || req.RetryAccount != target.Account {
		t.Fatalf("lost retry: %+v", req)
	}
	got := h.finishAndWait(next.ID, ExecResult{Draft: draftFor("o", "r", 1, first.Head)})
	if got.Outcome != state.OutcomeSucceeded || got.DraftID == "" {
		t.Fatalf("retry did not save draft: %+v", got)
	}
	h.waitPubsIdle()
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("manual retry published %s", id)
	default:
	}
}

type retryIdentityWatcher struct {
	*fakeWatcher
	login string
}

func (w *retryIdentityWatcher) DiscoveryLogin() string         { return w.login }
func (w *retryIdentityWatcher) DiscoveryIdentityExpired() bool { return false }

func TestRetryAccountChangeAtExecutorHandoff(t *testing.T) {
	h, first := startTargetReview(t)
	h.finishAndWait(first.ID, ExecResult{Err: errors.New("terminal failure")})
	active := &gh.Client{User: "me", Token: "fake"}
	if err := h.engine.call(h.ctx, func() error {
		h.engine.watcher = &liveClientWatcher{h.watcher, active}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	target := ReviewTarget{Head: first.Head, AttemptID: first.ID, Account: "ME"}
	if _, err := h.engine.RetryFailed(h.ctx, first.PR, state.ReviewParams{}, target); err != nil {
		t.Fatal(err)
	}
	a := h.awaitStarted()
	if a.retryBinding == nil {
		t.Fatal("dispatch dropped account binding")
	}
	if _, err := a.retryBinding.Bind(h.ctx, active, a.Me); err != nil {
		t.Fatalf("unchanged client refused: %v", err)
	}
	// Reproduce the executor lookup after the actor released the attempt.
	for _, replacement := range []*gh.Client{nil, {User: "other", Token: "other-fake"}, {User: "me", Token: "fake"}} {
		x := RunnerExecutor{GitHubFunc: func() *gh.Client { return replacement }, NewGitHub: func(context.Context, string) (*gh.Client, error) {
			t.Fatal("retried with fallback credentials")
			return nil, nil
		}}
		if got := x.Run(h.ctx, h.cfg, a, func(Progress) {}); !errors.Is(got.Err, gh.ErrReadHeld) {
			t.Fatalf("replaced client ran: %v", got.Err)
		}
	}
	// The service replaces the client before discovery accepts the login.
	if err := h.engine.call(h.ctx, func() error {
		h.engine.watcher = &liveClientWatcher{h.watcher, &gh.Client{User: "other", Token: "other-fake"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.finishAndWait(a.ID, ExecResult{Err: gh.ErrReadHeld})
	if v := h.engine.Snapshot().PRs[0]; v.Running != nil || v.Reason != policy.ReasonIdentityUnknown || v.Request == nil || v.Request.ID != a.RequestID {
		t.Fatalf("retry was not held during account change: %+v", v)
	}
	if err := h.engine.call(h.ctx, func() error {
		h.engine.me = "other"
		h.engine.decideAndDispatch([]state.PRKey{first.PR})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if h.book.Request(first.PR) != nil {
		t.Fatal("held retry crossed accounts")
	}
	h.expectNoStart()
}

func TestRetryAccountChangeBeforeDispatch(t *testing.T) {
	h, first := startTargetReview(t)
	h.finishAndWait(first.ID, ExecResult{Err: errors.New("terminal failure")})
	e, k := h.engine, first.PR
	target := ReviewTarget{Head: first.Head, AttemptID: first.ID, Account: "me"}
	w := &retryIdentityWatcher{fakeWatcher: h.watcher}
	if err := e.call(h.ctx, func() error { e.watcher = w; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RetryFailed(h.ctx, k, state.ReviewParams{}, target); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("admitted retry during switch: %v", err)
	}
	// Simulate the durable request while discovery is still establishing
	// identity, then release it under a different account.
	if err := e.call(h.ctx, func() error {
		req := state.Request{ID: "queued", Head: first.Head, RetryAccount: target.Account, Via: "tray", RequestedAt: h.clock.Now()}
		if err := h.book.SetRequest(k, req); err != nil {
			return err
		}
		e.decideAndDispatch([]state.PRKey{k})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if v := e.Snapshot().PRs[0]; v.Reason != policy.ReasonIdentityUnknown || v.Running != nil || h.book.Request(k) == nil {
		t.Fatalf("unexpected queue state %+v", v)
	}
	if err := e.call(h.ctx, func() error { w.login, e.me = "other", "other"; e.decideAndDispatch([]state.PRKey{k}); return nil }); err != nil {
		t.Fatal(err)
	}
	if h.book.Request(k) != nil || e.Snapshot().PRs[0].Running != nil {
		t.Fatal("queued retry crossed accounts")
	}
	h.expectNoStart()
}

func TestRetryFailedRejectsStaleTargets(t *testing.T) {
	for _, mode := range []string{"head", "account", "canceled", "running", "newer_failure", "too_large"} {
		t.Run(mode, func(t *testing.T) {
			h, first := startTargetReview(t)
			e, k := h.engine, first.PR
			failed := ExecResult{Err: errors.New("review failed")}
			if mode == "too_large" {
				failed = tooLargeResult()
			}
			h.finishAndWait(first.ID, failed)
			target := ReviewTarget{Head: first.Head, AttemptID: first.ID, Account: "me"}
			var next Attempt
			switch mode {
			case "head":
				if err := h.injectOpenPull(k, openPull(1, "me", "bbb222")); err != nil {
					t.Fatal(err)
				}
			case "account":
				if err := e.call(h.ctx, func() error { e.me = "other"; return nil }); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				if err := e.Cancel(h.ctx, k); err != nil {
					t.Fatal(err)
				}
			case "running", "newer_failure":
				if _, err := e.Request(h.ctx, k, state.ReviewParams{Model: "new"}, "cli"); err != nil {
					t.Fatal(err)
				}
				next = h.awaitStarted()
				if mode == "newer_failure" {
					h.finishAndWait(next.ID, failed)
				}
			case "too_large":
				p, err := e.PreviewBatchRetry(h.ctx, BatchFilter{AttemptIDs: []string{first.ID}})
				if err != nil || p.Skipped["too_large"] != 1 || p.Retryable != 0 {
					t.Fatalf("batch preview: %+v, %v", p, err)
				}
				if n, err := e.RegisterRetries(h.ctx, []RetryIntent{{Key: k, Head: first.Head, AttemptID: first.ID}}); err != nil || n != 0 {
					t.Fatalf("legacy retry: %d %v", n, err)
				}
			}
			before, canceled := h.book.Request(k), h.book.CanceledHead(k)
			if _, err := e.RetryFailed(h.ctx, k, state.ReviewParams{Full: true}, target); !errors.Is(err, ErrReviewChanged) {
				t.Fatalf("stale retry: %v", err)
			}
			after := h.book.Request(k)
			if (before == nil) != (after == nil) || before != nil && *before != *after || canceled != h.book.CanceledHead(k) {
				t.Fatalf("changed state: %+v -> %+v", before, after)
			}
			if mode == "running" {
				if v := h.finishAndWait(next.ID, ExecResult{}); v.Outcome != state.OutcomeSucceeded {
					t.Fatalf("replacement was preempted: %+v", v)
				}
			}
		})
	}
}
