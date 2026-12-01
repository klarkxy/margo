package diff

import (
	"strings"
	"testing"
)

func TestParseRenameDeletionOnlyNoEOLAndCRLF(t *testing.T) {
	patch := "diff --git a/old.go b/new.go\n" +
		"similarity index 88%\n" +
		"rename from old.go\n" +
		"rename to new.go\n" +
		"--- a/old.go\n" +
		"+++ b/new.go\n" +
		"@@ -10,4 +10,3 @@\n" +
		" context\n" +
		"-gone\n" +
		"+replacement\r\n" +
		" tail\n" +
		"\\ No newline at end of file\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Files) != 1 {
		t.Fatalf("got %d files", len(set.Files))
	}
	f := set.Files[0]
	if f.Status != StatusRenamed || f.OldPath != "old.go" || f.Path != "new.go" {
		t.Fatalf("rename not parsed: %#v", f)
	}
	if f.Added != 1 || f.Deleted != 1 {
		t.Fatalf("counts +%d -%d", f.Added, f.Deleted)
	}
	h := f.Hunks[0]
	if len(h.Lines) != 4 {
		t.Fatalf("got %d hunk lines", len(h.Lines))
	}
	if h.Lines[2].Text != "replacement\r" {
		t.Fatalf("CRLF content was not preserved: %q", h.Lines[2].Text)
	}
	if h.Lines[2].HeadLine != 11 || h.Lines[1].BaseLine != 11 {
		t.Fatalf("line numbers wrong: %#v", h.Lines)
	}
	if !h.Lines[3].NoEOL {
		t.Fatal("no-newline marker was not attached")
	}
}

func TestParseDeletionOnlyHunk(t *testing.T) {
	patch := "diff --git a/x.go b/x.go\n" +
		"--- a/x.go\n" +
		"+++ b/x.go\n" +
		"@@ -5,2 +4,0 @@\n" +
		"-one\n" +
		"-two\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	h := set.Files[0].Hunks[0]
	if h.HeadCount != 0 || h.HeadStart != 4 {
		t.Fatalf("bad deletion-only hunk: %#v", h)
	}
}

func TestNumberedFileGolden(t *testing.T) {
	f := &File{
		Path:    "packages/x/store.ts",
		Status:  StatusModified,
		Added:   1,
		Deleted: 1,
		Hunks: []*Hunk{{
			HeadStart: 120,
			HeadCount: 3,
			BaseStart: 119,
			BaseCount: 4,
			Lines: []Line{
				{Kind: LineContext, Text: "const a = load()", HeadLine: 120, BaseLine: 119},
				{Kind: LineAdded, Text: "const b = normalize(a)", HeadLine: 121},
				{Kind: LineRemoved, Text: "const b = a", BaseLine: 120},
				{Kind: LineContext, Text: "return b", HeadLine: 122, BaseLine: 121},
			},
		}},
	}
	got := NumberedFile(f, nil)
	want := "=== packages/x/store.ts (modified, +1 -1) ===\n" +
		"@@ head 120-122 @@\n" +
		"  120   const a = load()\n" +
		"  121 + const b = normalize(a)\n" +
		"      - const b = a  [base 120]\n" +
		"  122   return b\n"
	if got != want {
		t.Fatalf("numbered diff mismatch\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestNumberedDeletedFile(t *testing.T) {
	f := &File{Path: "old.txt", Status: StatusDeleted, Deleted: 3}
	got := NumberedFile(f, nil)
	if !strings.Contains(got, "(file deleted; read the old version with read_base_file)") {
		t.Fatalf("missing deletion note: %q", got)
	}
	if strings.Contains(got, "@@") {
		t.Fatalf("deleted file rendered hunks: %q", got)
	}
}
