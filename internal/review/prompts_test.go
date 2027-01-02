package review

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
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

func TestReviewerAndSurveyPrefixesAreByteIdentical(t *testing.T) {
	input := testInput()
	known := finding.Finding{ID: "known", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "x.go", StartLine: 1, EndLine: 1, Title: "known"}
	input.Known = []finding.Finding{known}
	input.Prior = []source.PriorFinding{{Finding: known, Replies: []source.ThreadReply{{Author: "alice", Body: "maybe fixed"}}}}
	common := BuildCommon(input, "zh")
	reviewTask := DirectionTask([]Direction{{Name: "check", Focus: "check x.go", Questions: []string{"ok?"}}}, 1, "zh")
	surveyTask := SurveyTask(input, "zh")
	reviewer := initialParts(common, reviewTask)
	survey := initialParts(common, surveyTask)
	recheck := initialParts(common, RecheckTask(input.Prior, "zh"))
	if len(reviewer) != 3 || len(survey) != 3 || len(recheck) != 3 {
		t.Fatalf("unexpected first-message layout: %d/%d/%d", len(reviewer), len(survey), len(recheck))
	}
	for i := 0; i < 2; i++ {
		if reviewer[i].Text != survey[i].Text || reviewer[i].Text != recheck[i].Text {
			t.Fatalf("L%d differs between reviewer, survey, and recheck", i+1)
		}
	}
	if !strings.Contains(common.Change, "## Findings already reported") {
		t.Fatal("known findings missing from L2")
	}
	if reviewer[2].Text == survey[2].Text {
		t.Fatal("L3 tasks should differ")
	}
	if !strings.Contains(common.System, "Simplified Chinese") || strings.Contains(common.System, "{{LANGUAGE}}") {
		t.Fatal("system language placeholder was not rendered")
	}
	if strings.Contains(reviewTask, "{{") || strings.Contains(surveyTask, "{{") {
		t.Fatal("task placeholder was not rendered")
	}
}
func TestVisibleDiffLinesExcludesDeletedAndSensitive(t *testing.T) {
	input := testInput()
	f := input.Diff.Files[0]
	f.Hunks = append(f.Hunks, &diff.Hunk{Lines: []diff.Line{
		{Kind: diff.LineRemoved, BaseLine: 10, Text: "removed"},
		{Kind: diff.LineContext, HeadLine: 10, Text: "context"},
		{Kind: diff.LineAdded, HeadLine: 11, Text: "added"},
	}})
	other := &diff.File{Path: "private", ExcludedReason: "sensitive path", Hunks: f.Hunks}
	deleted := &diff.File{Path: "gone", Status: diff.StatusDeleted, Hunks: f.Hunks}
	full := visibleDiffLines([]*diff.File{f, other, deleted})
	if len(full) != 1 || len(full[f.Path]) != 3 || full[f.Path][1] != "fmt.Println(1)" || full[f.Path][10] != "context" || full[f.Path][11] != "added" {
		t.Fatalf("full diff: %v", full)
	}
}

