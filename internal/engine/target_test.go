package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type targetExecutor struct{ *fakeExecutor }

func (x targetExecutor) RunRecheck(ctx context.Context, cfg store.Config, a Attempt, q followup.Recheck) ExecResult {
	a.RequestID = q.FindingID
	return x.Run(ctx, cfg, a, func(Progress) {})
}

func TestTargetDispatch(t *testing.T) {
	for _, scenario := range []string{"rebutted", "timeout", "late", "push", "cancel", "restart", "debounce"} {
		t.Run(scenario, func(t *testing.T) {
			h, _, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() {
				e.executor = targetExecutor{h.exec}
				e.settings.PerHour = 1
				if scenario == "debounce" {
					e.prs[k].decision = policy.Decision{Action: policy.ActionWait, Reason: policy.ReasonDebounce}
				}
				if scenario == "timeout" {
					e.settings.JobTimeout = 100 * time.Millisecond
				}
			})
			scan(1)
			if scenario == "debounce" {
				h.expectNoStart()
				actor(func() {
					if len(e.pendingRechecks(k)) != 2 {
						t.Error("debounce discarded evidence")
					}
				})
				return
			}
			a := h.awaitStarted()
			if a.Trigger != triggerRecheck || a.RequestID != "f2" || a.ExpectedHead != "same" {
				t.Fatal(a)
			}
			result := ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckRebutted, Note: "guard a.go:1"}}, Usage: &state.Usage{Output: 17}}
			switch scenario {
			case "timeout":
				h.exec.waitCanceled(t, a.ID)
				result.Err = context.DeadlineExceeded
			case "late":
				scan(3)
			case "push":
				actor(func() { pr := e.prs[k]; pr.obs.HeadSHA = "next"; e.applyDecision(pr, policy.Decision{}, h.clock.Now()) })
				h.exec.waitCanceled(t, a.ID)
			case "cancel":
				if err := e.Cancel(t.Context(), k); err != nil {
					t.Fatal(err)
				}
				h.exec.waitCanceled(t, a.ID)
			case "restart":
				actor(func() { e.beginShutdown() })
				h.exec.waitCanceled(t, a.ID)
			}
			v := h.finishAndWait(a.ID, result)
			if scenario == "timeout" && v.Outcome != state.OutcomeTimedOut {
				t.Fatal(v)
			}
			if scenario == "restart" {
				<-e.loopDone
			}
			book, err := state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "cancel" {
				if book.CanceledHead(k) != "" {
					t.Fatal("target canceled the whole pull")
				}
				actor(func() {
					if got := e.pendingRechecks(k); len(got) != 1 || got[0].FindingID != "f1" {
						t.Error("canceled request still queued")
					}
				})
			}
			doc := book.PublishedPR(k)
			if len(doc.Drafts) != 1 || len(doc.Findings) != 2 || len(h.publisher.posts) != 0 || book.HasPendingDraft(k) != (scenario == "rebutted") {
				t.Fatal(doc)
			}
			for _, r := range doc.Findings {
				want := store.PRFindingOpen
				if scenario == "rebutted" && r.Finding.ID == "f2" {
					want = store.PRFindingRebutted
				}
				if r.Status != want {
					t.Fatalf("%s got %s want %s, attempt %+v", r.Finding.ID, r.Status, want, v)
				}
			}
			if scenario == "restart" {
				restarted, err := New(Options{Store: h.store, Book: book, Watcher: e.watcher, Executor: e.executor, Clock: h.clock, LoadConfig: e.loadConfig})
				if err != nil {
					t.Fatal(err)
				}
				defer restarted.bgCancel()
				defer restarted.pubCancel()
				if restarted.recoverStartup(t.Context()) != "ready" || len(restarted.prs[k].summaries) != 0 || restarted.lastFinished(k) != nil || len(restarted.watchStarts) != 1 {
					t.Fatal("incorrect replay of target journal")
				}
				if global, repo := restarted.dailyTokenUsage(h.clock.Now(), k.FullName()); global != 17 || repo != 17 {
					t.Fatalf("restart usage = %d/%d", global, repo)
				}
				restarted.me = "me"
				if len(restarted.pendingRechecks(k)) != 2 {
					t.Fatal("lost canceled trigger on reopen")
				}
				return
			}
			actor(func() {
				if len(e.prs[k].summaries) != 0 || e.lastFinished(k) != nil {
					t.Error("target advanced whole review")
				}
				if global, repo := e.dailyTokenUsage(h.clock.Now(), "o/r"); global != 17 || repo != 17 {
					t.Error(global, repo)
				}
				if scenario == "push" {
					pr := e.prs[k]
					pr.decision = policy.Decision{Trigger: policy.TriggerWatch, Head: "next"}
					e.startAttempt(pr, h.clock.Now(), nil)
				}
			})
			if scenario == "push" {
				next := h.awaitStarted()
				if next.Trigger != policy.TriggerWatch || len(next.Pending) != 2 {
					t.Fatal(next)
				}
				h.finishAndWait(next.ID, ExecResult{Draft: &store.Draft{ID: "next", Owner: "o", Repo: "r", Number: 7, HeadSHA: "next", Rechecks: result.Rechecks}})
				actor(func() {
					if pending := e.pendingRechecks(k); len(pending) != 1 || pending[0].FindingID != "f1" {
						t.Errorf("pending %+v", pending)
					}
				})
			}
			if scenario == "rebutted" {
				if len(book.PendingAttemptFinishes()) != 0 {
					t.Fatal("journaled target was not acknowledged")
				}
				s, err := e.RecheckByComment(t.Context(), k, 21)
				if err != nil || s.Result == nil || s.Result.Note != "guard a.go:1" {
					t.Fatal(s, err)
				}
			}
			h.expectNoStart()
		})
	}
}

func TestTargetKeyUTC(t *testing.T) {
	at := time.Now()
	q := followup.Recheck{Triggers: []followup.Trigger{{UpdatedAt: at}}}
	a := targetKey(q)
	q.Triggers[0].UpdatedAt = at.In(time.FixedZone("offset", 8*3600))
	if a != targetKey(q) || a.UpdatedAt.Location() != time.UTC {
		t.Fatal("same trigger instant yielded distinct keys")
	}
}

