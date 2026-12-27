package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func seedBatch(t *testing.T, h *harness, count int) BatchCommit {
	t.Helper()
	e := h.engine
	if err := e.call(h.ctx, func() error {
		for n := 2; n < count+2; n++ {
			k := state.NewPRKey("o", "bad", n)
			ev := state.AttemptEvent{Ev: state.EvPreflightFailed, PR: k.String(), Head: "abc", ID: fmt.Sprintf("%016x", n), At: h.clock.Now(), Trigger: "manual", Stage: "prepare", Outcome: state.OutcomeFailed, ErrorClass: "github_transient", Params: &state.ReviewParams{Model: "model", Fresh: true}}
			e.indexPreflightFailure(e.pr(k), ev)
			if count < 10 {
				if err := h.store.AppendAttempt(ev); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p, err := e.PreviewBatchRetry(h.ctx, BatchFilter{Repo: "o/bad", Stage: "prepare", ErrorType: "github_transient", From: h.clock.Now()})
	if err != nil || p.Verify != count {
		t.Fatalf("preview verify=%d hit=%d skipped=%v err=%v", p.Verify, p.Hits, p.Skipped, err)
	}
	return BatchCommit{PreviewID: p.ID, Account: p.Account, BatchID: "batch-1", All: true}
}

func TestBatchRetryCooldown248(t *testing.T) {
	q := newPrepareQueue(t, map[string]int{"bad": 1}, false)
	q.waitCooldown("o/bad", "repo", time.Minute)
	initial := q.failed.Load()
	q.advance(time.Millisecond)
	c := seedBatch(t, q.harness, 248)
	p, err := q.engine.CommitBatchRetry(q.ctx, c)
	if err != nil || len(p.Items) != 248 {
		t.Fatalf("items=%d err=%v", len(p.Items), err)
	}
	for _, i := range p.Items {
		if i.Status != "deferred" || i.Reason == "" || q.book.Request(i.Key) != nil {
			t.Fatalf("cooldown: %+v", i)
		}
	}
	q.advance(59 * time.Second)
	if n := q.failed.Load() - initial; n != 0 {
		t.Fatalf("extra GETs=%d", n)
	}
	t.Logf("248 deferred, additional GETs=%d, reason=%s", q.failed.Load()-initial, p.Items[0].Reason)
	q.online.Store(true)
	q.advance(time.Second)
	t.Logf("first recovered PR %v, reads %d", q.finishDraft(), q.recovered.Load())
	beforeBatch := q.recovered.Load()
	q.advance(5 * time.Second)
	a := q.awaitStarted()
	if a.Trigger != policy.TriggerBatchRetry || a.Params.Fresh || a.Params.Model != "model" {
		t.Fatal(a)
	}
	t.Logf("batch %v reads %d", a.PR, q.recovered.Load())
	q.advance(4 * time.Second)
	if q.recovered.Load()-beforeBatch != 1 {
		t.Fatalf("recovery GETs=%d", q.recovered.Load())
	}
	if _, err = q.engine.StopBatchRetry(q.ctx, c.BatchID); err != nil {
		t.Fatal(err)
	}
	if err := q.engine.call(q.ctx, func() error { q.engine.me = "other"; return nil }); err != nil {
		t.Fatal(err)
	}
	if other, err := q.engine.ActiveBatchRetries(q.ctx); err != nil || other.Account != "other" || len(other.IDs) != 0 {
		t.Fatalf("cross-account discovery: %+v, %v", other, err)
	}
	if err := q.engine.call(q.ctx, func() error { q.engine.me = c.Account; return nil }); err != nil {
		t.Fatal(err)
	}
	index, err := q.engine.ActiveBatchRetries(q.ctx)
	if err != nil || len(index.IDs) != 1 || index.IDs[0] != c.BatchID {
		t.Fatalf("stop hid a running job: %+v, %v", index, err)
	}
	q.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "bad", a.PR.Number, "abc")})
	if index, err = q.engine.ActiveBatchRetries(q.ctx); err != nil || len(index.IDs) != 0 {
		t.Fatalf("finished batch still active: %+v, %v", index, err)
	}
	p, err = q.engine.BatchRetryProgress(q.ctx, c.BatchID)
	if err != nil || !p.Done || p.Items[0].Status != "finished" || p.Items[1].Status != "stopped" {
		t.Fatalf("after stop: %v %+v", err, p.Items[:2])
	}
}

func TestBatchRetryRestartAndPartialFailure(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
	h.start()
	defer h.stop()
	h.releasePoll()
	c := seedBatch(t, h, 2)
	if err := os.MkdirAll(filepath.Join(h.dir, "prs", "o~bad~3.json"), 0700); err != nil {
		t.Fatal(err)
	}
	p, err := h.engine.CommitBatchRetry(h.ctx, c)
	if err != nil || p.Items[0].Status != "error" {
		t.Fatalf("partial: %+v %v", p, err)
	}
	h.advance(5 * time.Second)
	i := p.Items[1]
	if r := h.book.Request(i.Key); r == nil || r.ID != i.RequestID {
		t.Fatalf("missing request %+v", r)
	}
	h.stop()
	h2 := newHarness(t)
	h2.engine.store = h.store
	book, err := state.OpenBook(h.store, h2.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	h2.engine.book = book
	h2.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
	h2.start()
	defer h2.stop()
	h2.releasePoll()
	index, err := h2.engine.ActiveBatchRetries(h2.ctx)
	if err != nil || index.Account != c.Account || len(index.IDs) != 1 || index.IDs[0] != c.BatchID {
		t.Fatalf("recovered batch not discoverable: %+v, %v", index, err)
	}
	replay, err := h2.engine.CommitBatchRetry(h2.ctx, c)
	if err != nil || replay.Items[0].Status != "error" || replay.Items[1].RequestID != i.RequestID {
		t.Fatalf("restart: %+v %v", replay, err)
	}
	if r := book.Request(i.Key); r == nil || r.ID != i.RequestID {
		t.Fatalf("replaced: %+v", r)
	}
	if _, err = h2.engine.Request(h2.ctx, i.Key, state.ReviewParams{}, "tray"); err != nil {
		t.Fatal(err)
	}
	if _, err = h2.engine.StopBatchRetry(h2.ctx, c.BatchID); err != nil {
		t.Fatal(err)
	}
	if r := book.Request(i.Key); r == nil || r.Via != "tray" {
		t.Fatalf("stop touched replacement: %+v", r)
	}
}

func TestBatchRetryRevalidate(t *testing.T) {
	q := newPrepareQueue(t, nil, false)
	e := q.engine
	c := seedBatch(t, q.harness, 1)
	if err := e.call(q.ctx, func() error { e.me = "other"; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CommitBatchRetry(q.ctx, c); !errors.Is(err, ErrBatchConflict) {
		t.Fatal(err)
	}
	if err := e.call(q.ctx, func() error { e.me = "me"; return nil }); err != nil {
		t.Fatal(err)
	}
	q.online.Store(true)
	k := state.NewPRKey("o", "bad", 2)
	if _, err := e.Request(q.ctx, k, state.ReviewParams{}, "tray"); err != nil {
		t.Fatal(err)
	}
	a := q.awaitStarted()
	p, err := e.CommitBatchRetry(q.ctx, c)
	if err != nil || p.Items[0].Reason != "running" {
		t.Fatalf("recheck: %+v %v", p, err)
	}
	if v := q.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "bad", 2, "abc")}); v.Outcome != state.OutcomeSucceeded {
		t.Fatalf("replacement canceled: %+v", v)
	}
}

func TestBatchRetryInterruptedDoesNotReplay(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		retry         int
		batch         bool
	}{
		{"manual_control", "manual", policy.MaxRetries, false},
		{"manual_interrupted", "manual", policy.MaxRetries, true},
		{"exhausted_watch", "watch", policy.MaxRetries, true},
		{"pending_watch", "watch", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			now := h.clock.Now()
			k := state.NewPRKey("o", "bad", 2)
			req := state.Request{ID: "claimed", Head: "abc", BatchAccount: "me", BatchAttemptID: "failure", Via: "batch_retry", RequestedAt: now}
			c := BatchCommit{Account: "me", All: true, PreviewID: "saved", BatchID: "once"}
			failedAt := now.Add(-20 * time.Second)
			events := []state.AttemptEvent{
				{Ev: state.EvStarted, ID: req.BatchAttemptID, At: failedAt.Add(-time.Minute), PR: k.String(), Head: req.Head, Trigger: tc.trigger, Retry: tc.retry},
				{Ev: state.EvFinished, ID: req.BatchAttemptID, At: failedAt, PR: k.String(), Head: req.Head, Outcome: state.OutcomeFailed, ErrorClass: "github_transient"},
			}
			if tc.batch {
				if err := h.book.SetRequest(k, req); err != nil {
					t.Fatal(err)
				}
				if err := h.engine.saveBatch(&retryBatch{Commit: c, Items: []BatchItem{{Key: k, Head: req.Head, Status: "queued", RequestID: req.ID, AttemptID: req.BatchAttemptID}}}); err != nil {
					t.Fatal(err)
				}
				events = append(events, state.AttemptEvent{Ev: state.EvStarted, ID: "started", At: now, PR: k.String(), Head: req.Head, RequestID: req.ID, Trigger: req.Via})
			}
			for _, ev := range events {
				if err := h.store.AppendAttempt(ev); err != nil {
					t.Fatal(err)
				}
			}
			h.cfg.Watch.AutoPost = true
			h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad", openPull(2, "me", "abc")), pullResult("o/bad", "o", "bad", openPull(2, "me", "def"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			if tc.batch {
				p, err := h.engine.CommitBatchRetry(h.ctx, c)
				if err != nil || !p.Done || p.Items[0].Reason != state.OutcomeInterrupted || h.book.Request(k) != nil {
					t.Fatalf("recovered: %+v %v", p, err)
				}
				v, ok := h.engine.Attempt("started")
				if !ok || v.Trigger != policy.TriggerBatchRetry {
					t.Fatalf("trigger changed: %+v", v)
				}
			}
			if tc.retry == 0 {
				h.advance(failedAt.Add(policy.Backoff(1)).Sub(now) - time.Millisecond)
				h.expectNoStart()
				h.advance(time.Millisecond)
				if a := h.awaitStarted(); a.Trigger != policy.TriggerWatch || a.Retry != 1 || a.RequestID != "" {
					t.Fatal(a)
				}
				return
			}
			h.advance(6 * time.Minute)
			select {
			case a := <-h.exec.started:
				t.Errorf("extra start %s retry=%d", a.Trigger, a.Retry)
				h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "bad", 2, "abc")})
			case <-time.After(200 * time.Millisecond):
			}
			select {
			case id := <-h.publisher.posts:
				t.Fatalf("unexpected publish %s", id)
			case <-time.After(50 * time.Millisecond):
			}
			h.advance(4 * time.Minute)
			h.releasePoll()
			h.advance(5 * time.Minute)
			if next := h.awaitStarted(); next.Head != "def" || next.Trigger != policy.TriggerWatch || next.Retry != 0 {
				t.Fatal(next)
			}
		})
	}
}

