package review

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

func testInput() *source.ReviewInput {
	f := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "fmt.Println(1)", HeadLine: 1}}}}}
	return &source.ReviewInput{
		Mode:  source.ModeWorktree,
		Base:  "base",
		Diff:  &diff.Set{Files: []*diff.File{f}},
		Rules: []source.RuleFile{{Path: "AGENTS.md", Content: "Review carefully."}},
	}
}

func TestReviewerAndVerifierPrefixesAreByteIdentical(t *testing.T) {
	input := testInput()
	common := BuildCommon(input, "zh")
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	reviewTask := ReviewTask(groups[0], len(groups), common.FullDiff, "zh")
	verifyTask, err := VerifyTask([]finding.Candidate{{ID: "c1", Kind: finding.KindBug, Severity: finding.SeverityLow, Path: "x.go", StartLine: 1, EndLine: 1, Title: "t", Scenario: "s"}}, "zh")
	if err != nil {
		t.Fatal(err)
	}
	reviewer := initialParts(common, reviewTask)
	verifier := initialParts(common, verifyTask)
	if len(reviewer) != 3 || len(verifier) != 3 {
		t.Fatalf("unexpected first-message layout: %d/%d", len(reviewer), len(verifier))
	}
	for i := 0; i < 2; i++ {
		if reviewer[i].Text != verifier[i].Text {
			t.Fatalf("L%d differs between reviewer and verifier", i+1)
		}
	}
	if reviewer[2].Text == verifier[2].Text {
		t.Fatal("L3 tasks should differ")
	}
	if !strings.Contains(common.System, "Simplified Chinese") || strings.Contains(common.System, "{{LANGUAGE}}") {
		t.Fatal("system language placeholder was not rendered")
	}
	if strings.Contains(reviewTask, "{{") || strings.Contains(verifyTask, "{{") {
		t.Fatal("task placeholder was not rendered")
	}
}

func TestRuleFileAppliesToSpecialDirectories(t *testing.T) {
	cases := map[string]string{
		"AGENTS.md":                "/",
		"pkg/AGENTS.md":            "pkg/",
		".github/AGENTS.md":        "/",
		"pkg/.github/REVIEW.md":    "pkg/",
		"pkg/.agents/CLAUDE.md":    "pkg/",
		"pkg/sub/.devin/AGENTS.md": "pkg/sub/",
	}
	for path, want := range cases {
		if got := appliesTo(path); got != want {
			t.Fatalf("%s: got %q want %q", path, got, want)
		}
	}
}

func TestManifestIncludesExcludedFiles(t *testing.T) {
	input := testInput()
	input.Diff.Files = append(input.Diff.Files, &diff.File{Path: "package-lock.json", Status: diff.StatusModified, Added: 10, Deleted: 2, ExcludedReason: "lockfile"})
	got := manifest(input.Diff)
	if !strings.Contains(got, "M x.go (+1 -0)") || !strings.Contains(got, "Not reviewed:\n- package-lock.json: lockfile") {
		t.Fatalf("bad manifest:\n%s", got)
	}
}

func TestRenderIsSinglePass(t *testing.T) {
	got := render("{{DIFF}}|{{CANDIDATES}}", map[string]string{"DIFF": "literal {{CANDIDATES}}", "CANDIDATES": "literal {{DIFF}}"})
	if got != "literal {{CANDIDATES}}|literal {{DIFF}}" {
		t.Fatalf("recursive substitution happened: %q", got)
	}
}

func TestPullRequestAppearsInL2AndPrefixesRemainIdentical(t *testing.T) {
	input := testInput()
	input.Mode = source.ModePR
	input.PR = &source.PRRef{Owner: "o", Repo: "r", Number: 7, Title: "Improve things", Body: "PR body", Author: "alice"}
	common := BuildCommon(input, "zh")
	for _, part := range []string{"## Pull request\n\nTitle: Improve things\nAuthor: alice\n\nDescription:\n\nPR body", "## Files changed", "## Diff"} {
		if !strings.Contains(common.Change, part) {
			t.Fatalf("L2 missing %q:\n%s", part, common.Change)
		}
	}
	if strings.Contains(common.Change, "{{PULL_REQUEST}}") {
		t.Fatal("pull request placeholder was not rendered")
	}
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	reviewTask := ReviewTask(groups[0], len(groups), common.FullDiff, "zh")
	verifyTask, err := VerifyTask([]finding.Candidate{{ID: "c1", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "t", Scenario: "s"}}, "zh")
	if err != nil {
		t.Fatal(err)
	}
	reviewer := initialParts(common, reviewTask)
	verifier := initialParts(common, verifyTask)
	for i := 0; i < 2; i++ {
		if reviewer[i].Text != verifier[i].Text {
			t.Fatalf("L%d differs between reviewer and verifier", i+1)
		}
	}
}

func TestPullRequestDescriptionEmptyAndTruncated(t *testing.T) {
	empty := renderPullRequest(&source.PRRef{Title: "t", Author: "a"})
	if !strings.HasSuffix(empty, "Description:\n\n(empty)") {
		t.Fatalf("empty description not rendered: %q", empty)
	}
	long := strings.Repeat("a", 8000) + "b"
	got := renderPullRequest(&source.PRRef{Title: "t", Author: "a", Body: long})
	wantSuffix := strings.Repeat("a", 8000) + "\n\n[description truncated]"
	if !strings.HasSuffix(got, wantSuffix) || strings.Contains(got, long) {
		t.Fatalf("truncated description incorrect: suffix %q", got[len(got)-100:])
	}
}