func TestTargetPreflight(t *testing.T) {
	h, _, actor, scan := setupRecheckInbox(t)
	k := state.NewPRKey("o", "r", 7)
	scan(0)
	scan(1)
	actor(func() {
		e := h.engine
		e.executor = targetExecutor{h.exec}
		pr := e.prs[k]
		pr.decision = policy.Decision{Action: policy.ActionRun, Trigger: policy.TriggerWatch, Head: pr.obs.HeadSHA}
		pr.ready = false
		pr.detail = &detailRead{cancel: func() {}}
		e.preparing = map[string]*detailRead{k.FullName(): pr.detail}
		e.dispatch(h.clock.Now())
		if pr.running != nil || len(pr.rechecks) != 2 || len(e.watchStarts) != 0 {
			t.Error("target took the due review's slot during preflight")
			return
		}
		delete(e.preparing, k.FullName())
		pr.detail = nil
		e.startAttempt(pr, h.clock.Now(), nil)
	})
	a := h.awaitStarted()
	if a.Trigger != policy.TriggerWatch || len(a.Pending) != 2 {
		t.Errorf("handoff trigger=%s pending=%d", a.Trigger, len(a.Pending))
	}
	h.finishAndWait(a.ID, ExecResult{Draft: &store.Draft{ID: "due", Owner: "o", Repo: "r", Number: 7, HeadSHA: "same", Rechecks: []finding.Recheck{{ID: "f1", Status: finding.RecheckOpen}, {ID: "f2", Status: finding.RecheckUnclear}}}})
	h.expectNoStart()
}

func TestTargetInboxInterleaving(t *testing.T) {
	for _, status := range []string{finding.RecheckResolved, finding.RecheckRebutted} {
		t.Run(status, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			h, _, actor, scan := setupRecheckInbox(t, func() {})
			defer unblock()
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() { e.executor = targetExecutor{h.exec}; e.settings.PerHour = 1 })
			scan(1)
			a := h.awaitStarted()
			before := e.book.PublishedPR(k)
			actor(func() {
				pause := sync.OnceFunc(func() { close(entered); <-release })
				e.replies.onCommit = func(string) { pause() }
			})
			done := make(chan struct{})
			go func() { defer close(done); scan(3) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("new command never reached local commit")
			}
			// Deliver the old completion synchronously while QueueRechecks owns a live
			// snapshot but has not yet checkpointed comment 22.
			actor(func() {
				e.finishAttempt(k, a.ID, ExecResult{Rechecks: []finding.Recheck{{ID: a.RequestID, Status: status, Note: "guard a.go:1"}}, Usage: &state.Usage{Output: 17}})
			})
			unblock()
			<-done
			h.exec.finish(a.ID, ExecResult{Err: context.Canceled})
			if v := h.waitFinish(a.ID); v.Outcome != state.OutcomeSuperseded {
				t.Errorf("old outcome = %s", v.Outcome)
			}
			if !reflect.DeepEqual(before, e.book.PublishedPR(k)) {
				t.Error("old result changed findings or published baseline")
			}
			actor(func() {
				pending := e.pendingRechecks(k)
				found := false
				for _, q := range pending {
					if q.FindingID == a.RequestID && targetKey(q).CommentID == 22 {
						found = true
					}
				}
				if !found {
					t.Error("new trigger ineligible")
				}
				if global, repo := e.dailyTokenUsage(h.clock.Now(), k.FullName()); global != 17 || repo != 17 {
					t.Errorf("usage = %d/%d", global, repo)
				}
			})
			assertSingleFinishedEvent(t, h.store, a.ID)
		})
	}
}

func TestTargetFinishReplay(t *testing.T) {
	for _, window := range []string{"before_append", "before_ack"} {
		t.Run(window, func(t *testing.T) {
			h, _, actor, scan := setupRecheckInbox(t)
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() {
				h.engine.executor = targetExecutor{h.exec}
				h.engine.settings.PerHour = 1
				h.engine.publishSnapshot("ready")
			})
			scan(1)
			a := h.awaitStarted()
			journal := filepath.Join(h.store.Dir(), "attempts", h.clock.Now().UTC().Format("2006-01")+".jsonl")
			if err := os.Rename(journal, journal+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(journal, 0700); err != nil {
				t.Fatal(err)
			}
			v := h.finishAndWait(a.ID, ExecResult{Rechecks: []finding.Recheck{{ID: a.RequestID, Status: finding.RecheckOpen}}, Usage: &state.Usage{Output: 17}})
			if v.Outcome != state.OutcomeInterrupted {
				t.Fatal(v)
			}
			if got := h.engine.Snapshot().Readiness; got != "recovery_failed" {
				t.Errorf("readiness = %s after journal failure", got)
			}
			actor(func() {
				e := h.engine
				e.settings.PerHour = 0
				e.dispatch(h.clock.Now())
				e.dispatchRechecks([]state.PRKey{k}, h.clock.Now())
				if e.prs[k].running != nil || len(e.watchStarts) != 1 {
					t.Error("dispatch continued after journal failure")
				}
			})
			h.cancel()
			<-h.engine.loopDone
			h.engine.bgWG.Wait()
			if err := os.Remove(journal); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(journal+".saved", journal); err != nil {
				t.Fatal(err)
			}
			if window == "before_ack" {
				pending := h.engine.book.PendingAttemptFinishes()
				if len(pending) != 1 {
					t.Fatalf("pending finishes = %d", len(pending))
				}
				if err := h.store.AppendAttempt(pending[0]); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				recovered, book := recoverFinishForTest(t, h)
				if global, repo := recovered.dailyTokenUsage(h.clock.Now(), k.FullName()); global != 17 || repo != 17 {
					t.Fatalf("replayed usage = %d/%d", global, repo)
				}
				if got, ok := recovered.attemptByID(a.ID); !ok || got.Outcome != state.OutcomeSucceeded || got.DraftID == "" || recovered.lastFinished(k) != nil {
					t.Fatal(got)
				}
				if len(book.PendingAttemptFinishes()) != 0 {
					t.Fatal("unacknowledged finish")
				}
				recovered.watcher = h.engine.watcher
				recovered.me = "me"
				if pending := recovered.pendingRechecks(k); len(pending) != 1 || pending[0].FindingID == a.RequestID {
					t.Fatal("consumption was lost")
				}
				assertSingleFinishedEvent(t, h.store, a.ID)
			}
		})
	}
}

