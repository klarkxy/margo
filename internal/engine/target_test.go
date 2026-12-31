package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestFullReviewDuringCanRecheckPreservesCommands(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var pauseOnce sync.Once
	h, c, actor, scan := setupRecheckInbox(t, func() {
		pauseOnce.Do(func() {
			close(entered)
			<-release
		})
	})
	defer unblock()
	e := h.engine
	k := state.NewPRKey("o", "r", 7)
	scan(0)
	actor(func() {
		e.executor = targetExecutor{h.exec}
		e.cfg.Watch.AutoPost = true
		h.cfg.Watch.AutoPost = true
		pr := e.prs[k]
		pr.decision = policy.Decision{Action: policy.ActionRun, Trigger: policy.TriggerWatch, Head: "same"}
		e.startAttempt(pr, h.clock.Now(), nil)
	})
	a := h.awaitStarted()

	// Start reply sync for stage 7 (commands 29 and 25 on f2) and pause inside
	// CanRecheck network I/O (not local commit!).
	done := make(chan struct{})
	go func() { defer close(done); scan(7) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("CanRecheck network read never started")
	}

	var writing bool
	actor(func() { writing = e.replies.isWriting("o/r") })
	if writing {
		t.Fatal("write lock must not be held during CanRecheck network read")
	}

	// Complete the whole-PR review on "same" while CanRecheck is paused.
	// Draft saving must complete immediately without blocking on CanRecheck,
	// premature f2=resolved must not be published, and f2 must stay open.
	d := draftFor("o", "r", 7, "same")
	d.Rechecks = []finding.Recheck{
		{ID: "f2", Status: finding.RecheckResolved, Note: "before replies"},
		{ID: "f1", Status: finding.RecheckOpen},
	}
	v := h.finishAndWait(a.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 19}})
	if v.Outcome != state.OutcomeSucceeded || v.DraftID == "" {
		t.Fatalf("draft save blocked or failed during CanRecheck: %+v", v)
	}
	saved, err := e.book.LoadDraft(v.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Rechecks) != 1 || saved.Rechecks[0].ID != "f1" {
		t.Fatalf("expected f2 stripped from saved draft while CanRecheck is pending, got %+v", saved.Rechecks)
	}
	if v.Publish == nil || v.Publish.Status != PublicationDeferred || v.Publish.Reason != ReasonRecheckPending {
		t.Fatalf("expected auto-post deferred while CanRecheck is pending, got %+v", v.Publish)
	}
	expectNoPost(h)

	// Unblock CanRecheck (returns maintain): commands 29 and 25 must NOT be dropped,
	// and f2 must remain open and dispatch a target recheck on "same".
	unblock()
	<-done
	b, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok29 := b.Request(29); !ok29 {
		t.Fatalf("command 29 dropped after CanRecheck completed: %+v", b.Rechecks)
	}
	if _, ok25 := b.Request(25); !ok25 {
		t.Fatalf("command 25 dropped after CanRecheck completed: %+v", b.Rechecks)
	}
	doc := e.book.PublishedPR(k)
	for _, row := range doc.Findings {
		if row.Finding.ID == "f2" && row.Status != store.PRFindingOpen {
			t.Fatalf("f2 closed prematurely: %+v", row)
		}
	}
	target := h.awaitStarted()
	if target.Trigger != triggerRecheck || target.RequestID != "f2" || target.Head != "same" {
		t.Fatalf("expected target recheck on f2/same, got %+v", target)
	}
	h.finishAndWait(target.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen, Note: "rechecked"}}})

	// Even when the deferred draft publishes after CanRecheck/recheck finishes,
	// it must only contain f1=open and never publish premature f2=resolved.
	select {
	case postedID := <-h.publisher.posts:
		if postedID != v.DraftID && postedID != state.ReplyID(2, 25) {
			t.Fatalf("unexpected posted draft %s", postedID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deferred publication did not resume after CanRecheck")
	}
	// The reply may post first. Its completion can start the deferred review
	// on the actor, so waiting on pubWG here would race with the next Add.
	h.waitPubsIdle()
	review, ok := e.Attempt(a.ID)
	if !ok || review.Publish == nil || review.Publish.Status != "posted" {
		t.Fatalf("deferred review %s was not posted: %+v", v.DraftID, review.Publish)
	}
	reloaded, err := e.book.LoadDraft(v.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Rechecks) != 1 || reloaded.Rechecks[0].ID != "f1" {
		t.Fatalf("posted draft contained premature f2 verdict: %+v", reloaded.Rechecks)
	}
}

func TestPushReviewDuringCanRecheckAdvancesTargetHead(t *testing.T) {
	for _, mode := range []string{"completed_during_auth", "running_during_auth"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			e := h.engine
			h.cfg.Watch.Debounce = "0s"
			h.cfg.Watch.Authors = []string{"OWNER"}
			h.cfg.Watch.Who = "all"
			h.watcher.scopes["o/r"] = policy.RepoScope{Watched: true, WriteReview: true}

			k := state.NewPRKey("o", "r", 7)
			posted := store.Draft{
				ID: "posted", Owner: "o", Repo: "r", Number: 7, HeadSHA: "same",
				Status: store.DraftPosted,
				Posted: &store.PostRecord{ReviewID: 3, PublisherID: 9, RootCommentIDs: map[string]int64{}},
			}
			doc := state.PRDoc{Key: k, Repo: "o/r", Number: 7, Tracked: true}
			for i := int64(1); i <= 2; i++ {
				f := finding.Finding{ID: fmt.Sprintf("f%d", i), Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
				posted.Findings = append(posted.Findings, f)
				posted.Posted.RootCommentIDs[f.ID] = i
				doc.Findings = append(doc.Findings, state.FindingEntry{PRFinding: store.PRFinding{Repo: "o/r", Number: 7, PostedDraftID: posted.ID, Finding: f, CommentID: i, Status: store.PRFindingOpen}})
			}
			doc.Drafts = []store.Draft{posted}
			if err := h.store.SavePR(doc); err != nil {
				t.Fatal(err)
			}

			now := h.clock.Now()
			var stage atomic.Int32
			var serverHead atomic.Value
			serverHead.Store("same")
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var pauseOnce sync.Once

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				st := stage.Load()
				if st == 0 {
					w.Header().Set("Date", now.Format(http.TimeFormat))
				} else {
					w.Header().Set("Date", now.Add(10*time.Minute).Format(http.TimeFormat))
				}
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"id":9,"login":"me"}`)
				case "/repos/o/r/pulls/7":
					fmt.Fprintf(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":%q}}`, serverHead.Load().(string))
				case "/repos/o/r/collaborators/alice/permission":
					pauseOnce.Do(func() {
						close(entered)
						select {
						case <-release:
						case <-r.Context().Done():
						}
					})
					fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"alice"}}`)
				case "/repos/o/r/pulls/comments", "/repos/o/r/pulls/7/comments":
					rows := []map[string]any{
						{"id": 1, "in_reply_to_id": 0, "pull_request_review_id": 3, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7", "user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": "root", "created_at": now, "updated_at": now},
						{"id": 2, "in_reply_to_id": 0, "pull_request_review_id": 3, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7", "user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": "root", "created_at": now, "updated_at": now},
					}
					if st >= 1 {
						rows = append(rows,
							map[string]any{"id": 29, "in_reply_to_id": 2, "pull_request_review_id": 3, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7", "user": map[string]any{"id": 43, "login": "alice", "type": "User"}, "body": "/margo recheck\nolder", "created_at": now, "updated_at": now.Add(time.Minute)},
							map[string]any{"id": 25, "in_reply_to_id": 2, "pull_request_review_id": 3, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7", "user": map[string]any{"id": 42, "login": "alice", "type": "User"}, "body": "/margo recheck\nnewer", "created_at": now, "updated_at": now.Add(8 * time.Minute)},
						)
					}
					if err := json.NewEncoder(w).Encode(rows); err != nil {
						t.Error(err)
					}
				default:
					t.Errorf("unexpected %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
			if _, err := c.CurrentUser(t.Context()); err != nil {
				t.Fatal(err)
			}
			e.watcher = localReads{h.watcher, c}
			e.executor = targetExecutor{h.exec}
			e.me = "me"
			e.cfg = h.cfg
			e.settings.Who = "all"
			e.settings.Authors = []string{"OWNER"}
			e.discovery.inventory.Repos = []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable)}}
			e.pr(k).obs = &policy.Observation{State: "open", HeadSHA: "same", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}
			var err error
			e.book, err = state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}

			go e.loop(h.ctx)
			defer func() {
				unblock()
				h.cancel()
				e.pubCancel()
				select {
				case <-e.loopDone:
				case <-time.After(5 * time.Second):
					t.Errorf("%s: cleanup timed out waiting for actor loop", mode)
					return
				}
				bgDone := make(chan struct{})
				go func() { e.bgWG.Wait(); close(bgDone) }()
				select {
				case <-bgDone:
				case <-time.After(5 * time.Second):
					t.Errorf("%s: cleanup timed out waiting for background reply sync", mode)
				}
			}()

			actor := func(fn func()) {
				t.Helper()
				if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			startScan := func(st int32) chan struct{} {
				stage.Store(st)
				done := make(chan struct{})
				actor(func() {
					e.stopReplies()
					e.startReplies()
					e.replies.onPassDone = append(e.replies.onPassDone, func() { close(done) })
				})
				return done
			}

			// Bootstrap stage 0, then start stage 1 which fetches HeadSHA=="same" and pauses in CanRecheck.
			<-startScan(0)
			pass1 := startScan(1)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("CanRecheck barrier never reached")
			}

			// Push moves PR from "same" to "next" while CanRecheck is paused.
			serverHead.Store("next")
			actor(func() {
				pr := e.prs[k]
				pr.obs.HeadSHA = "next"
				pr.obs.HeadSeenAt = now.Add(-time.Hour)
				e.decideAndDispatch([]state.PRKey{k})
			})
			push := h.awaitStarted()
			if push.Trigger != policy.TriggerWatch || push.Head != "next" || len(push.Pending) != 0 {
				t.Fatalf("expected push review on next without authorizing commands, got %+v", push)
			}
			pending, err := push.RefreshPending(t.Context())
			if err != nil || len(pending) != 0 {
				t.Fatalf("expected empty RefreshPending during CanRecheck, got %+v err=%v", pending, err)
			}

			d := draftFor("o", "r", 7, "next")
			d.Rechecks = []finding.Recheck{
				{ID: "f2", Status: finding.RecheckResolved, Note: "stale before replies"},
				{ID: "f1", Status: finding.RecheckOpen},
			}
			var pushView AttemptView
			if mode == "completed_during_auth" {
				pushView = h.finishAndWait(push.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 11}})
				unblock()
				select {
				case <-pass1:
				case <-time.After(5 * time.Second):
					t.Fatal("reply sync did not finish")
				}
			} else {
				unblock()
				select {
				case <-pass1:
				case <-time.After(5 * time.Second):
					t.Fatal("reply sync did not finish")
				}
				pushView = h.finishAndWait(push.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 11}})
			}
			h.barrier()

			saved, err := e.book.LoadDraft(pushView.DraftID)
			if err != nil {
				t.Fatal(err)
			}
			if len(saved.Rechecks) != 1 || saved.Rechecks[0].ID != "f1" {
				t.Fatalf("expected f2 stripped from push draft, got %+v", saved.Rechecks)
			}

			// Both commands must be queued on "next" (not orphaned on "same") and immediately
			// dispatch a target recheck on "next".
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r")
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []int64{29, 25} {
				q, ok := b.Request(id)
				if !ok || q.Head != "next" {
					t.Fatalf("command %d expected Head=next, got ok=%v q=%+v", id, ok, q)
				}
			}
			target := h.awaitStarted()
			if target.Trigger != triggerRecheck || target.RequestID != "f2" || target.Head != "next" || target.ExpectedHead != "next" {
				t.Fatalf("expected target recheck on next, got %+v", target)
			}
			final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "checked on next"}
			tv := h.finishAndWait(target.ID, ExecResult{Rechecks: []finding.Recheck{final}, Usage: &state.Usage{Output: 7}})
			if tv.Outcome != state.OutcomeSucceeded {
				t.Fatalf("target recheck on next failed: %+v", tv)
			}
			q25, _ := b.Request(25)
			if got, ok := e.book.RecheckResult(k, q25.Key()); !ok || got != final {
				t.Fatalf("expected applied result on next, got ok=%v %+v", ok, got)
			}
			h.expectNoStart()
		})
	}
}

func TestReplyResolveReviewHeadNeverDowngrades(t *testing.T) {
	t.Run("unit_history_and_closed", func(t *testing.T) {
		var r replySchedule
		k := state.NewPRKey("o", "r", 7)
		r.recordObservedHead(k, "open", "head1")
		before := r.currentReviewHeadSeq()
		r.recordObservedHead(k, "open", "head2")
		r.recordReviewHead(k, "head2")
		if got := r.resolveReviewHead(k, "head1", before); got != "head2" {
			t.Fatalf("expected head1 -> head2 advance, got %q", got)
		}
		// Unseen fresher head3 must never be downgraded to head2.
		if got := r.resolveReviewHead(k, "head3", before); got != "head3" {
			t.Fatalf("unseen head3 downgraded to %q", got)
		}
		// Closed PR must not advance head1 -> head2.
		r.recordObservedHead(k, "closed", "")
		if got := r.resolveReviewHead(k, "head1", before); got != "head1" {
			t.Fatalf("closed PR advanced to %q", got)
		}
	})

	t.Run("race_a_stale_review_starts_during_auth", func(t *testing.T) {
		h := newHarness(t)
		e := h.engine
		h.cfg.Watch.Debounce = "0s"
		h.cfg.Watch.Authors = []string{"OWNER"}
		h.cfg.Watch.Who = "all"
		h.watcher.scopes["o/r"] = policy.RepoScope{Watched: true, WriteReview: true}

		k := state.NewPRKey("o", "r", 7)
		f := finding.Finding{ID: "f1", Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
		posted := store.Draft{
			ID: "posted", Owner: "o", Repo: "r", Number: 7, HeadSHA: "head0",
			Status: store.DraftPosted, Findings: []finding.Finding{f},
			Posted: &store.PostRecord{ReviewID: 3, PublisherID: 9, RootCommentIDs: map[string]int64{"f1": 100}},
		}
		doc := state.PRDoc{
			Key: k, Repo: "o/r", Number: 7, Tracked: true,
			Drafts:   []store.Draft{posted},
			Findings: []state.FindingEntry{{PRFinding: store.PRFinding{Repo: "o/r", Number: 7, PostedDraftID: posted.ID, Finding: f, CommentID: 100, Status: store.PRFindingOpen}}},
		}
		if err := h.store.SavePR(doc); err != nil {
			t.Fatal(err)
		}

		now := h.clock.Now()
		var stage atomic.Int32
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var pauseOnce sync.Once

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st := stage.Load()
			if st == 0 {
				w.Header().Set("Date", now.Format(http.TimeFormat))
			} else {
				w.Header().Set("Date", now.Add(10*time.Minute).Format(http.TimeFormat))
			}
			reply := fmt.Sprintf(`{"id":701,"in_reply_to_id":100,"pull_request_review_id":3,"user":{"id":43,"login":"bob","type":"User"},"body":"/margo recheck\nverify","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, now.Add(time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339), r.Host)
			switch r.URL.Path {
			case "/user":
				fmt.Fprint(w, `{"id":9,"login":"me"}`)
			case "/repos/o/r/pulls/comments":
				if st == 0 {
					fmt.Fprint(w, "[]")
				} else {
					fmt.Fprintf(w, "[%s]", reply)
				}
			case "/repos/o/r/pulls/7":
				// GitHub already has fresher head2 while engine still observed head1.
				fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"head2"}}`)
			case "/repos/o/r/pulls/7/comments":
				fmt.Fprintf(w, `[{"id":100,"pull_request_review_id":3,"user":{"id":9}},%s]`, reply)
			case "/repos/o/r/collaborators/bob/permission":
				pauseOnce.Do(func() {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
					}
				})
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"bob"}}`)
			default:
				t.Errorf("unexpected %s", r.URL)
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
		if _, err := c.CurrentUser(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.watcher = localReads{h.watcher, c}
		e.executor = targetExecutor{h.exec}
		e.me = "me"
		e.cfg = h.cfg
		e.settings.Who = "all"
		e.settings.Authors = []string{"OWNER"}
		e.discovery.inventory.Repos = []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable)}}
		// Engine has only observed head1 (stale relative to GitHub head2).
		e.pr(k).obs = &policy.Observation{State: "open", HeadSHA: "head1", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}
		var err error
		e.book, err = state.OpenBook(h.store, h.clock.Now)
		if err != nil {
			t.Fatal(err)
		}

		go e.loop(h.ctx)
		defer func() {
			unblock()
			h.cancel()
			e.pubCancel()
			select {
			case <-e.loopDone:
			case <-time.After(5 * time.Second):
				t.Error("cleanup timed out waiting for actor loop")
				return
			}
			bgDone := make(chan struct{})
			go func() { e.bgWG.Wait(); close(bgDone) }()
			select {
			case <-bgDone:
			case <-time.After(5 * time.Second):
				t.Error("cleanup timed out waiting for background reply sync")
			}
		}()

		actor := func(fn func()) {
			t.Helper()
			if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
				t.Fatal(err)
			}
		}
		startScan := func(st int32) chan struct{} {
			stage.Store(st)
			done := make(chan struct{})
			actor(func() {
				e.stopReplies()
				e.startReplies()
				e.replies.onPassDone = append(e.replies.onPassDone, func() { close(done) })
			})
			return done
		}

		<-startScan(0)
		pass1 := startScan(1)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("CanRecheck never entered")
		}

		// While CanRecheck is paused after GetPR fetched fresher head2, the actor
		// starts its queued review on stale head1 (bumping reviewHeadSeq > beforeSeq).
		actor(func() {
			pr := e.prs[k]
			pr.decision = policy.Decision{Action: policy.ActionRun, Trigger: policy.TriggerWatch, Head: "head1"}
			e.startAttempt(pr, now, nil)
		})
		staleAttempt := h.awaitStarted()
		if staleAttempt.Head != "head1" {
			t.Fatalf("expected stale head1 attempt, got %+v", staleAttempt)
		}

		unblock()
		select {
		case <-pass1:
		case <-time.After(5 * time.Second):
			t.Fatal("reply sync did not finish")
		}
		h.barrier()

		b, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r")
		if err != nil {
			t.Fatal(err)
		}
		q, ok := b.Request(701)
		if !ok || q.Head != "head2" {
			t.Fatalf("fresher head2 was downgraded: ok=%v q=%+v", ok, q)
		}
		h.finishAndWait(staleAttempt.ID, ExecResult{Err: context.Canceled})
	})

	t.Run("race_b_multi_pr_and_three_heads", func(t *testing.T) {
		h := newHarness(t)
		e := h.engine
		h.cfg.Watch.Debounce = "0s"
		h.cfg.Watch.Authors = []string{"OWNER"}
		h.cfg.Watch.Who = "all"
		h.watcher.scopes["o/r"] = policy.RepoScope{Watched: true, WriteReview: true}

		k7 := state.NewPRKey("o", "r", 7)
		k8 := state.NewPRKey("o", "r", 8)
		savePR := func(num int, rootID int64, head string) {
			f := finding.Finding{ID: fmt.Sprintf("f%d", num), Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
			posted := store.Draft{
				ID: fmt.Sprintf("posted-%d", num), Owner: "o", Repo: "r", Number: num, HeadSHA: head,
				Status: store.DraftPosted, Findings: []finding.Finding{f},
				Posted: &store.PostRecord{ReviewID: int64(num), PublisherID: 9, RootCommentIDs: map[string]int64{f.ID: rootID}},
			}
			doc := state.PRDoc{
				Key: state.NewPRKey("o", "r", num), Repo: "o/r", Number: num, Tracked: true,
				Drafts:   []store.Draft{posted},
				Findings: []state.FindingEntry{{PRFinding: store.PRFinding{Repo: "o/r", Number: num, PostedDraftID: posted.ID, Finding: f, CommentID: rootID, Status: store.PRFindingOpen}}},
			}
			if err := h.store.SavePR(doc); err != nil {
				t.Fatal(err)
			}
		}
		savePR(7, 100, "h7")
		savePR(8, 200, "head1")

		now := h.clock.Now()
		var stage atomic.Int32
		var pr8ServerHead atomic.Value
		pr8ServerHead.Store("head2")
		pr7Entered, releasePR7 := make(chan struct{}), make(chan struct{})
		unblockPR7 := sync.OnceFunc(func() { close(releasePR7) })
		defer unblockPR7()
		var pausePR7 sync.Once
		pr8Entered, releasePR8 := make(chan struct{}), make(chan struct{})
		unblockPR8 := sync.OnceFunc(func() { close(releasePR8) })
		defer unblockPR8()
		var pausePR8 sync.Once

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st := stage.Load()
			if st == 0 {
				w.Header().Set("Date", now.Format(http.TimeFormat))
			} else {
				w.Header().Set("Date", now.Add(10*time.Minute).Format(http.TimeFormat))
			}
			r7 := fmt.Sprintf(`{"id":701,"in_reply_to_id":100,"pull_request_review_id":7,"user":{"id":43,"login":"bob","type":"User"},"body":"/margo recheck\npr7","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, now.Add(time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339), r.Host)
			r8 := fmt.Sprintf(`{"id":801,"in_reply_to_id":200,"pull_request_review_id":8,"user":{"id":44,"login":"carol","type":"User"},"body":"/margo recheck\npr8","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/8"}`, now.Add(2*time.Minute).Format(time.RFC3339), now.Add(2*time.Minute).Format(time.RFC3339), r.Host)
			switch r.URL.Path {
			case "/user":
				fmt.Fprint(w, `{"id":9,"login":"me"}`)
			case "/repos/o/r/pulls/comments":
				if st == 0 {
					fmt.Fprint(w, "[]")
				} else {
					fmt.Fprintf(w, "[%s,%s]", r7, r8)
				}
			case "/repos/o/r/pulls/7":
				fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h7"}}`)
			case "/repos/o/r/pulls/7/comments":
				fmt.Fprintf(w, `[{"id":100,"pull_request_review_id":7,"user":{"id":9}},%s]`, r7)
			case "/repos/o/r/pulls/8":
				select {
				case <-releasePR7:
				case <-r.Context().Done():
				}
				fmt.Fprintf(w, `{"number":8,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":%q}}`, pr8ServerHead.Load().(string))
			case "/repos/o/r/pulls/8/comments":
				fmt.Fprintf(w, `[{"id":200,"pull_request_review_id":8,"user":{"id":9}},%s]`, r8)
			case "/repos/o/r/collaborators/bob/permission":
				pausePR7.Do(func() {
					close(pr7Entered)
					select {
					case <-releasePR7:
					case <-r.Context().Done():
					}
				})
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"bob"}}`)
			case "/repos/o/r/collaborators/carol/permission":
				pausePR8.Do(func() {
					close(pr8Entered)
					select {
					case <-releasePR8:
					case <-r.Context().Done():
					}
				})
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":44,"login":"carol"}}`)
			default:
				t.Errorf("unexpected %s", r.URL)
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
		if _, err := c.CurrentUser(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.watcher = localReads{h.watcher, c}
		e.executor = targetExecutor{h.exec}
		e.me = "me"
		e.cfg = h.cfg
		e.settings.Who = "all"
		e.settings.Authors = []string{"OWNER"}
		e.discovery.inventory.Repos = []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable)}}
		e.pr(k7).obs = &policy.Observation{State: "open", HeadSHA: "h7", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}
		e.pr(k8).obs = &policy.Observation{State: "open", HeadSHA: "head1", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}
		var err error
		e.book, err = state.OpenBook(h.store, h.clock.Now)
		if err != nil {
			t.Fatal(err)
		}

		go e.loop(h.ctx)
		defer func() {
			unblockPR7()
			unblockPR8()
			h.cancel()
			e.pubCancel()
			select {
			case <-e.loopDone:
			case <-time.After(5 * time.Second):
				t.Error("cleanup timed out waiting for actor loop")
				return
			}
			bgDone := make(chan struct{})
			go func() { e.bgWG.Wait(); close(bgDone) }()
			select {
			case <-bgDone:
			case <-time.After(5 * time.Second):
				t.Error("cleanup timed out waiting for background reply sync")
			}
		}()

		actor := func(fn func()) {
			t.Helper()
			if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
				t.Fatal(err)
			}
		}
		startScan := func(st int32) chan struct{} {
			stage.Store(st)
			done := make(chan struct{})
			actor(func() {
				e.stopReplies()
				e.startReplies()
				e.replies.onPassDone = append(e.replies.onPassDone, func() { close(done) })
			})
			return done
		}

		<-startScan(0)
		// Engine observes PR #8 moving head1 -> head2 before stage 1.
		actor(func() {
			e.observeOpenPull(k8, openPull(8, "alice", "head2"), now)
		})

		pass1 := startScan(1)
		// Pause while PR #7 is in CanRecheck (before PR #8 is fetched).
		select {
		case <-pr7Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("PR #7 CanRecheck never entered")
		}
		// While PR #7 is being fetched, PR #8 starts a review on head2, then pushes head3 on GitHub.
		actor(func() {
			pr := e.prs[k8]
			pr.decision = policy.Decision{Action: policy.ActionRun, Trigger: policy.TriggerWatch, Head: "head2"}
			e.startAttempt(pr, now, nil)
		})
		a8First := h.awaitStarted()
		pr8ServerHead.Store("head3")
		unblockPR7()

		// Now QueueRechecks fetches PR #8 -> gets fresher head3 and pauses in PR #8 CanRecheck.
		select {
		case <-pr8Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("PR #8 CanRecheck never entered")
		}
		// Even if PR #8 finishes head2 and starts another head2 attempt during CanRecheck,
		// fresher unseen head3 must never be downgraded to head2.
		h.finishAndWait(a8First.ID, ExecResult{Err: context.Canceled})
		actor(func() {
			pr := e.prs[k8]
			pr.decision = policy.Decision{Action: policy.ActionRun, Trigger: policy.TriggerWatch, Head: "head2"}
			e.startAttempt(pr, now, nil)
		})
		a8Second := h.awaitStarted()
		unblockPR8()

		select {
		case <-pass1:
		case <-time.After(5 * time.Second):
			t.Fatal("reply sync did not finish")
		}
		h.barrier()

		b, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r")
		if err != nil {
			t.Fatal(err)
		}
		q8, ok := b.Request(801)
		if !ok || q8.Head != "head3" {
			t.Fatalf("PR #8 fresher head3 was downgraded: ok=%v q=%+v", ok, q8)
		}
		h.finishAndWait(a8Second.ID, ExecResult{Err: context.Canceled})
	})
}

