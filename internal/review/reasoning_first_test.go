package review

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

func TestReasoningFirstDefaultOffIsByteIdentical(t *testing.T) {
	input := testInput()
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	dirs := []Direction{{Name: "d1", Focus: "f1", Questions: []string{"q1"}}}
	prior := []source.PriorFinding{{Finding: findingForTest("f1")}}

	if string(findingsSchemaFor(false)) != string(findingsSchema()) {
		t.Fatal("findingsSchemaFor(false) diverged from default")
	}
	if string(assessedFindingsSchemaFor(false)) != string(assessedFindingsSchema()) {
		t.Fatal("assessedFindingsSchemaFor(false) diverged from default")
	}
	if string(directionsSchemaFor(false)) != string(directionsSchema()) {
		t.Fatal("directionsSchemaFor(false) diverged from default")
	}
	if string(rechecksSchemaFor(false)) != string(rechecksSchema()) {
		t.Fatal("rechecksSchemaFor(false) diverged from default")
	}
	if reviewTaskWithOptions(groups[0], 1, true, true, "en", "", false) != reviewTask(groups[0], 1, true, true, "en", "") {
		t.Fatal("reviewTaskWithOptions(false) diverged from default")
	}
	if directionTaskWithOptions(dirs, 1, "en", "", false) != DirectionTask(dirs, 1, "en") {
		t.Fatal("directionTaskWithOptions(false) diverged from default")
	}
	if planTaskWithOptions(input, "", "en", false) != PlanTask(input, "en") {
		t.Fatal("planTaskWithOptions(false) diverged from default")
	}
	if recheckTaskWithOptions(prior, "en", false) != RecheckTask(prior, "en") {
		t.Fatal("recheckTaskWithOptions(false) diverged from default")
	}
}

