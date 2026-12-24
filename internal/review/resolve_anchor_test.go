package review

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

func TestRunExistingCodeResolutionRelocationFallbackAndKnownFilter(t *testing.T) {
	dir := t.TempDir()
	aContent := "package p\n\nfunc a() {\n\tdriftedCall()\n}\n"
	bContent := "package p\n\nfunc b() {\n\tuniqueInB()\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(aContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte(bContent), 0o600); err != nil {
		t.Fatal(err)
	}
	set := &diff.Set{Files: []*diff.File{
		{
			Path:    "a.go",
			OldPath: "old_a.go",
			Status:  diff.StatusRenamed,
			Added:   2,
			Hunks: []*diff.Hunk{{
				HeadStart: 3,
				HeadCount: 3,
				Lines: []diff.Line{
					{Kind: diff.LineContext, HeadLine: 3, Text: "func a() {"},
					{Kind: diff.LineAdded, HeadLine: 4, Text: "\tdriftedCall()"},
					{Kind: diff.LineContext, HeadLine: 5, Text: "}"},
				},
			}},
		},
		{
			Path:   "b.go",
			Status: diff.StatusModified,
			Added:  1,
			Hunks: []*diff.Hunk{{
				HeadStart: 3,
				HeadCount: 3,
				Lines: []diff.Line{
					{Kind: diff.LineContext, HeadLine: 3, Text: "func b() {"},
					{Kind: diff.LineAdded, HeadLine: 4, Text: "\tuniqueInB()"},
					{Kind: diff.LineContext, HeadLine: 5, Text: "}"},
				},
			}},
		},
	}}

	known := []finding.Finding{{
		ID:           finding.Fingerprint(finding.KindBug, "old_a.go", "Original known title"),
		Kind:         finding.KindBug,
		Path:         "old_a.go",
		StartLine:    4,
		EndLine:      4,
		ExistingCode: "driftedCall()",
		Title:        "Original known title",
	}}

	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: dir,
		MainDir: dir,
		Diff:    set,
		Known:   known,
	}

	reply := `{
		"assessment": {"verdict": "changes-requested", "summary": "issues found", "direction": ""},
		"findings": [
			{
				"kind": "bug",
				"severity": "error",
				"path": "a.go",
				"start_line": 99,
				"end_line": 99,
				"existing_code": "\tdriftedCall()",
				"title": "Reworded known title on renamed file",
				"scenario": "already known",
				"evidence": [{"path": "a.go", "start_line": 4, "end_line": 4, "note": "known call"}]
			},
			{
				"kind": "bug",
				"severity": "error",
				"path": "a.go",
				"start_line": 4,
				"end_line": 4,
				"existing_code": "uniqueInB()",
				"title": "Relocated finding from wrong path",
				"scenario": "wrong path corrected via existing_code",
				"evidence": [{"path": "b.go", "start_line": 4, "end_line": 4, "note": "unique call"}]
			},
			{
				"kind": "security",
				"severity": "warning",
				"path": "a.go",
				"start_line": 4,
				"end_line": 4,
				"title": "Fallback finding without existing_code",
				"scenario": "anchors via legacy Anchor",
				"evidence": [{"path": "a.go", "start_line": 4, "end_line": 4, "note": "legacy anchor"}]
			}
		]
	}`

	stream := &routeStreamer{handler: func(llm.Request) []llm.Event {
		return terminalEvents("", reply)
	}}

	res, err := Run(t.Context(), Options{
		Input:  input,
		Plan:   "groups",
		Client: stream,
		Model:  "fake",
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if len(res.Findings) != 2 {
		t.Fatalf("got %d findings, want 2 (1 known filtered): %#v", len(res.Findings), res.Findings)
	}
	if res.Findings[0].Title != "Relocated finding from wrong path" ||
		res.Findings[0].Path != "b.go" || res.Findings[0].StartLine != 4 || !res.Findings[0].Inline {
		t.Fatalf("relocated finding mismatch: %#v", res.Findings[0])
	}
	if res.Findings[1].Title != "Fallback finding without existing_code" ||
		res.Findings[1].Path != "a.go" || res.Findings[1].StartLine != 4 || !res.Findings[1].Inline {
		t.Fatalf("fallback finding mismatch: %#v", res.Findings[1])
	}
}

func TestRunFiltersKnownBeforeDedupeSoOverlappingNewFindingSurvives(t *testing.T) {
	dir := t.TempDir()
	content := "package p\nfunc f() {\n\tknownCall()\n\tnewBug()\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	set := &diff.Set{Files: []*diff.File{{
		Path:   "a.go",
		Status: diff.StatusModified,
		Added:  2,
		Hunks: []*diff.Hunk{{
			HeadStart: 2,
			HeadCount: 4,
			Lines: []diff.Line{
				{Kind: diff.LineContext, HeadLine: 2, Text: "func f() {"},
				{Kind: diff.LineAdded, HeadLine: 3, Text: "\tknownCall()"},
				{Kind: diff.LineAdded, HeadLine: 4, Text: "\tnewBug()"},
				{Kind: diff.LineContext, HeadLine: 5, Text: "}"},
			},
		}},
	}}}
	known := []finding.Finding{{
		ID:           finding.Fingerprint(finding.KindBug, "a.go", "Known issue"),
		Kind:         finding.KindBug,
		Path:         "a.go",
		StartLine:    3,
		EndLine:      3,
		ExistingCode: "knownCall()",
		Title:        "Known issue",
	}}
	reply := `{
		"assessment": {"verdict": "changes-requested", "summary": "issues", "direction": ""},
		"findings": [
			{
				"kind": "bug",
				"severity": "warning",
				"path": "a.go",
				"start_line": 3,
				"end_line": 4,
				"existing_code": "knownCall()",
				"title": "Known issue reworded",
				"scenario": "already known",
				"evidence": [{"path": "a.go", "start_line": 3, "end_line": 3, "note": "known"}]
			},
			{
				"kind": "bug",
				"severity": "error",
				"path": "a.go",
				"start_line": 4,
				"end_line": 4,
				"existing_code": "newBug()",
				"title": "Brand new overlapping issue",
				"scenario": "distinct new bug",
				"evidence": [{"path": "a.go", "start_line": 4, "end_line": 4, "note": "new"}]
			}
		]
	}`
	stream := &routeStreamer{handler: func(llm.Request) []llm.Event {
		return terminalEvents("", reply)
	}}
	res, err := Run(t.Context(), Options{
		Input:  &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Diff: set, Known: known},
		Plan:   "groups",
		Client: stream,
		Model:  "fake",
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "Brand new overlapping issue" {
		t.Fatalf("expected overlapping brand-new finding to survive pre-dedupe known filter, got %#v", res.Findings)
	}
}

