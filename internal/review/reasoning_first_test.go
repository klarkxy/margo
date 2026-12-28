package review

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestReasoningFirstDefaultOffIsByteIdentical(t *testing.T) {
	input := testInput()
	dirs := []Direction{{Name: "d1", Focus: "f1", Questions: []string{"q1"}}}
	prior := []source.PriorFinding{{Finding: findingForTest("f1")}}

	if string(findingsSchemaFor(false)) != string(findingsSchema()) {
		t.Fatal("findingsSchemaFor(false) diverged from default")
	}
	if string(directionsSchemaFor(false)) != string(directionsSchema()) {
		t.Fatal("directionsSchemaFor(false) diverged from default")
	}
	if string(rechecksSchemaFor(false)) != string(rechecksSchema()) {
		t.Fatal("rechecksSchemaFor(false) diverged from default")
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

func TestReasoningFirstFindingsParity(t *testing.T) {
	// Only the ordering of properties and the corresponding required list
	// may change. Compare the entire schema, including nested constraints.
	schema := func(first bool) map[string]any {
		t.Helper()
		raw := findingsSchemaFor(first)
		var root map[string]any
		if err := json.Unmarshal(raw, &root); err != nil {
			t.Fatal(err)
		}
		items := root["properties"].(map[string]any)["findings"].(map[string]any)["items"].(map[string]any)
		props := items["properties"].(map[string]any)
		required := items["required"].([]any)
		if !reflect.DeepEqual(props["existing_code"], map[string]any{"type": "string"}) || slices.Contains(required, any("existing_code")) {
			t.Errorf("reasoning_first=%t: existing_code must be an optional string", first)
		}
		slices.SortFunc(required, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
		return root
	}
	if !reflect.DeepEqual(schema(false), schema(true)) {
		t.Error("reasoning-first findings schema differs from the default beyond field order")
	}

	// Compare the actual rendered tasks, so a stale example or an unrelated
	// change to the surrounding instructions cannot skew the comparison.
	task := func(first bool) (string, map[string]any) {
		t.Helper()
		dirs := []Direction{{Name: "review", Focus: "edge cases", Questions: []string{"what breaks?"}}}
		prompt := directionTaskWithBudget(dirs, 1, "en", "checklist", first, store.ReviewerTurns{FirstReminder: 7})
		before, block, ok := strings.Cut(prompt, "```json\n")
		if !ok {
			t.Fatal("missing direction task JSON")
		}
		example, after, ok := strings.Cut(block, "\n```")
		if !ok {
			t.Fatal("unterminated direction task JSON")
		}
		var root map[string]any
		if err := json.Unmarshal([]byte(example), &root); err != nil {
			t.Fatal(err)
		}
		item := root["findings"].([]any)[0].(map[string]any)
		if code, ok := item["existing_code"].(string); !ok || code == "" {
			t.Errorf("reasoning_first=%t: missing existing_code example", first)
		}
		return before + "\n" + after, root
	}
	a, x := task(false)
	b, y := task(true)
	if a != b || !reflect.DeepEqual(x, y) {
		t.Error("reasoning-first task differs from the default beyond example field order")
	}
}

func TestReasoningFirstOrderingAndL0L2CachePreservation(t *testing.T) {
	input := testInput()
	common := BuildCommon(input, "en")
	dirs := []Direction{{Name: "d1", Focus: "f1", Questions: []string{"q1"}}}
	prior := []source.PriorFinding{{Finding: findingForTest("f1")}}

	// Check schema field orders.
	fs := string(findingsSchemaFor(true))
	// Check properties themselves, even if the required list stays reordered.
	if strings.LastIndex(fs, `"scenario"`) >= strings.LastIndex(fs, `"kind"`) ||
		strings.LastIndex(fs, `"evidence"`) >= strings.LastIndex(fs, `"kind"`) ||
		strings.LastIndex(fs, `"evidence"`) >= strings.LastIndex(fs, `"severity"`) {
		t.Fatalf("reasoning-first findings schema must put scenario/evidence before kind/severity:\n%s", fs)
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
	dTask := directionTaskWithOptions(dirs, 1, "en", "", true)
	dJSON := dTask[strings.Index(dTask, "```json"):]
	if strings.Index(dJSON, `"scenario"`) >= strings.Index(dJSON, `"kind"`) ||
		strings.Index(dJSON, `"evidence"`) >= strings.Index(dJSON, `"kind"`) ||
		strings.Index(dJSON, `"evidence"`) >= strings.Index(dJSON, `"severity"`) {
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
	baseParts := initialParts(common, DirectionTask(dirs, 1, "en"))
	rfParts := initialParts(common, dTask)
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
		lastParts := req.Messages[len(req.Messages)-1].Parts
		task := lastParts[len(lastParts)-1].Text
		switch {
		case strings.Contains(task, "survey the change"):
			return terminalEvents("", "1. Purpose\nCheck x.go.\n2. Facts\nx.go:1\n3. Open questions\nAny bug?")
		case strings.Contains(task, "plan the review"):
			if strings.Index(task, `"summary"`) >= strings.Index(task, `"verdict"`) {
				t.Errorf("expected reasoning-first plan prompt, got:\n%s", task)
			}
			return terminalEvents("", `{
				"directions": [{"name": "d1", "focus": "check x.go", "questions": ["bug?"]}],
				"assessment": {
					"summary": "Summary before verdict",
					"direction": "Fix line 1",
					"verdict": "changes-requested"
				}
			}`)
		default:
			if strings.Index(task, `"scenario"`) >= strings.Index(task, `"kind"`) {
				t.Errorf("expected reasoning-first direction prompt, got:\n%s", task)
			}
			return terminalEvents("", `{
				"findings": [{
					"path": "x.go", "start_line": 1, "end_line": 1,
					"existing_code": "fmt.Println(1)",
					"title": "Reasoning first bug", "scenario": "Explained before verdict",
					"evidence": [{"path": "x.go", "start_line": 1, "end_line": 1, "note": "line 1"}],
					"kind": "bug", "severity": "error"
				}]
			}`)
		}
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
	if got := res.Findings[0].ExistingCode; got != "fmt.Println(1)" {
		t.Fatalf("existing_code did not survive review: %q", got)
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
		reviewerTurn := 0
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			lastParts := req.Messages[len(req.Messages)-1].Parts
			prompt := lastParts[len(lastParts)-1].Text
			switch {
			case strings.Contains(prompt, "survey the change"):
				return terminalEvents("", "1. Purpose\nCheck files.\n2. Facts\nNone.\n3. Open questions\nCheck?")
			case strings.Contains(prompt, "plan the review"):
				return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"d1","focus":"check","questions":["ok?"]}]}`)
			default:
				mu.Lock()
				reviewerTurn++
				cur := reviewerTurn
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
				return terminalEvents("", `{"findings":[]}`)
			}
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
		if len(res.Agents) != 3 || res.Agents[2].Stats.SearchCheckpointFired {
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
		if len(res.Agents) != 3 || !res.Agents[2].Stats.SearchCheckpointFired {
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

	base := ComputeInputFingerprint(common, Options{Input: in, Language: "en", Plan: "survey"})
	explicitZero := ComputeInputFingerprint(common, Options{Input: in, Language: "en", Plan: "survey", Experiments: Experiments{}})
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
		key := ComputeInputFingerprint(common, Options{Input: in, Language: "en", Plan: "survey", Experiments: exp})
		if seen[key] {
			t.Fatalf("experiment %+v collided with another checkpoint identity", exp)
		}
		seen[key] = true
	}
}
