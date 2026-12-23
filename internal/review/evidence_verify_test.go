package review

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

func TestVerifyFindingsEvidenceAgainstRepoSnapshot(t *testing.T) {
	repo := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("pkg/app.go", "package pkg\n\nfunc Run() error {\n\treturn nil\n}\n")
	mustWrite("pkg/helper.go", "package pkg\n\nfunc Help() int {\n\treturn 42\n}\n")
	mustWrite("assets/logo.bin", "PNG\x00\x01\x02binary")
	mustWrite(".env", "SECRET=1\n")

	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: repo,
		MainDir: repo,
		Diff: &diff.Set{Files: []*diff.File{
			{
				Path: "pkg/app.go", Status: diff.StatusModified, Added: 1,
				Hunks: []*diff.Hunk{{
					HeadStart: 3, HeadCount: 3,
					Lines: []diff.Line{
						{Kind: diff.LineContext, HeadLine: 3, Text: "func Run() error {"},
						{Kind: diff.LineAdded, HeadLine: 4, Text: "\treturn nil"},
						{Kind: diff.LineContext, HeadLine: 5, Text: "}"},
					},
				}},
			},
			{
				Path: "pkg/old.go", Status: diff.StatusDeleted, Deleted: 5,
			},
		}},
	}

	findings := []finding.Finding{
		{
			ID: "f-ok", Kind: finding.KindBug, Severity: finding.SeverityHigh,
			Path: "pkg/app.go", StartLine: 4, EndLine: 4, Title: "valid refs",
			Evidence: []finding.Ref{
				{Path: "pkg/app.go", StartLine: 3, EndLine: 5, Note: "in diff"},
				{Path: "pkg/helper.go", StartLine: 1, EndLine: 5, Note: "existing repo file"},
			},
		},
		{
			ID: "f-bad", Kind: finding.KindBug, Severity: finding.SeverityMedium,
			Path: "pkg/app.go", StartLine: 4, EndLine: 4, Title: "mixed invalid refs",
			Evidence: []finding.Ref{
				{Path: "../outside.go", StartLine: 1, EndLine: 1, Note: "traversal"},
				{Path: ".env", StartLine: 1, EndLine: 1, Note: "denied"},
				{Path: "pkg/app.go", StartLine: 5, EndLine: 3, Note: "inverted"},
				{Path: "pkg/old.go", StartLine: 1, EndLine: 2, Note: "deleted"},
				{Path: "pkg/missing.go", StartLine: 1, EndLine: 2, Note: "missing"},
				{Path: "assets/logo.bin", StartLine: 1, EndLine: 1, Note: "binary"},
				{Path: "pkg/app.go", StartLine: 4, EndLine: 99, Note: "out of range"},
			},
		},
	}

	report := VerifyFindingsEvidence(context.Background(), findings, input)
	if report.TotalFindings != 2 || report.FindingsWithIssues != 1 {
		t.Fatalf("unexpected finding totals: %+v", report)
	}
	if report.TotalRefs != 9 || report.VerifiedRefs != 2 || report.UnverifiedRefs != 7 {
		t.Fatalf("unexpected ref totals: %+v", report)
	}

	okCheck := report.Findings[0]
	if !okCheck.AllVerified || okCheck.VerifiedRefs != 2 || okCheck.UnverifiedRefs != 0 {
		t.Fatalf("expected f-ok all verified: %+v", okCheck)
	}
	if !okCheck.Refs[0].InDiff || !okCheck.Refs[0].InDiffHunk || okCheck.Refs[0].MaxLine != 5 {
		t.Fatalf("expected in-diff hunk metadata on ref 0: %+v", okCheck.Refs[0])
	}
	if okCheck.Refs[1].InDiff || okCheck.Refs[1].MaxLine != 5 {
		t.Fatalf("expected out-of-diff existing file verified: %+v", okCheck.Refs[1])
	}

	badCheck := report.Findings[1]
	wantReasons := []EvidenceIssueReason{
		EvidenceInvalidPath,
		EvidenceDeniedPath,
		EvidenceInvalidRange,
		EvidenceFileDeleted,
		EvidenceFileMissing,
		EvidenceBinaryFile,
		EvidenceLineOutOfRange,
	}
	if len(badCheck.Refs) != len(wantReasons) {
		t.Fatalf("got %d refs, want %d", len(badCheck.Refs), len(wantReasons))
	}
	for i, want := range wantReasons {
		got := badCheck.Refs[i]
		if got.Verified || got.Reason != want {
			t.Errorf("ref[%d] (%s): got verified=%v reason=%q, want false / %q", i, got.Ref.Path, got.Verified, got.Reason, want)
		}
	}
	if badCheck.Refs[6].MaxLine != 5 {
		t.Errorf("expected out-of-range ref to record MaxLine=5, got %d", badCheck.Refs[6].MaxLine)
	}

	summary := FormatUnverifiedEvidenceSummary(&report)
	for _, want := range []string{"f-bad", "line_out_of_range", "file has 5 lines", "file_deleted", "denied_path"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q:\n%s", want, summary)
		}
	}
}

