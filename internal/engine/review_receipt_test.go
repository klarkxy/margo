package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestReviewReceiptTracksRetryAndReplacement(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{{Me: "me"}}
	h.start()
	defer h.stop()
	h.releasePoll()
	e, k := h.engine, state.NewPRKey("o", "r", 1)
	submit := func(model string) ReviewReceipt {
		t.Helper()
		r, err := e.RequestReceipt(h.ctx, k, state.ReviewParams{Model: model}, "cli", nil)
		if err != nil || r.PR != k || r.Account != "me" || !state.ValidRequestID(r.RequestID) {
			t.Fatalf("receipt %+v, %v", r, err)
		}
		return r
	}
	r := submit("first")
	a := h.awaitStarted()
	if a.RequestID != r.RequestID || a.ID != r.AttemptID {
		t.Fatalf("%+v vs %+v", a, r)
	}
	h.finishAndWait(a.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 500}})
	p, err := e.ReviewRequest(h.ctx, r.RequestID)
	if err != nil || p.State != "retry" || p.Reason != policy.ReasonRetryBackoff || p.NextAt.IsZero() ||
		p.Attempt == nil || p.Attempt.ID != a.ID || p.Target == nil || p.Target.AttemptID != "" {
		t.Fatalf("backoff %+v, %v", p, err)
	}
	if duplicate := submit("first"); !duplicate.Reused || duplicate.RequestID != r.RequestID || duplicate.AttemptID != "" {
		t.Fatalf("reset backoff: %+v", duplicate)
	}
	h.advance(time.Minute + time.Second)
	retry := h.awaitStarted()
	active, err := e.ReviewRequest(h.ctx, r.RequestID)
	if err != nil || active.State != "running" || retry.RequestID != r.RequestID || retry.ID == a.ID ||
		active.Attempt == nil || active.Attempt.ID != retry.ID || active.Target == nil || active.Target.AttemptID != retry.ID {
		t.Fatalf("retry %+v progress %+v, %v", retry, active, err)
	}
	if err = e.CancelTarget(h.ctx, k, *p.Target); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("late queue cancel: %v", err)
	}
	next := submit("next")
	if next.AttemptID != "" || next.RequestID == r.RequestID {
		t.Fatalf("inherited old attempt: %+v", next)
	}
	h.exec.waitCanceled(t, retry.ID)
	if _, err = e.ReviewRequest(h.ctx, r.RequestID); !errors.Is(err, ErrRequestGone) {
		t.Fatalf("superseded live request: %v", err)
	}
	if err = e.CancelTarget(h.ctx, k, *active.Target); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("late running cancel: %v", err)
	}
	h.finishAndWait(retry.ID, ExecResult{Err: errors.New("superseded")})
	replacement := h.awaitStarted()
	h.finishAndWait(replacement.ID, ExecResult{})
	old, err := e.ReviewRequest(h.ctx, r.RequestID)
	if err != nil || old.State != "finished" || old.Attempt == nil || old.Attempt.ID != retry.ID || old.Attempt.Outcome != state.OutcomeSuperseded || old.Target != nil {
		t.Fatalf("replaced request followed another success: %+v %v", old, err)
	}
	done, err := e.ReviewRequest(h.ctx, next.RequestID)
	if err != nil || done.State != "finished" || done.Attempt == nil || done.Attempt.ID != replacement.ID || done.Attempt.Outcome != state.OutcomeSucceeded {
		t.Fatalf("new request: %+v %v", done, err)
	}
}

