package review

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/source"
)

func TestFilterUsesVisibleDiffOnce(t *testing.T) {
	visible := diff.NewAddedFile("visible.go", []byte("visibleLine()\n"))
	folded := diff.NewAddedFile("folded.go", []byte(strings.Repeat("foldedLine()\n", 300)))
	input := &source.ReviewInput{Mode: source.ModeRange, Diff: &diff.Set{Files: []*diff.File{visible, folded}}}
	findings := []finding.Finding{
		{ID: "one", Kind: finding.KindBug, Path: visible.Path, StartLine: 1, EndLine: 1},
		{ID: "two", Kind: finding.KindBug, Path: folded.Path, StartLine: 2, EndLine: 2},
		{ID: "three", Kind: finding.KindBug, Path: "omitted.go", StartLine: 1, EndLine: 1},
	}
	common := BuildCommonWithBudget(input, "en", 4096)
	if common.FullDiff || !common.FoldedFiles[folded.Path] || !strings.Contains(common.Change, "visibleLine()") {
		t.Fatal("fixture must show only the small file in the shared diff")
	}
	task, cov := buildConservativeFilterTaskWithCoverage(findings, nil, input, common, "en")
	if strings.Contains(task, "visibleLine()") || !cov.hasFullDiffFor(findings[0]) || cov.hasFullDiffFor(findings[1]) || cov.hasFullDiffFor(findings[2]) {
		t.Fatalf("incorrect partial coverage: %+v", cov)
	}
	// Enough room for the folded file only. Repeating the visible file
	// would leave insufficient space for the full subject diff.
	common.DiffBudget = len(numberedDiffFile(folded))
	task, cov = buildConservativeFilterTaskWithCoverage(findings, nil, input, common, "en")
	if strings.Contains(task, "visibleLine()") || strings.Count(task, "foldedLine()") != 300 ||
		!cov.hasFullDiffFor(findings[0]) || !cov.hasFullDiffFor(findings[1]) || cov.hasFullDiffFor(findings[2]) {
		t.Fatalf("incorrect full coverage: %+v", cov)
	}
}

func TestFilterBudgetIncludesTruncationMarkers(t *testing.T) {
	f := &diff.File{Path: "many.go", Status: diff.StatusModified}
	for i := 1; i <= 4; i++ {
		f.Hunks = append(f.Hunks, &diff.Hunk{HeadStart: i, HeadCount: 1,
			Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: i, Text: strings.Repeat("x", 40)}}})
	}
	input := &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{f}}}
	findings := []finding.Finding{{ID: "one", Kind: finding.KindBug, Path: f.Path, StartLine: 4, EndLine: 4}}
	full := numberedDiffFile(f)
	for budget := 1; budget <= len(full)+1; budget++ {
		text, cov := renderCandidateSubjectDiff(findings, input, nil, budget)
		if len(text) > budget || cov.hasFullDiffFor(findings[0]) != (budget >= len(full)) {
			t.Fatalf("budget=%d, got %d bytes and coverage %+v", budget, len(text), cov)
		}
		if text != "" && !strings.Contains(text, "@@ head 4-4 @@") {
			t.Fatalf("lost the candidate hunk under budget %d", budget)
		}
	}
}

func BenchmarkFilterLargeDiff(b *testing.B) {
	f := &diff.File{Path: "many.go", Status: diff.StatusModified}
	for i := 0; i < 800; i++ {
		line := i*10 + 1
		f.Hunks = append(f.Hunks, &diff.Hunk{HeadStart: line, HeadCount: 1,
			Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: line, Text: strings.Repeat("x", 160)}}})
	}
	target := map[int]bool{7991: true}
	b.ReportAllocs()
	for b.Loop() {
		text, truncated := trimDiffFileToBudget(f, target, 28_000)
		if !truncated || !strings.Contains(text, "@@ head 7991-7991 @@") {
			b.Fatal("missing target hunk")
		}
	}
}

func BenchmarkBudgetedDiff(b *testing.B) {
	line := "const Identifier = 123456789 // repeated source line for a large change\n"
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"compact", 80},
		{"visible", 1700},
		{"folded", 40000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			files := []*diff.File{
				diff.NewAddedFile("pkg/code.go", []byte("func Run() {}\n")),
				diff.NewAddedFile("testdata/fixture.go", []byte(strings.Repeat(line, tc.n))),
			}
			wantBytes := len(numberedDiffFiles(files))
			b.ReportAllocs()
			for b.Loop() {
				s, total, folded := renderBudgetedDiff(files, 150000)
				if total != wantBytes || !strings.Contains(s, "func Run()") || folded[files[1].Path] != (wantBytes > 150000) {
					b.Fatal("unexpected diff content, size or folding")
				}
			}
		})
	}
}

func numberedDiffFile(f *diff.File) string {
	var b strings.Builder
	diff.AppendNumberedFile(&b, f, nil)
	return b.String()
}

func numberedDiffFiles(files []*diff.File) string {
	var b strings.Builder
	for i, f := range files {
		if i != 0 {
			b.WriteByte('\n')
		}
		diff.AppendNumberedFile(&b, f, nil)
	}
	return b.String()
}
