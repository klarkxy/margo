package engine

import (
	"errors"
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

type checkpointExecutor struct {
	*fakeExecutor
	store *review.CheckpointStore
}

func (x checkpointExecutor) checkpointStore() *review.CheckpointStore { return x.store }

func seedPRCheckpoint(t *testing.T, dir, ch, pr, head string) string {
	t.Helper()
	return seedPRCheckpointAt(t, dir, ch, pr, head, time.Now())
}

func seedPRCheckpointAt(t *testing.T, dir, ch, pr, head string, when time.Time) string {
	t.Helper()
	key := strings.Repeat(ch, 64)
	s := review.NewCheckpointStore(dir)
	if err := s.Save(&review.Checkpoint{Key: key, Version: 1, PR: pr, Head: head, UpdatedAt: when, SurveyDone: true, SurveyText: strings.Repeat("data", 5000)}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, key+".leftover.tmp"), []byte("unused"), 0600); err != nil {
		t.Fatal(err)
	}
	return key
}

func checkPRCheckpoint(t *testing.T, dir, key string, want bool) {
	t.Helper()
	for _, suffix := range []string{".json", ".leftover.tmp"} {
		_, err := os.Stat(filepath.Join(dir, key+suffix))
		if want && err != nil || !want && !os.IsNotExist(err) {
			t.Errorf("%s%s present=%v: %v", key[:1], suffix, want, err)
		}
	}
}

func TestCheckpointCleanupOnObservedPushAndConfirmedClose(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	dir := t.TempDir()
	e := h.engine
	e.executor = &RunnerExecutor{Checkpoints: review.NewCheckpointStore(dir)}
	key := state.NewPRKey("o", "r", 7)
	old := seedPRCheckpoint(t, dir, "a", "O/R#7", "old")
	current := seedPRCheckpoint(t, dir, "b", key.String(), "NEW")
	other := seedPRCheckpoint(t, dir, "c", "o/other#7", "old")
	legacy := seedPRCheckpoint(t, dir, "d", "", "")
	active := seedPRCheckpoint(t, dir, "e", key.String(), "older")
	release, err := store.AcquireCheckpoint(dir, active)
	if err != nil {
		t.Fatal(err)
	}
	e.observeOpenPull(key, openPull(7, "me", "new"), time.Now())
	e.bgWG.Wait()
	checkPRCheckpoint(t, dir, old, false)
	for _, k := range []string{active, current, other, legacy} {
		checkPRCheckpoint(t, dir, k, true)
	}
	release()
	if err := e.closePull(key); err != nil {
		t.Fatal(err)
	}
	e.bgWG.Wait()
	checkPRCheckpoint(t, dir, active, false)
	checkPRCheckpoint(t, dir, current, false)
	checkPRCheckpoint(t, dir, other, true)
	checkPRCheckpoint(t, dir, legacy, true)
}

func TestCheckpointSupersededExitDoesNotReplayStaleObservation(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	h.engine.executor = checkpointExecutor{h.exec, review.NewCheckpointStore(dir)}
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "first")),
		pullResult("o/r", "o", "r", openPull(1, "me", "second")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	old := seedPRCheckpoint(t, dir, "a", first.PR.String(), "first")
	release, err := store.AcquireCheckpoint(dir, old)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	h.advance(10 * time.Minute)
	h.releasePoll()
	h.exec.waitCanceled(t, first.ID)
	// Another process has already observed a third head.
	newer := seedPRCheckpoint(t, dir, "c", first.PR.String(), "third")
	// Another client also saw a force push back to the original head.
	rolledBack := seedPRCheckpoint(t, dir, "d", first.PR.String(), "first")
	release()
	v := h.finishAndWait(first.ID, ExecResult{Err: errors.New("superseded")})
	if v.Outcome != state.OutcomeSuperseded {
		t.Fatalf("outcome=%v", v.Outcome)
	}
	h.stop()
	h.engine.bgWG.Wait()
	checkPRCheckpoint(t, dir, old, false)
	checkPRCheckpoint(t, dir, rolledBack, true)
	checkPRCheckpoint(t, dir, newer, true)
}

func TestCheckpointFinishUsesActualRevision(t *testing.T) {
	for _, outcome := range []string{"draft", "noop"} {
		t.Run(outcome, func(t *testing.T) {
			h := newHarness(t)
			dir := t.TempDir()
			h.engine.executor = checkpointExecutor{h.exec, review.NewCheckpointStore(dir)}
			h.cfg.Watch.Debounce = "1ms"
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "scheduled"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(2 * time.Millisecond)
			a := h.awaitStarted()
			if a.Head != "scheduled" || a.ExpectedHead != "" {
				t.Fatalf("want unpinned attempt: %+v", a)
			}
			// Match the attempt clock used by both live and replayed finishes.
			before := h.clock.Now().Add(-time.Second)
			old := seedPRCheckpointAt(t, dir, "a", "o/r#1", "scheduled", before)
			completed := seedPRCheckpointAt(t, dir, "b", "o/r#1", "actual", before)
			other := seedPRCheckpoint(t, dir, "c", "o/r#2", "actual")
			pull := openPull(1, "me", "actual")
			newer := seedPRCheckpoint(t, dir, "d", "o/r#1", "newer")
			result := ExecResult{Model: "m", Pull: &pull, SkippedNoOp: outcome == "noop"}
			if !result.SkippedNoOp {
				result.Draft = draftFor("o", "r", 1, "actual")
			}
			v := h.finishAndWait(a.ID, result)
			if v.Outcome != state.OutcomeSucceeded || v.Head != "actual" {
				t.Fatalf("wrong durable revision: %+v", v)
			}
			h.stop()
			// The harness bounds graceful shutdown at 100 ms. Wait for the
			// actual background sweep before inspecting either file.
			h.engine.bgWG.Wait()
			checkPRCheckpoint(t, dir, old, false)
			checkPRCheckpoint(t, dir, completed, false)
			checkPRCheckpoint(t, dir, newer, true)
			checkPRCheckpoint(t, dir, other, true)
			if result.SkippedNoOp {
				heads := h.book.CoveredHeads(a.PR)
				if !heads["actual"] || heads["scheduled"] {
					t.Fatalf("covered %v", heads)
				}
			}
		})
	}
}

func TestCheckpointCleanupAfterDurablePartialDraft(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	h.engine.executor = checkpointExecutor{h.exec, review.NewCheckpointStore(dir)}
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "rev"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	before := h.clock.Now().Add(-time.Second)
	one := seedPRCheckpointAt(t, dir, "a", "o/r#1", "rev", before)
	two := seedPRCheckpointAt(t, dir, "b", "o/r#1", "rev", before)
	other := seedPRCheckpoint(t, dir, "c", "o/r#2", "rev")
	draft := draftFor("o", "r", 1, "rev")
	draft.IncompleteDirections = []string{"2. concurrency"}
	v := h.finishAndWait(a.ID, ExecResult{Model: "m", Draft: draft})
	if v.DraftID == "" || v.Outcome != state.OutcomeSucceeded {
		t.Fatalf("finish: %+v", v)
	}
	h.stop()
	h.engine.bgWG.Wait()
	checkPRCheckpoint(t, dir, one, false)
	checkPRCheckpoint(t, dir, two, false)
	checkPRCheckpoint(t, dir, other, true)
}
