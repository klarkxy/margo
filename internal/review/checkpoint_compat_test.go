package review

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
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
	return opts, common, checkpointFingerprint(common, opts, opts.checklists, true), ComputeInputFingerprint(common, opts)
}

func TestCheckpointFinishBlocksReuseBeforeSweep(t *testing.T) {
	opts, common, old, key := legacyFixture(t)
	s := opts.Checkpoints
	cutoff := time.Now().UTC()
	for _, k := range []string{old, key} {
		cp := Checkpoint{Version: checkpointFormatVersion, Key: k, SurveyDone: true, SurveyText: "finished", UpdatedAt: cutoff.Add(-time.Minute)}
		if k == key {
			cp.setOwner(opts.Input)
		}
		if err := s.Save(&cp); err != nil {
			t.Fatal(err)
		}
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
		t.Fatal("reimported finished v7 progress")
	}
}

func TestCheckpointStandaloneFinishRetiresOtherLegacyWindow(t *testing.T) {
	for _, name := range []string{"pr", "local", "local-fresh"} {
		t.Run(name, func(t *testing.T) { checkStandaloneFinish(t, name) })
	}
}

func checkStandaloneFinish(t *testing.T, name string) {
	t.Helper()
	opts, _, _, _ := legacyFixture(t)
	if name != "pr" {
		opts.Input.Mode, opts.Input.PR, opts.Input.Head = source.ModeWorktree, nil, ""
	}
	opts.Input.Diff = checkpointInputDiff(strings.Repeat("large", 20000))
	opts.checklists = newChecklistSnapshot(t.Context(), opts.Input, false, 0)
	opts.ContextWindow = 32_000
	small := BuildCommonWithBudget(opts.Input, opts.Language, opts.ContextWindow)
	smallKey := checkpointFingerprint(small, opts, opts.checklists, true)
	s := opts.Checkpoints
	if err := s.Save(&Checkpoint{Version: checkpointFormatVersion, Key: smallKey,
		UpdatedAt: time.Now().Add(-time.Minute), SurveyDone: true, SurveyText: "obsolete"}); err != nil {
		t.Fatal(err)
	}
	opts.ContextWindow = 256_000
	large := BuildCommonWithBudget(opts.Input, opts.Language, opts.ContextWindow)
	key := ComputeInputFingerprint(large, opts)
	if checkpointFingerprint(large, opts, opts.checklists, true) == smallKey || ComputeInputFingerprint(small, opts) != key {
		t.Fatal("fixture must have two v7 variants and one stable v8 key")
	}
	opts.Fresh = name != "local"
	c, release := beginCheckpoint(opts, large, key)
	if c == nil {
		t.Fatal("fresh lease unavailable")
	}
	c.finish(opts)
	release()
	opts.Fresh, opts.ContextWindow = false, 32_000
	next, release := beginCheckpoint(opts, small, key)
	defer release()
	if next == nil || next.cp.SurveyDone {
		t.Fatal("restored obsolete small-window result")
	}
	if legacy, err := s.Load(smallKey); err != nil || legacy == nil || legacy.SurveyText != "obsolete" {
		t.Fatal("standalone finish changed the legacy writer's files")
	}
}

func TestCheckpointV7RawLineEndingsAndLegacyExcerpts(t *testing.T) {
	opts, _, _, _ := legacyFixture(t)
	in := opts.Input
	// The placeholder has exactly one rune like CR. Restore it only after
	// the old excerpt and catalog budgets have been applied independently.
	setText := func(cr string) {
		in.PR.Body = strings.Repeat("x"+cr+"\n", 3000) + "end"
		in.PR.Issues = []source.LinkedIssue{{Number: 12, Relation: "closing", Body: strings.Repeat("y"+cr+"\n", 1500),
			Comments: []source.IssueComment{{Author: "dev", Body: strings.Repeat("z"+cr+"\n", 300)}}}}
	}
	setText("§")
	legacy := BuildCommonWithBudget(in, "en", opts.ContextWindow)
	legacy.Change = strings.ReplaceAll(legacy.Change, "§", "\r")
	in.Prior = []source.PriorFinding{{Replies: []source.ThreadReply{{Author: "reviewer", Body: "reason\r\ntext"}}}}
	v7 := checkpointFingerprint(legacy, opts, opts.checklists, true)
	setText("\r")
	in.Prior[0].Replies[0] = source.ThreadReply{Author: "reviewer", Body: "reason\ntext", LegacyBody: "reason\r\ntext"}
	current := BuildCommonWithBudget(in, "en", opts.ContextWindow)
	key := ComputeInputFingerprint(current, opts)
	if !strings.Contains(legacy.Change, "[description truncated]") || strings.Contains(current.Change, "\r") || strings.Contains(current.Change, "[description truncated]") {
		t.Fatal("fixture must cross a rune truncation boundary")
	}
	if got := checkpointFingerprint(current, opts, opts.checklists, true); got != v7 {
		t.Fatalf("raw v7 key mismatch: %s vs %s", got, v7)
	}
	s := opts.Checkpoints
	history := syntheticSurveyHistory(legacy, "task", "summary")
	if err := s.Save(&Checkpoint{Key: v7, Version: checkpointFormatVersion, SurveyDone: true, SurveyEndpoint: "m", SurveyText: "summary", SurveyMessages: history}); err != nil {
		t.Fatal(err)
	}
	c, release := beginCheckpoint(opts, current, key)
	if c == nil || !c.cp.SurveyDone || c.cp.SurveyMessages[0].Parts[1].Text != current.Change {
		t.Fatal("failed to upgrade and refresh the common prefix")
	}
	c.finish(opts)
	release()
	again, release := beginCheckpoint(opts, current, key)
	defer release()
	if again == nil || again.cp.SurveyDone {
		t.Fatal("reimported completed work")
	}
	if original, err := s.Load(v7); err != nil || original == nil || original.SurveyMessages[0].Parts[1].Text != legacy.Change {
		t.Fatal("legacy writer's record changed")
	}
}

