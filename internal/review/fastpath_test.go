package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

func TestShouldUseFastPathBroadenedCriteria(t *testing.T) {
	makeFile := func(path string, added, deleted int) *diff.File {
		return &diff.File{Path: path, Status: diff.StatusModified, Added: added, Deleted: deleted}
	}
	tests := []struct {
		name      string
		opts      Options
		fullDiff  bool
		diffBytes int
		want      bool
	}{
		{
			name:      "small code diff up to 3 files and 150 lines",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("a.go", 40, 10), makeFile("b.go", 40, 10), makeFile("c.go", 40, 10)}}}},
			fullDiff:  true,
			diffBytes: 12000,
			want:      true,
		},
		{
			name:      "code diff over 150 lines bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("pkg/format/text.go", 100, 51)}}}},
			fullDiff:  true,
			diffBytes: 4000,
			want:      false,
		},
		{
			name: "code diff over 3 files bypasses fast path",
			opts: Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{
				makeFile("a.go", 1, 0), makeFile("b.go", 1, 0), makeFile("c.go", 1, 0), makeFile("d.go", 1, 0),
			}}}},
			fullDiff:  true,
			diffBytes: 400,
			want:      false,
		},
		{
			name:      "diff bytes over 16000 bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("a.go", 10, 0)}}}},
			fullDiff:  true,
			diffBytes: 16001,
			want:      false,
		},
		{
			name:      "folded diff bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("a.go", 10, 0)}}}},
			fullDiff:  false,
			diffBytes: 1000,
			want:      false,
		},
		{
			name:      "small incremental rework enters fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Since: "abc1234", Diff: &diff.Set{Files: []*diff.File{makeFile("x.go", 20, 5)}}}},
			fullDiff:  true,
			diffBytes: 1500,
			want:      true,
		},
		{
			name: "small incremental rework with prior findings enters fast path",
			opts: Options{Plan: "survey", Input: &source.ReviewInput{
				Since: "abc1234",
				Diff:  &diff.Set{Files: []*diff.File{makeFile("x.go", 10, 5)}},
				Prior: []source.PriorFinding{{Finding: finding.Finding{ID: "p1"}}},
			}},
			fullDiff:  true,
			diffBytes: 800,
			want:      true,
		},
		{
			name:      "legacy plan groups alias enters fast path when small",
			opts:      Options{Plan: "groups", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("x.go", 5, 2)}}}},
			fullDiff:  true,
			diffBytes: 300,
			want:      true,
		},
		{
			name:      "approvals path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("app/approvals.js", 5, 2)}}}},
			fullDiff:  true,
			diffBytes: 200,
			want:      false,
		},
		{
			name:      "camelCase auth path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("web/authMiddleware.ts", 4, 2)}}}},
			fullDiff:  true,
			diffBytes: 200,
			want:      false,
		},
		{
			name:      "github workflow path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile(".github/workflows/ci.yml", 3, 1)}}}},
			fullDiff:  true,
			diffBytes: 150,
			want:      false,
		},
		{
			name:      "non-risk words author and statement still allow fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("pkg/author.go", 4, 1), makeFile("pkg/statement.go", 3, 1)}}}},
			fullDiff:  true,
			diffBytes: 300,
			want:      true,
		},
		{
			name: "pure docs up to 5 files and 250 lines allow fast path",
			opts: Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{
				makeFile("README.md", 50, 10), makeFile("docs/a.md", 40, 10), makeFile("docs/b.md", 40, 10), makeFile("docs/c.md", 40, 10), makeFile("config.json", 30, 10),
			}}}},
			fullDiff:  true,
			diffBytes: 18000,
			want:      true,
		},
		{
			name:      "pure docs over 250 lines bypass fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("README.md", 200, 51)}}}},
			fullDiff:  true,
			diffBytes: 8000,
			want:      false,
		},
		{
			name:      "high-risk yaml bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("deploy/security_policy.yaml", 5, 2)}}}},
			fullDiff:  true,
			diffBytes: 200,
			want:      false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			common := CommonPrompts{FullDiff: tc.fullDiff, DiffBytes: tc.diffBytes}
			if got := shouldUseFastPath(tc.opts, common); got != tc.want {
				t.Fatalf("shouldUseFastPath() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSmallIncrementalReworkUsesFastPathWithRecheck(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &diff.File{
		Path:   "x.go",
		Status: diff.StatusModified,
		Added:  3,
		Hunks: []*diff.Hunk{{
			HeadStart: 1,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}},
		}},
	}
	input := &source.ReviewInput{
		Mode:    source.ModePR,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Head:    "head",
		Since:   "prevhead",
		Diff:    &diff.Set{Files: []*diff.File{file}},
		Prior:   []source.PriorFinding{{Finding: findingForTest("p1")}},
	}
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		last := req.Messages[len(req.Messages)-1].Parts
		text := last[len(last)-1].Text
		if strings.Contains(text, "rechecker") {
			return terminalEvents("", `{"rechecks":[{"id":"p1","status":"resolved","note":"fixed"}]}`)
		}
		return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"small fix ok","direction":""},"findings":[]}`)
	}}
	res, err := Run(context.Background(), Options{Input: input, Client: stream, Model: "fake", Plan: "survey", Language: "en"})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Manifest == nil || res.Manifest.Mode != "fast_path" {
		t.Fatalf("manifest mode = %+v, want fast_path", res.Manifest)
	}
	if len(res.Rechecks) != 1 || res.Rechecks[0].Status != finding.RecheckResolved {
		t.Fatalf("expected recheck resolved alongside fast_path, got %+v", res.Rechecks)
	}
	if res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentApproved {
		t.Fatalf("expected fast_path assessment, got %+v", res.Assessment)
	}
	for _, a := range res.Agents {
		if a.Kind == "survey" || a.Kind == "planner" {
			t.Fatalf("small incremental rework should not run survey/planner: %+v", res.Agents)
		}
	}
}
