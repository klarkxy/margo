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

func TestNumberedFileOffsets(t *testing.T) {
	f := &File{Path: "file.go", Status: StatusModified, Hunks: []*Hunk{
		{HeadStart: 1, HeadCount: 1, Lines: []Line{{Kind: LineAdded, HeadLine: 1, Text: "é"}}},
		{HeadStart: 5, Lines: []Line{{Kind: LineRemoved, BaseLine: 4, Text: "old"}}},
	}}
	got, offsets := NumberedFile(f, nil), f.NumberedOffsets()
	if f.NumberedSize() != len(got) || len(offsets) != 3 || offsets[2] != len(got) {
		t.Fatalf("unexpected numbered file or offsets: %q %v", got, offsets)
	}
	for i := range f.Hunks {
		if text := got[:offsets[0]] + got[offsets[i]:offsets[i+1]]; text != NumberedFile(f, []int{i}) {
			t.Fatalf("hunk %d: %q", i, text)
		}
	}
	f.Status = StatusDeleted
	if text, offsets := NumberedFile(f, nil), f.NumberedOffsets(); f.NumberedSize() != len(text) || len(offsets) != 1 || offsets[0] != len(text) {
		t.Fatalf("unexpected deleted file: %q %v", text, offsets)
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

func TestNumberedSizeTracksAllRenderedBytes(t *testing.T) {
	f := &File{Path: "pkg/新.go", OldPath: "pkg/原.go", Added: 100000, Deleted: 1,
		Hunks: []*Hunk{nil, {
			HeadStart: 99999, HeadCount: 2, Lines: []Line{
				{Kind: LineContext, HeadLine: 99999, Text: "é"},
				{Kind: LineRemoved, BaseLine: 100000, Text: "a\x00b"},
				{Kind: LineAdded, HeadLine: 100000, Text: "中文"},
				{Kind: 0, Text: "ignored"},
			},
		}, {HeadStart: 100001, Lines: []Line{{Kind: LineRemoved, BaseLine: 1, Text: "old"}}}}}
	for _, status := range []Status{StatusAdded, StatusModified, StatusRenamed, StatusCopied, StatusDeleted} {
		f.Status = status
		rendered := NumberedFile(f, nil)
		offsets := f.NumberedOffsets()
		if f.NumberedSize() != len(rendered) || offsets[len(offsets)-1] != len(rendered) ||
			offsets[0] != len(NumberedFile(f, []int{})) {
			t.Fatalf("status=%q size=%d actual=%d offsets=%v", status, f.NumberedSize(), len(rendered), offsets)
		}
		if status != StatusDeleted && (!strings.Contains(rendered, "99999   é\n") ||
			!strings.Contains(rendered, "100000 + 中文\n") || !strings.Contains(rendered, "      - a\x00b  [base 100000]\n")) {
			t.Fatalf("invalid line formatting: %q", rendered)
		}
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

func TestParseCopyHeaders(t *testing.T) {
	patch := "diff --git a/src.go b/dst.go\n" +
		"similarity index 92%\n" +
		"copy from src.go\n" +
		"copy to dst.go\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/src.go\n" +
		"+++ b/dst.go\n" +
		"@@ -1,2 +1,3 @@\n" +
		" package p\n" +
		"+var copied = true\n" +
		" func f() {}\n" +
		"diff --git \"a/dir/old \\t file.txt\" \"b/dir/new \\n file.txt\"\n" +
		"similarity index 100%\n" +
		"copy from \"dir/old \\t file.txt\"\n" +
		"copy to \"dir/new \\n file.txt\"\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Files) != 2 {
		t.Fatalf("got %d files, want 2", len(set.Files))
	}
	f0 := set.Files[0]
	if f0.Status != StatusCopied || f0.OldPath != "src.go" || f0.Path != "dst.go" || f0.Added != 1 || f0.Deleted != 0 {
		t.Fatalf("unexpected edited copy: %#v", f0)
	}
	if f0.DisplayStatus() != "copied from src.go" {
		t.Fatalf("DisplayStatus = %q", f0.DisplayStatus())
	}
	if !strings.Contains(NumberedFile(f0, nil), "=== dst.go (copied from src.go, +1 -0) ===") {
		t.Fatalf("unexpected NumberedFile header:\n%s", NumberedFile(f0, nil))
	}
	f1 := set.Files[1]
	if f1.Status != StatusCopied || f1.OldPath != "dir/old \t file.txt" || f1.Path != "dir/new \n file.txt" {
		t.Fatalf("unexpected quoted copy: %#v", f1)
	}
}

func TestParseMergesTypeChangeDeleteAddPairs(t *testing.T) {
	patch := "diff --git a/link.txt b/link.txt\n" +
		"deleted file mode 100644\n" +
		"index 1111111..0000000\n" +
		"--- a/link.txt\n" +
		"+++ /dev/null\n" +
		"@@ -1,2 +0,0 @@\n" +
		"-old one\n" +
		"-old two\n" +
		"diff --git a/link.txt b/link.txt\n" +
		"new file mode 120000\n" +
		"index 0000000..2222222\n" +
		"--- /dev/null\n" +
		"+++ b/link.txt\n" +
		"@@ -0,0 +1 @@\n" +
		"+target/file.txt\n" +
		"\\ No newline at end of file\n" +
		"diff --git a/regular.txt b/regular.txt\n" +
		"deleted file mode 120000\n" +
		"index 3333333..0000000\n" +
		"--- a/regular.txt\n" +
		"+++ /dev/null\n" +
		"@@ -1 +0,0 @@\n" +
		"-old/target\n" +
		"diff --git a/regular.txt b/regular.txt\n" +
		"new file mode 100644\n" +
		"index 0000000..4444444\n" +
		"--- /dev/null\n" +
		"+++ b/regular.txt\n" +
		"@@ -0,0 +1,2 @@\n" +
		"+new one\n" +
		"+new two\n" +
		"diff --git a/gone.txt b/gone.txt\n" +
		"deleted file mode 100644\n" +
		"--- a/gone.txt\n" +
		"+++ /dev/null\n" +
		"@@ -1 +0,0 @@\n" +
		"-bye\n" +
		"diff --git a/other.txt b/other.txt\n" +
		"new file mode 100644\n" +
		"--- /dev/null\n" +
		"+++ b/other.txt\n" +
		"@@ -0,0 +1 @@\n" +
		"+hi\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Files) != 4 {
		t.Fatalf("got %d files, want 4: %#v", len(set.Files), set.Files)
	}
	link := set.Files[0]
	if link.Path != "link.txt" || link.Status != StatusModified || link.OldMode != "100644" || link.NewMode != "120000" || link.Deleted != 2 || link.Added != 1 || len(link.Hunks) != 2 {
		t.Fatalf("file->symlink merge wrong: %#v", link)
	}
	if link.Hunks[1].Lines[0].HeadLine != 1 || link.Hunks[1].Lines[0].Text != "target/file.txt" {
		t.Fatalf("merged head hunk wrong: %#v", link.Hunks[1])
	}
	reg := set.Files[1]
	if reg.Path != "regular.txt" || reg.Status != StatusModified || reg.OldMode != "120000" || reg.NewMode != "100644" || reg.Deleted != 1 || reg.Added != 2 || len(reg.Hunks) != 2 {
		t.Fatalf("symlink->file merge wrong: %#v", reg)
	}
	if set.Files[2].Path != "gone.txt" || set.Files[2].Status != StatusDeleted {
		t.Fatalf("unrelated delete altered: %#v", set.Files[2])
	}
	if set.Files[3].Path != "other.txt" || set.Files[3].Status != StatusAdded {
		t.Fatalf("unrelated add altered: %#v", set.Files[3])
	}
}

func TestParseDoesNotMergeBinaryWithTextTypeChange(t *testing.T) {
	patch := "diff --git a/asset b/asset\n" +
		"deleted file mode 100644\n" +
		"index 1111111..0000000\n" +
		"Binary files a/asset and /dev/null differ\n" +
		"diff --git a/asset b/asset\n" +
		"new file mode 120000\n" +
		"index 0000000..2222222\n" +
		"--- /dev/null\n" +
		"+++ b/asset\n" +
		"@@ -0,0 +1 @@\n" +
		"+../outside/secret\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Files) != 2 {
		t.Fatalf("binary+text typechange should remain separate so symlink stays reviewable: %#v", set.Files)
	}
	if !set.Files[0].Binary || set.Files[0].Status != StatusDeleted {
		t.Fatalf("first entry should stay deleted binary: %#v", set.Files[0])
	}
	if set.Files[1].Binary || set.Files[1].Status != StatusAdded || len(set.Files[1].Hunks) != 1 {
		t.Fatalf("second entry should stay reviewable non-binary symlink: %#v", set.Files[1])
	}
}

func TestParseCQuotedNonUTF8CopyAndRenamePaths(t *testing.T) {
	// Raw non-UTF-8 byte 0xff alongside octal-escaped 0xfe inside Git C-quoted headers.
	rawOld := "dir/bad\xff\xfesrc.txt"
	rawNew := "dir/bad\xff\xfedst.txt"
	patch := "diff --git \"a/dir/bad\xff\\376src.txt\" \"b/dir/bad\xff\\376dst.txt\"\n" +
		"similarity index 100%\n" +
		"copy from \"dir/bad\xff\\376src.txt\"\n" +
		"copy to \"dir/bad\xff\\376dst.txt\"\n"
	set, err := Parse([]byte(patch))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Files) != 1 {
		t.Fatalf("got %d files, want 1", len(set.Files))
	}
	f := set.Files[0]
	if f.Status != StatusCopied || f.OldPath != rawOld || f.Path != rawNew {
		t.Fatalf("non-UTF-8 C-quoted copy corrupted: got old=%x new=%x want old=%x new=%x", f.OldPath, f.Path, rawOld, rawNew)
	}
}

func TestParseModeOnlyChange(t *testing.T) {
	set, err := Parse([]byte("diff --git a/build.sh b/build.sh\nold mode 100644\nnew mode 100755\n"))
	if err != nil || len(set.Files) != 1 {
		t.Fatalf("mode-only patch: %v %v", set, err)
	}
	f := set.Files[0]
	if f.OldMode != "100644" || f.NewMode != "100755" || f.ChangedLines() != 0 {
		t.Fatalf("mode-only change lost: %+v", f)
	}
}