func TestVerifyFindingsEvidenceDiffOnlyFallback(t *testing.T) {
	input := &source.ReviewInput{
		Mode: source.ModeRange,
		Diff: &diff.Set{Files: []*diff.File{
			{
				Path: "a.go", Status: diff.StatusModified, Added: 2,
				Hunks: []*diff.Hunk{{
					HeadStart: 10, HeadCount: 3,
					Lines: []diff.Line{
						{Kind: diff.LineContext, HeadLine: 10, Text: "line10"},
						{Kind: diff.LineAdded, HeadLine: 11, Text: "line11"},
						{Kind: diff.LineAdded, HeadLine: 12, Text: "line12"},
					},
				}},
			},
		}},
	}
	findings := []finding.Finding{{
		ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityHigh,
		Path: "a.go", StartLine: 11, EndLine: 12, Title: "bug",
		Evidence: []finding.Ref{
			{Path: "a.go", StartLine: 11, EndLine: 12, Note: "ok"},
			{Path: "a.go", StartLine: 11, EndLine: 50, Note: "too high"},
			{Path: "b.go", StartLine: 1, EndLine: 2, Note: "not in diff"},
		},
	}}

	report := VerifyFindingsEvidence(context.Background(), findings, input)
	if report.VerifiedRefs != 1 || report.UnverifiedRefs != 2 {
		t.Fatalf("unexpected diff-only fallback result: %+v", report)
	}
	if report.Findings[0].Refs[1].Reason != EvidenceLineOutOfRange || report.Findings[0].Refs[2].Reason != EvidenceFileMissing {
		t.Fatalf("unexpected fallback reasons: %+v", report.Findings[0].Refs)
	}
}

func TestRunPopulatesEvidenceCheckNonDestructively(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		calls++
		return terminalEvents("", `{
			"assessment": {"verdict": "changes-requested", "summary": "issue found", "direction": ""},
			"findings": [{
				"kind": "bug", "severity": "medium", "path": "x.go", "start_line": 1, "end_line": 1,
				"title": "fabricated evidence ref", "scenario": "scenario",
				"evidence": [{"path": "x.go", "start_line": 1, "end_line": 99, "note": "bad line"}]
			}]
		}`)
	}}

	res, err := Run(t.Context(), Options{
		Input:  input,
		Plan:   "groups",
		Client: stream,
		Model:  "fake",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 LLM call (zero LLM cost for evidence verification), got %d", calls)
	}
	if len(res.Findings) != 1 {
		t.Fatalf("evidence check must be non-destructive by default, got %d findings", len(res.Findings))
	}
	if res.EvidenceCheck == nil || res.EvidenceCheck.UnverifiedRefs != 1 || res.EvidenceCheck.FindingsWithIssues != 1 {
		t.Fatalf("expected EvidenceCheck to record 1 unverified ref, got %+v", res.EvidenceCheck)
	}
	if res.EvidenceCheck.Findings[0].Refs[0].Reason != EvidenceLineOutOfRange {
		t.Fatalf("expected EvidenceLineOutOfRange, got %+v", res.EvidenceCheck.Findings[0].Refs[0])
	}
}
