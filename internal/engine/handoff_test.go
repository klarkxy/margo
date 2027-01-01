package engine

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func reopenHandoff(t *testing.T, old *harness) *harness {
	t.Helper()
	h := newHarness(t)
	h.clock.now = old.clock.Now()
	h.cfg = old.cfg
	h.dir, h.store = old.dir, old.store
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	h.book, h.engine.book, h.engine.store = book, book, h.store
	return h
}

func TestHandoffReplacementKeepsOwnFreshRequest(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "old"}, "cli"); err != nil {
		t.Fatal(err)
	}
	old := h.awaitStarted()
	// The clock has not advanced. Only the request ID distinguishes the runs.
	params := state.ReviewParams{Model: "new", Fresh: true}
	if _, err := h.engine.Request(h.ctx, key, params, "cli"); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, old.ID)
	req := h.book.Request(key)
	if req == nil || req.ID == old.RequestID {
		t.Fatalf("missing replacement: %+v", req)
	}
	if err := h.engine.BeginHandoff(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.exec.finish(old.ID, ExecResult{Err: context.Canceled})
	h.stop()
	r := reopenHandoff(t, h)
	r.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
	r.start()
	defer r.stop()
	r.releasePoll()
	next := r.awaitStarted()
	if v, ok := r.engine.Attempt(old.ID); !ok || v.Outcome != state.OutcomeSuperseded {
		t.Fatalf("lost supersession: %+v", v)
	}
	if next.RequestID != req.ID || next.Trigger != policy.TriggerManual || next.Params != params || next.Retry != 0 {
		t.Fatalf("replacement inherited the interrupted run: %+v", next)
	}
	r.finishAndWait(next.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc")})
	if r.book.Request(key) != nil {
		t.Fatal("replacement not consumed")
	}
}

func TestHandoffBatchResumesOnlyLiveClaim(t *testing.T) {
	for _, mode := range []string{"resume", "partial", "failed recheck", "success", "stopped"} {
		t.Run(mode, func(t *testing.T) {
			q := newPrepareQueue(t, nil, false)
			q.online.Store(true)
			c := seedBatch(t, q.harness, 1)
			if _, err := q.engine.CommitBatchRetry(q.ctx, c); err != nil {
				t.Fatal(err)
			}
			a := q.awaitStarted()
			if a.Trigger != policy.TriggerBatchRetry || a.RequestID == "" || a.Params.Fresh {
				t.Fatalf("wrong original attempt: %+v", a)
			}
			if mode == "stopped" {
				if _, err := q.engine.StopBatchRetry(q.ctx, c.BatchID); err != nil {
					t.Fatal(err)
				}
			}
			if err := q.engine.BeginHandoff(q.ctx); err != nil {
				t.Fatal(err)
			}
			q.exec.waitCanceled(t, a.ID)
			result := ExecResult{Err: context.Canceled}
			if mode == "partial" || mode == "failed recheck" || mode == "success" {
				result = ExecResult{Draft: draftFor("o", "bad", 2, "abc")}
				switch mode {
				case "partial":
					result.Draft.Coverage = &store.CoverageSummary{Status: store.CoveragePartial}
				case "failed recheck":
					result.Draft.Rechecks = []finding.Recheck{{ID: "incomplete", ExecutionFailed: true}}
				}
			}
			q.exec.finish(a.ID, result)
			q.stop()
			wantOutcome := state.OutcomeInterrupted
			if mode == "success" {
				wantOutcome = state.OutcomeSucceeded
			}
			v, ok := q.engine.Attempt(a.ID)
			if !ok || v.Outcome != wantOutcome || (v.DraftID != "") != (mode == "success") || len(q.publisher.posts) != 0 {
				t.Fatalf("unexpected handoff result: %+v", v)
			}
			h := reopenHandoff(t, q.harness)
			h.engine.executor = queueExecutor{h.exec, q.checks.GitHub()}
			h.engine.watcher = localReads{h.watcher, q.checks.GitHub()}
			h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad", openPull(2, "me", "abc"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			p, err := h.engine.BatchRetryProgress(h.ctx, c.BatchID)
			if err != nil || len(p.Items) != 1 || p.Items[0].RequestID != a.RequestID {
				t.Fatalf("lost batch: %+v %v", p, err)
			}
			switch mode {
			case "success":
				if !p.Done || p.Items[0].Reason != state.OutcomeSucceeded || h.book.Request(a.PR) != nil {
					t.Fatalf("completed batch replayed: %+v", p)
				}
			case "stopped":
				if !p.Done || !p.Stopped || p.Items[0].Status != "stopped" || h.book.Request(a.PR) != nil {
					t.Fatalf("revived stopped batch: %+v", p)
				}
			default:
				if p.Done || h.book.Request(a.PR) == nil {
					t.Fatalf("prematurely completed: %+v", p)
				}
				h.advance(batchStartInterval)
				next := h.awaitStarted()
				if next.ID == a.ID || next.RequestID != a.RequestID || next.Trigger != a.Trigger || next.ExpectedHead != a.Head || next.Params != a.Params || next.Params.Fresh {
					t.Fatalf("wrong continuation: %+v", next)
				}
				h.finishAndWait(next.ID, ExecResult{Draft: draftFor("o", "bad", 2, "abc")})
				p, err = h.engine.BatchRetryProgress(h.ctx, c.BatchID)
				if err != nil || !p.Done || p.Items[0].Reason != state.OutcomeSucceeded || h.book.Request(a.PR) != nil {
					t.Fatalf("batch did not finish: %+v %v", p, err)
				}
			}
			h.advance(6 * time.Minute)
			h.expectNoStart()
		})
	}
}

func TestHandoffDrainsRunningAndBackgroundPastGrace(t *testing.T) {
	h := newHarness(t)
	h.engine.shutdownGrace = 15 * time.Millisecond
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.AutoPost = true
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "head"))}
	h.engine.bgWG.Add(1)
	release := sync.OnceFunc(h.engine.bgWG.Done)
	h.start()
	defer h.stop()
	defer release()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	if err := h.engine.BeginHandoff(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, a.ID)
	// The service can also cancel its parent after accepting the handoff.
	h.cancel()
	if _, err := h.engine.Request(t.Context(), a.PR, state.ReviewParams{}, "cli"); !errors.Is(err, ErrStopped) {
		t.Fatalf("admitted new request: %v", err)
	}
	if err := h.engine.SetPaused(t.Context(), true); !errors.Is(err, ErrStopped) {
		t.Fatalf("accepted pause: %v", err)
	}
	select {
	case <-h.engine.loopDone:
		t.Fatal("actor left before the interrupted executor returned")
	case <-time.After(4 * h.engine.shutdownGrace):
	}
	// A completion already in transit cannot publish after admission closes.
	h.exec.finish(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "head")})
	select {
	case <-h.engine.loopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("actor did not drain")
	}
	select {
	case err := <-h.done:
		_ = err
		h.stopped = true
		t.Fatal("Run returned with an outstanding background writer")
	case <-time.After(4 * h.engine.shutdownGrace):
	}
	release()
	h.stop()
	v, ok := h.engine.Attempt(a.ID)
	if !ok || v.Outcome != state.OutcomeSucceeded || v.DraftID == "" || v.Publish == nil || v.Publish.Status != PublicationDeferred || v.Publish.Reason != ReasonShutdown || len(h.publisher.posts) != 0 {
		t.Fatalf("late success was lost or published: %+v", v)
	}
	if settings, err := h.store.LoadSettings(); err != nil || settings.Paused {
		t.Fatalf("pause changed: %+v %v", settings, err)
	}
	r := reopenHandoff(t, h)
	if _, err := r.book.LoadDraft(v.DraftID); err != nil {
		t.Fatal(err)
	}
	r.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "head"))}
	r.publisher.postGate = make(chan struct{})
	unblock := sync.OnceFunc(func() { close(r.publisher.postGate) })
	r.start()
	defer r.stop()
	defer unblock()
	r.releasePoll()
	select {
	case id := <-r.publisher.posts:
		if id != v.DraftID {
			t.Fatalf("published %s, want original draft %s", id, v.DraftID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("successor did not publish saved draft")
	}
	if err := r.engine.BeginHandoff(r.ctx); !errors.Is(err, ErrHandoffBusy) || r.engine.pubCtx.Err() != nil {
		t.Fatalf("handoff interrupted publication: %v", err)
	}
	unblock()
	r.waitPubsIdle()
	r.advance(time.Minute)
	r.expectNoStart()
	if restored, ok := r.engine.Attempt(a.ID); !ok || restored.Publish == nil || restored.Publish.ReviewID != 42 || len(r.publisher.posts) != 0 {
		t.Fatalf("missing or duplicate publication: %+v", restored)
	}
	if err := r.engine.BeginHandoff(r.ctx); err != nil {
		t.Fatalf("retry after publication: %v", err)
	}
}

func TestHandoffRejectsUnsafeWritersWithoutCanceling(t *testing.T) {
	h := newHarness(t)
	h.start()
	defer h.stop()
	h.releasePoll()
	key := state.NewPRKey("o", "r", 1)
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	a := h.awaitStarted()
	e := h.engine
	writer, cancel := context.WithCancel(e.bgCtx)
	defer cancel()
	for _, mode := range []string{"reconcile", "reply", "recovery"} {
		if err := e.call(h.ctx, func() error {
			switch mode {
			case "reconcile":
				e.reconciling = true
			case "reply":
				e.replies.writing = map[string]bool{key.FullName(): true}
				e.replies.cancel = cancel
			case "recovery":
				e.recoveryFailed = true
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		err := e.BeginHandoff(h.ctx)
		if err == nil || errors.Is(err, ErrHandoffBusy) != (mode != "recovery") {
			t.Fatalf("%s: %v", mode, err)
		}
		if err := e.call(h.ctx, func() error {
			if e.shutdown || e.handoff || e.pubCtx.Err() != nil || writer.Err() != nil || e.prs[key].running.causeCtx.Err() != nil {
				t.Errorf("%s canceled active work", mode)
			}
			e.reconciling, e.recoveryFailed = false, false
			e.replies.writing, e.replies.cancel = nil, nil
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if err := e.BeginHandoff(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := e.BeginHandoff(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, a.ID)
	h.exec.finish(a.ID, ExecResult{Err: context.Canceled})
}

// Stop at the first direction after the real survey and plan checkpoints.
type handoffReview struct {
	dir                     string
	checkpoints             *review.CheckpointStore
	started                 chan Attempt
	direction               chan struct{}
	surveys, plans, reviews atomic.Int32
}

func (x *handoffReview) Run(ctx context.Context, _ store.Config, a Attempt, _ func(Progress)) ExecResult {
	x.started <- a
	input := &source.ReviewInput{Mode: source.ModePR, Head: "abc", RepoDir: x.dir, Diff: &diff.Set{Files: []*diff.File{{Path: "x.go", Status: diff.StatusModified, Added: 1}}}}
	res, err := review.Run(ctx, review.Options{Input: input, Client: x, Model: "fake", Plan: "survey", Language: "en", Fresh: a.Params.Fresh, Checkpoints: x.checkpoints})
	if err != nil {
		return ExecResult{Err: err}
	}
	d := draftFor("o", "r", 1, "abc")
	d.Findings = res.Findings
	return ExecResult{Draft: d}
}

func (x *handoffReview) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	parts := req.Messages[len(req.Messages)-1].Parts
	task := parts[len(parts)-1].Text
	switch {
	case strings.Contains(task, "survey the change"):
		x.surveys.Add(1)
	case strings.Contains(task, "plan the review"):
		x.plans.Add(1)
	case strings.Contains(task, "review direction") && x.reviews.Add(1) == 1:
		return func(yield func(llm.Event, error) bool) {
			close(x.direction)
			<-ctx.Done()
			yield(llm.Event{}, ctx.Err())
		}
	}
	return (pushRecheckStream{}).Stream(ctx, req)
}

func TestHandoffResumesFreshManualFromCheckpointWhilePaused(t *testing.T) {
	h := newHarness(t)
	x := &handoffReview{dir: t.TempDir(), checkpoints: review.NewCheckpointStore(t.TempDir()), started: make(chan Attempt, 4), direction: make(chan struct{})}
	h.engine.executor = x
	h.start()
	defer h.stop()
	h.releasePoll()
	if err := h.engine.SetPaused(h.ctx, true); err != nil {
		t.Fatal(err)
	}
	k := state.NewPRKey("o", "r", 1)
	params := state.ReviewParams{Model: "provider/m", Fresh: true, Full: true}
	id, err := h.engine.Request(h.ctx, k, params, "cli")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-x.direction:
	case <-time.After(5 * time.Second):
		t.Fatalf("direction not reached: %+v", h.engine.Snapshot())
	}
	a := <-x.started
	if a.ID != id || !a.Params.Fresh || a.RequestID == "" {
		t.Fatal(a)
	}
	if err := h.engine.BeginHandoff(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.stop()
	r := reopenHandoff(t, h)
	request := r.book.Request(k)
	if request == nil || request.ID != a.RequestID || request.Params != params {
		t.Fatalf("lost original request: %+v", request)
	}
	r.engine.executor = x
	r.start()
	defer r.stop()
	var next Attempt
	select {
	case next = <-x.started:
	case <-time.After(5 * time.Second):
		t.Fatalf("no resumed attempt: %+v", r.engine.Snapshot())
	}
	params.Fresh = false
	if next.ID == a.ID || next.RequestID != a.RequestID || next.Trigger != policy.TriggerManual || next.Retry != a.Retry || next.Params != params {
		t.Fatalf("incorrect resume: %+v", next)
	}
	if v := r.waitFinish(next.ID); v.Outcome != state.OutcomeSucceeded || v.DraftID == "" {
		t.Fatalf("resume failed: %+v", v)
	}
	if v, ok := r.engine.Attempt(a.ID); !ok || v.Outcome != state.OutcomeInterrupted {
		t.Fatal(v)
	}
	if r.book.Request(k) != nil || x.surveys.Load() != 1 || x.plans.Load() != 1 || x.reviews.Load() != 2 {
		t.Fatalf("checkpoint lost or request left over: %d/%d/%d", x.surveys.Load(), x.plans.Load(), x.reviews.Load())
	}
	if settings, err := r.store.LoadSettings(); err != nil || !settings.Paused {
		t.Fatal("handoff unpaused discovery", err)
	}
}
