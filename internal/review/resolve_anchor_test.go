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
				"severity": "high",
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
				"severity": "high",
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
				"severity": "medium",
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
