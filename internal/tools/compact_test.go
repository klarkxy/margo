package tools

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func TestCompactGrepPagesKeepMatchesContextAndOffsets(t *testing.T) {
	path := "src/components/checkout/customer/收据:1-view.go"
	var entries []grepEntry
	for i := 1; i <= 12; i++ {
		entries = append(entries, grepEntry{path: path, line: i, text: fmt.Sprintf("row:%d", i), match: i%3 == 2})
	}
	entries = append(entries, grepEntry{path: "z.go", line: 1, text: "last", match: true})
	units := buildGrepUnits(entries, 1)
	for _, offset := range []int{0, 2} {
		got := renderGrepContent(grepOptions{offset: offset, maxResults: 2}, units, nil, 2000)
		want := "File " + strconv.Quote(path) + "\n"
		for n := offset*3 + 1; n <= offset*3+6; n++ {
			sep := "-"
			if n%3 == 2 {
				sep = ":"
			}
			want += fmt.Sprintf("%s%d%srow:%d\n", sep, n, sep, n)
		}
		if !strings.Contains(got, want) || strings.Count(got, path) != 1 || !strings.Contains(got, fmt.Sprintf("Use offset=%d", offset+2)) {
			t.Fatalf("offset %d: %q", offset, got)
		}
	}
	all := renderGrepContent(grepOptions{maxResults: 100}, units, nil, 2000)
	if !strings.HasSuffix(all, "z.go:1:last\n") || strings.Contains(all, "to continue") {
		t.Fatalf("path boundary: %q", all)
	}
}

func TestVisibleHeadFoldsOnlyMatchingLines(t *testing.T) {
	dir := initRepo(t)
	same := strings.Repeat("abc", 100)
	lines := []string{"package main", same, "live edit", same, "tail"}
	writeFile(t, dir, "f.go", strings.Join(lines, "\n")+"\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "base")
	env := Env{RepoDir: dir, MainDir: dir, Base: "HEAD", Worktree: true, VisibleHead: map[string]map[int]string{"f.go": {2: same, 3: "earlier", 4: same}}}.WithReadCache()
	read := callTool(t, env, "read_file", `{"path":"f.go"}`)
	want := "f.go (lines 1-5 of 5)\n    1  package main\n[Same as diff: head lines 2-2]\n    3  live edit\n[Same as diff: head lines 4-4]\n    5  tail\n(End of file - total 5 lines)\n"
	if read != want {
		t.Fatalf("read: %q", read)
	}
	got := callTool(t, env, "read_files", `{"files":[{"path":"f.go"},{"path":"f.go","base":true},{"path":"f.go","outline":true}]}`)
	if !strings.Contains(got, want) || strings.Count(got, same) != 2 || !strings.Contains(got, "f.go [outline]") {
		t.Fatalf("batch: %s", got)
	}
	env.VisibleHead = nil
	if full := callTool(t, env, "read_file", `{"path":"f.go"}`); strings.Count(full, same) != 2 {
		t.Fatal("folded read leaked through shared file cache")
	}
}

func TestCompactReadKeepsPageAndChecksUnclippedText(t *testing.T) {
	lines := []string{"a", strings.Repeat("x", 300), strings.Repeat("y", 300), strings.Repeat("z", 300)}
	p := preparedRead{prefix: "file", lines: lines, lo: 2, hi: 4, atEOF: true, visible: map[int]string{2: lines[1], 3: lines[2], 4: lines[3]}}
	got := p.render(800)
	if !strings.Contains(got, "[Same as diff: head lines 2-3]\nOutput capped. Showing lines 2-3 of 4. Use start_line=4 to continue.") {
		t.Fatalf("lost page boundary: %s", got)
	}
	long := strings.Repeat("x", 2100)
	p = preparedRead{prefix: "file", lines: []string{long + "a"}, lo: 1, hi: 1, visible: map[int]string{1: long + "b"}}
	if got := p.render(5000); strings.Contains(got, "Same as diff") || !strings.Contains(got, "line truncated") {
		t.Fatalf("different tails folded: %q", got)
	}
}

func TestBuildGrepUnitsTieBreakingAndStability(t *testing.T) {
	entries := []grepEntry{
		{path: "b.go", line: 5, text: "b-match", match: true},
		{path: "a.go", line: 10, text: "match-first", match: true},
		{path: "a.go", line: 10, text: "ctx-first", match: false},
		{path: "a.go", line: 10, text: "match-second", match: true},
		{path: "a.go", line: 10, text: "ctx-second", match: false},
	}
	units := buildGrepUnits(entries, 1)
	if len(units) != 3 {
		t.Fatalf("got %d units, want 3", len(units))
	}
	if units[0].path != "a.go" || units[1].path != "a.go" || units[2].path != "b.go" {
		t.Fatalf("unexpected unit path order: %v, %v, %v", units[0].path, units[1].path, units[2].path)
	}
	gotTexts := make([]string, len(units[0].entries))
	for i, e := range units[0].entries {
		gotTexts[i] = e.text
	}
	wantTexts := []string{"ctx-first", "ctx-second", "match-first"}
	if strings.Join(gotTexts, ",") != strings.Join(wantTexts, ",") {
		t.Fatalf("unit 0 entries = %v, want %v", gotTexts, wantTexts)
	}
	if len(units[1].entries) != 1 || units[1].entries[0].text != "match-second" {
		t.Fatalf("unit 1 entries = %+v, want [match-second]", units[1].entries)
	}
}

func TestClosestMatchBoundaryLookups(t *testing.T) {
	tests := []struct {
		name         string
		matchLines   []int
		line         int
		contextLines int
		want         int
	}{
		{name: "empty", matchLines: nil, line: 5, contextLines: 2, want: -1},
		{name: "before_first_within", matchLines: []int{10, 20}, line: 8, contextLines: 2, want: 0},
		{name: "before_first_outside", matchLines: []int{10, 20}, line: 7, contextLines: 2, want: -1},
		{name: "exact_hit", matchLines: []int{10, 20, 30}, line: 20, contextLines: 0, want: 1},
		{name: "between_closer_left", matchLines: []int{10, 20}, line: 13, contextLines: 5, want: 0},
		{name: "between_closer_right", matchLines: []int{10, 20}, line: 17, contextLines: 5, want: 1},
		{name: "between_tie_prefers_left", matchLines: []int{10, 20}, line: 15, contextLines: 5, want: 0},
		{name: "after_last_within", matchLines: []int{10, 20}, line: 22, contextLines: 2, want: 1},
		{name: "after_last_outside", matchLines: []int{10, 20}, line: 23, contextLines: 2, want: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := closestMatch(tc.matchLines, tc.line, tc.contextLines); got != tc.want {
				t.Fatalf("closestMatch(%v, %d, %d) = %d, want %d", tc.matchLines, tc.line, tc.contextLines, got, tc.want)
			}
		})
	}
}