func TestReasoningFirstOrderingAndL0L2CachePreservation(t *testing.T) {
	input := testInput()
	common := BuildCommon(input, "en")
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	dirs := []Direction{{Name: "d1", Focus: "f1", Questions: []string{"q1"}}}
	prior := []source.PriorFinding{{Finding: findingForTest("f1")}}

	// Check schema field orders.
	fs := string(findingsSchemaFor(true))
	if strings.Index(fs, `"scenario"`) >= strings.Index(fs, `"kind"`) ||
		strings.Index(fs, `"evidence"`) >= strings.Index(fs, `"severity"`) {
		t.Fatalf("reasoning-first findings schema must put scenario/evidence before kind/severity:\n%s", fs)
	}

	afs := string(assessedFindingsSchemaFor(true))
	if strings.Index(afs, `"summary"`) >= strings.Index(afs, `"verdict"`) ||
		strings.Index(afs, `"findings"`) >= strings.Index(afs, `"assessment"`) {
		t.Fatalf("reasoning-first assessed schema must put findings and summary before verdict:\n%s", afs)
	}

	ds := string(directionsSchemaFor(true))
	if strings.Index(ds, `"summary"`) >= strings.Index(ds, `"verdict"`) {
		t.Fatalf("reasoning-first directions schema must put summary before verdict:\n%s", ds)
	}

	rs := string(rechecksSchemaFor(true))
	rsProps := rs[strings.LastIndex(rs, `"items"`):]
	rsProps = rsProps[strings.Index(rsProps, `"properties"`):]
	if strings.Index(rsProps, `"evidence"`) >= strings.Index(rsProps, `"status"`) ||
		strings.Index(rsProps, `"note"`) >= strings.Index(rsProps, `"status"`) {
		t.Fatalf("reasoning-first rechecks schema must put evidence/note before status:\n%s", rs)
	}

	// Check task prompt JSON examples.
	rTask := reviewTaskWithOptions(groups[0], 1, true, true, "en", "", true)
	rJSON := rTask[strings.Index(rTask, "```json"):]
	if strings.Index(rJSON, `"scenario"`) >= strings.Index(rJSON, `"kind"`) ||
		strings.Index(rJSON, `"summary"`) >= strings.Index(rJSON, `"verdict"`) {
		t.Fatalf("reasoning-first review task example wrong order:\n%s", rJSON)
	}

	dTask := directionTaskWithOptions(dirs, 1, "en", "", true)
	dJSON := dTask[strings.Index(dTask, "```json"):]
	if strings.Index(dJSON, `"scenario"`) >= strings.Index(dJSON, `"kind"`) {
		t.Fatalf("reasoning-first direction task example wrong order:\n%s", dJSON)
	}

	pTask := planTaskWithOptions(input, "", "en", true)
	pJSON := pTask[strings.Index(pTask, "```json"):]
	if strings.Index(pJSON, `"summary"`) >= strings.Index(pJSON, `"verdict"`) {
		t.Fatalf("reasoning-first plan task example wrong order:\n%s", pJSON)
	}

	rcTask := recheckTaskWithOptions(prior, "en", true)
	rcJSON := rcTask[strings.Index(rcTask, "```json"):]
	firstObj, secondObj, ok := strings.Cut(rcJSON, "}, {")
	if !ok {
		t.Fatalf("expected two recheck example objects:\n%s", rcJSON)
	}
	if strings.Index(firstObj, `"note"`) >= strings.Index(firstObj, `"status"`) {
		t.Fatalf("first recheck example must place note before status:\n%s", firstObj)
	}
	if strings.Index(secondObj, `"evidence"`) >= strings.Index(secondObj, `"status"`) ||
		strings.Index(secondObj, `"note"`) >= strings.Index(secondObj, `"status"`) {
		t.Fatalf("rebutted recheck example must place evidence and note before status:\n%s", secondObj)
	}

	// L0-L2 prefix stays 100% byte-identical between baseline and reasoning-first!
	baseParts := initialParts(common, reviewTaskWithOptions(groups[0], 1, true, true, "en", "", false))
	rfParts := initialParts(common, rTask)
	if baseParts[0].Text != rfParts[0].Text || baseParts[1].Text != rfParts[1].Text {
		t.Fatal("L1 or L2 changed when ReasoningFirst toggled")
	}
	if baseParts[2].Text == rfParts[2].Text {
		t.Fatal("L3 task prompt should differ when ReasoningFirst=true")
	}
}

