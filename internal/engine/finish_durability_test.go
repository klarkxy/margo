package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestFailedFinishJournalBlocksAutoPostAndRecoversDraft(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	h.engine.executor = checkpointExecutor{h.exec, review.NewCheckpointStore(dir)}
	h.cfg.Watch.AutoPost = true
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(5*time.Minute + time.Second)
	attempt := h.awaitStarted()
	if attempt.Trigger != policy.TriggerWatch {
		t.Fatalf("fixture must be eligible for auto-post: %+v", attempt)
	}
	journal := filepath.Join(h.store.Dir(), "attempts", h.clock.Now().UTC().Format("2006-01")+".jsonl")
	if err := os.Rename(journal, journal+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}

	before := seedPRCheckpointAt(t, dir, "a", "o/r#1", "aaa111", h.clock.Now().Add(-time.Second))
	view := h.finishAndWait(attempt.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	if view.Outcome != state.OutcomeInterrupted || view.DraftID == "" || h.engine.Snapshot().Readiness != "recovery_failed" {
		t.Fatalf("must retain the draft without reporting success: %+v", view)
	}
	h.barrier()
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("auto-posted unjournaled draft %s", id)
	default:
	}
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(journal+".saved", journal); err != nil {
		t.Fatal(err)
	}
	h.stop()

	checkPRCheckpoint(t, dir, before, true)
	after := seedPRCheckpointAt(t, dir, "b", "o/r#1", "aaa111", h.clock.Now().Add(time.Second))
	recovered, book := recoverFinishForTest(t, h)
	recovered.bgWG.Wait()
	checkPRCheckpoint(t, dir, before, false)
	checkPRCheckpoint(t, dir, after, true)
	if got, ok := recovered.attemptByID(attempt.ID); !ok || got.Outcome != state.OutcomeSucceeded || got.DraftID != view.DraftID {
		t.Fatalf("recovered attempt = %+v, want success with original draft %q", got, view.DraftID)
	}
	if _, err := book.LoadDraft(view.DraftID); err != nil {
		t.Fatal(err)
	}
	if events := book.PendingAttemptFinishes(); len(events) != 0 {
		t.Fatalf("replayed handoff still present: %+v", events)
	}
	assertSingleFinishedEvent(t, h.store, attempt.ID)
}

func TestRecoveryAcknowledgesAlreadyJournaledFinishWithoutDuplicatingIt(t *testing.T) {
	h := newHarness(t)
	now := h.clock.Now()
	const id = "000000000000000000001"
	key := state.NewPRKey("o", "r", 1)
	started := state.AttemptEvent{Ev: state.EvStarted, ID: id, At: now, PR: key.String(), Head: "aaa111"}
	if err := h.store.AppendAttempt(started); err != nil {
		t.Fatal(err)
	}
	finish := state.AttemptEvent{Ev: state.EvFinished, ID: id, At: now, PR: key.String(), Head: "aaa111", Outcome: state.OutcomeSucceeded}
	draft := draftFor("o", "r", 1, "aaa111")
	if err := h.book.SaveDraftWithAttemptFinish(draft, finish); err != nil {
		t.Fatal(err)
	}
	finish.DraftID = draft.ID
	if err := h.store.AppendAttempt(finish); err != nil {
		t.Fatal(err)
	}
	_, book := recoverFinishForTest(t, h)
	if events := book.PendingAttemptFinishes(); len(events) != 0 {
		t.Fatalf("journaled handoff still present: %+v", events)
	}
	assertSingleFinishedEvent(t, h.store, id)
}

func recoverFinishForTest(t *testing.T, h *harness) (*Engine, *state.Book) {
	t.Helper()
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := New(Options{Store: h.store, Book: book, Clock: h.clock, LoadConfig: h.engine.loadConfig, Executor: h.engine.executor})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.bgCancel)
	t.Cleanup(engine.pubCancel)
	if got := engine.recoverStartup(context.Background()); got != "ready" {
		t.Fatalf("startup readiness = %q", got)
	}
	return engine, book
}

func assertSingleFinishedEvent(t *testing.T, store *state.Store, attemptID string) {
	t.Helper()
	count := 0
	_, err := store.ScanAttempts(func(event state.AttemptEvent) error {
		if event.ID == attemptID && event.Ev == state.EvFinished {
			count++
		}
		return nil
	})
	if err != nil || count != 1 {
		t.Fatalf("finished count = %d, err = %v", count, err)
	}
}