func TestTargetDelayedAuthorization(t *testing.T) {
	for _, phase := range []string{"before_dispatch", "during_attempt"} {
		t.Run(phase, func(t *testing.T) {
			h, c, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			before := e.book.PublishedPR(k)
			enable := func() { e.executor = targetExecutor{h.exec} }
			if phase == "during_attempt" {
				actor(enable)
			}
			scan(5)
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			if err != nil || len(b.Pending[29]) == 0 || len(b.Rechecks) != 1 || b.Rechecks[0].ID != 25 {
				t.Fatalf("initial inbox %+v %v", b.Rechecks, err)
			}
			if phase == "before_dispatch" {
				actor(enable)
			}
			scan(6)
			b, err = followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			if err != nil || len(b.Rechecks) != 2 || len(b.Pending[29]) != 0 {
				t.Fatalf("retried inbox %+v %v", b.Rechecks, err)
			}
			a := h.awaitStarted()
			actor(func() {
				if q := e.prs[k].running.target.request; q.ID != 25 {
					t.Errorf("dispatched %d instead of 25", q.ID)
				}
			})
			if b.Rechecks[0].ID != 25 || b.Rechecks[1].ID != 29 {
				t.Fatal("expected newer request persisted first")
			}
			keys := consumedRechecks(Attempt{Pending: b.Rechecks}, store.Draft{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}})
			if len(keys) != 1 || keys[0].CommentID != 25 {
				t.Fatalf("push watermark %+v", keys)
			}
			result := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "new evidence"}
			v := h.finishAndWait(a.ID, ExecResult{Rechecks: []finding.Recheck{result}, Usage: &state.Usage{Output: 17}})
			if v.Outcome != state.OutcomeSucceeded {
				t.Errorf("new result %s", v.Outcome)
			}
			q, _ := b.Request(25)
			if got, ok := e.book.RecheckResult(k, targetKey(q)); !ok || got != result {
				t.Error("new result lost")
			}
			after := e.book.PublishedPR(k)
			if !reflect.DeepEqual(before.Drafts, after.Drafts) || !reflect.DeepEqual(before.Findings[0], after.Findings[0]) {
				t.Fatal("baseline or other blocker changed")
			}
			actor(func() {
				if len(e.pendingRechecks(k)) != 0 || len(e.watchStarts) != 1 {
					t.Error("older trigger remained eligible")
				}
				if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 17 || r != 17 {
					t.Error(g, r)
				}
			})
			assertSingleFinishedEvent(t, h.store, a.ID)
			h.expectNoStart()
		})
	}
}
func TestTargetMergedVersion(t *testing.T) {
	at := time.Now().UTC()
	q := followup.Recheck{Triggers: []followup.Trigger{{CommentID: 25, UpdatedAt: at}, {CommentID: 24, UpdatedAt: at}, {CommentID: 29, UpdatedAt: at.Add(-time.Minute)}}}
	if got := targetKey(q).CommentID; got != 25 {
		t.Fatalf("merged version = %d", got)
	}
}

func TestReplyWriterPushHandoff(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	h, _, actor, scan := setupRecheckInbox(t, func() {})
	defer unblock()
	e := h.engine
	k := state.NewPRKey("o", "r", 7)
	scan(0)
	actor(func() {
		e.executor = targetExecutor{h.exec}
		pause := sync.OnceFunc(func() { close(entered); <-release })
		e.replies.onCommit = func(string) { pause() }
	})
	done := make(chan struct{})
	go func() { defer close(done); scan(7) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("local commit never started")
	}
	actor(func() {
		pr := e.prs[k]
		pr.obs.HeadSHA = "next"
		pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
		e.decideAndDispatch([]state.PRKey{k})
		if !pr.ready || pr.running != nil || len(e.watchStarts) != 0 {
			t.Errorf("review did not wait for inbox: %+v", pr.decision)
		}
	})
	unblock()
	<-done
	a := h.awaitStarted()
	if a.Head != "next" || a.Trigger != policy.TriggerWatch || len(a.Pending) != 2 {
		t.Fatalf("head %s, trigger %s, evidence groups %d", a.Head, a.Trigger, len(a.Pending))
	}
	seen := map[int64]bool{}
	for _, q := range a.Pending {
		if q.Head != "same" || q.FindingID != "f2" {
			t.Fatal(q)
		}
		seen[q.ID] = true
	}
	if !seen[29] || !seen[25] {
		t.Fatal(seen)
	}
	draft := draftFor("o", "r", 7, "next")
	draft.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}
	h.finishAndWait(a.ID, ExecResult{Draft: draft, Usage: &state.Usage{Output: 17}})
	actor(func() {
		if len(e.pendingRechecks(k)) != 0 || len(e.watchStarts) != 1 {
			t.Error("push did not consume both triggers once")
		}
		if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 17 || r != 17 {
			t.Error(g, r)
		}
	})
	assertSingleFinishedEvent(t, h.store, a.ID)
	h.expectNoStart()
}

func TestTargetExpandedGroup(t *testing.T) {
	for _, phase := range []string{"running", "finished", "closed"} {
		t.Run(phase, func(t *testing.T) {
			h, c, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			before := e.book.PublishedPR(k)
			actor(func() { e.executor = targetExecutor{h.exec} })
			scan(8)
			a := h.awaitStarted()
			first := finding.Recheck{ID: "f2", Status: finding.RecheckOpen}
			if phase != "finished" {
				first.Status = finding.RecheckRebutted
			}
			if phase == "running" {
				scan(9)
			}
			v := h.finishAndWait(a.ID, ExecResult{Rechecks: []finding.Recheck{first}, Usage: &state.Usage{Output: 7}})
			if phase == "running" {
				if v.Outcome != state.OutcomeSuperseded {
					t.Fatalf("old group returned %s", v.Outcome)
				}
			} else {
				if v.Outcome != state.OutcomeSucceeded {
					t.Fatal(v)
				}
				scan(9)
			}
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			q, ok := b.Request(29)
			if err != nil || !ok || len(q.Triggers) != 2 || q.Key().CommentID != 25 {
				t.Fatalf("missing expanded group: %+v %v", q, err)
			}
			actor(func() {
				if r := e.prs[k].running; r == nil || r.target == nil || len(r.target.request.Triggers) != 2 {
					t.Error("expanded group not dispatched")
				}
			})
			if t.Failed() {
				return
			}
			second := h.awaitStarted()
			final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "both replies checked"}
			h.finishAndWait(second.ID, ExecResult{Rechecks: []finding.Recheck{final}, Usage: &state.Usage{Output: 11}})
			if got, ok := e.book.RecheckResult(k, q.Key()); !ok || got != final {
				t.Fatal(got)
			}
			after := e.book.PublishedPR(k)
			if !reflect.DeepEqual(before.Drafts, after.Drafts) || !reflect.DeepEqual(before.Findings[0], after.Findings[0]) {
				t.Fatal("baseline or other blocker changed")
			}
			actor(func() {
				if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 18 || r != 18 {
					t.Error(g, r)
				}
				if len(e.pendingRechecks(k)) != 0 {
					t.Error("unconsumed group")
				}
			})
			assertSingleFinishedEvent(t, h.store, a.ID)
			assertSingleFinishedEvent(t, h.store, second.ID)
			h.expectNoStart()
		})
	}
}

func TestReplyPushFirst(t *testing.T) {
	for _, status := range []string{finding.RecheckResolved, finding.RecheckOpen} {
		t.Run(status, func(t *testing.T) {
			h, _, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() {
				e.executor = targetExecutor{h.exec}
				pr := e.prs[k]
				pr.obs.HeadSHA = "next"
				pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
				e.decideAndDispatch([]state.PRKey{k})
			})
			a := h.awaitStarted()
			if a.Head != "next" || a.Trigger != policy.TriggerWatch || len(a.Pending) != 0 || a.RefreshPending == nil {
				t.Fatal("expected push before poll")
			}
			scan(10)
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			if pending, err := a.RefreshPending(canceled); err != context.Canceled || pending != nil {
				t.Fatalf("canceled refresh: %v %v", pending, err)
			}
			pending, err := a.RefreshPending(t.Context())
			if err != nil || len(pending) != 1 || len(pending[0].Triggers) != 2 || pending[0].Head != "next" {
				t.Fatalf("refresh %+v %v", pending, err)
			}
			d := draftFor("o", "r", 7, "next")
			d.Rechecks = []finding.Recheck{{ID: "f2", Status: status}}
			v := h.finishAndWait(a.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 17}})
			saved, err := e.book.LoadDraft(v.DraftID)
			if err != nil || len(saved.Rechecks) != 1 || saved.Rechecks[0].Status != status {
				t.Fatal(saved, err)
			}
			actor(func() {
				if len(e.pendingRechecks(k)) != 0 || len(e.watchStarts) != 1 {
					t.Error("extra recheck")
				}
				if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 17 || r != 17 {
					t.Error(g, r)
				}
			})
			assertSingleFinishedEvent(t, h.store, a.ID)
			h.expectNoStart()
		})
	}
}