func TestCheckpointUpgradeNeverAdoptsMissingPayload(t *testing.T) {
	opts, common, old, key := legacyFixture(t)
	s := opts.Checkpoints
	id := strings.Repeat("A", 26)
	legacy := Checkpoint{Key: old, Version: checkpointFormatVersion, SurveyDone: true, SurveyText: "old", Outputs: map[string]agent.ResultSource{
		id: {Head: opts.Input.Head, Windows: []agent.ReadWindow{{Path: "a.go", First: 1, Bounds: []int{0, 1}}}},
	}}
	if err := s.Save(&legacy); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(s.dir, key+"."+id+".tmp")
	if err := os.WriteFile(dst, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	conflict, done := beginCheckpoint(opts, common, key)
	done()
	if conflict != nil {
		t.Fatal("unavailable source adopted colliding destination")
	}
	if saved, err := s.Load(key); err != nil || saved != nil {
		t.Fatal("partial migration published")
	}
	if saved, err := s.Load(old); err != nil || saved == nil {
		t.Fatal("lost old record")
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "unrelated" {
		t.Fatal("changed collision")
	}
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	c, release := beginCheckpoint(opts, common, key)
	defer release()
	if c == nil || !c.cp.Outputs[id].Unavailable || len(c.cp.Outputs[id].Windows) != 0 {
		t.Fatal("unverified legacy windows survived without a payload or original call")
	}
	if err := os.WriteFile(dst, []byte("later"), 0600); err != nil {
		t.Fatal(err)
	}
	outputs := agent.ResumeOutputs(s.dir, key, opts.Input.Head, c.cp.Outputs)
	defer outputs.Close()
	args := json.RawMessage(`{"id":"` + id + `"}`)
	if _, err := outputs.Call(t.Context(), args); err == nil {
		t.Fatal("read an unrelated file")
	}
	if page, ok := outputs.DeliveredPage(args, `{"body":"a"}`); !ok || len(page.Windows) != 0 {
		t.Fatal("delivered bytes must not establish unverified legacy lines")
	}
}

func TestCheckpointFreshRunSkipsV7AcrossLeaseAndFailover(t *testing.T) {
	opts, common, old, key := legacyFixture(t)
	s := opts.Checkpoints
	if err := s.Save(&Checkpoint{Version: checkpointFormatVersion, Key: old, SurveyDone: true, SurveyText: "legacy"}); err != nil {
		t.Fatal(err)
	}
	releaseOld, err := store.AcquireCheckpoint(s.dir, old)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOld()
	scoped, closeRun := s.ForFreshRun()
	defer closeRun()
	opts.Fresh = true
	opts.Checkpoints = scoped
	first, release := beginCheckpoint(opts, common, key)
	if first == nil || first.cp.SurveyDone {
		t.Fatal("fresh run restored old state")
	}
	release() // First model failed before making any progress.
	releaseOld()
	if err := s.Delete(key); !errors.Is(err, store.ErrCheckpointBusy) {
		t.Fatalf("lease gap between candidates: %v", err)
	}
	opts.Fresh = false
	opts.Model = "backup"
	second, release := beginCheckpoint(opts, common, key)
	if second == nil || second.cp.SurveyDone {
		t.Fatal("backup imported pre-run v7 work")
	}
	second.recordSurveyDone(agent.Result{Text: "fresh summary"}, AgentReport{}, "task")
	release()
	third, release := beginCheckpoint(opts, common, key)
	if third == nil || third.cp.SurveyText != "fresh summary" {
		t.Fatal("second failover discarded this run's progress")
	}
	release()
	closeRun()
	if got, err := s.Load(old); err != nil || got == nil || got.SurveyText != "legacy" {
		t.Fatal("fresh purge harmed old writer")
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

func TestCheckpointLegacySoftWrapUpKeepsSearchAndEvidence(t *testing.T) {
	msgs := []llm.Message{
		llm.TextMessage("user", surveyTimeMessage),
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{Content: "evidence"}}, {Text: agent.DefaultSearchCheckpointPrompt}, {Text: surveyTimeMessage}}},
	}
	stripLegacyWrapUp(msgs)
	if msgs[0].Parts[0].Text != surveyTimeMessage || len(msgs[1].Parts) != 2 || msgs[1].Parts[1].Text != agent.DefaultSearchCheckpointPrompt {
		t.Fatal("incorrect legacy soft hint cleanup")
	}
}

func TestLegacyUpgradeStripsAttemptRemindersOnWire(t *testing.T) {
	for _, hint := range []string{legacySurveyTurnMessage, surveyTurnMessage, surveySecondTurnMessage, legacyReviewerTurnMessage, directionOutputMessage} {
		opts, common, old, key := legacyFixture(t)
		msgs := []llm.Message{llm.TextMessage("user", hint),
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "r", Name: "read_file", Args: json.RawMessage("{}")}}}},
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "r", Content: "evidence"}}, {Text: agent.DefaultSearchCheckpointPrompt}, {Text: hint}}},
		}
		if err := opts.Checkpoints.Save(&Checkpoint{Key: old, Version: checkpointFormatVersion, InProgressAgents: map[string]agent.TurnCheckpoint{"survey": {Model: "m", CompletedTurns: 1, Messages: msgs}}}); err != nil {
			t.Fatal(err)
		}
		cp, release := beginCheckpoint(opts, common, key)
		if cp == nil {
			release()
			t.Fatal("missing upgrade")
		}
		client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "done")}}
		_, err := cp.runAgent(t.Context(), "survey", client, agent.RunConfig{Model: "m", MaxTurns: 12}, []llm.Part{{Text: "new"}}, nil)
		release()
		if err != nil || len(client.requests) != 1 {
			t.Fatal(err)
		}
		got := client.requests[0].Messages
		if len(got) != 3 || got[0].Parts[0].Text != hint || len(got[2].Parts) != 2 || got[2].Parts[0].ToolResult.Content != "evidence" || got[2].Parts[1].Text != agent.DefaultSearchCheckpointPrompt {
			t.Fatalf("obsolete hint replayed or useful text lost: %+v", got)
		}
	}
}