func TestBatchRetryExpiryAndReservation(t *testing.T) {
	q := newPrepareQueue(t, nil, false)
	e := q.engine
	c := seedBatch(t, q.harness, 1)
	q.advance(10 * time.Minute)
	if _, err := e.CommitBatchRetry(q.ctx, c); !errors.Is(err, ErrBatchConflict) {
		t.Fatalf("expired: %v", err)
	}
	if err := e.SetPaused(q.ctx, true); err != nil {
		t.Fatal(err)
	}
	p, err := e.PreviewBatchRetry(q.ctx, BatchFilter{})
	if err != nil {
		t.Fatal(err)
	}
	c.PreviewID = p.ID
	if _, err = e.CommitBatchRetry(q.ctx, c); err != nil {
		t.Fatal(err)
	}
	again, err := e.PreviewBatchRetry(q.ctx, BatchFilter{})
	if err != nil || again.Skipped["queued"] != 1 {
		t.Fatalf("reserved: %+v %v", again, err)
	}
}

func TestBatchRetryTerminalAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, outcome string
		retry                  int
	}{
		{"exhausted", "watch", state.OutcomeFailed, policy.MaxRetries},
		{"no_watch", "manual", state.OutcomeFailed, 0},
		{"private_draft", "watch", state.OutcomeSucceeded, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome := tc.outcome
			q := newPrepareQueue(t, nil, false)
			q.online.Store(true)
			k := state.NewPRKey("o", "bad", 2)
			ev := state.AttemptEvent{Ev: state.EvPreflightFailed, ID: "prior", PR: k.String(), Head: "abc", At: q.clock.Now().Add(-time.Hour), Trigger: tc.trigger, Retry: tc.retry, Outcome: state.OutcomeFailed, ErrorClass: "github_transient"}
			if err := q.engine.call(q.ctx, func() error {
				q.engine.cfg.Watch.AutoPost = true
				if err := q.store.AppendAttempt(ev); err != nil {
					return err
				}
				q.engine.indexPreflightFailure(q.engine.pr(k), ev)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p, err := q.engine.PreviewBatchRetry(q.ctx, BatchFilter{})
			if err != nil {
				t.Fatal(err)
			}
			c := BatchCommit{PreviewID: p.ID, Account: p.Account, BatchID: "terminal", All: true}
			if _, err = q.engine.CommitBatchRetry(q.ctx, c); err != nil {
				t.Fatal(err)
			}
			a := q.awaitStarted()
			if a.Trigger != policy.TriggerBatchRetry {
				t.Fatal(a)
			}
			result := ExecResult{Err: &gh.APIError{Status: 503}}
			if outcome == state.OutcomeSucceeded {
				result = ExecResult{Draft: draftFor("o", "bad", 2, "abc")}
			}
			v := q.finishAndWait(a.ID, result)
			if v.Outcome != outcome || outcome == state.OutcomeFailed && (v.Publish != nil || v.ErrorClass != policy.ErrClassGitHubTransient) || outcome == state.OutcomeSucceeded && v.DraftID == "" {
				t.Fatal(v)
			}
			if outcome == state.OutcomeSucceeded {
				select {
				case id := <-q.publisher.posts:
					if id != v.DraftID {
						t.Fatalf("published %q, want %q", id, v.DraftID)
					}
				case <-time.After(time.Second):
					t.Fatalf("expected auto-post for succeeded batch retry %s", v.DraftID)
				}
			}
			check := func(h *harness) {
				t.Helper()
				h.advance(6 * time.Minute)
				h.expectNoStart()
				if h.book.Request(k) != nil {
					t.Fatal("request retained")
				}
				select {
				case id := <-h.publisher.posts:
					t.Fatalf("unexpected extra publish %s", id)
				default:
				}
				progress, err := h.engine.BatchRetryProgress(h.ctx, c.BatchID)
				if err != nil || !progress.Done || progress.Items[0].Reason != outcome {
					t.Fatalf("%+v %v", progress, err)
				}
			}
			check(q.harness)
			q.stop()
			h := newHarness(t)
			h.engine.store = q.store
			h.book, err = state.OpenBook(q.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			h.engine.book = h.book
			h.cfg.Watch.AutoPost = true
			h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad", openPull(2, "me", "abc")), pullResult("o/bad", "o", "bad", openPull(2, "me", "def"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			check(h)
			h.advance(4 * time.Minute)
			h.releasePoll()
			h.advance(5 * time.Minute)
			if next := h.awaitStarted(); next.Head != "def" || next.Trigger != policy.TriggerWatch || next.Retry != 0 {
				t.Fatal(next)
			}
		})
	}
}

func TestBatchFailurePreservesWatchDeadline(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			q := newPrepareQueue(t, nil, false)
			q.online.Store(true)
			k := state.NewPRKey("o", "bad", 2)
			ev := state.AttemptEvent{Ev: state.EvPreflightFailed, ID: "initial", PR: k.String(), Head: "abc", At: q.clock.Now().Add(-20 * time.Second), Trigger: "watch", Outcome: state.OutcomeFailed, ErrorClass: "github_transient"}
			if err := q.engine.call(q.ctx, func() error {
				q.engine.cfg.Watch.AutoPost = true
				if err := q.store.AppendAttempt(ev); err != nil {
					return err
				}
				q.engine.indexPreflightFailure(q.engine.pr(k), ev)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p, err := q.engine.PreviewBatchRetry(q.ctx, BatchFilter{})
			if err != nil || p.Verify != 1 {
				t.Fatalf("preview %+v %v", p, err)
			}
			c := BatchCommit{PreviewID: p.ID, Account: p.Account, BatchID: "pending", All: true}
			if _, err = q.engine.CommitBatchRetry(q.ctx, c); err != nil {
				t.Fatal(err)
			}
			a := q.awaitStarted()
			if a.Trigger != policy.TriggerBatchRetry {
				t.Fatal(a)
			}
			v := q.finishAndWait(a.ID, ExecResult{Err: &gh.APIError{Status: 503}})
			if v.ErrorClass != policy.ErrClassGitHubTransient || v.Publish != nil || q.book.Request(k) != nil {
				t.Fatal(v)
			}
			h := q.harness
			if restart {
				q.stop()
				h = newHarness(t)
				h.engine.store = q.store
				h.book, err = state.OpenBook(q.store, h.clock.Now)
				if err != nil {
					t.Fatal(err)
				}
				h.engine.book = h.book
				h.cfg.Watch.AutoPost = true
				h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad", openPull(2, "me", "abc"))}
				h.start()
				defer h.stop()
				h.releasePoll()
			}
			due := ev.At.Add(policy.Backoff(1))
			h.advance(due.Sub(h.clock.Now()) - time.Millisecond)
			h.expectNoStart()
			if h.book.Request(k) != nil {
				t.Fatal("request retained")
			}
			select {
			case id := <-h.publisher.posts:
				t.Fatalf("batch published %s", id)
			default:
			}
			h.advance(time.Millisecond)
			if next := h.awaitStarted(); next.Trigger != policy.TriggerWatch || next.Retry != 1 || next.RequestID != "" || next.Head != "abc" {
				t.Fatal(next)
			}
		})
	}
}