func TestReplyPushAfterModelInput(t *testing.T) {
	h, _, actor, scan := setupRecheckInbox(t)
	e := h.engine
	k := state.NewPRKey("o", "r", 7)
	scan(0)
	actor(func() {
		e.executor = targetExecutor{h.exec}
		pr := e.prs[k]
		pr.obs.HeadSHA = "next"
		pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
		e.decideAndDispatch([]state.PRKey{k})
	})
	a := h.awaitStarted()
	if pending, err := a.RefreshPending(t.Context()); err != nil || len(pending) != 0 {
		t.Fatal(pending, err)
	}
	scan(10)
	d := draftFor("o", "r", 7, "next")
	d.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckResolved}, {ID: "f1", Status: finding.RecheckOpen}}
	v := h.finishAndWait(a.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 7}})
	saved, err := e.book.LoadDraft(v.DraftID)
	if err != nil || len(saved.Rechecks) != 1 || saved.Rechecks[0].ID != "f1" {
		t.Fatal(saved, err)
	}
	next := h.awaitStarted()
	if next.Trigger != triggerRecheck || next.RequestID != "f2" {
		t.Fatal(next)
	}
	h.finishAndWait(next.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}, Usage: &state.Usage{Output: 11}})
	actor(func() {
		if len(e.pendingRechecks(k)) != 0 {
			t.Error("unread evidence lost")
		}
		if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 18 || r != 18 {
			t.Error(g, r)
		}
	})
	assertSingleFinishedEvent(t, h.store, a.ID)
	assertSingleFinishedEvent(t, h.store, next.ID)
	h.expectNoStart()
}