func TestCheckpointFreshRetryAfterBusyLegacyLease(t *testing.T) {
	opts, common, old, key := legacyFixture(t)
	s := opts.Checkpoints
	if err := s.Save(&Checkpoint{Key: old, Version: checkpointFormatVersion, SurveyDone: true,
		UpdatedAt: time.Now().Add(-time.Minute), SurveyText: "pre-fresh"}); err != nil {
		t.Fatal(err)
	}
	unlock, err := store.AcquireCheckpoint(s.dir, old)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	scoped, closeRun := s.ForFreshRun()
	opts.Checkpoints, opts.Fresh = scoped, true
	c, release := beginCheckpoint(opts, common, key)
	release() // The run stops before its first save.
	closeRun()
	unlock()
	if c == nil || c.cp.SurveyDone {
		t.Fatal("fresh attempt did not start cleanly")
	}
	opts.Checkpoints, opts.Fresh = NewCheckpointStore(s.dir), false
	c, release = beginCheckpoint(opts, common, key)
	if c == nil || c.cp.SurveyDone {
		release()
		t.Fatal("retry after restart adopted pre-fresh progress")
	}
	c.recordSurveyDone(agent.Result{Text: "this run"}, AgentReport{}, "task")
	release()
	c, release = beginCheckpoint(opts, common, key)
	defer release()
	if c == nil || c.cp.SurveyText != "this run" {
		t.Fatal("retry lost fresh progress")
	}
	if cp, err := s.Load(old); err != nil || cp == nil || cp.SurveyText != "pre-fresh" {
		t.Fatal("modified legacy record")
	}
}

func TestCheckpointFreshCutoffIsScopedAndFailClosed(t *testing.T) {
	opts, common, old, key := legacyFixture(t)
	s := opts.Checkpoints
	if err := s.Save(&Checkpoint{Key: old, Version: checkpointFormatVersion, SurveyDone: true, SurveyText: "newer", UpdatedAt: time.Now()}); err != nil {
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
			t.Fatal("unreadable cutoff permitted destructive purge or legacy import")
		}
	}
	if err := os.WriteFile(marker, []byte(time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		t.Fatal(err)
	}
	c, release := beginCheckpoint(opts, common, key)
	defer release()
	if c == nil || c.cp.SurveyText != "newer" {
		t.Fatal("cutoff damaged or rejected newer legacy progress")
	}
}

func TestReadmeCheckpointIdentity(t *testing.T) {
	opts, _, _, key := legacyFixture(t)
	fingerprint := func(body string, window int) string {
		opts.Input.Readme = body
		opts.ContextWindow = window
		return ComputeInputFingerprint(BuildCommonWithBudget(opts.Input, opts.Language, window), opts)
	}
	if fingerprint("\uFEFF \n", 32000) != key {
		t.Fatal("an empty overview changed the checkpoint key")
	}
	body := strings.Repeat("project purpose\n", 300)
	if small := fingerprint(body, 32000); small == key || small != fingerprint(body, 256000) {
		t.Fatal("a visible overview must affect the key independently of the rendering budget")
	}
}
