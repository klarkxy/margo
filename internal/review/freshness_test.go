package review

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestBuildCommonIncludesRevisionMetadataDeterministically(t *testing.T) {
	input := &source.ReviewInput{
		Mode:            source.ModePR,
		Base:            "1111111111111111",
		MergeBase:       "1111111111111111",
		BaseTip:         "2222222222222222",
		BaseRef:         "main`bad\nline",
		Head:            "3333333333333333",
		BehindBase:      5,
		BehindBaseKnown: true,
		MergeStatus:     source.MergeStatusConflict,
		ConflictFiles:   []string{"a.go\ninject", "b`c.go"},
		Diff:            &diff.Set{},
	}
	c1 := BuildCommon(input, "en")
	c2 := BuildCommon(input, "en")
	if c1.System != c2.System || c1.Repository != c2.Repository || c1.Change != c2.Change {
		t.Fatal("L0/L1/L2 prefixes must remain byte-identical across calls")
	}
	for _, want := range []string{
		"Target base: `main'bad line` (`222222222222`)",
		"Merge base: `111111111111`",
		"Head: `333333333333`",
		"5 commits behind current target base",
		"CONFLICT (a.go inject, b'c.go)",
	} {
		if !strings.Contains(c1.Change, want) {
			t.Fatalf("missing %q in context-change:\n%s", want, c1.Change)
		}
	}
}

func TestRevisionOnlyChangesPreserveSharedDiffPrefix(t *testing.T) {
	patch, err := diff.Parse([]byte("diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-var X = 1\n+var X = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	in := &source.ReviewInput{Mode: source.ModePR, Diff: patch, BaseRef: "main", BaseTip: "aaaa", Head: "bbbb",
		PR: &source.PRRef{Number: 7, Body: strings.Repeat("stable description ", 500)}}
	before := BuildCommon(in, "en")
	in.BaseTip, in.Head = "cccc", "dddd"
	after := BuildCommon(in, "en")
	prefix, _, ok := strings.Cut(before.Change, "## Revision metadata")
	if !ok || !strings.Contains(prefix, "var X = 2") || !strings.HasPrefix(after.Change, prefix) ||
		!strings.Contains(after.Change, "Head: `dddd`") || strings.Contains(after.Change, "Head: `bbbb`") {
		t.Fatal("the shared change must include the diff and retain the new revision at the end")
	}
}

func TestIncrementalReviewPreservesBlockingAnchorExclusionsAndAllowsGenerated(t *testing.T) {
	incremental := &diff.Set{Files: []*diff.File{
		{Path: "app.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{
			BaseStart: 1, BaseCount: 1, HeadStart: 1, HeadCount: 2,
			Lines: []diff.Line{{Kind: diff.LineContext, Text: "package p", BaseLine: 1, HeadLine: 1}, {Kind: diff.LineAdded, Text: "var X = 1", HeadLine: 2}},
		}}},
	}}

	// 1. Built bundle classified as ExclusionGenerated + lockfile in Anchor does NOT block approval.
	generatedAnchor := &diff.Set{Files: []*diff.File{
		{Path: "ds-bot/client.js", Generated: true, ExcludedReason: diff.ExclusionGenerated},
		{Path: "package-lock.json", ExcludedReason: "lockfile"},
		{Path: "app.go", Status: diff.StatusModified},
	}}
	input := &source.ReviewInput{
		Mode:    source.ModePR,
		RepoDir: t.TempDir(),
		MainDir: t.TempDir(),
		Base:    "since",
		Since:   "since",
		Head:    "head",
		Diff:    incremental,
		Anchor:  generatedAnchor,
	}
	result, err := Run(context.Background(), Options{
		Input:  input,
		Client: &sequenceStreamer{responses: [][]llm.Event{terminalEvents("submit_findings", `{"findings":[]}`)}},
		Model:  "fake",
		Plan:   "groups",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Excluded) != 2 || result.Excluded[0].Path != "ds-bot/client.js" || result.Excluded[0].Reason != diff.ExclusionGenerated {
		t.Fatalf("result.Excluded = %+v, want generated bundle + lockfile", result.Excluded)
	}
	draft := store.Draft{HeadSHA: "head"}
	for _, x := range result.Excluded {
		draft.Excluded = append(draft.Excluded, store.DraftExcluded{Path: x.Path, Reason: x.Reason})
	}
	if got := sink.Verdict(draft, nil); got != sink.VerdictApproved {
		t.Fatalf("verdict with generated bundle = %q, want %q", got, sink.VerdictApproved)
	}

	// 2. Unreviewed handwritten file hitting ExclusionSizeLimit in Anchor MUST stay in result.Excluded
	// so an incremental push touching another file cannot bypass needs-decision and auto-approve.
	blockingAnchor := &diff.Set{Files: []*diff.File{
		{Path: "huge_handwritten.go", ExcludedReason: diff.ExclusionSizeLimit},
		{Path: "app.go", Status: diff.StatusModified},
	}}
	input.Anchor = blockingAnchor
	got := initialExcludedFiles(input)
	if len(got) != 1 || got[0].Path != "huge_handwritten.go" || got[0].Reason != diff.ExclusionSizeLimit {
		t.Fatalf("initialExcludedFiles = %+v, want preserved ExclusionSizeLimit", got)
	}
	blockingDraft := store.Draft{HeadSHA: "head", Excluded: []store.DraftExcluded{{Path: got[0].Path, Reason: got[0].Reason}}}
	if verdict := sink.Verdict(blockingDraft, nil); verdict != sink.VerdictNeedsDecision {
		t.Fatalf("verdict with unreviewed huge handwritten file = %q, want %q", verdict, sink.VerdictNeedsDecision)
	}
}