func TestTargetClosedGroupRetry(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		scan         int32
	}{
		{"newer_time", finding.RecheckResolved, 11}, {"same_time_higher_id", finding.RecheckRebutted, 12},
		{"pair_resolved", finding.RecheckResolved, 27}, {"pair_rebutted", finding.RecheckRebutted, 27},
		{"split_forward_resolved", finding.RecheckResolved, 28}, {"split_forward_rebutted", finding.RecheckRebutted, 28},
		{"split_reverse_resolved", finding.RecheckResolved, 29}, {"split_reverse_rebutted", finding.RecheckRebutted, 29},
		{"denied_360", finding.RecheckResolved, 26},
		{"resolved_299", finding.RecheckResolved, 23}, {"resolved_300", finding.RecheckResolved, 24}, {"resolved_360", finding.RecheckResolved, 25},
		{"rebutted_299", finding.RecheckRebutted, 23}, {"rebutted_300", finding.RecheckRebutted, 24}, {"rebutted_360", finding.RecheckRebutted, 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			h, c, actor, scan := setupRecheckInbox(t, func() { probes.Add(1) })
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			before := e.book.PublishedPR(k)
			actor(func() { e.executor = targetExecutor{h.exec} })
			scan(tc.scan)
			a := h.awaitStarted()
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			old, ok := b.Request(25)
			if tc.scan >= 27 {
				// The first 503 holds further permission reads in that engine pass.
				idx := followup.Registered(e.book, 9, func(state.PRKey) bool { return true })[k.FullName()]
				if err := followup.QueueRechecks(t.Context(), h.store, e.book, c, "me", k.FullName(), idx); err == nil || probes.Load() != 3 {
					t.Fatalf("initial probes=%d err=%v", probes.Load(), err)
				}
				b, err = followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			}
			if err != nil || !ok || len(old.Triggers) != 1 || len(b.Pending[29]) != 1 || (tc.scan >= 27 && len(b.Pending[28]) != 1) {
				t.Fatalf("missing pending A before B closes: %v %v", b.Rechecks, err)
			}
			status := tc.status
			if v := h.finishAndWait(a.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: status}}, Usage: &state.Usage{Output: 7}}); v.Outcome != state.OutcomeSucceeded {
				t.Fatal(v)
			}
			h.cancel()
			<-e.loopDone
			e.bgWG.Wait()
			restarted, book := recoverFinishForTest(t, h)
			restarted.watcher = e.watcher
			restarted.executor = e.executor
			restarted.me = "me"
			restarted.settings = e.settings
			restarted.discovery.inventory = e.discovery.inventory
			restarted.pr(k).obs = e.prs[k].obs
			h.engine = restarted
			ctx, cancel := context.WithCancel(t.Context())
			go restarted.loop(ctx)
			defer func() { cancel(); <-restarted.loopDone; restarted.bgWG.Wait() }()
			poll := func() {
				if err := restarted.call(ctx, func() error { restarted.stopReplies(); restarted.startReplies(); return nil }); err != nil {
					t.Fatal(err)
				}
				restarted.bgWG.Wait()
				h.barrier()
			}
			poll()
			if tc.scan >= 28 {
				stale := h.awaitStarted()
				poll()
				if v := h.finishAndWait(stale.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}}); v.Outcome != state.OutcomeSuperseded {
					t.Fatalf("stale result applied: %+v", v)
				}
				if _, ok := book.RecheckResult(k, old.Key()); !ok {
					t.Fatal("stale result changed ledger")
				}
			}
			b, err = followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			q, ok := b.Request(29)
			_, late := b.Request(50)
			wantID, wantMembers := int64(25), 2
			if tc.scan >= 24 {
				wantID, wantMembers = 29, 1
			}
			if tc.scan >= 27 {
				wantID, wantMembers = 28, 2
				if tc.scan == 29 {
					wantID = 29
				}
				other, found := b.Request(28)
				if !found || other.Key() != q.Key() || q.PendingFrom != 25 || len(b.Pending[28]) != 0 || len(b.Rechecks) != 2 || probes.Load() != min(tc.scan-22, 6) {
					t.Fatalf("pair split or missing: %+v probes=%d", b.Rechecks, probes.Load())
				}
			} else if tc.scan >= 23 && probes.Load() != 2 {
				t.Errorf("permission probes=%d", probes.Load())
			}
			if tc.scan == 26 {
				if err != nil || ok || late || len(b.Pending[29]) != 0 || len(b.Pending[50]) != 0 || len(b.Rechecks) != 1 {
					t.Fatalf("denied retry: %+v, %v", b, err)
				}
				h.expectNoStart()
				return
			}
			if err != nil || !ok || q.ID != wantID || len(q.Triggers) != wantMembers || q.Key().CommentID != 29 || late || len(b.Pending[50]) != 0 || len(b.Pending[29]) != 0 {
				t.Fatalf("retry A found=%v pending=%d late=%v err=%v", ok, len(b.Pending[29]), late, err)
			}
			second := h.awaitStarted()
			if err := restarted.call(ctx, func() error {
				if restarted.pr(k).running.target.request.Key() != q.Key() {
					t.Error("incomplete execution evidence")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "checked A and B"}
			if v := h.finishAndWait(second.ID, ExecResult{Rechecks: []finding.Recheck{final}, Usage: &state.Usage{Output: 11}}); v.Outcome != state.OutcomeSucceeded {
				t.Fatal(v)
			}
			if got, ok := book.RecheckResult(k, q.Key()); !ok || got != final {
				t.Fatal(got)
			}
			if _, ok := book.RecheckResult(k, old.Key()); ok {
				t.Fatal("old result still current")
			}
			after := book.PublishedPR(k)
			if !reflect.DeepEqual(before.Drafts, after.Drafts) || !reflect.DeepEqual(before.Findings[0], after.Findings[0]) {
				t.Fatal("baseline or other blocker changed")
			}
			if err := restarted.call(ctx, func() error {
				if g, r := restarted.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 18 || r != 18 {
					t.Error(g, r)
				}
				if len(restarted.pendingRechecks(k)) != 0 {
					t.Error("duplicate retry")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			assertSingleFinishedEvent(t, h.store, a.ID)
			assertSingleFinishedEvent(t, h.store, second.ID)
			h.expectNoStart()
		})
	}
}

func TestReplyExpandedPush(t *testing.T) {
	for _, tc := range []struct {
		name             string
		advance, include bool
	}{{"missing", false, false}, {"covered", false, true}, {"advanced_missing", true, false}, {"advanced_covered", true, true}, {"filtered_input", true, false}, {"budget", true, false}, {"budget_incomplete", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			include := tc.include
			h, c, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			before := e.book.PublishedPR(k)
			actor(func() { e.executor = targetExecutor{h.exec} })
			scan(11)
			first := h.awaitStarted()
			h.finishAndWait(first.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckRebutted}}, Usage: &state.Usage{Output: 7}})
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			if err != nil || len(b.Pending[29]) != 1 {
				t.Fatal("A not pending before push", err)
			}
			if tc.advance {
				actor(func() {
					e.prs[k].obs.HeadSHA = "next"
					e.prs[k].decision = policy.Decision{Action: policy.ActionWait, Reason: policy.ReasonDebounce}
				})
				scan(13)
			} else {
				actor(func() { e.executor = h.exec })
				scan(11)
			}
			b, err = followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			q, found := b.Request(29)
			if err != nil || !found || q.Head != "same" || q.ID != 25 || len(q.Triggers) != 2 || len(b.Pending[29]) != 0 {
				t.Fatalf("A_found=%t head=%s triggers=%d pending=%d err=%v", found, q.Head, len(q.Triggers), len(b.Pending[29]), err)
			}
			actor(func() {
				e.executor = targetExecutor{h.exec}
				if tc.name == "budget" || tc.name == "budget_incomplete" {
					e.cfg.Watch.AutoPost = true
					h.cfg.Watch.AutoPost = true
					e.settings.PerHour = 2
				}
				pr := e.prs[k]
				pr.obs.HeadSHA = "next"
				pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
				e.decideAndDispatch([]state.PRKey{k})
			})
			a := h.awaitStarted()
			if a.Trigger != policy.TriggerWatch || a.Head != "next" || len(a.Pending) != 1 || a.Pending[0].Head != "same" || a.Pending[0].ID != 25 || a.Pending[0].Key().CommentID != 29 {
				t.Fatal(a)
			}
			pending, err := a.RefreshPending(t.Context())
			if err != nil || len(pending) != 1 || len(pending[0].Triggers) != 2 || pending[0].Triggers[1].Reason != "A" {
				t.Fatal(pending, err)
			}
			d := draftFor("o", "r", 7, "next")
			if include {
				d.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}
			}
			result := ExecResult{Draft: d, Usage: &state.Usage{Output: 11}}
			if tc.name == "filtered_input" {
				d.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}
				result.RecheckInput = []followup.Recheck{}
			}
			if tc.name == "budget" || tc.name == "budget_incomplete" {
				other := finding.Recheck{ID: "f1", Status: finding.RecheckOpen, Note: "keep blocker"}
				d.Rechecks = []finding.Recheck{other}
				result.RecheckInput = a.Pending
				incomplete := tc.name == "budget_incomplete"
				if incomplete {
					d.Excluded = []store.DraftExcluded{{Path: "z/z.go", Reason: diff.ExclusionTimedOut}}
				}
				v := h.finishAndWait(a.ID, result)
				if !incomplete && (v.Publish == nil || v.Publish.Status != PublicationDeferred) {
					t.Fatalf("missing hold: %+v", v.Publish)
				}
				if incomplete {
					requireIncompleteSkip(t, v.Publish)
					if warning := v.Publish.Warnings[0]; strings.Contains(warning, "margo post") || !strings.Contains(warning, "pending rechecks") {
						t.Fatal(warning)
					}
				}
				expectNoPost(h)
				h.cancel()
				<-e.loopDone
				e.bgWG.Wait()
				r, book := recoverFinishForTest(t, h)
				r.watcher = e.watcher
				r.publisher = h.publisher
				r.executor = e.executor
				r.me = "me"
				r.settings = e.settings
				r.settings.PerHour = 10
				r.discovery.inventory = e.discovery.inventory
				r.pr(k).obs = e.prs[k].obs
				h.engine = r
				saved, err := book.LoadDraft(v.DraftID)
				if err != nil || !reflect.DeepEqual(saved.PendingRechecks, []string{"f2"}) || !reflect.DeepEqual(saved.Rechecks, []finding.Recheck{other}) {
					t.Fatal(saved, err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				go r.loop(ctx)
				defer func() { cancel(); <-r.loopDone; r.bgWG.Wait() }()
				if err := r.call(ctx, func() error { r.startReplies(); return nil }); err != nil {
					t.Fatal(err)
				}
				retry := h.awaitStarted()
				if retry.Head != "next" || retry.RequestID != "f2" || retry.Trigger != triggerRecheck {
					t.Fatal(retry)
				}
				expectNoPost(h)
				final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "H2 checked"}
				if done := h.finishAndWait(retry.ID, ExecResult{Rechecks: []finding.Recheck{final}}); done.Outcome != state.OutcomeSucceeded {
					t.Fatal(done)
				}
				if incomplete {
					// Resolving a held recheck cannot complete a timed-out file.
					expectNoPost(h)
				} else {
					select {
					case id := <-h.publisher.posts:
						if id != v.DraftID {
							t.Fatal(id)
						}
					case <-time.After(3 * time.Second):
						t.Fatal("missing simulated post")
					}
				}
				r.pubWG.Wait()
				h.barrier()
				saved, err = book.LoadDraft(v.DraftID)
				if err != nil || len(saved.PendingRechecks) != 0 || !reflect.DeepEqual(saved.Rechecks, []finding.Recheck{other, final}) {
					t.Fatal(saved, err)
				}
				after := book.PublishedPR(k)
				if !reflect.DeepEqual(before.Findings[0], after.Findings[0]) || !reflect.DeepEqual(before.Drafts, after.Drafts) {
					t.Fatal("baseline or blocker changed")
				}
				if err := r.call(ctx, func() error { r.decideAndDispatch(nil); return nil }); err != nil {
					t.Fatal(err)
				}
				expectNoPost(h)
				h.expectNoStart()
				return
			}
			h.finishAndWait(a.ID, result)
			actor(func() {
				if (len(e.pendingRechecks(k)) == 0) != include || (include && len(e.watchStarts) != 2) {
					t.Error("consumption did not match draft")
				}
				if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 18 || r != 18 {
					t.Error(g, r)
				}
			})
			after := e.book.PublishedPR(k)
			if !reflect.DeepEqual(before.Findings[0], after.Findings[0]) || !reflect.DeepEqual(before.Drafts, after.Drafts) {
				t.Error("other blocker or baseline changed")
			}
			assertSingleFinishedEvent(t, h.store, first.ID)
			assertSingleFinishedEvent(t, h.store, a.ID)
			if !include {
				retry := h.awaitStarted()
				if retry.Head != "next" || retry.RequestID != "f2" || retry.Trigger != triggerRecheck {
					t.Fatal(retry)
				}
				actor(func() {
					if e.prs[k].running.target.request.Key() != q.Key() {
						t.Error("wrong retry evidence")
					}
				})
				h.finishAndWait(retry.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}})
			}
			h.expectNoStart()
		})
	}
}