func TestAuthorizedRecheckPreservedWhenPendingCommandRejected(t *testing.T) {
	for _, mode := range []string{"same_head", "push_head"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			e := h.engine
			h.cfg.Watch.Debounce = "0s"
			h.cfg.Watch.Authors = []string{"OWNER"}
			h.cfg.Watch.Who = "all"
			h.watcher.scopes["o/r"] = policy.RepoScope{Watched: true, WriteReview: true}

			k := state.NewPRKey("o", "r", 7)
			posted := store.Draft{
				ID: "posted", Owner: "o", Repo: "r", Number: 7, HeadSHA: "same",
				Status: store.DraftPosted,
				Posted: &store.PostRecord{ReviewID: 3, PublisherID: 9, RootCommentIDs: map[string]int64{}},
			}
			doc := state.PRDoc{Key: k, Repo: "o/r", Number: 7, Tracked: true}
			for i := int64(1); i <= 2; i++ {
				f := finding.Finding{ID: fmt.Sprintf("f%d", i), Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
				posted.Findings = append(posted.Findings, f)
				posted.Posted.RootCommentIDs[f.ID] = i
				doc.Findings = append(doc.Findings, state.FindingEntry{PRFinding: store.PRFinding{Repo: "o/r", Number: 7, PostedDraftID: posted.ID, Finding: f, CommentID: i, Status: store.PRFindingOpen}})
			}
			doc.Drafts = []store.Draft{posted}
			if err := h.store.SavePR(doc); err != nil {
				t.Fatal(err)
			}

			now := h.clock.Now()
			var stage atomic.Int32
			var serverHead atomic.Value
			serverHead.Store("same")
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var pauseOnce sync.Once

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				st := stage.Load()
				if st == 0 {
					w.Header().Set("Date", now.Format(http.TimeFormat))
				} else {
					w.Header().Set("Date", now.Add(10*time.Minute).Format(http.TimeFormat))
				}
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"id":9,"login":"me"}`)
				case "/repos/o/r/pulls/7":
					fmt.Fprintf(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":%q}}`, serverHead.Load().(string))
				case "/repos/o/r/collaborators/outsider/permission":
					pauseOnce.Do(func() {
						close(entered)
						select {
						case <-release:
						case <-r.Context().Done():
						}
					})
					// Unauthorized user: read-only permission.
					fmt.Fprint(w, `{"role_name":"read","user":{"id":44,"login":"outsider"}}`)
				case "/repos/o/r/pulls/comments", "/repos/o/r/pulls/7/comments":
					rows := []map[string]any{
						{"id": 1, "in_reply_to_id": 0, "pull_request_review_id": 3, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7", "user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": "root", "created_at": now, "updated_at": now},
						{"id": 2, "in_reply_to_id": 0, "pull_request_review_id": 3, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7", "user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": "root", "created_at": now, "updated_at": now},
					}
					if st >= 1 {
						// Authorized PR author command 25 (q1).
						rows = append(rows, map[string]any{
							"id": 25, "in_reply_to_id": 2, "pull_request_review_id": 3,
							"pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7",
							"user":             map[string]any{"id": 42, "login": "alice", "type": "User"},
							"body":             "/margo recheck\nauthorized q1",
							"created_at":       now, "updated_at": now.Add(time.Minute),
						})
					}
					if st >= 2 {
						// Unauthorized outsider command 29 (c2).
						rows = append(rows, map[string]any{
							"id": 29, "in_reply_to_id": 2, "pull_request_review_id": 3,
							"pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7",
							"user":             map[string]any{"id": 44, "login": "outsider", "type": "User"},
							"body":             "/margo recheck\nunauthorized c2",
							"created_at":       now, "updated_at": now.Add(2 * time.Minute),
						})
					}
					if err := json.NewEncoder(w).Encode(rows); err != nil {
						t.Error(err)
					}
				default:
					t.Errorf("unexpected %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
			if _, err := c.CurrentUser(t.Context()); err != nil {
				t.Fatal(err)
			}
			e.watcher = localReads{h.watcher, c}
			e.me = "me"
			e.cfg = h.cfg
			e.settings.Who = "all"
			e.settings.Authors = []string{"OWNER"}
			e.discovery.inventory.Repos = []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable)}}
			e.pr(k).obs = &policy.Observation{State: "open", HeadSHA: "same", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}
			var err error
			e.book, err = state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}

			go e.loop(h.ctx)
			defer func() {
				unblock()
				h.cancel()
				e.pubCancel()
				select {
				case <-e.loopDone:
				case <-time.After(5 * time.Second):
					t.Errorf("%s: cleanup timed out waiting for actor loop", mode)
					return
				}
				bgDone := make(chan struct{})
				go func() { e.bgWG.Wait(); close(bgDone) }()
				select {
				case <-bgDone:
				case <-time.After(5 * time.Second):
					t.Errorf("%s: cleanup timed out waiting for background reply sync", mode)
				}
			}()

			actor := func(fn func()) {
				t.Helper()
				if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			startScan := func(st int32) chan struct{} {
				stage.Store(st)
				done := make(chan struct{})
				actor(func() {
					e.stopReplies()
					e.startReplies()
					e.replies.onPassDone = append(e.replies.onPassDone, func() { close(done) })
				})
				return done
			}

			// Stage 0 + 1: authorize and queue q1 (comment 25) on "same" without starting target recheck yet.
			<-startScan(0)
			<-startScan(1)
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r")
			if err != nil {
				t.Fatal(err)
			}
			q1, ok := b.Request(25)
			if !ok {
				t.Fatalf("missing initial authorized q1: %+v", b.Rechecks)
			}

			// Enable target executor and start whole-PR review carrying q1 in a.Pending.
			reviewHead := "same"
			if mode == "push_head" {
				reviewHead = "next"
				serverHead.Store("next")
			}
			actor(func() {
				e.executor = targetExecutor{h.exec}
				e.cfg.Watch.AutoPost = true
				h.cfg.Watch.AutoPost = true
				pr := e.prs[k]
				if mode == "push_head" {
					nextPull := openPull(7, "alice", "next")
					nextPull.AuthorAssociation = "OWNER"
					e.observeOpenPull(k, nextPull, now)
				}
				pr.decision = policy.Decision{Action: policy.ActionRun, Trigger: policy.TriggerWatch, Head: reviewHead}
				e.startAttempt(pr, now, nil)
			})
			whole := h.awaitStarted()
			if whole.Head != reviewHead || len(whole.Pending) != 1 || whole.Pending[0].ID != 25 {
				t.Fatalf("expected whole-PR review evaluating q1 on %s, got %+v", reviewHead, whole)
			}

			// Stage 2: unauthorized outsider comment 29 (c2) is discovered into b.Pending
			// and pauses inside CanRecheck.
			pass2 := startScan(2)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("CanRecheck for outsider c2 never entered")
			}

			// Whole-PR review finishes while c2 is awaiting CanRecheck.
			d := draftFor("o", "r", 7, reviewHead)
			d.Rechecks = []finding.Recheck{
				{ID: "f2", Status: finding.RecheckResolved, Note: "evaluated q1"},
				{ID: "f1", Status: finding.RecheckOpen},
			}
			v := h.finishAndWait(whole.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 13}})
			if v.Outcome != state.OutcomeSucceeded || v.DraftID == "" {
				t.Fatalf("whole-PR review failed: %+v", v)
			}
			saved, err := e.book.LoadDraft(v.DraftID)
			if err != nil {
				t.Fatal(err)
			}
			if len(saved.Rechecks) != 1 || saved.Rechecks[0].ID != "f1" {
				t.Fatalf("expected f2 stripped while c2 pending auth, got %+v", saved.Rechecks)
			}
			// Crucial invariant: q1 was NOT consumed since f2 was stripped solely due to pendingAuth!
			if _, stillEligible := e.book.RecheckTarget(k, q1.Key()); !stillEligible {
				t.Fatal("authorized q1 was prematurely consumed before c2 authorization finished")
			}

			// Release CanRecheck for c2 -> returns read (unauthorized) and drops c2.
			unblock()
			select {
			case <-pass2:
			case <-time.After(5 * time.Second):
				t.Fatal("stage 2 reply sync did not finish")
			}
			h.barrier()

			b, err = followup.LoadInbox(h.store, c.BaseURL, 9, "o/r")
			if err != nil {
				t.Fatal(err)
			}
			if _, hasC2 := b.Request(29); hasC2 || len(b.Pending[29]) != 0 {
				t.Fatalf("unauthorized c2 was not dropped cleanly: pending=%d rechecks=%+v", len(b.Pending[29]), b.Rechecks)
			}
			q1After, hasQ1 := b.Request(25)
			if !hasQ1 || q1After.Head != reviewHead {
				t.Fatalf("authorized q1 missing or wrong head after c2 rejection: ok=%v q=%+v wantHead=%s", hasQ1, q1After, reviewHead)
			}
			if _, stillEligible := e.book.RecheckTarget(k, q1After.Key()); !stillEligible {
				t.Fatalf("authorized q1 no longer eligible after c2 rejection: %+v", q1After)
			}

			// q1 must immediately dispatch and complete on reviewHead!
			target := h.awaitStarted()
			if target.Trigger != triggerRecheck || target.RequestID != "f2" || target.Head != reviewHead {
				t.Fatalf("expected target recheck for q1 on %s, got %+v", reviewHead, target)
			}
			final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "q1 preserved"}
			tv := h.finishAndWait(target.ID, ExecResult{Rechecks: []finding.Recheck{final}, Usage: &state.Usage{Output: 7}})
			if tv.Outcome != state.OutcomeSucceeded {
				t.Fatalf("target recheck for preserved q1 failed: %+v", tv)
			}
			if got, ok := e.book.RecheckResult(k, q1After.Key()); !ok || got != final {
				t.Fatalf("preserved q1 result not recorded: ok=%v %+v", ok, got)
			}
		})
	}
}
