package plan

import (
	"fmt"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func file(path string, sizeLines int) *diff.File {
	f := &diff.File{Path: path, Status: diff.StatusModified, Added: sizeLines}
	h := &diff.Hunk{HeadStart: 1, HeadCount: sizeLines}
	for i := 0; i < sizeLines; i++ {
		h.Lines = append(h.Lines, diff.Line{Kind: diff.LineAdded, Text: "x", HeadLine: i + 1})
	}
	f.Added = sizeLines
	f.Hunks = []*diff.Hunk{h}
	return f
}

func TestGroupsPairSourceAndTest(t *testing.T) {
	groups := Groups([]*diff.File{file("pkg/foo.go", 2), file("pkg/foo_test.go", 2), file("pkg/bar.go", 2)}, 10000)
	if len(groups) != 1 {
		t.Fatalf("got %d groups", len(groups))
	}
	paths := groups[0].Paths()
	if len(paths) != 3 {
		t.Fatalf("source/test pair or directory files split: %#v", paths)
	}
}

func TestGroupsSplitLargeFileByHunk(t *testing.T) {
	f := file("big.go", 1)
	f.Hunks = append(f.Hunks, f.Hunks[0], f.Hunks[0])
	groups := Groups([]*diff.File{f}, 80)
	if len(groups) < 2 {
		t.Fatalf("large file was not split: %#v", groups)
	}
	for _, group := range groups {
		if len(group.Items) != 1 || len(group.Items[0].Hunks) == 0 {
			t.Fatalf("split group does not reference hunk indexes: %#v", group)
		}
	}
}

func TestSmallGroupsMergeAcrossDirectories(t *testing.T) {
	groups := Groups([]*diff.File{file("a/x.go", 1), file("z/y.go", 1)}, 40000)
	if len(groups) != 1 {
		t.Fatalf("small groups did not merge: %#v", groups)
	}
}

func manyDirs(n, lines int) []*diff.File {
	var files []*diff.File
	for i := 0; i < n; i++ {
		files = append(files, file(fmt.Sprintf("d%02d/f.go", i), lines))
	}
	return files
}

func TestCappedMergesByRaisingBudget(t *testing.T) {
	files := manyDirs(20, 200)
	budget := len(diff.NumberedFile(files[0], nil)) + 10
	if got := len(Groups(files, budget)); got != 20 {
		t.Fatalf("baseline groups = %d, want 20", got)
	}
	kept, dropped := Capped(files, budget, budget*8, 5)
	if len(dropped) != 0 || len(kept) == 0 || len(kept) > 5 {
		t.Fatalf("kept %d dropped %d, want <=5 kept and none dropped", len(kept), len(dropped))
	}
	seen := 0
	for i, g := range kept {
		if g.Index != i+1 {
			t.Fatalf("group %d has index %d", i, g.Index)
		}
		seen += len(g.Paths())
	}
	if seen != 20 {
		t.Fatalf("kept groups cover %d files, want 20", seen)
	}
}

func TestCappedDropsLargestWhenBudgetCannotGrow(t *testing.T) {
	files := manyDirs(6, 50)
	files = append(files, file("big/huge.go", 400))
	budget := len(diff.NumberedFile(files[0], nil)) + 10
	kept, dropped := Capped(files, budget, budget, 4)
	if len(kept) != 4 {
		t.Fatalf("kept %d groups, want 4", len(kept))
	}
	if len(dropped) == 0 || dropped[0].Paths()[0] != "big/huge.go" {
		t.Fatalf("dropped = %#v, want the huge file first", dropped)
	}
	for i, g := range kept {
		if g.Index != i+1 {
			t.Fatalf("kept group %d has index %d", i, g.Index)
		}
	}
}

func TestCappedPacksAdjacentDirectoriesWithinBudget(t *testing.T) {
	files := manyDirs(6, 200)
	budget := len(diff.Numbered(files[:2]))
	if got := len(Groups(files, budget)); got != 6 {
		t.Fatalf("unpacked groups = %d", got)
	}
	for _, limit := range []int{0, 6, 12} {
		groups, dropped := Capped(files, budget, budget, limit)
		if len(groups) != 3 || len(dropped) != 0 {
			t.Fatalf("limit %d: got %d groups and %d dropped", limit, len(groups), len(dropped))
		}
		for i, g := range groups {
			if g.Index != i+1 || g.Size() > budget || g.Diff() != diff.Numbered(files[2*i:2*i+2]) {
				t.Fatalf("group %d changed coverage or exceeded %d bytes", i+1, budget)
			}
		}
	}
	if groups, _ := Capped(files, budget-1, budget, 0); len(groups) != 6 {
		t.Fatal("packing ignored the separator byte")
	}
}

func TestCappedNoLimit(t *testing.T) {
	files := manyDirs(10, 200)
	budget := len(diff.NumberedFile(files[0], nil)) + 10
	kept, dropped := Capped(files, budget, budget*8, 0)
	if len(kept) != 10 || len(dropped) != 0 {
		t.Fatalf("kept %d dropped %d, want 10 and 0", len(kept), len(dropped))
	}
}

func TestCappedPacksSplitHunksOfOneFile(t *testing.T) {
	f := &diff.File{Path: "big.go", Status: diff.StatusModified}
	for i := 0; i < 8; i++ {
		h := &diff.Hunk{HeadStart: i*100 + 1, HeadCount: 50}
		for j := 0; j < 50; j++ {
			h.Lines = append(h.Lines, diff.Line{Kind: diff.LineAdded, Text: "x", HeadLine: i*100 + j + 1})
		}
		f.Hunks = append(f.Hunks, h)
	}
	budget := len(diff.NumberedFile(f, []int{0})) + 10
	if got := len(Groups([]*diff.File{f}, budget)); got != 8 {
		t.Fatalf("baseline groups = %d, want 8", got)
	}
	kept, dropped := Capped([]*diff.File{f}, budget, budget, 2)
	if len(kept) != 2 || len(dropped) != 6 {
		t.Fatalf("kept %d dropped %d at fixed budget, want 2 and 6", len(kept), len(dropped))
	}
	kept, dropped = Capped([]*diff.File{f}, budget, budget*8, 2)
	if len(kept) > 2 || len(dropped) != 0 {
		t.Fatalf("kept %d dropped %d", len(kept), len(dropped))
	}
	hunks := 0
	for _, g := range kept {
		if len(g.Items) != 1 {
			t.Fatalf("group has %d items for one file, want 1", len(g.Items))
		}
		if g.Items[0].Hunks == nil {
			hunks += len(f.Hunks)
		} else {
			hunks += len(g.Items[0].Hunks)
		}
	}
	if hunks != 8 {
		t.Fatalf("kept groups cover %d hunks, want 8", hunks)
	}
}
