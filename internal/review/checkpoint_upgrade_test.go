package review

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestLegacyCheckpointUpgradeOwnsBothKeysAndPreservesOutputs(t *testing.T) {
	dir := t.TempDir()
	s := NewCheckpointStore(dir)
	in := surveyTestInput(t)
	in.Mode = source.ModePR
	in.PR = &source.PRRef{Owner: "o", Repo: "r", Number: 7}
	in.Head = "current"
	opts := Options{Input: in, Model: "m", Language: "en", Plan: "survey", Checkpoints: s}
	opts.checklists = newChecklistSnapshot(t.Context(), in, false, 0)
	common := BuildCommon(in, "en")
	key := ComputeInputFingerprint(common, opts)
	old := checkpointFingerprint(common, opts, opts.checklists, true)
	if old == key {
		t.Fatal("fixture must exercise a key change")
	}
	id := strings.Repeat("A", 26)
	cp := Checkpoint{Key: old, Version: checkpointFormatVersion, SurveyDone: true, SurveyText: "retained",
		Outputs: map[string]agent.ResultSource{id: {Head: in.Head}, "../invalid": {Head: in.Head}},
		InProgressAgents: map[string]agent.TurnCheckpoint{"planner": {
			Model: "m", CompletedTurns: 3, Messages: []llm.Message{llm.TextMessage("user", "bad")},
		}},
	}
	if err := s.Save(&cp); err != nil {
		t.Fatal(err)
	}
	payload := func(k string) string { return filepath.Join(dir, k+"."+id+".tmp") }
	if err := os.WriteFile(payload(old), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}

	hold, err := store.AcquireCheckpoint(dir, old)
	if err != nil {
		t.Fatal(err)
	}
	busy, release := beginCheckpoint(opts, common, key)
	if busy.cp.SurveyDone {
		t.Error("adopted active v7 record")
	}
	release()
	hold()

	// A destination collision must leave the old checkpoint readable and
	// must not overwrite unrelated output bytes.
	if err := os.WriteFile(payload(key), []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	failed, release := beginCheckpoint(opts, common, key)
	if failed != nil {
		t.Error("conflicting destination must disable persistence for this attempt")
	}
	release()
	if data, err := os.ReadFile(payload(key)); err != nil || string(data) != "unrelated" {
		t.Fatal("overwrote colliding output")
	}
	if err := os.Remove(payload(key)); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(payload(old)); err != nil || string(data) != "original" {
		t.Fatal("lost legacy output on failed migration")
	}

	current, release := beginCheckpoint(opts, common, key)
	defer release()
	if !current.cp.SurveyDone || current.cp.PR != "o/r#7" || current.cp.Head != in.Head || len(current.cp.Outputs) != 1 {
		t.Fatalf("upgrade lost identity or survey: %+v", current.cp)
	}
	if got, err := s.Load(old); err != nil || got == nil || !got.SurveyDone {
		t.Fatal("migration removed legacy record")
	}
	if data, err := os.ReadFile(payload(old)); err != nil || string(data) != "original" {
		t.Fatal("legacy reader lost its original output")
	}
	outputs := agent.ResumeOutputs(dir, key, in.Head, current.cp.Outputs)
	defer outputs.CloseKeeping(current.cp.Outputs)
	page, err := outputs.Call(t.Context(), json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(page, "original") {
		t.Fatalf("read_result: %s %v", page, err)
	}
	turn, _ := current.agentHooks("planner", agent.RunConfig{CheckpointModel: "m", MaxTurns: 3})
	if turn != nil {
		t.Fatal("poisoned planner replayed")
	}
	saved, err := s.Load(key)
	if err != nil || saved == nil || len(saved.InProgressAgents) != 0 || !saved.SurveyDone {
		t.Fatal("worker reset discarded survey")
	}
	opts.Fresh = true
	competing, done := beginCheckpoint(opts, common, key)
	defer done()
	if competing != nil {
		t.Fatal("concurrent fresh review acquired live key")
	}
	if err := s.Delete(key); !errors.Is(err, store.ErrCheckpointBusy) {
		t.Fatalf("delete active: %v", err)
	}
	if _, err := os.Stat(payload(key)); err != nil {
		t.Fatal(err)
	}
}

func TestCheckpointImportWithoutHardLinksIsExclusive(t *testing.T) {
	dir := t.TempDir()
	s := NewCheckpointStore(dir)
	key, id := strings.Repeat("b", 64), strings.Repeat("A", 26)
	path := func(id string) string { return filepath.Join(dir, key+"."+id+".tmp") }
	src, dst := filepath.Join(dir, "source"), path(id)
	if err := os.WriteFile(src, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(src)
	if err != nil {
		t.Fatal(err)
	}
	noLinks := func(string, string) error { return errors.ErrUnsupported }
	orphan, err := s.importPayload(src, key, id, info, noLinks)
	if err != nil || orphan == "" || orphan == id {
		t.Fatalf("first copy: %s %v", orphan, err)
	}
	// Simulate an interruption before the record was published.
	if err := os.Truncate(path(orphan), 2); err != nil {
		t.Fatal(err)
	}
	copyID, err := s.importPayload(src, key, id, info, noLinks)
	if err != nil || copyID == "" || copyID == orphan {
		t.Fatalf("retry: %s %v", copyID, err)
	}
	sources := map[string]agent.ResultSource{id: {Head: "h", CopyID: copyID}}
	outputs := agent.ResumeOutputs(dir, key, "h", sources)
	page, err := outputs.Call(t.Context(), json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(page, "original") || outputs.Sources()[id].CopyID != copyID {
		t.Fatalf("lost original handle: %s %v", page, err)
	}
	outputs.CloseKeeping(sources)
	agent.DeleteResults(dir, key, sources)
	if _, err := os.Stat(path(copyID)); !os.IsNotExist(err) {
		t.Fatal("retained copy")
	}
	if b, err := os.ReadFile(path(orphan)); err != nil || string(b) != "or" {
		t.Fatal("adopted or replaced earlier copy")
	}
	if err := os.WriteFile(dst, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	if created, err := s.importPayload(src, key, id, info, noLinks); err == nil || created != "" {
		t.Fatal("accepted unrelated copy")
	}
	for path, want := range map[string]string{src: "original", dst: "unrelated"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("changed %s", path)
		}
	}
}

func TestCheckpointImportRepairsInterruptedMarkerBeforeCleanup(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		opts, common, old, key := legacyFixture(t)
		s := opts.Checkpoints
		if err := s.Save(&Checkpoint{Version: checkpointFormatVersion, Key: old, SurveyDone: true, SurveyText: "legacy"}); err != nil {
			t.Fatal(err)
		}
		c, release := beginCheckpoint(opts, common, key)
		release()
		if c == nil || c.cp.ImportedFrom != old {
			t.Fatal("missing migration source")
		}
		// Simulate termination after publishing v8, before marking v7.
		marker := filepath.Join(s.dir, store.CheckpointImportMarker(old))
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		opts.Fresh = fresh
		opts.Input.BaseTip = "new base"
		newCommon := BuildCommonWithBudget(opts.Input, opts.Language, opts.ContextWindow)
		c, release = beginCheckpoint(opts, newCommon, key)
		if c == nil || c.cp.SurveyDone == fresh {
			t.Fatal("unexpected recovered state")
		}
		c.finish(opts)
		release()
		opts.Fresh = false
		opts.Input.BaseTip = ""
		next, release := beginCheckpoint(opts, common, key)
		release()
		if next == nil || next.cp.SurveyDone {
			t.Fatal("reimported completed work")
		}
		if original, err := s.Load(old); err != nil || original == nil || original.SurveyText != "legacy" {
			t.Fatal("repair damaged source")
		}
	}
}

func TestCheckpointRetryAdaptsChangedSurveyHandoffOnlyOnSameEndpoint(t *testing.T) {
	common := CommonPrompts{Repository: "repo", Change: "diff"}
	survey := largeCitedSurvey(common)
	slim := syntheticSurveyHistory(common, "task", survey.Text)
	for _, fullFirst := range []bool{true, false} {
		from, to := survey.Messages, slim
		if !fullFirst {
			from, to = to, from
		}
		msgs := append([]llm.Message(nil), from...)
		msgs = append(msgs, llm.TextMessage("user", "direction task"), llm.TextMessage("assistant", "investigate"), llm.TextMessage("user", "read evidence"))
		turn := &agent.TurnCheckpoint{Model: "home", BaseHistoryLen: len(from), CompletedTurns: 4, Messages: msgs, CacheMarks: [][2]int{{len(msgs) - 1, 0}}}
		cfg := agent.RunConfig{CheckpointModel: "home", History: to}
		got := workerHistoryForRetry(turn, cfg)
		if got == nil || got.BaseHistoryLen != len(to) || len(got.Messages) != len(to)+3 ||
			got.Messages[len(to)].Parts[0].Text != "direction task" || got.CacheMarks[len(got.CacheMarks)-1][0] != len(to)+2 {
			t.Fatal("failed to preserve worker-only tail and relocate its cache marks")
		}
		if turn.BaseHistoryLen != len(from) || turn.CacheMarks[0][0] != len(msgs)-1 {
			t.Fatal("mutated saved history")
		}
		cfg.CheckpointModel = "other"
		if workerHistoryForRetry(turn, cfg) != nil {
			t.Fatal("cross-endpoint replay")
		}
		cfg.CheckpointModel = "home"
		cfg.History = agent.CloneMessagesWithCacheMarks(to, nil)
		cfg.History[0].Parts[2].Text = "different task"
		if workerHistoryForRetry(turn, cfg) != nil {
			t.Fatal("incompatible history boundary accepted")
		}
	}
}