func TestRunDoesNotDropMergedNewFindingsAfterDedupe(t *testing.T) {
	dir := t.TempDir()
	// Line 2 has a known finding with common snippet "return nil".
	// Lines 10-12 have two distinct overlapping NEW findings (one using "return nil"
	// at line 12, outside the +/-5 drift window from line 2, and another spanning
	// lines 6-11). After Dedupe merges lines 6-11 and 11-12 into 6-12, its StartLine
	// (6) is within +/-5 of known line 2, so running FilterKnownWithDiff a second
	// time after Dedupe would falsely drop the merged new finding!
	lines := make([]string, 14)
	lines[0] = "package p"
	lines[1] = "\treturn nil" // line 2 (known)
	for i := 2; i < 13; i++ {
		lines[i] = "\tnoop()"
	}
	lines[5] = "\tsetupNewBug()" // line 6
	lines[10] = "\ttriggerBug()" // line 11
	lines[11] = "\treturn nil"   // line 12 (new bug sharing snippet, far from line 2)
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var hunkLines []diff.Line
	for i, text := range lines {
		hunkLines = append(hunkLines, diff.Line{Kind: diff.LineAdded, HeadLine: i + 1, Text: text})
	}
	set := &diff.Set{Files: []*diff.File{{
		Path:   "a.go",
		Status: diff.StatusModified,
		Added:  len(lines),
		Hunks:  []*diff.Hunk{{HeadStart: 1, HeadCount: len(lines), Lines: hunkLines}},
	}}}
	known := []finding.Finding{{
		ID:           finding.Fingerprint(finding.KindBug, "a.go", "Known early return"),
		Kind:         finding.KindBug,
		Path:         "a.go",
		StartLine:    2,
		EndLine:      2,
		ExistingCode: "return nil",
		Title:        "Known early return",
	}}
	reply := `{
		"assessment": {"verdict": "changes-requested", "summary": "issues", "direction": ""},
		"findings": [
			{
				"kind": "bug",
				"severity": "error",
				"path": "a.go",
				"start_line": 6,
				"end_line": 12,
				"title": "New bug setup through trigger",
				"scenario": "new bug",
				"evidence": [{"path": "a.go", "start_line": 6, "end_line": 12, "note": "new"}]
			},
			{
				"kind": "bug",
				"severity": "warning",
				"path": "a.go",
				"start_line": 11,
				"end_line": 12,
				"existing_code": "return nil",
				"title": "Silent error return in new handler",
				"scenario": "new handler drops error",
				"evidence": [{"path": "a.go", "start_line": 12, "end_line": 12, "note": "new return"}]
			}
		]
	}`
	stream := &routeStreamer{handler: func(llm.Request) []llm.Event {
		return terminalEvents("", reply)
	}}
	res, err := Run(t.Context(), Options{
		Input:  &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Diff: set, Known: known},
		Plan:   "groups",
		Client: stream,
		Model:  "fake",
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "New bug setup through trigger" {
		t.Fatalf("post-dedupe filtering dropped surviving merged new finding: %#v", res.Findings)
	}
}

func TestExistingCodeFormatDoesNotAffectL0ToL2CachePrefixes(t *testing.T) {
	input := testInput()
	common := BuildCommon(input, "en")
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)

	reviewTask := ReviewTask(groups[0], len(groups), common.FullDiff, "en")
	directionTask := DirectionTask([]Direction{{Name: "d1", Focus: "f1", Questions: []string{"q1"}}}, 1, "en")
	surveyTask := SurveyTask(input, "en")

	if !strings.Contains(reviewTask, `"existing_code"`) {
		t.Fatalf("ReviewTask missing optional existing_code field:\n%s", reviewTask)
	}
	if !strings.Contains(directionTask, `"existing_code"`) {
		t.Fatalf("DirectionTask missing optional existing_code field:\n%s", directionTask)
	}
	if strings.Contains(common.System, "existing_code") || strings.Contains(common.Repository, "existing_code") || strings.Contains(common.Change, "existing_code") {
		t.Fatal("existing_code prompt instructions must live only in L3 task formats, not L0-L2")
	}

	rParts := initialParts(common, reviewTask)
	dParts := initialParts(common, directionTask)
	sParts := initialParts(common, surveyTask)
	for i := 0; i < 2; i++ {
		if rParts[i].Text != dParts[i].Text || rParts[i].Text != sParts[i].Text {
			t.Fatalf("L%d cache prefix diverged across tasks", i+1)
		}
	}
}