func TestRunReasoningFirstParsesFindingsAndAssessment(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		task := req.Messages[0].Parts[2].Text
		if strings.Index(task, `"scenario"`) >= strings.Index(task, `"kind"`) {
			t.Errorf("expected reasoning-first task prompt, got:\n%s", task)
		}
		return terminalEvents("", `{
			"findings": [{
				"path": "x.go", "start_line": 1, "end_line": 1,
				"title": "Reasoning first bug", "scenario": "Explained before verdict",
				"evidence": [{"path": "x.go", "start_line": 1, "end_line": 1, "note": "line 1"}],
				"kind": "bug", "severity": "error"
			}],
			"assessment": {
				"summary": "Summary before verdict",
				"direction": "Fix line 1",
				"verdict": "changes-requested"
			}
		}`)
	}}
	res, err := Run(t.Context(), Options{
		Input:       input,
		Plan:        "groups",
		Client:      stream,
		Model:       "fake",
		Experiments: Experiments{ReasoningFirst: true},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(res.Findings) != 1 || res.Findings[0].Kind != finding.KindBug || res.Findings[0].Severity != finding.SeverityError {
		t.Fatalf("unexpected findings: %+v", res.Findings)
	}
	if res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentChangesRequested || res.Assessment.Summary != "Summary before verdict" {
		t.Fatalf("unexpected assessment: %+v", res.Assessment)
	}
}

func TestSearchCheckpointWiringMultiFileVsSingleFile(t *testing.T) {
	runWithFiles := func(t *testing.T, files []*diff.File) (Result, []llm.Request) {
		t.Helper()
		repo := t.TempDir()
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(repo, f.Path), []byte("package p\nvar x = 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		input := &source.ReviewInput{
			Mode:    source.ModeWorktree,
			RepoDir: repo,
			MainDir: repo,
			Base:    "base",
			Diff:    &diff.Set{Files: files},
		}
		var mu sync.Mutex
		var reqs []llm.Request
		turn := 0
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			mu.Lock()
			turn++
			cur := turn
			reqs = append(reqs, req)
			mu.Unlock()
			if cur <= 2 {
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "r" + string(rune('0'+cur)), Name: "file_stats"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"` + files[0].Path + `"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}
			}
			return terminalEvents("", `{"findings":[],"assessment":{"verdict":"approved","summary":"ok","direction":""}}`)
		}}
		res, err := Run(t.Context(), Options{
			Input:       input,
			Plan:        "groups",
			Client:      stream,
			Model:       "fake",
			Experiments: Experiments{SearchCheckpointRounds: 2},
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		return res, reqs
	}

	f1 := &diff.File{Path: "a.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package p", HeadLine: 1}}}}}
	f2 := &diff.File{Path: "b.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package p", HeadLine: 1}}}}}

	t.Run("single file stays off", func(t *testing.T) {
		res, reqs := runWithFiles(t, []*diff.File{f1})
		if len(res.Agents) != 1 || res.Agents[0].Stats.SearchCheckpointFired {
			t.Fatalf("single-file review should not fire search checkpoint: %+v", res.Agents)
		}
		for _, req := range reqs {
			for _, m := range req.Messages {
				for _, p := range m.Parts {
					if strings.Contains(p.Text, agent.DefaultSearchCheckpointPrompt) {
						t.Fatal("single-file review injected search checkpoint")
					}
				}
			}
		}
	})

	t.Run("multi file fires once and keeps L0-L2 prefix identical", func(t *testing.T) {
		res, reqs := runWithFiles(t, []*diff.File{f1, f2})
		if len(res.Agents) != 1 || !res.Agents[0].Stats.SearchCheckpointFired {
			t.Fatalf("multi-file review should fire search checkpoint: %+v", res.Agents)
		}
		if len(reqs) != 3 {
			t.Fatalf("expected 3 turns, got %d", len(reqs))
		}
		// Compare L0, L1, L2 between turn 1 and turn 3.
		if reqs[0].System != reqs[2].System ||
			reqs[0].Messages[0].Parts[0].Text != reqs[2].Messages[0].Parts[0].Text ||
			reqs[0].Messages[0].Parts[1].Text != reqs[2].Messages[0].Parts[1].Text {
			t.Fatal("L0-L2 prefix changed after search checkpoint fired")
		}
	})
}

func TestCheckpointIdentityDistinguishesExperiments(t *testing.T) {
	in := testInput()
	common := BuildCommon(in, "en")
	groups := plan.Groups(in.Diff.Reviewed(), plan.DefaultGroupDiffBudget)

	base := ComputeInputFingerprint(common, Options{Input: in, Language: "en", Plan: "groups"}, groups, false)
	explicitZero := ComputeInputFingerprint(common, Options{Input: in, Language: "en", Plan: "groups", Experiments: Experiments{}}, groups, false)
	if base != explicitZero {
		t.Fatal("zero-value Experiments must not change default checkpoint identity")
	}

	variants := []Experiments{
		{ConservativeFilter: true},
		{ReasoningFirst: true},
		{SearchCheckpointRounds: 5},
	}
	seen := map[string]bool{base: true}
	for _, exp := range variants {
		key := ComputeInputFingerprint(common, Options{Input: in, Language: "en", Plan: "groups", Experiments: exp}, groups, false)
		if seen[key] {
			t.Fatalf("experiment %+v collided with another checkpoint identity", exp)
		}
		seen[key] = true
	}
}