func TestReviewFoldsDiffButRecheckReadsNumberedEvidence(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	line := "if ok { call() } // " + strings.Repeat("guard", 100)
	input.Diff.Files[0].Hunks[0].Lines[0].Text = line
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	input.Prior = []source.PriorFinding{{Finding: findingForTest("f1"), Replies: []source.ThreadReply{{Body: "The caller checks ok."}}}}
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		isRecheck := false
		isPlanner := false
		isDirection := false
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				if strings.Contains(p.Text, "rechecker") {
					isRecheck = true
				}
				if strings.Contains(p.Text, "plan the review") {
					isPlanner = true
				}
				if strings.Contains(p.Text, "review direction ") || strings.Contains(p.Text, "## Direction") {
					isDirection = true
				}
			}
		}
		if isPlanner {
			return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"guard present","direction":""},"directions":[{"name":"guard","focus":"x.go","questions":["ok?"]}]}`)
		}
		if !isRecheck && !isDirection {
			return terminalEvents("", "survey summary")
		}
		lastMsg := req.Messages[len(req.Messages)-1]
		last := lastMsg.Parts[0]
		if last.ToolResult == nil {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "read", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"x.go"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		}
		body := last.ToolResult.Content
		if isRecheck {
			if !strings.Contains(body, "    1  "+line) {
				t.Errorf("recheck missing original evidence: %s", body)
			}
			return terminalEvents("", `{"rechecks":[{"id":"f1","status":"rebutted","note":"Guarded at x.go:1.","evidence":{"path":"x.go","line":1}}]}`)
		}
		if !strings.Contains(body, "[Same as diff: head lines 1-1]") || strings.Contains(body, line) {
			t.Errorf("direction reviewer repeated diff: %s", body)
		}
		return terminalEvents("", `{"findings":[]}`)
	}}
	res, err := Run(t.Context(), Options{Input: input, Plan: "groups", Client: stream, Model: "fake"})
	if err != nil || len(res.Failures) != 0 || len(res.Rechecks) != 1 || res.Rechecks[0].Status != finding.RecheckRebutted {
		t.Fatalf("err=%v failures=%v rechecks=%v", err, res.Failures, res.Rechecks)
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

func TestUncommittedReviewMarksLiveWorkingTree(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	path := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(path, []byte("captured content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input, cleanup, err := source.Prepare(t.Context(), source.Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := os.WriteFile(path, []byte("live content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt := BuildCommon(input, "en").Change
	if !strings.Contains(prompt, "captured content") || !strings.Contains(prompt, source.LiveInputNotice) {
		t.Fatalf("expected captured diff with live input notice:\n%s", prompt)
	}
	for _, tool := range tools.All(tools.Env{RepoDir: input.RepoDir, Base: input.Base, Worktree: input.Mode == source.ModeWorktree}) {
		if tool.Name() == "read_file" {
			out, err := tool.Call(t.Context(), json.RawMessage(`{"path":"x.txt"}`))
			if err != nil || !strings.Contains(out, "live content") {
				t.Fatalf("expected live content: %q, %v", out, err)
			}
			return
		}
	}
	t.Fatal("read_file tool not found")
}

func TestPreparedSensitiveFilesDoNotReachReviewPrompts(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init")
	for path, data := range map[string]string{
		".env.tracked": "SYNTHETIC_TRACKED\n", "private.key": "SYNTHETIC_UNTRACKED\n", "normal.go": "package normal\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-f", ".env.tracked")
	input, cleanup, err := source.Prepare(t.Context(), source.Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	common := BuildCommon(input, "en")
	if !common.FullDiff {
		t.Fatalf("expected inline diff, got FullDiff=%t", common.FullDiff)
	}
	surv := SurveyTask(input, "en")
	plan := PlanTask(input, "en")
	for _, prompt := range []string{common.Change, surv, plan} {
		if strings.Contains(prompt, "SYNTHETIC_") {
			t.Fatalf("unexpected sensitive content in prompt:\n%s", prompt)
		}
	}
	if !strings.Contains(common.Change, "package normal") {
		t.Fatalf("missing normal diff in L2:\n%s", common.Change)
	}
	for _, path := range []string{".env.tracked", "private.key"} {
		if !strings.Contains(common.Change, "- "+path+": sensitive path") || strings.Contains(surv, path) || strings.Contains(plan, path) {
			t.Fatalf("%s should appear only as an exclusion in the change manifest", path)
		}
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
	for _, part := range []string{"## Pull request\n\nPR #7 (o/r)\nTitle: Improve things\nAuthor: alice\n\nDescription:\n\nPR body", "## Files changed", "## Diff"} {
		if !strings.Contains(common.Change, part) {
			t.Fatalf("L2 missing %q:\n%s", part, common.Change)
		}
	}
	if strings.Contains(common.Change, "{{PULL_REQUEST}}") {
		t.Fatal("pull request placeholder was not rendered")
	}
	reviewTask := DirectionTask([]Direction{{Name: "check", Focus: "check x.go", Questions: []string{"ok?"}}}, 1, "zh")
	surveyTask := SurveyTask(input, "zh")
	reviewer := initialParts(common, reviewTask)
	survey := initialParts(common, surveyTask)
	for i := 0; i < 2; i++ {
		if reviewer[i].Text != survey[i].Text {
			t.Fatalf("L%d differs between reviewer and survey", i+1)
		}
	}
}

func TestPullRequestIdentityVariants(t *testing.T) {
	full := renderPullRequest(&source.PRRef{Owner: "acme", Repo: "app", Number: 42, Title: "t", Author: "a"})
	if !strings.Contains(full, "PR #42 (acme/app)\nTitle: t") {
		t.Fatalf("missing full PR identity: %q", full)
	}
	numOnly := renderPullRequest(&source.PRRef{Number: 42, Title: "t", Author: "a"})
	if !strings.Contains(numOnly, "PR #42\nTitle: t") {
		t.Fatalf("missing number-only PR identity: %q", numOnly)
	}
	repoOnly := renderPullRequest(&source.PRRef{Owner: "acme", Repo: "app", Title: "t", Author: "a"})
	if !strings.Contains(repoOnly, "Repository: acme/app\nTitle: t") {
		t.Fatalf("missing repo-only identity: %q", repoOnly)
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

func TestLinkedIssuesRenderAndTruncate(t *testing.T) {
	issue := source.LinkedIssue{Number: 2, Title: "bug", State: "open", Author: "bob", Body: strings.Repeat("b", 8001), Comments: []source.IssueComment{{Author: "c", Body: strings.Repeat("c", 2001)}}}
	got := renderPullRequest(&source.PRRef{Title: "t", Author: "a", Body: "body", Issues: []source.LinkedIssue{issue}})
	for _, part := range []string{"## Linked issues", "bug (open, by bob)", "### #2", "[issue truncated]", "#### Comment by c", "[comment truncated]"} {
		if !strings.Contains(got, part) {
			t.Fatalf("missing %q in\n%s", part, got)
		}
	}
}

func TestDirectionTaskShowsOnlyItsOwnDirection(t *testing.T) {
	directions := []Direction{
		{Name: "data flow", Focus: "the request reaches the sink", Questions: []string{"does the input reach the output?"}},
		{Name: "error paths", Focus: "failures are handled", Questions: []string{"are errors handled?"}},
	}
	task := DirectionTask(directions, 1, "en")
	for _, want := range []string{"does the input reach the output?", "the request reaches the sink", "data flow", "2. Other direction: error paths"} {
		if !strings.Contains(task, want) {
			t.Fatalf("task missing %q:\n%s", want, task)
		}
	}
	for _, leak := range []string{"are errors handled?", "failures are handled"} {
		if strings.Contains(task, leak) {
			t.Fatalf("task leaks another direction: %q\n%s", leak, task)
		}
	}
	other := DirectionTask(directions, 2, "en")
	if !strings.Contains(other, "are errors handled?") || strings.Contains(other, "does the input reach the output?") {
		t.Fatalf("second reviewer task is wrong:\n%s", other)
	}
	if !strings.Contains(other, "1. Other direction: data flow") {
		t.Fatalf("second reviewer task misses the other title:\n%s", other)
	}
}

func TestSingleDirectionTaskListsNoOtherDirection(t *testing.T) {
	task := DirectionTask([]Direction{{Name: "only", Focus: "one risk", Questions: []string{"can it break?"}}}, 1, "en")
	if strings.Contains(task, "Other direction") {
		t.Fatalf("single direction task lists other directions:\n%s", task)
	}
	if !strings.Contains(task, "can it break?") || !strings.Contains(task, "one risk") {
		t.Fatalf("single direction task lost its own direction:\n%s", task)
	}
}

func TestPlanTaskCarriesChangeScaleAndTierWithoutCap(t *testing.T) {
	input := testInput()
	input.Diff.Files = append(input.Diff.Files, &diff.File{Path: "y.go", Status: diff.StatusAdded, Added: 4, Deleted: 2})
	task := PlanTask(input, "en")
	if !strings.Contains(task, "Change scale: 2 files changed, 5 lines added, 2 lines deleted (small).") {
		t.Fatalf("change scale or tier missing:\n%s", task)
	}
	if strings.Contains(task, "Return at most") || strings.Contains(task, "Aim for") {
		t.Fatalf("unexpected direction cap or numeric range:\n%s", task)
	}
}

func TestChangeHintsInjectedAtTaskLevelOnlyAndPreserveL0L2CachePrefix(t *testing.T) {
	input := &source.ReviewInput{
		Mode: source.ModeWorktree,
		Base: "base",
		Diff: &diff.Set{Files: []*diff.File{
			{
				Path: "pkg/old_auth.go", Status: diff.StatusModified, Deleted: 1,
				Hunks: []*diff.Hunk{{BaseStart: 1, BaseCount: 1, Lines: []diff.Line{{Kind: diff.LineRemoved, Text: "func VerifySessionToken() {}", BaseLine: 1}}}},
			},
			{
				Path: "pkg/new_auth.go", Status: diff.StatusModified, Added: 1,
				Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "func VerifySessionToken() {}", HeadLine: 1}}}},
			},
			{
				Path: "config/auth.yaml", Status: diff.StatusModified, Added: 1,
				Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "session_ttl: 3600", HeadLine: 1}}}},
			},
			{
				Path: "pkg/notes.go", Status: diff.StatusModified, Added: 1,
				Hunks: []*diff.Hunk{{BaseStart: 1, BaseCount: 0, HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "// clarify token lifetime", HeadLine: 1}}}},
			},
		}},
		Rules: []source.RuleFile{{Path: "AGENTS.md", Content: "Keep prompts deterministic."}},
	}

	common := BuildCommon(input, "en")
	if common.ChangeHints == "" || !common.hintsComputed {
		t.Fatalf("BuildCommon should precompute task-level ChangeHints once")
	}
	for name, text := range map[string]string{"L0": common.System, "L1": common.Repository, "L2": common.Change} {
		for _, forbidden := range []string{"Automated change hints", "Possible migration:", "Changed config keys:", "Comment-only change"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("%s must not contain task-level hint %q", name, forbidden)
			}
		}
	}

	surveyTask := surveyTaskForOpts(common, Options{Input: input, Language: "en"}, nil)
	planTask := planTaskWithHints(input, common.changeHintsFor(input), "en")
	if surveyTask != SurveyTask(input, "en") || planTask != PlanTask(input, "en") {
		t.Fatal("cached CommonPrompts.ChangeHints diverged from SurveyTask/PlanTask")
	}
	for name, task := range map[string]string{"survey": surveyTask, "plan": planTask} {
		if strings.Contains(task, "{{CHANGE_HINTS}}") {
			t.Fatalf("%s task left placeholder unrendered", name)
		}
		for _, want := range []string{
			"Automated change hints (verify in code):",
			"- [pkg/old_auth.go -> pkg/new_auth.go] Possible migration: VerifySessionToken",
			"- [config/auth.yaml] Changed config keys: session_ttl",
			"- [pkg/notes.go] Comment-only change",
		} {
			if !strings.Contains(task, want) {
				t.Fatalf("%s task missing %q:\n%s", name, want, task)
			}
		}
	}

	reviewer := initialParts(common, DirectionTask([]Direction{{Name: "check", Focus: "check", Questions: []string{"ok?"}}}, 1, "en"))
	survey := surveyInitialParts(common, surveyTask)
	for i := 0; i < 2; i++ {
		if reviewer[i].Text != survey[i].Text {
			t.Fatalf("L%d cache prefix differs between reviewer and survey", i+1)
		}
	}

	// Input without hints omits the hints section cleanly.
	simple := testInput()
	for name, task := range map[string]string{"survey": SurveyTask(simple, "en"), "plan": PlanTask(simple, "en")} {
		if strings.Contains(task, "Automated change hints") || strings.Contains(task, "{{") || strings.Contains(task, "\n\n\n") {
			t.Fatalf("%s task unexpectedly rendered hints or blank lines:\n%s", name, task)
		}
	}
}

func TestDiffBudgetBytesScalesWithContextWindow(t *testing.T) {
	if got := diffBudgetBytes(0); got != fullDiffCap {
		t.Fatalf("unknown window budget = %d, want %d", got, fullDiffCap)
	}
	if got := diffBudgetBytes(32_000); got != 25_000 {
		t.Fatalf("32k budget = %d, want 25000", got)
	}
	if got := diffBudgetBytes(64_000); got != 50_000 {
		t.Fatalf("64k budget = %d, want 50000", got)
	}
	if got := diffBudgetBytes(128_000); got != minDiffBudgetCap {
		t.Fatalf("128k budget = %d, want %d", got, minDiffBudgetCap)
	}
	if got := diffBudgetBytes(200_000); got != midDiffBudgetCap {
		t.Fatalf("200k budget = %d, want %d", got, midDiffBudgetCap)
	}
	if got := diffBudgetBytes(256_000); got != midDiffBudgetCap {
		t.Fatalf("256k budget = %d, want %d", got, midDiffBudgetCap)
	}
	mid := diffBudgetBytes(378_000)
	if mid <= midDiffBudgetCap || mid >= maxDiffBudgetCap {
		t.Fatalf("378k budget = %d, want strictly between %d and %d", mid, midDiffBudgetCap, maxDiffBudgetCap)
	}
	if got := diffBudgetBytes(500_000); got != maxDiffBudgetCap {
		t.Fatalf("500k budget = %d, want %d", got, maxDiffBudgetCap)
	}
	if got := diffBudgetBytes(1_000_000); got != maxDiffBudgetCap {
		t.Fatalf("1M budget = %d, want %d", got, maxDiffBudgetCap)
	}
}

func TestBuildCommonWithBudgetFoldsTestsBeforeCoreSource(t *testing.T) {
	makeFile := func(path, lineText string, count int) *diff.File {
		lines := make([]diff.Line, 0, count)
		for i := 1; i <= count; i++ {
			lines = append(lines, diff.Line{Kind: diff.LineAdded, HeadLine: i, Text: lineText})
		}
		return &diff.File{
			Path:   path,
			Status: diff.StatusAdded,
			Added:  count,
			Hunks:  []*diff.Hunk{{HeadStart: 1, HeadCount: count, Lines: lines}},
		}
	}
	core := makeFile("internal/service/core.go", "func CriticalLogic() error { return nil } // CORE_KEEP", 200)
	testFixture := makeFile("internal/service/core_test.go", "var fixture = "+strings.Repeat("x", 500), 250)
	dataFile := makeFile("testdata/golden.json", strings.Repeat("d", 500), 120)

	input := &source.ReviewInput{
		Mode: source.ModeWorktree,
		Base: "base",
		Diff: &diff.Set{Files: []*diff.File{core, testFixture, dataFile}},
	}

	// On a 128k model (100KB budget), testFixture (~125KB) + dataFile (~60KB) exceed budget.
	// Folding tests/data first must keep core.go completely intact in L2.
	smallWin := BuildCommonWithBudget(input, "en", 128_000)
	if smallWin.FullDiff {
		t.Fatal("expected small window to fold oversized test/data files")
	}
	if !smallWin.FoldedFiles["internal/service/core_test.go"] {
		t.Fatalf("expected core_test.go folded, folded=%v", smallWin.FoldedFiles)
	}
	if smallWin.FoldedFiles["internal/service/core.go"] {
		t.Fatalf("core.go should not be folded before tests/data, folded=%v", smallWin.FoldedFiles)
	}
	if !strings.Contains(smallWin.Change, "CORE_KEEP") {
		t.Fatal("core.go diff body missing from L2")
	}
	if !strings.Contains(smallWin.Change, "[large diff omitted") || !strings.Contains(smallWin.Change, "use read_diff]") {
		t.Fatal("folded placeholder missing from L2")
	}

	// VisibleHead must include non-folded core.go and exclude folded files.
	visible := visibleDiffLinesForCommon(input.Diff.Reviewed(), smallWin)
	if len(visible["internal/service/core.go"]) == 0 {
		t.Fatal("non-folded core.go missing from VisibleHead")
	}
	if len(visible["internal/service/core_test.go"]) != 0 {
		t.Fatal("folded core_test.go must be excluded from VisibleHead")
	}

	// On a 1M model (400KB budget), the same ~200KB diff fits completely without folding.
	bigWin := BuildCommonWithBudget(input, "en", 1_000_000)
	if !bigWin.FullDiff || len(bigWin.FoldedFiles) != 0 {
		t.Fatalf("expected 1M window to keep full diff, FullDiff=%v folded=%v", bigWin.FullDiff, bigWin.FoldedFiles)
	}
	if strings.Contains(bigWin.Change, "[large diff omitted") {
		t.Fatal("1M window unexpectedly folded diff")
	}
}

func TestFrozenWorktreeOmitsLiveInputNoticeAndPreservesPrefixes(t *testing.T) {
	liveInput := testInput()
	liveInput.FS = tools.NewLocalBackend(t.TempDir(), "", "base", true, nil)
	if liveInput.IsFrozen() {
		t.Fatal("expected live local worktree backend not to be frozen")
	}
	liveCommon := BuildCommon(liveInput, "en")
	if !strings.Contains(liveCommon.Change, source.LiveInputNotice) {
		t.Fatalf("live worktree should include LiveInputNotice:\n%s", liveCommon.Change)
	}

	frozenInput := testInput()
	frozenInput.FS = tools.NewLayerFSBackend(&layerfs.Snapshot{Project: "margo/repo_1", Head: "wt_1", Backend: "layerfs"}, nil, "", nil)
	if !frozenInput.IsFrozen() {
		t.Fatal("expected LayerFS worktree backend to be frozen")
	}
	frozenCommon := BuildCommon(frozenInput, "en")
	if strings.Contains(frozenCommon.Change, source.LiveInputNotice) {
		t.Fatalf("frozen worktree must not include LiveInputNotice:\n%s", frozenCommon.Change)
	}
	if !strings.Contains(frozenCommon.Change, "Frozen snapshot of uncommitted changes in the working tree") {
		t.Fatalf("frozen worktree prompt should describe frozen working tree snapshot:\n%s", frozenCommon.Change)
	}

	reviewer := initialParts(frozenCommon, DirectionTask([]Direction{{Name: "check", Focus: "check", Questions: []string{"ok?"}}}, 1, "en"))
	survey := initialParts(frozenCommon, SurveyTask(frozenInput, "en"))
	recheck := initialParts(frozenCommon, RecheckTask(frozenInput.Prior, "en"))
	for i := 0; i < 2; i++ {
		if reviewer[i].Text != survey[i].Text || reviewer[i].Text != recheck[i].Text {
			t.Fatalf("L%d differs between reviewer, survey, and recheck on frozen worktree", i+1)
		}
	}
}

func TestInternalReasoningAndHandoffsDefaultToEnglish(t *testing.T) {
	input := testInput()
	input.Prior = []source.PriorFinding{{Finding: finding.Finding{
		ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError,
		Path: "x.go", StartLine: 1, EndLine: 1, Title: "t", Scenario: "s",
	}}}

	for _, tc := range []struct {
		code     string
		wantName string
	}{
		{code: "zh", wantName: "Simplified Chinese"},
		{code: "ja", wantName: "Japanese"},
		{code: "en", wantName: "English"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			common := BuildCommon(input, tc.code)
			if !strings.Contains(common.System, "Always do your internal thinking, reasoning, and intermediate handoffs in English, regardless of the final output language.") {
				t.Fatalf("system prompt missing English internal reasoning instruction:\n%s", common.System)
			}
			if !strings.Contains(common.System, "Write `title`, `scenario`, `evidence` notes, and `example` in "+tc.wantName+".") {
				t.Fatalf("system prompt lost localized finding language %q:\n%s", tc.wantName, common.System)
			}

			survey := SurveyTask(input, tc.code)
			if !strings.Contains(survey, "Write the reply in English, as plain text with these three sections:") {
				t.Fatalf("survey task should request English handoff:\n%s", survey)
			}
			if tc.code != "en" && strings.Contains(survey, tc.wantName) {
				t.Fatalf("survey task should not localize intermediate handoff to %q:\n%s", tc.wantName, survey)
			}

			planTask := PlanTask(input, tc.code)
			wantPlanLine := "Write `focus` and `questions` in English (keep `name`, `assessment.summary`, and `assessment.direction` in " + tc.wantName + ")."
			if !strings.Contains(planTask, wantPlanLine) {
				t.Fatalf("plan task missing %q:\n%s", wantPlanLine, planTask)
			}
			if !strings.Contains(planTask, "write them in "+tc.wantName) {
				t.Fatalf("plan task lost localized assessment instruction %q:\n%s", tc.wantName, planTask)
			}

			recheck := RecheckTask(input.Prior, tc.code)
			if !strings.Contains(recheck, "Write each note in "+tc.wantName+" in one or two sentences.") {
				t.Fatalf("recheck task lost localized note language %q:\n%s", tc.wantName, recheck)
			}

			filter := BuildConservativeFilterTask([]finding.Finding{input.Prior[0].Finding}, nil, tc.code)
			if !strings.Contains(filter, "Write `reasoning` in English.") {
				t.Fatalf("conservative filter task should request English reasoning:\n%s", filter)
			}
			if tc.code != "en" && strings.Contains(filter, tc.wantName) {
				t.Fatalf("conservative filter task should not localize reasoning to %q:\n%s", tc.wantName, filter)
			}
		})
	}
}

func TestRunSendsEnglishReasoningPromptsForSurveyAndGroups(t *testing.T) {
	for _, planMode := range []string{"survey", "groups"} {
		t.Run(planMode, func(t *testing.T) {
			input := testInput()
			if planMode == "survey" || planMode == "groups" {
				input = surveyTestInput(t)
			}
			var reqs []llm.Request
			stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
				reqs = append(reqs, req)
				last := req.Messages[len(req.Messages)-1]
				task := last.Parts[len(last.Parts)-1].Text
				switch {
				case strings.Contains(task, "# Your task: survey the change"):
					return terminalEvents("", "1. Purpose: print 1.\n2. Facts: x.go:1.\n3. Open questions: none.")
				case strings.Contains(task, "# Next task: plan the review"):
					return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"- 范围：单行打印。\n- 验证缺口：无。","direction":""},"directions":[{"name":"输出行为","focus":"Check print behavior","questions":["Does x.go print 1?"]}]}`)
				case strings.Contains(task, "# Next task: review direction"):
					return terminalEvents("", `{"findings":[]}`)
				default:
					return terminalEvents("", `{"findings":[],"assessment":{"verdict":"approved","summary":"- 范围：单行打印。\n- 验证缺口：无。","direction":""}}`)
				}
			}}
			res, err := Run(t.Context(), Options{Input: input, Plan: planMode, Language: "zh", Client: stream, Model: "fake"})
			if err != nil || len(res.Failures) != 0 {
				t.Fatalf("Run(%s): err=%v failures=%v", planMode, err, res.Failures)
			}
			if len(reqs) == 0 {
				t.Fatalf("Run(%s): expected at least one LLM request", planMode)
			}
			for i, req := range reqs {
				if !strings.Contains(req.System, "Always do your internal thinking, reasoning, and intermediate handoffs in English, regardless of the final output language.") {
					t.Fatalf("req %d missing English internal reasoning instruction", i)
				}
				if !strings.Contains(req.System, "in Simplified Chinese.") {
					t.Fatalf("req %d missing Simplified Chinese final output instruction", i)
				}
			}
			if planMode == "survey" || planMode == "groups" {
				if len(reqs) < 3 {
					t.Fatalf("survey plan expected >=3 requests, got %d", len(reqs))
				}
				surveyTask := reqs[0].Messages[0].Parts[2].Text
				if !strings.Contains(surveyTask, "Write the reply in English") {
					t.Fatalf("survey request missing English handoff instruction:\n%s", surveyTask)
				}
				planTask := reqs[1].Messages[len(reqs[1].Messages)-1].Parts[0].Text
				if !strings.Contains(planTask, "Write `focus` and `questions` in English (keep `name`, `assessment.summary`, and `assessment.direction` in Simplified Chinese).") {
					t.Fatalf("planner request missing split direction/user-facing language instruction:\n%s", planTask)
				}
			}
		})
	}
}

