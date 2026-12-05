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
		"@@ -10,3 +10,3 @@\n" +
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

func TestParseGitPathMetadata(t *testing.T) {
	// Captured from git -c core.quotepath=off diff --cached --no-color --no-ext-diff --find-renames -U3.
	patch := "diff --git \"a/old \\t name\" \"b/a/new \\n name\"\n" +
		"similarity index 100%\n" +
		"rename from \"old \\t name\"\n" +
		"rename to \"a/new \\n name\"\n" +
		"diff --git \"a/b/removed\\t ü.md \" \"b/b/removed\\t ü.md \"\n" +
		"deleted file mode 100644\n" +
		"index f719efd..0000000\n" +
		"--- \"a/b/removed\\t ü.md \"\t\n" +
		"+++ /dev/null\n" +
		"@@ -1 +0,0 @@\n" +
		"-two\n" +
		"diff --git a/raw b/binary data b/raw b/binary data\n" +
		"index e7be1ea..f9e371f 100644\n" +
		"Binary files a/raw b/binary data and b/raw b/binary data differ\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		path, oldPath string
		status        Status
		binary        bool
	}{
		{path: "a/new \n name", oldPath: "old \t name", status: StatusRenamed},
		{path: "b/removed\t ü.md ", status: StatusDeleted},
		{path: "raw b/binary data", status: StatusModified, binary: true},
	}
	if len(set.Files) != len(want) {
		t.Fatalf("got %d files, want %d", len(set.Files), len(want))
	}
	for i, w := range want {
		f := set.Files[i]
		if f.Path != w.path || f.OldPath != w.oldPath || f.Status != w.status || f.Binary != w.binary {
			t.Errorf("file %d: got %#v, want metadata %#v", i, f, w)
		}
	}
}

func TestParseTimestampedCRLFHeaders(t *testing.T) {
	const timestamp = "\t2024-01-01 00:00:00 +0000\n"
	const oldQuoted = `"a/\344\270\255\346\226\207.go"`
	const newQuoted = `"b/\344\270\255\346\226\207.go"`
	patch := "diff --git " + oldQuoted + " " + newQuoted + "\n" +
		"--- " + oldQuoted + timestamp +
		"+++ " + newQuoted + timestamp +
		"@@ -1 +1 @@ section\n" +
		"-old\n+new\n\\ No newline at end of file\n" +
		"diff --git a/with space.md b/with space.md\n" +
		"deleted file mode 100644\n" +
		"--- a/with space.md" + timestamp +
		"+++ /dev/null" + timestamp +
		"@@ -1 +0,0 @@\n-removed\n"
	set, err := Parse([]byte(strings.ReplaceAll(patch, "\n", "\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Files) != 2 || set.Files[0].Path != "中文.go" || set.Files[1].Path != "with space.md" || set.Files[1].Status != StatusDeleted {
		t.Fatalf("unexpected paths or status: %s", Numbered(set.Files))
	}
	h := set.Files[0].Hunks[0]
	if h.Section != " section" || h.Lines[1] != (Line{Kind: LineAdded, Text: "new", HeadLine: 1, NoEOL: true}) {
		t.Fatalf("incorrect CRLF hunk: %#v", h)
	}
}

func TestParseHunkHeaderAfterTruncation(t *testing.T) {
	patch := "diff --git a/x b/x\n" +
		"@@ -1,2 +1,2 @@\n" +
		"-@@ -1,1 +1,1 @@\n" +
		"+@@ -1,1 +1,1 @@\n" +
		"@@ -20 +21 @@\n" +
		" @@ -1,1 +1,1 @@\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	want := []Line{
		{Kind: LineRemoved, Text: "@@ -1,1 +1,1 @@", BaseLine: 1},
		{Kind: LineAdded, Text: "@@ -1,1 +1,1 @@", HeadLine: 1},
		{Kind: LineContext, Text: "@@ -1,1 +1,1 @@", BaseLine: 20, HeadLine: 21},
	}
	hunks := set.Files[0].Hunks
	if len(hunks) != 2 || len(hunks[0].Lines) != 2 || len(hunks[1].Lines) != 1 {
		t.Fatalf("expected two hunks and three body lines: %s", Numbered(set.Files))
	}
	if hunks[0].Lines[0] != want[0] || hunks[0].Lines[1] != want[1] || hunks[1].Lines[0] != want[2] {
		t.Fatalf("incorrect hunk body: %s", Numbered(set.Files))
	}
}

func TestParseRejectsInvalidHunkBody(t *testing.T) {
	for _, tc := range []struct{ name, hunk, errorText string }{
		{"context overrun", "@@ -1 +0,0 @@\n context\n", "context line exceeds hunk counts"},
		{"added overrun", "@@ -1 +0,0 @@\n+extra\n", "added line exceeds hunk head count"},
		{"removed overrun", "@@ -0,0 +1 @@\n-extra\n", "removed line exceeds hunk base count"},
		{"invalid line", "@@ -0,0 +1 @@\ninvalid\n", "invalid hunk line"},
		{"file ends before counts satisfied", "@@ -1 +1 @@\n-old\n", "truncated hunk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte("diff --git a/x b/x\n" + tc.hunk))
			if err == nil || !strings.Contains(err.Error(), tc.errorText) {
				t.Fatalf("got error %v, want %q", err, tc.errorText)
			}
		})
	}
}

func TestParseIgnoresUnrecognizedLinesAfterCompletedHunk(t *testing.T) {
	patch := "diff --git a/x b/x\n" +
		"@@ -0,0 +1 @@\n+valid\n+++ extra\n" +
		"Submodule z-module 1234567..89abcde:\n" +
		"  > bump version\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Files) != 1 || set.Files[0].Path != "x" || set.Files[0].Added != 1 || len(set.Files[0].Hunks[0].Lines) != 1 {
		t.Fatalf("unexpected diff: %s", Numbered(set.Files))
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
