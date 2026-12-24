package review

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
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
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	reviewTask := ReviewTask(groups[0], len(groups), common.FullDiff, "zh")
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
func TestVisibleDiffLinesRespectGroupBoundaries(t *testing.T) {
	input := testInput()
	f := input.Diff.Files[0]
	f.Hunks = append(f.Hunks, &diff.Hunk{Lines: []diff.Line{
		{Kind: diff.LineRemoved, BaseLine: 10, Text: "removed"},
		{Kind: diff.LineContext, HeadLine: 10, Text: "context"},
		{Kind: diff.LineAdded, HeadLine: 11, Text: "added"},
	}})
	other := &diff.File{Path: "private", ExcludedReason: "sensitive path", Hunks: f.Hunks}
	deleted := &diff.File{Path: "gone", Status: diff.StatusDeleted, Hunks: f.Hunks}
	partial := visibleDiffLines(nil, []plan.Item{{File: f, Hunks: []int{1}}, {File: other}, {File: deleted}})
	if len(partial) != 1 || len(partial[f.Path]) != 2 || partial[f.Path][10] != "context" || partial[f.Path][11] != "added" {
		t.Fatalf("visible lines: %v", partial)
	}
	full := visibleDiffLines(input.Diff.Reviewed(), nil)
	if len(full[f.Path]) != 3 || full[f.Path][1] != "fmt.Println(1)" {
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
		recheck := strings.Contains(req.Messages[0].Parts[2].Text, "rechecker")
		if len(req.Messages) == 1 {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "read", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"x.go"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		}
		last := req.Messages[len(req.Messages)-1].Parts[0]
		if last.ToolResult == nil {
			t.Error("expected read result")
			return terminalEvents("", "{}")
		}
		body := last.ToolResult.Content
		if recheck {
			if !strings.Contains(body, "    1  "+line) {
				t.Errorf("recheck missing original evidence: %s", body)
			}
			return terminalEvents("", `{"rechecks":[{"id":"f1","status":"rebutted","note":"Guarded at x.go:1.","evidence":{"path":"x.go","line":1}}]}`)
		}
		if !strings.Contains(body, "[Same as diff: head lines 1-1]") || strings.Contains(body, line) {
			t.Errorf("group repeated diff: %s", body)
		}
		return terminalEvents("", `{"findings":[],"assessment":{"verdict":"approved","summary":"guard present","direction":""}}`)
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
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	if len(groups) != 1 || !common.FullDiff {
		t.Fatalf("expected one group and an inline diff, got %d groups, inline=%t", len(groups), common.FullDiff)
	}
	grouped := ReviewTask(groups[0], len(groups), false, "en")
	for _, prompt := range []string{common.Change, grouped} {
		if strings.Contains(prompt, "SYNTHETIC_") || !strings.Contains(prompt, "package normal") {
			t.Fatalf("unexpected prompt content:\n%s", prompt)
		}
	}
	for _, path := range []string{".env.tracked", "private.key"} {
		if !strings.Contains(common.Change, "- "+path+": sensitive path") || strings.Contains(grouped, path) {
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
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	reviewTask := ReviewTask(groups[0], len(groups), common.FullDiff, "zh")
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
	full := renderPullRequest(&source.PRRef{Owner: "klarkxy", Repo: "margo", Number: 42, Title: "t", Author: "a"})
	if !strings.Contains(full, "PR #42 (klarkxy/margo)\nTitle: t") {
		t.Fatalf("missing full PR identity: %q", full)
	}
	numOnly := renderPullRequest(&source.PRRef{Number: 42, Title: "t", Author: "a"})
	if !strings.Contains(numOnly, "PR #42\nTitle: t") {
		t.Fatalf("missing number-only PR identity: %q", numOnly)
	}
	repoOnly := renderPullRequest(&source.PRRef{Owner: "klarkxy", Repo: "margo", Title: "t", Author: "a"})
	if !strings.Contains(repoOnly, "Repository: klarkxy/margo\nTitle: t") {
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

func TestPlanTaskCarriesChangeScaleAndFreeCount(t *testing.T) {
	input := testInput()
	input.Diff.Files = append(input.Diff.Files, &diff.File{Path: "y.go", Status: diff.StatusAdded, Added: 4, Deleted: 2})
	task := PlanTask(input, "en")
	if !strings.Contains(task, "Change scale: 2 files changed, 5 lines added, 2 lines deleted") {
		t.Fatalf("change scale missing:\n%s", task)
	}
	if strings.Contains(task, "2 to 5") {
		t.Fatalf("plan task still fixes the direction count:\n%s", task)
	}
	if !strings.Contains(task, "The count is your call") {
		t.Fatalf("plan task does not leave the count to the planner:\n%s", task)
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

	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	reviewer := initialParts(common, ReviewTask(groups[0], len(groups), common.FullDiff, "en"))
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

func TestReviewGroupsEnforceRenderedTaskBudget(t *testing.T) {
	// Two files whose combined raw diff fits in DefaultGroupDiffBudget (40000),
	// but whose rendered ReviewTask (diff + template + file list) exceeds 40000.
	payload := strings.Repeat("a", 19600)
	f1 := &diff.File{
		Path: "a/one.go", Status: diff.StatusModified, Added: 1,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: payload, HeadLine: 1}}}},
	}
	f2 := &diff.File{
		Path: "a/two.go", Status: diff.StatusModified, Added: 1,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: payload, HeadLine: 1}}}},
	}
	combinedRaw := len(diff.Numbered([]*diff.File{f1, f2}))
	if combinedRaw > plan.DefaultGroupDiffBudget {
		t.Fatalf("fixture raw diff %d exceeds %d", combinedRaw, plan.DefaultGroupDiffBudget)
	}
	common := CommonPrompts{FullDiff: false}
	groups, dropped := reviewGroups([]*diff.File{f1, f2}, common, 0)
	if len(dropped) != 0 || len(groups) != 2 {
		t.Fatalf("got %d groups (%d dropped), want 2 groups when rendered task exceeds budget", len(groups), len(dropped))
	}
	for _, g := range groups {
		rendered := ReviewTask(g, len(groups), false, "en")
		if len(rendered) > plan.DefaultGroupDiffBudget {
			t.Fatalf("group %d rendered ReviewTask length %d exceeds budget %d", g.Index, len(rendered), plan.DefaultGroupDiffBudget)
		}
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

	groups := plan.Groups(frozenInput.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	reviewer := initialParts(frozenCommon, ReviewTask(groups[0], len(groups), frozenCommon.FullDiff, "en"))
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
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)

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
			if !strings.Contains(common.System, "Write `title`, `scenario`, `evidence` notes, `example`, and `fix` in "+tc.wantName+".") {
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

			reviewTask := ReviewTask(groups[0], len(groups), common.FullDiff, tc.code)
			if !strings.Contains(reviewTask, "write them in "+tc.wantName) {
				t.Fatalf("single-group review task lost localized assessment instruction %q:\n%s", tc.wantName, reviewTask)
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

	compaction := template("compaction.md")
	if !strings.Contains(compaction, "Write the summary in English") {
		t.Fatalf("compaction prompt should instruct English summary:\n%s", compaction)
	}
}

func TestRunSendsEnglishReasoningPromptsForSurveyAndGroups(t *testing.T) {
	for _, planMode := range []string{"survey", "groups"} {
		t.Run(planMode, func(t *testing.T) {
			input := testInput()
			if planMode == "survey" {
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
			if planMode == "survey" {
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
