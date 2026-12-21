package engine

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/policy"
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
			if len(doc.Drafts) != 1 || len(doc.Findings) != 2 || len(h.publisher.posts) != 0 || book.HasPendingDraft(k) {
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
				s, err := e.RecheckByComment(t.Context(), k, 21)
				if err != nil || s.Result == nil || s.Result.Note != "guard a.go:1" {
					t.Fatal(s, err)
				}
			}
			h.expectNoStart()
		})
	}
}