func TestBatchSkipSaveFailure(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("items=%d", count), func(t *testing.T) {
			h := newHarness(t)
			h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
			h.start()
			defer h.stop()
			h.releasePoll()
			c := seedBatch(t, h, count)
			e := h.engine
			if err := e.call(h.ctx, func() error { e.nextBatch = h.clock.Now().Add(batchStartInterval); return nil }); err != nil {
				t.Fatal(err)
			}
			p, err := e.CommitBatchRetry(h.ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			first := p.Items[0].Key
			if err = h.book.SetRequest(first, state.Request{ID: "other", Via: "tray", RequestedAt: h.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			// Block only the batch file's atomic replacement on the first pump.
			path := filepath.Join(h.dir, "retry-"+c.PreviewID+".json")
			if err = os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
			if err = os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			h.advance(batchStartInterval)
			if err = os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err = os.Rename(path+".saved", path); err != nil {
				t.Fatal(err)
			}
			pending, err := e.BatchRetryProgress(h.ctx, c.BatchID)
			if err != nil {
				t.Fatal(err)
			}
			if pending.Done || pending.Items[0].Status != "deferred" || pending.Items[0].Reason != "storage" {
				t.Errorf("failed save exposed status=%s done=%v", pending.Items[0].Status, pending.Done)
			}
			if count == 2 && h.book.Request(p.Items[1].Key) != nil {
				t.Fatal("queued before durable receipt")
			}
			if err = h.book.ClearRequest(first); err != nil {
				t.Fatal(err)
			}
			h.advance(batchStartInterval)
			check := func(h *harness) {
				t.Helper()
				got, err := h.engine.CommitBatchRetry(h.ctx, c)
				if err != nil {
					t.Fatal(err)
				}
				if got.Items[0].Status != "skipped" || got.Items[0].Reason != "queued" || h.book.Request(first) != nil || got.Done != (count == 1) {
					t.Fatalf("skip not retained: %+v", got)
				}
				if count == 2 {
					if r := h.book.Request(p.Items[1].Key); r == nil || r.ID != p.Items[1].RequestID {
						t.Fatalf("second request: %+v", r)
					}
				}
			}
			check(h)
			h.stop()
			h2 := newHarness(t)
			h2.engine.store = h.store
			h2.book, err = state.OpenBook(h.store, h2.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			h2.engine.book = h2.book
			h2.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
			h2.start()
			defer h2.stop()
			h2.releasePoll()
			h2.advance(2 * batchStartInterval)
			check(h2)
		})
	}
}