func TestReplyClosedRetryRejectedAfterPush(t *testing.T) {
	for i, name := range []string{"denied", "deleted", "forbidden"} {
		t.Run(name, func(t *testing.T) {
			h, c, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() { e.executor = targetExecutor{h.exec} })
			scan(11)
			a := h.awaitStarted()
			h.finishAndWait(a.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckRebutted}}})
			before := e.book.PublishedPR(k)
			actor(func() { e.prs[k].obs.HeadSHA = "next" })
			scan(int32(14 + i))
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			_, found := b.Request(29)
			if err != nil || found || len(b.Pending[29]) != 0 || len(b.Rechecks) != 1 || len(b.Rechecks[0].Triggers) != 1 || !reflect.DeepEqual(before, e.book.PublishedPR(k)) {
				t.Fatal("invalid retry changed inbox or ledger", err)
			}
			h.expectNoStart()
		})
	}
}

func TestReplyLateClosedExpansion(t *testing.T) {
	for _, mode := range []string{"live", "restart", "restart_ready", "cancel_retry", "cancel_restart", "disabled", "unconsumed", "cold_evidence", "new_head"} {
		t.Run(mode, func(t *testing.T) {
			restart := mode == "restart"
			h, c, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			before := e.book.PublishedPR(k)
			actor(func() { e.executor = targetExecutor{h.exec}; e.cfg.Watch.AutoPost = true; h.cfg.Watch.AutoPost = true })
			scan(17)
			first := h.awaitStarted()
			h.finishAndWait(first.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckRebutted}}, Usage: &state.Usage{Output: 7}})
			select {
			case got := <-h.publisher.posts:
				if got != state.ReplyID(2, 25) {
					t.Fatal(got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing first reply")
			}
			e.pubWG.Wait()
			h.barrier()
			actor(func() {
				pr := e.prs[k]
				pr.obs.HeadSHA = "next"
				pr.decision = policy.Decision{Action: policy.ActionWait, Reason: policy.ReasonDebounce}
			})
			scan(18)
			actor(func() { e.prs[k].obs.HeadSeenAt = h.clock.Now().Add(-time.Hour); e.decideAndDispatch([]state.PRKey{k}) })
			push := h.awaitStarted()
			pending, err := push.RefreshPending(t.Context())
			if err != nil || push.Head != "next" || len(pending) != 1 || len(pending[0].Triggers) != 2 || pending[0].Key().CommentID != 29 {
				t.Fatal("wrong H2 snapshot", pending, err)
			}
			d := draftFor("o", "r", 7, "next")
			d.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckResolved, Note: "stale"}, {ID: "f1", Status: finding.RecheckOpen}}
			scan(19)
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			q, ok := b.Request(31)
			if err != nil || !ok || q.Head != "same" || len(q.Triggers) != 3 {
				t.Fatal("A2 missing", b.Rechecks, err)
			}
			if restart {
				actor(func() { e.settings.PerHour = 2 })
			}
			v := h.finishAndWait(push.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 11}})
			if v.Publish == nil || v.Publish.Status != PublicationDeferred || len(h.publisher.posts) != 0 {
				t.Error("missing durable publication hold", v.Publish)
			}
			saved, err := e.book.LoadDraft(v.DraftID)
			if err != nil || len(saved.Rechecks) != 1 || saved.Rechecks[0].ID != "f1" {
				t.Fatalf("stale draft %+v %v", saved.Rechecks, err)
			}
			if mode == "cancel_retry" || mode == "cancel_restart" {
				canceled := h.awaitStarted()
				scan(19)
				if err := e.Cancel(t.Context(), k); err != nil {
					t.Fatal(err)
				}
				h.exec.waitCanceled(t, canceled.ID)
				late := h.finishAndWait(canceled.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckResolved, Note: "ignored late result"}}})
				if late.Outcome != state.OutcomeStopped {
					t.Fatal(late)
				}
				if _, _, err := e.book.ClaimDraft(saved.ID); !errors.Is(err, store.ErrRecheckPending) {
					t.Fatal("canceled evidence released draft", err)
				}
				expectNoPost(h)
				assertSingleFinishedEvent(t, h.store, canceled.ID)
				h.expectNoStart()
				if mode == "cancel_retry" {
					scan(19)
				}
			}
			if restart || mode == "cancel_restart" {
				h.cancel()
				<-e.loopDone
				e.bgWG.Wait()
				r, _ := recoverFinishForTest(t, h)
				r.publisher = h.publisher
				r.watcher = e.watcher
				r.executor = e.executor
				r.me = "me"
				r.discovery.inventory = e.discovery.inventory
				r.pr(k).obs = e.prs[k].obs
				r.settings = e.settings
				r.settings.PerHour = 10
				e = r
				h.engine = r
				ctx, cancel := context.WithCancel(t.Context())
				go r.loop(ctx)
				defer func() { cancel(); <-r.loopDone; r.bgWG.Wait() }()
				if err := r.call(ctx, func() error { r.startReplies(); return nil }); err != nil {
					t.Fatal(err)
				}
				r.bgWG.Wait()
				h.barrier()
			}
			next := h.awaitStarted()
			if next.Head != "next" || next.ExpectedHead != "next" || next.Trigger != triggerRecheck || next.RequestID != "f2" {
				t.Fatal(next)
			}
			if err := e.call(t.Context(), func() error {
				job := e.prs[k].running.target
				if job.request.Key() != q.Key() || job.request.Triggers[2].Reason != "A2" {
					t.Error("wrong evidence")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "restart_ready" {
				setAutoHold(h, string(policy.ReasonScanUnverified))
			}
			if mode == "disabled" {
				actor(func() { e.cfg.Watch.AutoPost = false; e.decideAndDispatch(nil); e.cfg.Watch.AutoPost = true })
			}
			if mode == "cold_evidence" {
				failed := h.finishAndWait(next.ID, ExecResult{Err: errors.New("target recheck incomplete: original published commit unavailable")})
				if failed.Outcome != state.OutcomeFailed || failed.Usage != nil {
					t.Fatal(failed)
				}
				assertSingleFinishedEvent(t, h.store, next.ID)
				recovered, book := recoverFinishForTest(t, h)
				if _, ok := recovered.deferred[push.ID]; !ok {
					t.Fatal("lost deferred publication")
				}
				if _, ok := book.RecheckTarget(k, q.Key()); !ok {
					t.Fatal("lost retry eligibility")
				}
				if _, ok := book.RecheckResult(k, q.Key()); ok {
					t.Fatal("saved decision despite missing evidence")
				}
				if _, _, err := book.ClaimDraft(saved.ID); !errors.Is(err, store.ErrRecheckPending) {
					t.Fatal(err)
				}
				expectNoPost(h)
				scan(19)
				next = h.awaitStarted()
				if next.Head != "next" || next.Trigger != triggerRecheck {
					t.Fatal(next)
				}
			}
			if mode == "unconsumed" {
				h.finishAndWait(next.ID, ExecResult{Err: context.DeadlineExceeded})
				actor(func() { e.decideAndDispatch(nil) })
				expectNoPost(h)
				return
			}
			if mode == "new_head" {
				actor(func() {
					pr := e.prs[k]
					pr.obs.HeadSHA = "third"
					pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
					e.decideAndDispatch(nil)
				})
				h.exec.waitCanceled(t, next.ID)
				h.finishAndWait(next.ID, ExecResult{Err: context.Canceled})
				third := h.awaitStarted()
				if third.Trigger != policy.TriggerWatch || third.Head != "third" || len(third.Pending) != 1 || third.Pending[0].Key() != q.Key() {
					t.Fatal("H3 lost evidence", third)
				}
				expectNoPost(h)
				scan(20)
				h3 := draftFor("o", "r", 7, "third")
				h3.ID = "third-draft"
				thirdView := h.finishAndWait(third.ID, ExecResult{Draft: h3})
				if thirdView.Publish == nil || thirdView.Publish.Status != PublicationDeferred {
					t.Fatal("H3 did not wait", thirdView)
				}
				retry := h.awaitStarted()
				if retry.Head != "third" || retry.Trigger != triggerRecheck {
					t.Fatal("stale H2 execution", retry)
				}
				h.finishAndWait(retry.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen, Note: "H3 read A2"}}})
				select {
				case posted := <-h.publisher.posts:
					if posted != thirdView.DraftID {
						t.Fatal("posted stale draft", posted)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("H3 not released")
				}
				e.pubWG.Wait()
				h.barrier()
				expectNoPost(h)
				return
			}
			final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "checked A2 on H2"}
			v = h.finishAndWait(next.ID, ExecResult{Rechecks: []finding.Recheck{final}, Usage: &state.Usage{Output: 13}})
			if v.Outcome != state.OutcomeSucceeded {
				t.Fatal(v)
			}
			if got, ok := e.book.RecheckResult(k, q.Key()); !ok || got != final {
				t.Fatal(got)
			}
			after := e.book.PublishedPR(k)
			if !reflect.DeepEqual(before.Drafts, after.Drafts) || !reflect.DeepEqual(before.Findings[0], after.Findings[0]) || after.Findings[1].LastCheckedHead != "next" {
				t.Fatal("wrong attribution")
			}
			if err := e.call(t.Context(), func() error {
				if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 31 || r != 31 {
					t.Error(g, r)
				}
				if len(e.pendingRechecks(k)) != 0 {
					t.Error("unconsumed A2")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for _, a := range []Attempt{first, push, next} {
				assertSingleFinishedEvent(t, h.store, a.ID)
			}
			if mode == "restart_ready" {
				expectNoPost(h)
				h.cancel()
				<-e.loopDone
				e.bgWG.Wait()
				setAutoHold(h, "")
				r, _ := recoverFinishForTest(t, h)
				r.publisher = h.publisher
				r.watcher = e.watcher
				r.executor = e.executor
				r.me = "me"
				r.discovery.inventory = e.discovery.inventory
				r.pr(k).obs = e.prs[k].obs
				r.settings = e.settings
				e = r
				h.engine = r
				ctx, cancel := context.WithCancel(t.Context())
				go r.loop(ctx)
				defer func() { cancel(); <-r.loopDone; r.bgWG.Wait() }()
				if err := r.call(ctx, func() error { r.decideAndDispatch(nil); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "disabled" {
				expectNoPost(h)
				return
			}
			select {
			case id := <-h.publisher.posts:
				if id != saved.ID {
					t.Fatalf("posted %s want %s", id, saved.ID)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("H2 was never published after A2")
			}
			e.pubWG.Wait()
			h.barrier()
			if err := e.call(t.Context(), func() error {
				e.decideAndDispatch(nil)
				if len(e.deferred) != 0 {
					t.Error("publication still pending")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			expectNoPost(h)
			replayed, _ := recoverFinishForTest(t, h)
			if len(replayed.deferred) != 0 {
				t.Fatal("posted attempt restored as pending")
			}
			updated, err := e.book.LoadDraft(saved.ID)
			if err != nil || len(updated.Rechecks) != 2 || updated.Rechecks[0].ID != "f1" || updated.Rechecks[1] != final {
				t.Fatal("wrong draft on release", updated.Rechecks, err)
			}
			h.expectNoStart()
		})
	}
}

func TestFullReviewWriterDrain(t *testing.T) {
	for _, scenario := range []string{"normal", "cancel", "push", "partial-cancel", "partial-push", "partial-normal"} {
		t.Run(scenario, func(t *testing.T) {
			mode, partial := strings.CutPrefix(scenario, "partial-")
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			h, _, actor, scan := setupRecheckInbox(t, func() {})
			defer unblock()
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() {
				e.cfg.Watch.AutoPost = mode != "normal" || partial
				if partial {
					e.settings.JobTimeout = time.Minute
				}
				pause := sync.OnceFunc(func() { close(entered); <-release })
				e.replies.onCommit = func(string) { pause() }
				pr := e.prs[k]
				pr.decision = policy.Decision{Action: policy.ActionRun, Trigger: policy.TriggerWatch, Head: "same"}
				e.startAttempt(pr, h.clock.Now(), nil)
			})
			a := h.awaitStarted()
			done := make(chan struct{})
			go func() { defer close(done); scan(7) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("writer never started")
			}
			d := draftFor("o", "r", 7, "same")
			d.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckResolved, Note: "before replies"}, {ID: "f1", Status: finding.RecheckOpen}}
			result := ExecResult{Draft: d, Usage: &state.Usage{Output: 19}}
			if partial {
				h.clock.Advance(a.JobTimeout)
				d.IncompleteDirections = []string{"2. blocked"}
				d.Coverage = &store.CoverageSummary{Status: store.CoveragePartial, CompletedDirections: 1, FailedDirections: 1}
				result.retryIfTime = &review.IncompleteRetryableError{FailedAgents: []string{"reviewer-d2"}, Cause: review.ErrReviewTimeout}
			}
			h.exec.finish(a.ID, result)
			deadline := time.Now().Add(4 * time.Second)
			for {
				waiting := false
				actor(func() { waiting = e.prs[k].running != nil && e.prs[k].running.awaitingHandoff })
				if waiting {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("completion did not wait for writer")
				}
				time.Sleep(time.Millisecond)
			}
			switch mode {
			case "cancel":
				if err := e.Cancel(t.Context(), k); err != nil {
					t.Fatal(err)
				}
			case "push":
				actor(func() {
					pr := e.prs[k]
					pr.obs.HeadSHA = "next"
					pr.obs.HeadSeenAt = h.clock.Now()
					e.settings.Debounce = time.Hour
					e.decideAndDispatch(nil)
				})
			}
			unblock()
			<-done
			v := h.waitFinish(a.ID)
			if v.Outcome != state.OutcomeSucceeded || v.DraftID == "" {
				t.Fatalf("lost completed draft: outcome=%s id=%q", v.Outcome, v.DraftID)
			}
			saved, err := e.book.LoadDraft(v.DraftID)
			if err != nil || saved.HeadSHA != "same" || len(saved.Rechecks) != 1 || saved.Rechecks[0].ID != "f1" || (saved.Status == store.DraftStale) != (mode == "push") {
				t.Fatalf("draft=%+v err=%v", saved, err)
			}
			if partial {
				reason := map[string]string{"cancel": string(policy.ReasonCanceled), "push": ReasonHeadChanged, "normal": ReasonDraftIncomplete}[mode]
				if !saved.IsIncomplete() || saved.PublishIntent != nil || v.Publish == nil || v.Publish.Status != "skipped" || v.Publish.Reason != reason {
					t.Fatalf("partial draft lost or scheduled for publication: %+v", v.Publish)
				}
			}
			actor(func() {
				if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 19 || r != 19 {
					t.Error(g, r)
				}
				if len(e.pendingRechecks(k)) != 2 {
					t.Error("lost late triggers")
				}
			})
			assertSingleFinishedEvent(t, h.store, a.ID)
			expectNoPost(h)
		})
	}
}

func TestTargetReplyPolicy(t *testing.T) {
	for _, auto := range []bool{false, true} {
		t.Run(map[bool]string{true: "automatic", false: "manual"}[auto], func(t *testing.T) {
			h, _, actor, scan := setupRecheckInbox(t)
			e := h.engine
			scan(0)
			actor(func() { e.executor = targetExecutor{h.exec}; e.settings.PerHour = 1; e.cfg.Watch.AutoPost = auto })
			scan(1)
			a := h.awaitStarted()
			v := h.finishAndWait(a.ID, ExecResult{Language: "zh", Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen, Note: "a.go:1 nil input"}}})
			e.pubWG.Wait()
			h.barrier()
			d, err := e.book.LoadDraft(v.DraftID)
			if err != nil || d.Reply == nil || d.Reply.RequestID != 21 || !strings.Contains(d.Reply.Body, "仍可触发") || !strings.Contains(d.Reply.Body, "a.go:1") {
				t.Fatalf("draft %+v err %v", d, err)
			}
			if auto {
				select {
				case got := <-h.publisher.posts:
					if got != d.ID {
						t.Fatal(got)
					}
				default:
					t.Fatalf("no auto reply: %+v", v.Publish)
				}
			} else {
				if v.Publish == nil || v.Publish.Reason != ReasonAutoPostDisabled {
					t.Fatalf("missing skip reason: %+v", v.Publish)
				}
				if err := e.book.DiscardDraft(d.ID); err != nil {
					t.Fatal(err)
				}
			}
			scan(1)
			if len(h.publisher.posts) != 0 {
				t.Fatal("unexpected extra reply")
			}
			actor(func() {
				if len(e.pendingRechecks(a.PR)) != 1 || e.lastFinished(a.PR) != nil {
					t.Error("reply changed review history or requeued")
				}
			})
		})
	}
}

func TestTargetReplyReceiptIsolation(t *testing.T) {
	h, _, actor, scan := setupRecheckInbox(t)
	e := h.engine
	scan(0)
	actor(func() { e.executor = targetExecutor{h.exec}; e.settings.PerHour = 1 })
	scan(1)
	a := h.awaitStarted()
	v := h.finishAndWait(a.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen, Note: "a.go:1"}}})
	b := e.book
	other := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "other"}
	if err := b.SaveDraft(&other); err != nil {
		t.Fatal(err)
	}
	d, token, err := b.ClaimDraft(v.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := b.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.SetPRFindingStatus("o/r", 7, "f2", store.PRFindingResolved, "later"); err != nil {
		t.Fatal(err)
	}
	receipt := store.PostRecord{PublisherID: 9, PostedAt: time.Now(), PublishID: intent.ID, ReplyIDs: map[int64]int64{99: 2}}
	if err := b.FinishPublish(d.ID, token, receipt, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := b.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	if latest, ok, err := b.LatestPostedDraft("o", "r", 7); err != nil || !ok || latest.ID != "posted" {
		t.Fatal(latest.ID, err)
	}
	if saved, err := b.LoadDraft(other.ID); err != nil || saved.Status != store.DraftOpen {
		t.Fatal(saved, err)
	}
	rows, err := b.PRFindings("o/r", 7)
	if err != nil || len(rows) != 2 || rows[1].Status != store.PRFindingResolved || rows[1].LastCheckedHead != "later" {
		t.Fatal(rows, err)
	}
	if err := b.SetPRFindingStatus("o/r", 7, "f2", store.PRFindingOpen, "later2"); err != nil {
		t.Fatal(err)
	}
	idx := followup.Registered(b, 9, func(state.PRKey) bool { return true })["o/r"]
	if _, ok := idx.Lookup(gh.PullComment{ID: 100, InReplyToID: 2}); !ok {
		t.Fatal("lost original thread")
	}
	if _, ok := idx.Lookup(gh.PullComment{ID: 99, InReplyToID: 2}); ok {
		t.Fatal("reply triggered itself")
	}
}
