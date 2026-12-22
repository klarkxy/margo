package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
)

func TestTargetObservedHeadChange(t *testing.T) {
	for _, phase := range []string{"prepare", "final", "concurrent refresh"} {
		t.Run(phase, func(t *testing.T) {
			h, _, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() { e.executor = targetExecutor{h.exec}; e.settings.Debounce = 5 * time.Minute })
			scan(1)
			a := h.awaitStarted()
			if a.Trigger != triggerRecheck || a.ExpectedHead != "same" || a.RequestID != "f2" {
				t.Fatal(a)
			}
			old := openPull(7, "alice", "same")
			old.AuthorAssociation = "OWNER"
			next := old
			next.HeadSHA = "next"
			result := ExecResult{Pull: &next, Err: runner.ErrRefused, Usage: &state.Usage{Output: 17}}
			if phase == "final" {
				scan(10) // The final GetPR now returns the new head.
				result.Pull, result.Err = &old, nil
				result.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckRebutted}}
			} else if phase == "concurrent refresh" {
				actor(func() { e.observeOpenPull(k, old, h.clock.Now()) })
			}
			v := h.finishAndWait(a.ID, result)
			if v.Outcome != state.OutcomeSuperseded || v.ErrorClass != "" || v.Error != "" || v.Head != "same" {
				t.Fatal(v)
			}
			scan(1) // Write the old requests back with spare hourly capacity.
			h.expectNoStart()
			actor(func() {
				pr := e.prs[k]
				if phase == "concurrent refresh" {
					if !pr.verificationPending || pr.obs.HeadSHA != "same" {
						t.Error("stale result replaced a newer observation")
					}
				} else if pr.obs.HeadSHA != "next" || pr.verificationPending {
					t.Error("lost the verified head change")
				}
				if g, r := e.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 17 || r != 17 || len(e.watchStarts) != 1 {
					t.Error(g, r, e.watchStarts)
				}
				e.beginShutdown()
			})
			<-e.loopDone
			assertSingleFinishedEvent(t, h.store, a.ID)
			book, err := state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			restarted, err := New(Options{Store: h.store, Book: book, Watcher: e.watcher, Executor: e.executor, Clock: h.clock, LoadConfig: e.loadConfig})
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.bgCancel()
			defer restarted.pubCancel()
			if restarted.recoverStartup(t.Context()) != "ready" || len(restarted.watchStarts) != 1 || restarted.lastFinished(k) != nil {
				t.Fatal("replay changed the watch budget or full-review history")
			}
			if g, r := restarted.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 17 || r != 17 {
				t.Fatal(g, r)
			}
			restarted.me, restarted.cfg, restarted.settings = "me", h.cfg, e.settings
			restarted.discovery.inventory.Repos = e.discovery.inventory.Repos
			restarted.observeOpenPull(k, next, h.clock.Now().Add(-time.Hour))
			pr := restarted.prs[k]
			pr.rechecks = restarted.pendingRechecks(k)
			restarted.decideAndDispatch([]state.PRKey{k})
			go restarted.loop(h.ctx)
			defer func() { h.cancel(); <-restarted.loopDone; restarted.bgWG.Wait() }()
			h.engine = restarted
			push := h.awaitStarted()
			if push.Trigger != policy.TriggerWatch || push.Head != "next" || len(push.Pending) == 0 {
				t.Fatal(push)
			}
			found := false
			for _, q := range push.Pending {
				if q.FindingID == "f2" && q.Head == "same" {
					found = true
				}
			}
			if !found {
				t.Fatalf("lost old evidence on restart: %+v", push.Pending)
			}
			d := draftFor("o", "r", 7, "next")
			d.Rechecks = []finding.Recheck{{ID: "f1", Status: finding.RecheckOpen}, {ID: "f2", Status: finding.RecheckOpen}}
			if got := h.finishAndWait(push.ID, ExecResult{Draft: d}); got.Outcome != state.OutcomeSucceeded {
				t.Fatal(got)
			}
			h.expectNoStart()
			if err := restarted.call(t.Context(), func() error {
				if pending := restarted.pendingRechecks(k); len(pending) != 0 {
					t.Errorf("unconsumed evidence: %+v", pending)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
