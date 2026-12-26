package source

import (
	"fmt"
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func TestSymmetricSizeLimitPreservesExclusionReasons(t *testing.T) {
	for _, tc := range []struct {
		file diff.File
		want diff.ExclusionReason
	}{
		{diff.File{Path: "insert.go", Added: 3000}, ""},
		{diff.File{Path: "remove.go", Deleted: 3000}, ""},
		{diff.File{Path: "replace.go", Added: 1500, Deleted: 1500}, ""},
		{diff.File{Path: "insert.go", Added: 3001}, diff.ExclusionSizeLimit},
		{diff.File{Path: "remove.go", Deleted: 3001}, diff.ExclusionSizeLimit},
		{diff.File{Path: "replace.go", Added: 1500, Deleted: 1501}, diff.ExclusionSizeLimit},
		{diff.File{Path: "generated.go", Generated: true, Deleted: 3001}, diff.ExclusionGenerated},
		{diff.File{Path: "binary", Binary: true, Deleted: 3001}, "binary"},
		{diff.File{Path: "package-lock.json", Deleted: 3001}, "lockfile"},
		{diff.File{Path: "ignored", ExcludedReason: "ignored", Deleted: 3001}, "ignored"},
	} {
		ExcludeDiffSet(&diff.Set{Files: []*diff.File{&tc.file}})
		if tc.file.ExcludedReason != tc.want {
			t.Errorf("%s (+%d -%d): reason %q, want %q", tc.file.Path, tc.file.Added, tc.file.Deleted, tc.file.ExcludedReason, tc.want)
		}
	}
}

func TestBulkRemovalsDoNotConsumeReviewBudget(t *testing.T) {
	set := &diff.Set{}
	for i := range 4 {
		set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("a%d.go", i), Added: 2, Deleted: 4700})
	}
	for i := range 40 {
		set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("z%d.go", i), Added: 500})
	}
	ExcludeDiffSet(set)
	if len(set.Reviewed()) != 40 || len(set.Excluded()) != 4 {
		t.Fatalf("reviewed %d files, excluded %d", len(set.Reviewed()), len(set.Excluded()))
	}
	for _, f := range set.Excluded() {
		if f.Deleted != 4700 || f.ExcludedReason != diff.ExclusionSizeLimit {
			t.Errorf("unexpected exclusion: %+v", f)
		}
	}
}

func TestForwardingStubsDoNotCrowdOutNewCode(t *testing.T) {
	set := &diff.Set{}
	for i := range 7 {
		set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("legacy%d.go", i), Added: 2, Deleted: 2700})
	}
	logic := &diff.File{Path: "z.go", Added: 2900}
	set.Files = append(set.Files, logic)
	ExcludeDiffSet(set)
	if logic.ExcludedReason != "" || len(set.Excluded()) != 1 {
		t.Fatalf("new code exclusion=%q, excluded files=%d", logic.ExcludedReason, len(set.Excluded()))
	}
}

func TestLineBudgetPrefersCodeWithoutReorderingInput(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		set := &diff.Set{}
		for i := range 6 {
			set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("src/f%d.go", i), Added: 3000})
		}
		set.Files = append(set.Files,
			&diff.File{Path: "a.md", Added: 600},
			&diff.File{Path: "b.JSON", Added: 600},
			&diff.File{Path: "c.go", Status: diff.StatusDeleted, Deleted: 600},
			&diff.File{Path: "docs/data.txt", Added: 500},
			&diff.File{Path: "e.csv", Added: 500},
			&diff.File{Path: "z.go", Added: 1500},
			&diff.File{Path: "zz.go", Status: diff.StatusRenamed},
		)
		if reverse {
			slices.Reverse(set.Files)
		}
		original := slices.Clone(set.Files)
		ExcludeDiffSet(set)
		if !slices.Equal(set.Files, original) {
			t.Fatal("input order changed")
		}
		total := 0
		for _, f := range set.Reviewed() {
			total += f.ChangedLines()
		}
		if total != 20000 {
			t.Fatalf("reviewed %d lines, want 20000", total)
		}
		var excluded []string
		for _, f := range set.Excluded() {
			excluded = append(excluded, f.Path)
			if f.ExcludedReason != diff.ExclusionSizeLimit {
				t.Fatalf("%s: reason %q", f.Path, f.ExcludedReason)
			}
		}
		if !slices.Equal(excluded, []string{"a.md", "b.JSON", "c.go", "e.csv"}) {
			t.Errorf("reverse=%v: excluded %v", reverse, excluded)
		}
	}
}

func TestSmallDeletionInLiveCodeOutranksDocumentation(t *testing.T) {
	set := &diff.Set{}
	for i := range 6 {
		set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("src/f%d.go", i), Added: 3000})
	}
	doc := &diff.File{Path: "a.md", Added: 1}
	code := &diff.File{Path: "z.go", Status: diff.StatusModified, Deleted: 1}
	set.Files = append(set.Files, &diff.File{Path: "core.go", Added: 1999}, doc, code)
	ExcludeDiffSet(set)
	if code.ExcludedReason != "" || doc.ExcludedReason != diff.ExclusionSizeLimit {
		t.Fatalf("single deletion priority: code=%q doc=%q", code.ExcludedReason, doc.ExcludedReason)
	}
}
