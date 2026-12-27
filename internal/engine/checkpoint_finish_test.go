package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestCheckpointFinishMarkerMustPrecedeAcknowledgement(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	s := review.NewCheckpointStore(dir)
	h.engine.executor = checkpointExecutor{h.exec, s}
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "head"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	at := h.clock.Now()
	older := seedPRCheckpointAt(t, dir, "a", a.PR.String(), "head", at.Add(-time.Second))
	if err := s.RecordFinish(a.PR.String(), "head", at.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(dir, ".*.finished"))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	marker := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(paths[0]), "."), ".finished")
	unlock, err := store.AcquireCheckpoint(dir, marker)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	v := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "head")})
	h.stop()
	h.engine.bgWG.Wait()
	if v.DraftID == "" || len(h.book.PendingAttemptFinishes()) != 1 || h.engine.Snapshot().Readiness != "recovery_failed" {
		t.Fatalf("finish acknowledged despite busy cutoff: %+v", v)
	}
	h.clock.Advance(time.Hour)
	newer := seedPRCheckpointAt(t, dir, "b", a.PR.String(), "head", at.Add(time.Second))
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(Options{Book: book, Store: h.store, Clock: h.clock, Executor: h.engine.executor, LoadConfig: h.engine.loadConfig})
	if err != nil {
		t.Fatal(err)
	}
	defer e.bgCancel()
	defer e.pubCancel()
	if got := e.recoverStartup(context.Background()); got != "recovery_failed" || len(book.PendingAttemptFinishes()) != 1 {
		t.Fatalf("lost replay during contention: %s", got)
	}
	e.bgWG.Wait()
	unlock()
	recovered, book := recoverFinishForTest(t, h)
	recovered.bgWG.Wait()
	if len(book.PendingAttemptFinishes()) != 0 {
		t.Fatal("finish not acknowledged after repair")
	}
	data, err := os.ReadFile(paths[0])
	if err != nil || string(data) != at.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("wrong cutoff %q %v", data, err)
	}
	checkPRCheckpoint(t, dir, older, false)
	checkPRCheckpoint(t, dir, newer, true)
	assertSingleFinishedEvent(t, h.store, a.ID)
}

func TestCheckpointLegacyFinishUsesPersistedDraftHead(t *testing.T) {
	for _, journaled := range []bool{true, false} {
		h := newHarness(t)
		defer h.cancel()
		dir := t.TempDir()
		h.engine.executor = checkpointExecutor{h.exec, review.NewCheckpointStore(dir)}
		key := state.NewPRKey("o", "r", 1)
		at := h.clock.Now()
		ev := state.AttemptEvent{Ev: state.EvStarted, ID: "legacy", PR: key.String(), Head: "scheduled", At: at}
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
		ev.Ev, ev.Outcome = state.EvFinished, state.OutcomeSucceeded
		d := draftFor("o", "r", 1, "actual")
		if err := h.book.SaveDraftWithAttemptFinish(d, ev); err != nil {
			t.Fatal(err)
		}
		if journaled {
			ev.DraftID = d.ID
			if err := h.store.AppendAttempt(ev); err != nil {
				t.Fatal(err)
			}
		}
		scheduled := seedPRCheckpointAt(t, dir, "c", key.String(), "scheduled", at.Add(-time.Minute))
		actual := seedPRCheckpointAt(t, dir, "d", key.String(), "actual", at.Add(-time.Minute))
		e, book := recoverFinishForTest(t, h)
		e.bgWG.Wait()
		checkPRCheckpoint(t, dir, scheduled, true)
		checkPRCheckpoint(t, dir, actual, false)
		if len(book.PendingAttemptFinishes()) != 0 {
			t.Fatal("did not acknowledge verified finish")
		}
		assertSingleFinishedEvent(t, h.store, ev.ID)
	}
}

func TestCheckpointUnverifiableLegacyFinishStaysPending(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	s := review.NewCheckpointStore(t.TempDir())
	key := state.NewPRKey("o", "r", 1)
	ev := state.AttemptEvent{Ev: state.EvStarted, ID: "missing-head", PR: key.String(), Head: "scheduled", At: h.clock.Now()}
	if err := h.store.AppendAttempt(ev); err != nil {
		t.Fatal(err)
	}
	ev.Ev, ev.Outcome = state.EvFinished, state.OutcomeSucceeded
	d := draftFor("o", "r", 1, "")
	if err := h.book.SaveDraftWithAttemptFinish(d, ev); err != nil {
		t.Fatal(err)
	}
	h.engine.executor = checkpointExecutor{h.exec, s}
	if got := h.engine.recoverStartup(t.Context()); got != "recovery_failed" || len(h.book.PendingAttemptFinishes()) != 1 {
		t.Fatalf("unverified finish was acknowledged: %s", got)
	}
	ev.DraftID = d.ID
	d.HeadSHA = "actual"
	if err := h.book.SaveDraft(d); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.finishDraftCheckpoint(state.NewPRKey("o", "r", 2), ev); err == nil {
		t.Fatal("accepted a draft belonging to another PR")
	}
	h.engine.bgWG.Wait()
	recovered, book := recoverFinishForTest(t, h)
	recovered.bgWG.Wait()
	if len(book.PendingAttemptFinishes()) != 0 {
		t.Fatal("verified event did not recover")
	}
	assertSingleFinishedEvent(t, h.store, ev.ID)
}