func TestSystemPromptPrecisionGuardrailsAndPrefixInvariance(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prior := finding.Finding{ID: "known", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "x.go", StartLine: 1, EndLine: 1, Title: "prior"}
	input.Prior = []source.PriorFinding{{Finding: prior}}

	common := BuildCommon(input, "en")
	for _, want := range []string{
		"Never classify a claim as `bug` or `security` when it depends on unverified third-party dependency internals or uninspected binary/generated assets",
		"Do not use `investigate` to park pure speculation about unseen third-party dependency contracts or unreadable binary/generated assets; omit such claims entirely",
		"when the triggering path and contradiction are proven inside inspected repository source, diff, or tests",
		"inspect sibling implementations and existing unit tests in the repository to verify the behavior is not intentional by design",
		"Do not report pre-existing defects in untouched code unless the diff directly introduces, exposes, or regresses them",
	} {
		if !strings.Contains(common.System, want) {
			t.Fatalf("system prompt missing precision rule %q:\n%s", want, common.System)
		}
	}

	// Run full review with survey, planner, direction, recheck, and conservative filter
	// and assert byte-identical L0 (System + Tools), L1, and L2 across every request.
	bugID := finding.Fingerprint(finding.KindBug, "x.go", "Spurious bug")
	var mu sync.Mutex
	var reqs []llm.Request
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		if req.ToolChoice == llm.ToolChoiceNone {
			return terminalEvents("", `{"analysis":[{"id":"`+bugID+`","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"ok"}],"comment_ids":[]}`)
		}
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		switch {
		case strings.Contains(task, "rechecker"):
			return terminalEvents("", `{"rechecks":[{"id":"known","status":"open","note":"still open"}]}`)
		case strings.Contains(task, "plan the review"):
			return terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"check","focus":"x.go","questions":["ok?"]}]}`)
		case strings.Contains(task, "review direction"):
			return terminalEvents("", `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"Spurious bug","scenario":"s","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`)
		default:
			return terminalEvents("", "1. Purpose\nPrint.\n2. Facts\nx.go:1.\n3. Open questions\nNone.")
		}
	}}
	res, err := Run(t.Context(), Options{
		Input:       input,
		Plan:        "survey",
		Language:    "en",
		Client:      stream,
		Model:       "fake",
		Experiments: Experiments{ConservativeFilter: true},
	})
	if err != nil || len(res.Failures) != 0 {
		t.Fatalf("Run failed: err=%v failures=%+v", err, res.Failures)
	}
	if len(reqs) != 5 {
		t.Fatalf("expected 5 requests (survey + planner + direction + recheck + filter), got %d", len(reqs))
	}
	base := reqs[0]
	if base.System != common.System || len(base.Tools) == 0 {
		t.Fatalf("unexpected L0 baseline: systemMatch=%v tools=%d", base.System == common.System, len(base.Tools))
	}
	for i, req := range reqs[1:] {
		if req.System != base.System {
			t.Fatalf("req[%d] L0 System prompt diverged", i+1)
		}
		if len(req.Tools) != len(base.Tools) {
			t.Fatalf("req[%d] L0 tool count %d != %d", i+1, len(req.Tools), len(base.Tools))
		}
		for j := range base.Tools {
			if req.Tools[j].Name != base.Tools[j].Name ||
				req.Tools[j].Description != base.Tools[j].Description ||
				string(req.Tools[j].Schema) != string(base.Tools[j].Schema) {
				t.Fatalf("req[%d] L0 tool[%d] (%s) diverged from baseline", i+1, j, base.Tools[j].Name)
			}
		}
		if req.Messages[0].Parts[0].Text != base.Messages[0].Parts[0].Text {
			t.Fatalf("req[%d] L1 repo prefix diverged", i+1)
		}
		if req.Messages[0].Parts[1].Text != base.Messages[0].Parts[1].Text {
			t.Fatalf("req[%d] L2 change prefix diverged", i+1)
		}
	}
}

func TestReadmeOverview(t *testing.T) {
	if renderReadme("purpose", 0) != "" || renderReadme("  \uFEFF  ", 100) != "" {
		t.Fatal("empty budget or blank README should omit the entire overview")
	}
	in := testInput()
	original := BuildCommon(in, "en")
	in.Readme = "  \n"
	if BuildCommon(in, "en").Repository != original.Repository || strings.Contains(original.Repository, "PROJECT_OVERVIEW") {
		t.Fatal("missing README should leave no placeholder or heading")
	}
	in.Readme = "# 工具\r\n{{RULE_FILES}}\n" + strings.Repeat("猫", 2000) + "tail"
	for _, window := range []int{0, 8000} {
		got := BuildCommonWithBudget(in, "en", window)
		if !strings.HasSuffix(got.Repository, original.Repository) || !strings.Contains(got.Repository, "> # 工具\n> {{RULE_FILES}}\n> 猫") ||
			!strings.Contains(got.Repository, "[README truncated]") || strings.Contains(got.Repository, "tail") || !utf8.ValidString(got.Repository) {
			t.Fatalf("unexpected README context: %q", got.Repository)
		}
		if got.System != original.System || got.Change != original.Change {
			t.Fatal("README should affect repository context only")
		}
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