func TestMergeConflictPreventsApprovedVerdictAndAddsWarning(t *testing.T) {
	input := &source.ReviewInput{
		Mode:          source.ModePR,
		RepoDir:       t.TempDir(),
		MainDir:       t.TempDir(),
		Base:          "mb",
		MergeBase:     "mb",
		BaseTip:       "base12345678",
		BaseRef:       "main`evil\ninjected",
		Head:          "head12345678",
		BehindBase:    3,
		MergeStatus:   source.MergeStatusConflict,
		ConflictFiles: []string{"pkg/core.go\nsecond"},
		Diff: &diff.Set{Files: []*diff.File{{
			Path:   "pkg/core.go",
			Status: diff.StatusModified,
			Added:  1,
			Hunks: []*diff.Hunk{{
				BaseStart: 1, BaseCount: 1, HeadStart: 1, HeadCount: 2,
				Lines: []diff.Line{{Kind: diff.LineContext, Text: "package pkg", BaseLine: 1, HeadLine: 1}, {Kind: diff.LineAdded, Text: "var ok = true", HeadLine: 2}},
			}},
		}}},
	}
	streamer := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		switch {
		case strings.Contains(task, "# Your task: survey the change"):
			return terminalEvents("", "1. Purpose\nSet ok.\n2. Facts\npkg/core.go adds ok.\n3. Open questions\nNone."), nil
		case strings.Contains(task, "# Next task: plan the review"):
			return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"Looks good.","direction":"Clean change."},"directions":[{"name":"core","focus":"check core","questions":["is ok safe?"]}]}`), nil
		default:
			return terminalEvents("submit_findings", `{"findings":[]}`), nil
		}
	}}
	result, err := Run(context.Background(), Options{
		Input:    input,
		Client:   streamer,
		Model:    "fake",
		Plan:     "groups",
		Language: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Assessment == nil || result.Assessment.Verdict != sink.VerdictNeedsDecision {
		t.Fatalf("assessment = %+v, want verdict %q", result.Assessment, sink.VerdictNeedsDecision)
	}
	if !strings.Contains(result.Assessment.Summary, "Looks good.") {
		t.Fatalf("expected model approved assessment summary preserved and downgraded, got %q", result.Assessment.Summary)
	}
	if strings.ContainsAny(result.Warnings[0], "\r\n") {
		t.Fatalf("warning contains unsanitized newline: %q", result.Warnings[0])
	}
	if !strings.Contains(result.Assessment.Summary, "pkg/core.go") {
		t.Fatalf("assessment summary missing conflict file: %q", result.Assessment.Summary)
	}
	if len(result.Warnings) == 0 || !strings.Contains(result.Warnings[0], "Merge conflict") {
		t.Fatalf("warnings = %v, want merge conflict warning", result.Warnings)
	}
	draft := store.Draft{HeadSHA: "head12345678", Assessment: result.Assessment, Warnings: result.Warnings}
	if got := sink.Verdict(draft, nil); got != sink.VerdictNeedsDecision {
		t.Fatalf("sink.Verdict = %q, want %q", got, sink.VerdictNeedsDecision)
	}
}