func TestReviewReceiptQueuedTakeoverAndIdentity(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{{Me: "me"}}
	h.watcher.scopes["o/r"] = policy.RepoScope{Blocked: true}
	h.start()
	defer h.stop()
	h.releasePoll()
	e, k := h.engine, state.NewPRKey("o", "r", 1)
	r, err := e.RequestReceipt(h.ctx, k, state.ReviewParams{}, "cli", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.ReviewRequest(h.ctx, r.RequestID)
	if err != nil || p.State != "queued" || p.Reason != policy.ReasonAccessBlocked || p.Target == nil {
		t.Fatalf("queue: %+v %v", p, err)
	}
	params := state.ReviewParams{Full: true}
	next, err := e.RequestReceipt(h.ctx, k, params, "cli", nil)
	if err != nil || next.RequestID == r.RequestID || next.AttemptID != "" {
		t.Fatalf("replacement: %+v %v", next, err)
	}
	if _, err = e.ReviewRequest(h.ctx, r.RequestID); !errors.Is(err, ErrRequestGone) {
		t.Fatalf("queued takeover: %v", err)
	}
	if err = e.CancelTarget(h.ctx, k, *p.Target); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("queued cancel: %v", err)
	}
	p, err = e.ReviewRequest(h.ctx, next.RequestID)
	if err != nil || p.Target == nil {
		t.Fatalf("new target: %+v %v", p, err)
	}
	w := &retryIdentityWatcher{fakeWatcher: h.watcher, login: "other"}
	if err = e.call(h.ctx, func() error { e.watcher = w; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, me := range []string{"me", "other"} {
		if err = e.call(h.ctx, func() error { e.me = me; return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err = e.ReviewRequest(h.ctx, next.RequestID); !errors.Is(err, ErrRequestGone) {
			t.Fatalf("read crossed identity %s: %v", me, err)
		}
		if err = e.CancelTarget(h.ctx, k, *p.Target); !errors.Is(err, ErrReviewChanged) {
			t.Fatalf("cancel crossed identity %s: %v", me, err)
		}
		if _, err = e.RequestReceipt(h.ctx, k, params, "cli", nil); !errors.Is(err, ErrReviewChanged) {
			t.Fatalf("reuse crossed identity %s: %v", me, err)
		}
	}
	if err = e.call(h.ctx, func() error {
		delete(h.watcher.scopes, "o/r")
		e.decideAndDispatch([]state.PRKey{k})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if h.book.Request(k) != nil {
		t.Fatal("queued request survived an account change")
	}
	h.expectNoStart()
}

func TestReviewReceiptBeforeIdentityDiscovery(t *testing.T) {
	for _, mode := range []string{"verified", "switched", "restarted"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			h.watcher.scopes["o/r"] = policy.RepoScope{Blocked: true}
			h.watcher.results = []watch.Result{{Me: "me"}}
			e, k := h.engine, state.NewPRKey("o", "r", 7)
			w := &liveClientWatcher{fakeWatcher: h.watcher, client: &gh.Client{Token: "fake-a"}}
			e.watcher = w
			h.start()
			defer h.stop()
			r, err := e.RequestReceipt(h.ctx, k, state.ReviewParams{}, "cli", nil)
			if err != nil {
				t.Fatal(err)
			}
			p, err := e.ReviewRequest(h.ctx, r.RequestID)
			if err != nil || p.State != "queued" || p.Account != "" || p.Target == nil {
				t.Fatalf("pending: %+v %v", p, err)
			}
			if err = e.call(h.ctx, func() error {
				switch mode {
				case "switched":
					w.client = &gh.Client{Token: "fake-b"}
				case "restarted":
					e.prs[k].requestOrigin = nil
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			h.releasePoll()
			if mode == "verified" {
				req := h.book.Request(k)
				if req == nil || req.Account != "me" || req.AwaitingAccount {
					t.Fatalf("not bound: %+v", req)
				}
				if again, err := e.RequestReceipt(h.ctx, k, state.ReviewParams{}, "cli", nil); err != nil || !again.Reused || again.RequestID != r.RequestID || again.Account != "me" {
					t.Fatalf("lost request %+v %v", again, err)
				}
			} else {
				if _, err = e.ReviewRequest(h.ctx, r.RequestID); !errors.Is(err, ErrRequestGone) {
					t.Fatalf("inherited request: %v", err)
				}
				if err = e.CancelTarget(h.ctx, k, *p.Target); !errors.Is(err, ErrReviewChanged) {
					t.Fatalf("cancel: %v", err)
				}
				if _, err = e.RequestReceipt(h.ctx, k, state.ReviewParams{}, "cli", nil); !errors.Is(err, ErrReviewChanged) {
					t.Fatalf("inherited duplicate: %v", err)
				}
			}
			if err = e.call(h.ctx, func() error {
				e.observeOpenPull(k, openPull(7, "me", "abc"), h.clock.Now())
				delete(h.watcher.scopes, "o/r")
				e.decideAndDispatch([]state.PRKey{k})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "verified" {
				a := h.awaitStarted()
				if a.RequestID != r.RequestID {
					t.Fatalf("wrong attempt %+v", a)
				}
				h.finishAndWait(a.ID, ExecResult{})
			} else {
				if h.book.Request(k) != nil {
					t.Fatal("unverifiable request retained")
				}
				h.expectNoStart()
			}
		})
	}
}

func TestReviewReceiptReopensQueueAndRejectsUnownedHistory(t *testing.T) {
	h := newHarness(t)
	k := state.NewPRKey("o", "r", 7)
	now := h.clock.Now()
	r := state.Request{ID: newRequestID(now), RequestedAt: now, Via: "cli", Account: "me"}
	if err := h.book.SetRequest(k, r); err != nil {
		t.Fatal(err)
	}
	// Reopen the persisted PR document, with no running attempt or prior snapshot.
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	h.book, h.engine.book = book, book
	const legacy = "legacy-5"
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: legacy, At: now, PR: "o/r#8", Trigger: "manual"},
		{Ev: state.EvFinished, ID: legacy, At: now, Outcome: state.OutcomeFailed},
	} {
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	h.watcher.scopes["o/r"] = policy.RepoScope{Blocked: true}
	h.watcher.results = []watch.Result{{Me: "ME"}}
	h.start()
	defer h.stop()
	h.releasePoll()
	p, err := h.engine.ReviewRequest(h.ctx, r.ID)
	if err != nil || p.State != "queued" || p.PR != k || !p.RequestedAt.Equal(now) || p.Target == nil {
		t.Fatalf("lost queued receipt %+v: %v", p, err)
	}
	if _, err = h.engine.RequestReceipt(h.ctx, state.NewPRKey("o", "r", 8), state.ReviewParams{}, ViaCLIRetry, &ReviewTarget{AttemptID: legacy}); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("inherited unowned history: %v", err)
	}
}

func TestReviewReceiptFreshHandoffKeepsOwner(t *testing.T) {
	for _, login := range []string{"me", "other"} {
		t.Run(login, func(t *testing.T) {
			h := newHarness(t)
			h.watcher.results = []watch.Result{{Me: "me"}}
			h.start()
			defer h.stop()
			h.releasePoll()
			key := state.NewPRKey("o", "r", 7)
			receipt, err := h.engine.RequestReceipt(h.ctx, key, state.ReviewParams{Fresh: true}, "cli", nil)
			if err != nil {
				t.Fatal(err)
			}
			first := h.awaitStarted()
			p, err := h.engine.ReviewRequest(h.ctx, receipt.RequestID)
			if err != nil || p.Target == nil || p.Target.AttemptID != first.ID || p.Target.Account != "me" {
				t.Fatalf("missing initial target: %+v %v", p, err)
			}
			if err := h.engine.BeginHandoff(h.ctx); err != nil {
				t.Fatal(err)
			}
			h.exec.waitCanceled(t, first.ID)
			h.exec.finish(first.ID, ExecResult{Err: context.Canceled})
			h.stop()

			r := reopenHandoff(t, h)
			r.watcher.results = []watch.Result{{Me: login}}
			r.start()
			defer r.stop()
			if _, err := r.engine.ReviewRequest(r.ctx, receipt.RequestID); !errors.Is(err, ErrReviewIdentityPending) {
				t.Fatalf("unverified receipt: %v", err)
			}
			r.releasePoll()
			if login != "me" {
				r.expectNoStart()
				if _, err := r.engine.ReviewRequest(r.ctx, receipt.RequestID); !errors.Is(err, ErrRequestGone) {
					t.Fatalf("receipt crossed accounts: %v", err)
				}
				return
			}
			next := r.awaitStarted()
			prior, ok := r.engine.Attempt(first.ID)
			if !ok || prior.RequestID != receipt.RequestID || prior.ErrorClass != policy.ErrClassHandoff ||
				next.RequestID != receipt.RequestID || next.ID == first.ID || !next.Params.Fresh {
				t.Fatalf("lost request or fresh handoff: prior=%+v next=%+v", prior, next)
			}
			if err := r.engine.CancelTarget(r.ctx, key, *p.Target); !errors.Is(err, ErrReviewChanged) {
				t.Fatalf("stale target canceled successor: %v", err)
			}
			r.finishAndWait(next.ID, ExecResult{})
			done, err := r.engine.ReviewRequest(r.ctx, receipt.RequestID)
			if err != nil || done.State != "finished" || done.Account != login || done.Attempt == nil || done.Attempt.ID != next.ID {
				t.Fatalf("receipt did not follow successor: %+v %v", done, err)
			}
		})
	}
}

func TestReviewReceiptReplayBeyondLatestPage(t *testing.T) {
	h := newHarness(t)
	now := h.clock.Now()
	h.watcher.results = []watch.Result{{Me: "me"}}
	first, preflight := newRequestID(now), newRequestID(now)
	appendEvent := func(ev state.AttemptEvent) {
		t.Helper()
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(state.AttemptEvent{Ev: state.EvPreflightFailed, ID: "0000000000001aaaaaaaa", At: now, Login: "me", PR: "o/r#7",
		Trigger: "manual", RequestID: preflight, Stage: "prepare", Outcome: state.OutcomeFailed})
	for i := 0; i < 60; i++ {
		request := newRequestID(now)
		if i < 2 {
			request = first
		}
		id := fmt.Sprintf("%021x", i+1)
		appendEvent(state.AttemptEvent{Ev: state.EvStarted, ID: id, At: now, PR: "o/r#7", Login: "me", Trigger: "manual", RequestID: request})
		appendEvent(state.AttemptEvent{Ev: state.EvFinished, ID: id, At: now, Outcome: state.OutcomeSucceeded})
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	for req, id := range map[string]string{first: "000000000000000000002", preflight: "0000000000001aaaaaaaa"} {
		p, err := h.engine.ReviewRequest(h.ctx, req)
		if err != nil || p.State != "finished" || p.Attempt == nil || p.Attempt.ID != id || p.Attempt.RequestID != req || p.Target != nil {
			t.Fatalf("replay %s: %+v %v", req, p, err)
		}
	}
}

type receiptStartupWatcher struct {
	*retryIdentityWatcher
	client *gh.Client
}

func (w *receiptStartupWatcher) GitHub() *gh.Client { return w.client }

func TestReviewReceiptInitialLoginCannotFollowSwappedClient(t *testing.T) {
	h := newHarness(t)
	e := h.engine
	w := &receiptStartupWatcher{retryIdentityWatcher: &retryIdentityWatcher{fakeWatcher: h.watcher}, client: &gh.Client{User: "me", Token: "synthetic"}}
	e.watcher, e.initialLogin = w, "me"
	h.watcher.scopes["o/r"] = policy.RepoScope{Blocked: true}
	h.start()
	defer h.stop()
	k := state.NewPRKey("o", "r", 7)
	r, err := e.RequestReceipt(h.ctx, k, state.ReviewParams{}, "cli", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.ReviewRequest(h.ctx, r.RequestID)
	if err != nil || p.Target == nil || p.Account != "me" {
		t.Fatalf("unusable initial receipt: %+v %v", p, err)
	}
	for _, user := range []string{"other", ""} {
		if err = e.call(h.ctx, func() error { w.client = &gh.Client{User: user, Token: "replacement"}; return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err = e.ReviewRequest(h.ctx, r.RequestID); !errors.Is(err, ErrRequestGone) {
			t.Fatalf("read across startup switch: %v", err)
		}
		if err = e.CancelTarget(h.ctx, k, *p.Target); !errors.Is(err, ErrReviewChanged) {
			t.Fatalf("canceled across startup switch: %v", err)
		}
	}
	if req := h.book.Request(k); req == nil || req.ID != r.RequestID {
		t.Fatal("lost original pending request")
	}
}

func TestReviewReceiptPinsCLIAccountThroughExecution(t *testing.T) {
	for _, via := range []string{"cli", ViaCLIRetry} {
		t.Run(via, func(t *testing.T) {
			h, first := startTargetReview(t)
			h.finishAndWait(first.ID, ExecResult{Err: errors.New("terminal failure")})
			e := h.engine
			active := &gh.Client{User: "me", Token: "synthetic"}
			if err := e.call(h.ctx, func() error {
				e.watcher = &liveClientWatcher{h.watcher, active}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var target *ReviewTarget
			limit := 0
			if via == ViaCLIRetry {
				target = &ReviewTarget{AttemptID: first.ID, Head: first.Head}
				limit = 800
			}
			r, err := e.RequestReceipt(h.ctx, first.PR, state.ReviewParams{}, via, target)
			if err != nil {
				t.Fatal(err)
			}
			a := h.awaitStarted()
			if a.ID != r.AttemptID || a.RequestID != r.RequestID || r.Account != "me" || requestMaxLines(h.cfg, a) != limit {
				t.Fatalf("wrong receipt or line limit: %+v limit=%d", r, requestMaxLines(h.cfg, a))
			}
			if a.retryBinding == nil {
				t.Fatal("receipt owner was checked in the queue but not bound at dispatch")
			}
			if _, err := a.retryBinding.Bind(h.ctx, active, a.Me); err != nil {
				t.Fatal(err)
			}
			swapped := &gh.Client{User: "other", Token: "synthetic-other"}
			if _, err := a.retryBinding.Bind(h.ctx, swapped, a.Me); !errors.Is(err, gh.ErrReadHeld) {
				t.Fatalf("attempt followed a different client: %v", err)
			}
			p, err := e.ReviewRequest(h.ctx, r.RequestID)
			if err != nil || p.Target == nil || p.Target.AttemptID != a.ID || p.Target.RequestID != r.RequestID {
				t.Fatalf("progress %+v %v", p, err)
			}
			if err := e.call(h.ctx, func() error {
				e.watcher = &liveClientWatcher{h.watcher, swapped}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.CancelTarget(h.ctx, first.PR, *p.Target); !errors.Is(err, ErrReviewChanged) {
				t.Fatalf("cancel crossed account: %v", err)
			}
			if err := e.call(h.ctx, func() error {
				e.watcher = &liveClientWatcher{h.watcher, active}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.CancelTarget(h.ctx, first.PR, *p.Target); err != nil {
				t.Fatal(err)
			}
			h.exec.waitCanceled(t, a.ID)
			if got := h.finishAndWait(a.ID, ExecResult{Err: errors.New("canceled")}); got.Outcome != state.OutcomeStopped {
				t.Fatalf("canceled outcome %s", got.Outcome)
			}
		})
	}
}

func TestCLIConditionalRetryRejectsChangedSourceAndAccount(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{{Me: "me"}}
	h.start()
	defer h.stop()
	h.releasePoll()
	e, k := h.engine, state.NewPRKey("o", "r", 1)
	params := state.ReviewParams{Model: "m"}
	r, err := e.RequestReceipt(h.ctx, k, params, "cli", nil)
	if err != nil {
		t.Fatal(err)
	}
	a := h.awaitStarted()
	h.finishAndWait(a.ID, ExecResult{Err: errors.New("failed")})
	target := ReviewTarget{AttemptID: a.ID, RequestID: r.RequestID}
	refuse := func(tgt ReviewTarget, p state.ReviewParams) {
		t.Helper()
		if _, err := e.RequestReceipt(h.ctx, k, p, ViaCLIRetry, &tgt); !errors.Is(err, ErrReviewChanged) {
			t.Fatalf("retried %+v %+v: %v", tgt, p, err)
		}
	}
	refuse(ReviewTarget{AttemptID: a.ID}, params)
	refuse(target, state.ReviewParams{Full: true})
	if err = e.call(h.ctx, func() error { e.me = "other"; return nil }); err != nil {
		t.Fatal(err)
	}
	refuse(target, params)
	if err = e.call(h.ctx, func() error { e.me = "me"; return nil }); err != nil {
		t.Fatal(err)
	}
	next, err := e.RequestReceipt(h.ctx, k, params, ViaCLIRetry, &target)
	if err != nil || next.RequestID == r.RequestID || next.AttemptID == "" {
		t.Fatalf("retry %+v %v", next, err)
	}
	b := h.awaitStarted()
	same, err := e.RequestReceipt(h.ctx, k, params, ViaCLIRetry, &target)
	if err != nil || !same.Reused || same.RequestID != next.RequestID || same.AttemptID != b.ID {
		t.Fatalf("duplicate retry %+v %v", same, err)
	}
	params.Fresh = true
	refuse(target, params)
	h.finishAndWait(b.ID, ExecResult{})
	other, err := e.RequestReceipt(h.ctx, k, params, "cli", nil)
	if err != nil {
		t.Fatal(err)
	}
	c := h.awaitStarted()
	refuse(target, params)
	if req := h.book.Request(k); req == nil || req.ID != other.RequestID {
		t.Fatalf("replaced another request: %+v", req)
	}
	h.finishAndWait(c.ID, ExecResult{})
}
