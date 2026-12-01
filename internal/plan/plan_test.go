package plan

import (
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
