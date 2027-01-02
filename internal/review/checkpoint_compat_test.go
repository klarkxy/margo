package review

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func legacyFixture(t *testing.T) (Options, CommonPrompts, string, string) {
	t.Helper()
	in := surveyTestInput(t)
	in.Mode = source.ModePR
	in.Head = "revision"
	in.PR = &source.PRRef{Owner: "o", Repo: "r", Number: 7, Body: "old"}
	opts := Options{Input: in, Model: "m", Language: "en", ContextWindow: 128000, Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir())}
	opts.checklists = newChecklistSnapshot(t.Context(), in, false, 0)
	common := BuildCommonWithBudget(in, "en", opts.ContextWindow)
	key := ComputeInputFingerprint(common, opts)
	return opts, common, key, key
}

func TestCheckpointFinishBlocksReuseBeforeSweep(t *testing.T) {
	opts, common, _, key := legacyFixture(t)
	s := opts.Checkpoints
	cutoff := time.Now().UTC()
	cp := Checkpoint{Version: checkpointFormatVersion, Key: key, SurveyDone: true, SurveyText: "finished", UpdatedAt: cutoff.Add(-time.Minute)}
	cp.setOwner(opts.Input)
	if err := s.Save(&cp); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordFinish("O/R#7", "REVISION", cutoff); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordFinish("o/r#7", "revision", cutoff.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if s.finishedBefore("o/r#8", "revision", time.Time{}) || s.finishedBefore("o/r#7", "next", time.Time{}) ||
		s.finishedBefore("o/r#7", "revision", cutoff) {
		t.Fatal("finish crossed PR, head or writer boundary")
	}
	// No sweep has run, and a new store has no in-memory state to rely on.
	opts.Checkpoints = NewCheckpointStore(s.dir)
	c, release := beginCheckpoint(opts, common, key)
	if c == nil || c.cp.SurveyDone {
		t.Fatal("reused finished work")
	}
	c.recordSurveyDone(agent.Result{Text: "new"}, AgentReport{}, "task")
	release()
	c, release = beginCheckpoint(opts, common, key)
	if c == nil || c.cp.SurveyText != "new" {
		t.Fatal("rejected new progress")
	}
	c.finish(opts)
	release()
	c, release = beginCheckpoint(opts, common, key)
	defer release()
	if c == nil || c.cp.SurveyDone {
		t.Fatal("reused finished progress")
	}
}

func TestCheckpointFreshRunCannotAdoptBusyV8OnFallback(t *testing.T) {
	opts, common, _, key := legacyFixture(t)
	s := opts.Checkpoints
	if err := s.Save(&Checkpoint{Version: checkpointFormatVersion, Key: key, SurveyDone: true, SurveyText: "competing"}); err != nil {
		t.Fatal(err)
	}
	owner, err := store.AcquireCheckpoint(s.dir, key)
	if err != nil {
		t.Fatal(err)
	}
	defer owner()
	scoped, closeRun := s.ForFreshRun()
	defer closeRun()
	opts.Checkpoints = scoped
	for _, first := range []bool{true, false} {
		opts.Fresh = first
		c, release := beginCheckpoint(opts, common, key)
		release()
		if c != nil {
			t.Fatal("adopted another run's work")
		}
		owner()
	}
	if cp, err := s.Load(key); err != nil || cp == nil || cp.SurveyText != "competing" {
		t.Fatal("changed another run's checkpoint")
	}
}

func TestCheckpointFreshCutoffIsScopedAndFailClosed(t *testing.T) {
	opts, common, _, key := legacyFixture(t)
	s := opts.Checkpoints
	if err := s.Save(&Checkpoint{Key: key, Version: checkpointFormatVersion, SurveyDone: true, SurveyText: "newer", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(s.dir, store.CheckpointFinishMarker(key))
	if err := os.WriteFile(marker, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, fresh := range []bool{true, false} {
		opts.Fresh = fresh
		c, release := beginCheckpoint(opts, common, key)
		release()
		if c != nil {
			t.Fatal("unreadable cutoff permitted destructive purge or resume")
		}
	}
	if err := os.WriteFile(marker, []byte(time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		t.Fatal(err)
	}
	c, release := beginCheckpoint(opts, common, key)
	defer release()
	if c == nil || c.cp.SurveyText != "newer" {
		t.Fatal("cutoff damaged or rejected newer progress")
	}
}
