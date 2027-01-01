package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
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
			ID: "f-ok", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "pkg/app.go", StartLine: 4, EndLine: 4, Title: "valid refs",
			Evidence: []finding.Ref{
				{Path: "pkg/app.go", StartLine: 3, EndLine: 5, Note: "in diff"},
				{Path: "pkg/helper.go", StartLine: 1, EndLine: 5, Note: "existing repo file"},
			},
		},
		{
			ID: "f-bad", Kind: finding.KindBug, Severity: finding.SeverityWarning,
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
		ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError,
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
		last := req.Messages[len(req.Messages)-1]
		text := ""
		for _, p := range last.Parts {
			text += p.Text
		}
		switch {
		case strings.Contains(text, "plan the review"):
			return terminalEvents("", `{
				"assessment": {"verdict": "changes-requested", "summary": "issue found", "direction": ""},
				"directions": [{"name": "verify", "focus": "x.go", "questions": ["check x.go"]}]
			}`)
		case strings.Contains(text, "review direction"):
			return terminalEvents("", `{
				"findings": [{
					"kind": "bug", "severity": "warning", "path": "x.go", "start_line": 1, "end_line": 1,
					"title": "fabricated evidence ref", "scenario": "scenario",
					"evidence": [{"path": "x.go", "start_line": 1, "end_line": 99, "note": "bad line"}]
				}]
			}`)
		default:
			return terminalEvents("", "survey summary")
		}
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
	if calls != 3 {
		t.Fatalf("expected 3 LLM calls (survey+planner+direction; zero LLM cost for evidence verification), got %d", calls)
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

type stubFileStatsTool struct {
	fn func(ctx context.Context, path string) (string, error)
}

func (s stubFileStatsTool) Name() string        { return "file_stats" }
func (s stubFileStatsTool) Description() string { return "stub file_stats" }
func (s stubFileStatsTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`)
}
func (s stubFileStatsTool) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(raw, &a)
	return s.fn(ctx, a.Path)
}

func TestVerifyFindingsEvidenceEdgeCases(t *testing.T) {
	input := &source.ReviewInput{
		Mode:    source.ModeRange,
		RepoDir: t.TempDir(),
		Diff: &diff.Set{Files: []*diff.File{
			{Path: "[id]/page.tsx", Status: diff.StatusModified, Added: 1},
			{Path: "dir: v2/file.go", Status: diff.StatusModified, Added: 1},
			{Path: "vendor/dep.go", Status: diff.StatusModified, Added: 1},
			{Path: "transient.go", Status: diff.StatusModified, Added: 1},
		}},
	}
	transientCalls := 0
	tool := stubFileStatsTool{fn: func(ctx context.Context, path string) (string, error) {
		switch path {
		case "[id]/page.tsx":
			return "[id]/page.tsx: 15 lines, 200 characters, 200 bytes, longest line 30 chars\n", nil
		case "dir: v2/file.go":
			return "dir: v2/file.go: 25 lines, 400 characters, 400 bytes, longest line 40 chars\n", nil
		case "vendor/dep.go":
			return "vendor/dep.go: 50 lines, 500 characters, 500 bytes, longest line 40 chars\n[dependency fallback: read from base]\n", nil
		case "transient.go":
			transientCalls++
			return "", errors.New("io timeout while reading snapshot")
		default:
			return "", os.ErrNotExist
		}
	}}

	findings := []finding.Finding{
		{
			ID: "f-special", Kind: finding.KindBug, Severity: finding.SeverityWarning,
			Path: "[id]/page.tsx", StartLine: 5, EndLine: 5, Title: "special paths",
			Evidence: []finding.Ref{
				{Path: "[id]/page.tsx", StartLine: 1, EndLine: 15, Note: "bracket path"},
				{Path: "dir: v2/file.go", StartLine: 1, EndLine: 25, Note: "colon space path"},
				{Path: "vendor/dep.go", StartLine: 1, EndLine: 10, Note: "dependency fallback is not head"},
				{Path: "transient.go", StartLine: 1, EndLine: 5, Note: "transient error 1"},
				{Path: "transient.go", StartLine: 1, EndLine: 5, Note: "transient error 2"},
			},
		},
	}

	report := VerifyFindingsEvidence(context.Background(), findings, input, agent.Tool(tool))
	refs := report.Findings[0].Refs
	if !refs[0].Verified || refs[0].MaxLine != 15 {
		t.Fatalf("bracket path should verify: %+v", refs[0])
	}
	if !refs[1].Verified || refs[1].MaxLine != 25 {
		t.Fatalf("colon-space path should verify: %+v", refs[1])
	}
	if refs[2].Verified || refs[2].Reason != EvidenceFileMissing {
		t.Fatalf("dependency fallback must not count as head existence: %+v", refs[2])
	}
	if refs[3].Verified || refs[3].Reason != EvidenceCheckError {
		t.Fatalf("transient tool error must report EvidenceCheckError, got %+v", refs[3])
	}
	if transientCalls != 2 {
		t.Fatalf("transient tool errors must not be cached as file_missing, got %d calls", transientCalls)
	}

	// Verify diff-only fallback wording distinguishes visible diff bound from full file lines.
	diffOnlyReport := VerifyFindingsEvidence(context.Background(), []finding.Finding{{
		ID: "f-diff", Kind: finding.KindBug, Severity: finding.SeverityWarning,
		Path: "a.go", StartLine: 1, EndLine: 1, Title: "diff bound",
		Evidence: []finding.Ref{{Path: "a.go", StartLine: 1, EndLine: 99, Note: "high"}},
	}}, &source.ReviewInput{
		Mode: source.ModeRange,
		Diff: &diff.Set{Files: []*diff.File{{
			Path: "a.go", Status: diff.StatusModified, Added: 1,
			Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 5, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 5, Text: "x"}}}},
		}}},
	})
	summary := FormatUnverifiedEvidenceSummary(&diffOnlyReport)
	if !strings.Contains(summary, "(max visible diff line is 5)") || strings.Contains(summary, "(file has 5 lines)") {
		t.Fatalf("diff-only summary misreported hunk bound as file line count:\n%s", summary)
	}
}

type failingLayerFSCaller struct{}

func (failingLayerFSCaller) Call(context.Context, []byte, any, ...string) error {
	return errors.New("layerfs backend outage")
}

func TestVerifyFindingsEvidenceR2Hardening(t *testing.T) {
	// 1. Strict LayerFS error during evidence check must NOT fail shared input.FS,
	// even when a shared toolset built from input.FS is passed in.
	sharedSnap := &layerfs.Snapshot{
		Client:  failingLayerFSCaller{},
		Project: "margo/test",
		Base:    "c_base",
		Head:    "c_head",
		Backend: "layerfs-strict",
	}
	sharedFS := tools.NewLayerFSBackend(sharedSnap, nil, "", nil)
	snapInput := &source.ReviewInput{
		Mode: source.ModePR,
		FS:   sharedFS,
		Diff: &diff.Set{Files: []*diff.File{{Path: "a.go", Status: diff.StatusModified, Added: 1}}},
	}
	sharedTools := tools.All(tools.Env{FS: sharedFS}.WithReadCache())
	rep := VerifyFindingsEvidence(context.Background(), []finding.Finding{{
		ID: "f1", Path: "a.go", StartLine: 1, EndLine: 1,
		Evidence: []finding.Ref{{Path: "a.go", StartLine: 1, EndLine: 1, Note: "n"}},
	}}, snapInput, sharedTools...)
	if sharedSnap.Err() != nil {
		t.Fatalf("evidence verification poisoned shared StrictController.Err(): %v", sharedSnap.Err())
	}
	if rep.Findings[0].Refs[0].Reason != EvidenceCheckError {
		t.Fatalf("expected EvidenceCheckError on strict backend failure, got %+v", rep.Findings[0].Refs[0])
	}

	// 2. Anchored file_stats regex does not match filename substring; broad "not found" error is CheckError, not missing.
	if meta, ok := parseFileStatsOutputForPath("a: 99 lines, 1 characters, 1 bytes/real.go: 3 lines, 10 characters, 10 bytes, longest line 5 chars\n", "a: 99 lines, 1 characters, 1 bytes/real.go"); !ok || meta.lines != 3 {
		t.Fatalf("anchored parser matched filename substring instead of real line count: ok=%v meta=%+v", ok, meta)
	}
	if isFileNotFoundToolError(errors.New("endpoint not found in cache")) || isFileNotFoundToolError(context.Canceled) {
		t.Fatal("broad 'not found' or context.Canceled must not be classified as file_missing")
	}
	if !isFileNotFoundToolError(os.ErrNotExist) {
		t.Fatal("os.ErrNotExist must be classified as file_missing")
	}
	if !isFileNotFoundToolError(&layerfs.Error{Code: "NotFound", Message: "missing"}) {
		t.Fatal("layerfs NotFound must be classified as file_missing")
	}
	if isFileNotFoundToolError(&layerfs.Error{Code: "Unavailable", Message: "daemon down"}) {
		t.Fatal("layerfs Unavailable must not be classified as file_missing")
	}

	// 3. Repo-internal absolute paths normalize cleanly while outside-repo absolute paths remain invalid.
	repo := t.TempDir()
	absInside := filepath.Join(repo, "pkg", "ok.go")
	if err := os.MkdirAll(filepath.Dir(absInside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absInside, []byte("package pkg\nvar x = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	absOutside := filepath.Join(t.TempDir(), "escape.go")
	absRep := VerifyFindingsEvidence(context.Background(), []finding.Finding{{
		ID: "f-abs", Path: "pkg/ok.go", StartLine: 1, EndLine: 2,
		Evidence: []finding.Ref{
			{Path: absInside, StartLine: 1, EndLine: 2, Note: "inside"},
			{Path: absOutside, StartLine: 1, EndLine: 1, Note: "outside"},
		},
	}}, &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: repo, MainDir: repo, Diff: &diff.Set{}})
	if !absRep.Findings[0].Refs[0].Verified || absRep.Findings[0].Refs[0].NormalizedPath != "pkg/ok.go" {
		t.Fatalf("repo-internal absolute path should verify: %+v", absRep.Findings[0].Refs[0])
	}
	if absRep.Findings[0].Refs[1].Verified || absRep.Findings[0].Refs[1].Reason != EvidenceInvalidPath {
		t.Fatalf("outside-repo absolute path must remain invalid_path: %+v", absRep.Findings[0].Refs[1])
	}

	// 4. Diff-only fallback verifies only intervals covered by HeadCount>0 hunks (not gaps or HeadCount==0 deletions).
	diffOnly := &source.ReviewInput{
		Mode: source.ModeRange,
		Diff: &diff.Set{Files: []*diff.File{
			{
				Path: "gapped.go", Status: diff.StatusModified, Added: 2,
				Hunks: []*diff.Hunk{
					{HeadStart: 10, HeadCount: 0, BaseStart: 10, BaseCount: 3}, // deletion-only hunk must not extend maxHead
					{HeadStart: 20, HeadCount: 3, Lines: []diff.Line{
						{Kind: diff.LineContext, HeadLine: 20, Text: "a"},
						{Kind: diff.LineAdded, HeadLine: 21, Text: "b"},
						{Kind: diff.LineContext, HeadLine: 22, Text: "c"},
					}},
				},
			},
		}},
	}
	gapRep := VerifyFindingsEvidence(context.Background(), []finding.Finding{{
		ID: "f-gap", Path: "gapped.go", StartLine: 20, EndLine: 22,
		Evidence: []finding.Ref{
			{Path: "gapped.go", StartLine: 20, EndLine: 22, Note: "covered"},
			{Path: "gapped.go", StartLine: 5, EndLine: 6, Note: "outside hunk gap"},
			{Path: "gapped.go", StartLine: 10, EndLine: 10, Note: "headcount 0 deletion"},
		},
	}}, diffOnly)
	if !gapRep.Findings[0].Refs[0].Verified {
		t.Fatalf("covered hunk interval should verify: %+v", gapRep.Findings[0].Refs[0])
	}
	if gapRep.Findings[0].Refs[1].Verified || gapRep.Findings[0].Refs[2].Verified {
		t.Fatalf("lines outside HeadCount>0 hunks must not verify in diff-only mode: %+v", gapRep.Findings[0].Refs)
	}
}

type staticTextLayerFSCaller struct {
	content string
}

func (s staticTextLayerFSCaller) Call(_ context.Context, _ []byte, out any, _ ...string) error {
	raw, _ := json.Marshal(map[string]any{
		"text":   s.content,
		"binary": false,
		"size":   len(s.content),
		"commit": "c_head",
	})
	return json.Unmarshal(raw, out)
}

func TestVerifyFindingsEvidenceGitTreeAndFrozenWorktreeDoNotProbeLiveDiskBinary(t *testing.T) {
	t.Run("git-tree reads committed head and ignores binary bytes on live disk RepoDir", func(t *testing.T) {
		dir := t.TempDir()
		git := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		git("init")
		if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pkg", "doc.txt"), []byte("line1\nline2\nline3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pkg", "real.bin"), []byte("PNG\x00\x01\x02"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "pkg/doc.txt", "pkg/real.bin")
		git("-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-m", "head")
		headSHA := git("rev-parse", "HEAD")

		// Mutate live disk: turn text file into binary and binary file into text.
		if err := os.WriteFile(filepath.Join(dir, "pkg", "doc.txt"), []byte("PNG\x00\x01\x02live-binary"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pkg", "real.bin"), []byte("plain text on live disk\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		input := &source.ReviewInput{
			Mode:    source.ModeRange,
			RepoDir: dir,
			MainDir: dir,
			Base:    headSHA,
			Head:    headSHA,
			FS:      tools.NewGitTreeBackend(dir, headSHA, headSHA, nil),
			Diff: &diff.Set{Files: []*diff.File{
				{Path: "pkg/doc.txt", Status: diff.StatusModified, Added: 3},
				{Path: "pkg/real.bin", Status: diff.StatusModified, Added: 1},
			}},
		}
		rep := VerifyFindingsEvidence(context.Background(), []finding.Finding{{
			ID: "f-gt", Path: "pkg/doc.txt", StartLine: 1, EndLine: 3,
			Evidence: []finding.Ref{
				{Path: "pkg/doc.txt", StartLine: 1, EndLine: 3, Note: "text in git tree"},
				{Path: "pkg/doc.txt", StartLine: 1, EndLine: 10, Note: "past committed line count"},
				{Path: "pkg/real.bin", StartLine: 1, EndLine: 1, Note: "binary in git tree"},
			},
		}}, input)
		refs := rep.Findings[0].Refs
		if !refs[0].Verified || refs[0].MaxLine != 3 {
			t.Fatalf("expected git-tree text file to verify despite binary live disk, got %+v", refs[0])
		}
		if refs[1].Verified || refs[1].Reason != EvidenceLineOutOfRange || refs[1].MaxLine != 3 {
			t.Fatalf("expected git-tree line bound 3, got %+v", refs[1])
		}
		if refs[2].Verified || refs[2].Reason != EvidenceBinaryFile {
			t.Fatalf("expected git-tree binary file to fail as EvidenceBinaryFile, got %+v", refs[2])
		}
	})

	t.Run("frozen layerfs ModeWorktree ignores binary bytes on live disk RepoDir", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("PNG\x00\x01\x02live-binary"), 0o600); err != nil {
			t.Fatal(err)
		}
		snap := &layerfs.Snapshot{
			Client:  staticTextLayerFSCaller{content: "package app\n\nfunc Run() {}\n"},
			Project: "margo/repo_1",
			Head:    "wt_1",
			GitDir:  dir,
			Backend: "layerfs-strict",
		}
		input := &source.ReviewInput{
			Mode:    source.ModeWorktree,
			RepoDir: dir,
			MainDir: dir,
			FS:      tools.NewLayerFSBackend(snap, nil, dir, nil),
			Diff:    &diff.Set{Files: []*diff.File{{Path: "app.go", Status: diff.StatusModified, Added: 3}}},
		}
		rep := VerifyFindingsEvidence(context.Background(), []finding.Finding{{
			ID: "f-wt", Path: "app.go", StartLine: 1, EndLine: 3,
			Evidence: []finding.Ref{
				{Path: "app.go", StartLine: 1, EndLine: 3, Note: "text in frozen layerfs"},
			},
		}}, input)
		if !rep.Findings[0].Refs[0].Verified || rep.Findings[0].Refs[0].MaxLine != 3 {
			t.Fatalf("expected frozen layerfs worktree file to verify despite binary live disk, got %+v", rep.Findings[0].Refs[0])
		}
	})
}

func TestVerifyFindingsEvidenceWorktreeLayerFSFallbackDetectsBinary(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "logo.bin"), []byte("PNG\x00\x01\x02binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "app.go"), []byte("package pkg\nfunc Run() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("non-strict worktree layerfs fallback to local disk detects binary files", func(t *testing.T) {
		snap := &layerfs.Snapshot{
			Client:  failingLayerFSCaller{},
			Project: "margo/repo_1",
			Head:    "wt_1",
			GitDir:  dir,
			Backend: "layerfs",
		}
		fallback := tools.NewLocalBackend(dir, dir, "", true, nil)
		input := &source.ReviewInput{
			Mode:    source.ModeWorktree,
			RepoDir: dir,
			MainDir: dir,
			FS:      tools.NewLayerFSBackend(snap, fallback, dir, nil),
			Diff: &diff.Set{Files: []*diff.File{
				{Path: "pkg/app.go", Status: diff.StatusModified, Added: 2},
			}},
		}
		rep := VerifyFindingsEvidence(context.Background(), []finding.Finding{{
			ID: "f-fb", Path: "pkg/app.go", StartLine: 1, EndLine: 2,
			Evidence: []finding.Ref{
				{Path: "assets/logo.bin", StartLine: 1, EndLine: 1, Note: "binary on fallback disk"},
				{Path: "pkg/app.go", StartLine: 1, EndLine: 2, Note: "text on fallback disk"},
			},
		}}, input)
		refs := rep.Findings[0].Refs
		if refs[0].Verified || refs[0].Reason != EvidenceBinaryFile {
			t.Fatalf("expected fallback binary file to fail with EvidenceBinaryFile, got %+v", refs[0])
		}
		if !refs[1].Verified || refs[1].MaxLine != 2 {
			t.Fatalf("expected fallback text file to verify with MaxLine=2, got %+v", refs[1])
		}
	})

	t.Run("non-strict worktree layerfs serving frozen text still ignores binary live disk", func(t *testing.T) {
		snap := &layerfs.Snapshot{
			Client:  staticTextLayerFSCaller{content: "line1\nline2\n"},
			Project: "margo/repo_1",
			Head:    "wt_1",
			GitDir:  dir,
			Backend: "layerfs",
		}
		fallback := tools.NewLocalBackend(dir, dir, "", true, nil)
		input := &source.ReviewInput{
			Mode:    source.ModeWorktree,
			RepoDir: dir,
			MainDir: dir,
			FS:      tools.NewLayerFSBackend(snap, fallback, dir, nil),
			Diff:    &diff.Set{},
		}
		rep := VerifyFindingsEvidence(context.Background(), []finding.Finding{{
			ID: "f-frozen", Path: "assets/logo.bin", StartLine: 1, EndLine: 2,
			Evidence: []finding.Ref{
				{Path: "assets/logo.bin", StartLine: 1, EndLine: 2, Note: "frozen text in layerfs"},
			},
		}}, input)
		if !rep.Findings[0].Refs[0].Verified || rep.Findings[0].Refs[0].MaxLine != 2 {
			t.Fatalf("expected frozen layerfs text to verify without probing live disk binary, got %+v", rep.Findings[0].Refs[0])
		}
	})
}

func makeEvidenceDirLink(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J %s -> %s: %v: %s", link, target, err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink(%q, %q): %v", target, link, err)
	}
}

func TestNormalizeEvidencePathForInputCanonicalizesLinksAndPreservesCase(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	pkgDir := filepath.Join(repo, "Pkg", "SubDir")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(pkgDir, "App.go")
	if err := os.WriteFile(existing, []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	linkedRepo := filepath.Join(t.TempDir(), "repo-link")
	makeEvidenceDirLink(t, repo, linkedRepo)

	escapeLink := filepath.Join(repo, "escape")
	makeEvidenceDirLink(t, outside, escapeLink)

	input := &source.ReviewInput{RepoDir: repo}

	// Existing file through linked repo root preserves original relative casing.
	if got := normalizeEvidencePathForInput(filepath.Join(linkedRepo, "Pkg", "SubDir", "App.go"), input); got != "Pkg/SubDir/App.go" {
		t.Fatalf("existing via link = %q, want %q", got, "Pkg/SubDir/App.go")
	}

	// Nonexistent / deleted file through linked repo root still resolves and preserves casing.
	if got := normalizeEvidencePathForInput(filepath.Join(linkedRepo, "Pkg", "SubDir", "DeletedFile.Go"), input); got != "Pkg/SubDir/DeletedFile.Go" {
		t.Fatalf("deleted via link = %q, want %q", got, "Pkg/SubDir/DeletedFile.Go")
	}

	// Linked RepoDir with real target path.
	linkedInput := &source.ReviewInput{RepoDir: linkedRepo}
	if got := normalizeEvidencePathForInput(filepath.Join(repo, "Pkg", "SubDir", "DeletedFile.Go"), linkedInput); got != "Pkg/SubDir/DeletedFile.Go" {
		t.Fatalf("deleted with linked RepoDir = %q, want %q", got, "Pkg/SubDir/DeletedFile.Go")
	}

	// Repo root itself and escaping links must be rejected.
	if got := normalizeEvidencePathForInput(linkedRepo, input); got != "" {
		t.Fatalf("repo root via link = %q, want empty", got)
	}
	if got := normalizeEvidencePathForInput(filepath.Join(escapeLink, "secret.go"), input); got != "" {
		t.Fatalf("escaping link = %q, want empty", got)
	}
}
