package codefs_test

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/codefs"
)

type stubBackend struct {
	name      string
	id        codefs.Identity
	frozen    bool
	headFiles map[string]codefs.FileBlob
	baseFiles map[string]codefs.FileBlob
	headList  []string
	baseList  []string
	readErr   map[string]error
	findErr   error
}

func (s *stubBackend) Name() string              { return s.name }
func (s *stubBackend) Identity() codefs.Identity { return s.id }
func (s *stubBackend) IsFrozen() bool            { return s.frozen }

func (s *stubBackend) ReadHead(_ context.Context, rel string) (codefs.FileBlob, error) {
	if err := s.readErr[rel]; err != nil {
		return codefs.FileBlob{}, err
	}
	b, ok := s.headFiles[rel]
	if !ok {
		return codefs.FileBlob{}, os.ErrNotExist
	}
	return b, nil
}

func (s *stubBackend) ReadBase(_ context.Context, rel string) (codefs.FileBlob, error) {
	if err := s.readErr[rel]; err != nil {
		return codefs.FileBlob{}, err
	}
	b, ok := s.baseFiles[rel]
	if !ok {
		return codefs.FileBlob{}, os.ErrNotExist
	}
	return b, nil
}

func (s *stubBackend) FindFiles(_ context.Context, glob string) ([]string, error) {
	if s.findErr != nil {
		return nil, s.findErr
	}
	if s.headList != nil {
		return s.headList, nil
	}
	var out []string
	for p := range s.headFiles {
		if codefs.MatchGlobSegments(glob, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *stubBackend) FindBaseFiles(_ context.Context, glob string) ([]string, error) {
	if s.findErr != nil {
		return nil, s.findErr
	}
	if s.baseList != nil {
		return s.baseList, nil
	}
	var out []string
	for p := range s.baseFiles {
		if codefs.MatchGlobSegments(glob, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

type fullBackend struct {
	*stubBackend
}

func (f *fullBackend) Grep(ctx context.Context, req codefs.GrepRequest) ([]codefs.GrepMatch, error) {
	return codefs.FallbackGrep(ctx, f.stubBackend, false, req)
}
func (f *fullBackend) GrepBase(ctx context.Context, req codefs.GrepRequest) ([]codefs.GrepMatch, error) {
	return codefs.FallbackGrep(ctx, f.stubBackend, true, req)
}
func (f *fullBackend) GitLog(context.Context, string, int) (string, error) { return "abc msg\n", nil }
func (f *fullBackend) Blame(context.Context, string, int, int) (string, error) {
	return "abc (a) line\n", nil
}
func (f *fullBackend) PreloadBase(context.Context, []string) map[string]error { return nil }
func (f *fullBackend) Bind(context.CancelCauseFunc) func()                    { return func() {} }
func (f *fullBackend) Err() error                                             { return nil }
func (f *fullBackend) CloneIsolated() codefs.Backend                          { return &fullBackend{stubBackend: f.stubBackend} }
func (f *fullBackend) PeekFirstNonBlankLine(context.Context, string, bool) (string, bool) {
	return "package main", true
}

func TestIdentityAndCapabilities(t *testing.T) {
	idA := codefs.Identity{
		Backend:  "layerfs",
		Root:     "exec:docker:exec -i c layerfs:/var/lib/layerfs",
		Project:  "store/proj",
		Base:     "base111",
		Head:     "head222",
		External: true,
	}
	idB := idA
	if idA != idB {
		t.Fatal("identical identities should compare equal")
	}
	idB.External = false
	if idA == idB {
		t.Fatal("identities differing in External should not compare equal")
	}

	var minimal codefs.Backend = &stubBackend{name: "minimal", id: idA, frozen: true}
	if minimal.Name() != "minimal" || minimal.Identity() != idA || !minimal.IsFrozen() {
		t.Fatalf("unexpected minimal backend metadata: %s %#v %v", minimal.Name(), minimal.Identity(), minimal.IsFrozen())
	}
	if _, ok := minimal.(codefs.Searcher); ok {
		t.Fatal("minimal backend should not implement Searcher")
	}
	if _, ok := minimal.(codefs.HistoryProvider); ok {
		t.Fatal("minimal backend should not implement HistoryProvider")
	}
	if _, ok := minimal.(codefs.Preloader); ok {
		t.Fatal("minimal backend should not implement Preloader")
	}
	if _, ok := minimal.(codefs.StrictController); ok {
		t.Fatal("minimal backend should not implement StrictController")
	}
	if _, ok := minimal.(codefs.QuickPeeker); ok {
		t.Fatal("minimal backend should not implement QuickPeeker")
	}

	var rich codefs.Backend = &fullBackend{stubBackend: &stubBackend{name: "full", id: idA, frozen: true}}
	if _, ok := rich.(codefs.Searcher); !ok {
		t.Fatal("full backend should implement Searcher")
	}
	if _, ok := rich.(codefs.HistoryProvider); !ok {
		t.Fatal("full backend should implement HistoryProvider")
	}
	if _, ok := rich.(codefs.Preloader); !ok {
		t.Fatal("full backend should implement Preloader")
	}
	sc, ok := rich.(codefs.StrictController)
	if !ok {
		t.Fatal("full backend should implement StrictController")
	}
	if cloned := sc.CloneIsolated(); cloned == nil || cloned.Name() != "full" {
		t.Fatalf("unexpected clone: %#v", cloned)
	}
	qp, ok := rich.(codefs.QuickPeeker)
	if !ok {
		t.Fatal("full backend should implement QuickPeeker")
	}
	if line, ok := qp.PeekFirstNonBlankLine(t.Context(), "main.go", false); !ok || line != "package main" {
		t.Fatalf("unexpected peek: %q %v", line, ok)
	}
}

func TestMatchGlobSegments(t *testing.T) {
	cases := []struct {
		pattern string
		name    string
		want    bool
	}{
		{"**/*", "main.go", true},
		{"**/*", "a/b/c.go", true},
		{"**/*.go", "main.go", true},
		{"**/*.go", "internal/codefs/grep.go", true},
		{"**/*.go", "internal/codefs/grep.txt", false},
		{"internal/**/*.go", "internal/grep.go", true},
		{"internal/**/*.go", "internal/a/b/grep.go", true},
		{"internal/**/*.go", "cmd/grep.go", false},
		{"a/**/b/**/c.go", "a/b/c.go", true},
		{"a/**/b/**/c.go", "a/x/b/y/z/c.go", true},
		{"a/**/**/c.go", "a/x/c.go", true},
		{`internal\*.go`, "internal/a.go", true},
		{"internal/*.go", `internal\a.go`, true},
		{"*.go", "a/b.go", false},
		{"file?.go", "file1.go", true},
		{"file?.go", "file12.go", false},
	}
	for _, tc := range cases {
		if got := codefs.MatchGlobSegments(tc.pattern, tc.name); got != tc.want {
			t.Errorf("MatchGlobSegments(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}

	// Regression guard against exponential backtracking on repeated "**".
	pattern := strings.Repeat("**/", 20) + "target.go"
	name := strings.Repeat("a/", 30) + "other.go"
	start := time.Now()
	if codefs.MatchGlobSegments(pattern, name) {
		t.Fatal("expected mismatch")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("MatchGlobSegments took %v; backtracking guard broken", elapsed)
	}
}

func TestMatchGlobSegmentSlices(t *testing.T) {
	cases := []struct {
		name     string
		patSegs  []string
		pathSegs []string
		want     bool
	}{
		{
			name:     "empty pattern and path",
			patSegs:  nil,
			pathSegs: nil,
			want:     true,
		},
		{
			name:     "empty pattern non-empty path",
			patSegs:  nil,
			pathSegs: []string{"a"},
			want:     false,
		},
		{
			name:     "doublestar matches empty path",
			patSegs:  []string{"**"},
			pathSegs: nil,
			want:     true,
		},
		{
			name:     "single wildcard does not match empty path",
			patSegs:  []string{"*"},
			pathSegs: nil,
			want:     false,
		},
		{
			name:     "empty segments match literally",
			patSegs:  []string{"a", "", "b"},
			pathSegs: []string{"a", "", "b"},
			want:     true,
		},
		{
			name:     "empty segment does not match missing segment",
			patSegs:  []string{"a", "", "b"},
			pathSegs: []string{"a", "b"},
			want:     false,
		},
		{
			name:     "single empty segment matches empty segment",
			patSegs:  []string{""},
			pathSegs: []string{""},
			want:     true,
		},
		{
			name:     "literal backslash in target segment matched by wildcard",
			patSegs:  []string{"**", "*.go"},
			pathSegs: []string{"dir", `a\b.go`},
			want:     true,
		},
		{
			name:     "literal backslash in target segment is not split as separator",
			patSegs:  []string{"dir", "a", "b.go"},
			pathSegs: []string{"dir", `a\b.go`},
			want:     false,
		},
		{
			name:     "literal leading whitespace in target segment preserved",
			patSegs:  []string{"*.go"},
			pathSegs: []string{" leading.go"},
			want:     true,
		},
		{
			name:     "invalid character class returns false",
			patSegs:  []string{"[unclosed"},
			pathSegs: []string{"a"},
			want:     false,
		},
		{
			name:     "invalid syntax after doublestar returns false",
			patSegs:  []string{"**", "[unclosed"},
			pathSegs: []string{"a", "b"},
			want:     false,
		},
		{
			name:     "trailing escape in pattern returns false",
			patSegs:  []string{`a\`},
			pathSegs: []string{"a"},
			want:     false,
		},
		{
			name:     "trailing doublestar matches zero segments",
			patSegs:  []string{"a", "**"},
			pathSegs: []string{"a"},
			want:     true,
		},
		{
			name:     "multiple non-adjacent doublestars match",
			patSegs:  []string{"a", "**", "b", "**", "c", "**", "d", "*.js"},
			pathSegs: []string{"a", "x", "y", "b", "z", "c", "d", "file.js"},
			want:     true,
		},
	}
	for _, tc := range cases {
		if got := codefs.MatchGlobSegmentSlices(tc.patSegs, tc.pathSegs); got != tc.want {
			t.Errorf("%s: MatchGlobSegmentSlices(%q, %q) = %v, want %v", tc.name, tc.patSegs, tc.pathSegs, got, tc.want)
		}
	}

	// Regression guard against exponential backtracking on adjacent and non-adjacent "**".
	patAdjacent := make([]string, 0, 21)
	for range 20 {
		patAdjacent = append(patAdjacent, "**")
	}
	patAdjacent = append(patAdjacent, "target.go")
	patInterleaved := []string{"**", "a", "**", "a", "**", "a", "**", "a", "**", "a", "**", "a", "**", "nope.go"}
	pathSegs := make([]string, 0, 31)
	for range 30 {
		pathSegs = append(pathSegs, "a")
	}
	pathSegs = append(pathSegs, "other.go")

	start := time.Now()
	if codefs.MatchGlobSegmentSlices(patAdjacent, pathSegs) {
		t.Fatal("expected mismatch for adjacent doublestars")
	}
	if codefs.MatchGlobSegmentSlices(patInterleaved, pathSegs) {
		t.Fatal("expected mismatch for interleaved doublestars")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("MatchGlobSegmentSlices took %v; DP backtracking bound broken", elapsed)
	}
}

func TestFallbackGrepModesAndContext(t *testing.T) {
	b := &stubBackend{
		name:   "mem",
		frozen: true,
		headFiles: map[string]codefs.FileBlob{
			"b.go": {
				Content: "line1\r\nfoo bar foo\r\nline3\r\nline4\r\nFOO baz\r\nline6\r\n",
				Size:    44,
			},
			"a/sub.go": {
				Content: "alpha\nbeta foo\ngamma\n",
				Size:    21,
			},
			"empty.go": {
				Content: "",
				Size:    0,
			},
			"bin_empty.dat": {
				Binary: true,
				Size:   10,
			},
			"bin_match.dat": {
				Content: "hdr\x00foo\x00tail",
				Size:    12,
				Binary:  true,
			},
			"bin_implicit.dat": {
				Content: "raw\x00foo\x00end",
				Size:    11,
			},
		},
		baseFiles: map[string]codefs.FileBlob{
			"old.go": {
				Content: "old foo here\n",
				Size:    13,
			},
		},
	}

	ctx := t.Context()

	// Content mode, case-sensitive.
	got, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: "foo"})
	if err != nil {
		t.Fatal(err)
	}
	want := []codefs.GrepMatch{
		{Path: "a/sub.go", Line: 2, Column: 6, Text: "beta foo", IsHit: true},
		{Path: "b.go", Line: 2, Column: 1, Text: "foo bar foo", IsHit: true},
		{Path: "bin_implicit.dat", Line: 1, Text: "[binary file matches]", IsHit: true, Binary: true},
		{Path: "bin_match.dat", Line: 1, Text: "[binary file matches]", IsHit: true, Binary: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("content matches:\ngot  %#v\nwant %#v", got, want)
	}

	// IgnoreCase + overlapping context windows on b.go (hits at line 2 and line 5, context 2 overlaps lines 3 and 4).
	gotCtx, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{
		Pattern:    "foo",
		Glob:       "b.go",
		IgnoreCase: true,
		Context:    2,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantCtx := []codefs.GrepMatch{
		{Path: "b.go", Line: 1, Text: "line1", IsHit: false},
		{Path: "b.go", Line: 2, Column: 1, Text: "foo bar foo", IsHit: true},
		{Path: "b.go", Line: 3, Text: "line3", IsHit: false},
		{Path: "b.go", Line: 4, Text: "line4", IsHit: false},
		{Path: "b.go", Line: 5, Column: 1, Text: "FOO baz", IsHit: true},
		{Path: "b.go", Line: 6, Text: "line6", IsHit: false},
	}
	if !reflect.DeepEqual(gotCtx, wantCtx) {
		t.Fatalf("context matches:\ngot  %#v\nwant %#v", gotCtx, wantCtx)
	}

	// Files mode.
	gotFiles, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: "foo", Mode: "files"})
	if err != nil {
		t.Fatal(err)
	}
	wantFiles := []codefs.GrepMatch{
		{Path: "a/sub.go", IsHit: true},
		{Path: "b.go", IsHit: true},
		{Path: "bin_implicit.dat", IsHit: true, Binary: true},
		{Path: "bin_match.dat", IsHit: true, Binary: true},
	}
	if !reflect.DeepEqual(gotFiles, wantFiles) {
		t.Fatalf("files mode:\ngot  %#v\nwant %#v", gotFiles, wantFiles)
	}

	// Count mode (b.go has two "foo" on line 2 plus "FOO" on line 5 -> 2 matching lines when IgnoreCase).
	gotCount, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: "foo", IgnoreCase: true, Mode: "count"})
	if err != nil {
		t.Fatal(err)
	}
	wantCount := []codefs.GrepMatch{
		{Path: "a/sub.go", IsHit: true, Count: 1},
		{Path: "b.go", IsHit: true, Count: 2},
		{Path: "bin_implicit.dat", IsHit: true, Binary: true, Count: 1},
		{Path: "bin_match.dat", IsHit: true, Binary: true, Count: 1},
	}
	if !reflect.DeepEqual(gotCount, wantCount) {
		t.Fatalf("count mode:\ngot  %#v\nwant %#v", gotCount, wantCount)
	}

	// Binary blobs with omitted Content must not false-positive even on match-all patterns.
	gotBinEmpty, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: ".*", Glob: "bin_empty.dat"})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotBinEmpty) != 0 {
		t.Fatalf("expected omitted-content binary blob to be skipped, got %#v", gotBinEmpty)
	}

	// Binary blobs with supplied Content must not match unrelated patterns.
	gotBinMiss, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: "nonexistent", Glob: "bin_match.dat"})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotBinMiss) != 0 {
		t.Fatalf("expected no match for unrelated pattern on binary blob, got %#v", gotBinMiss)
	}

	// Base side search.
	gotBase, err := codefs.FallbackGrep(ctx, b, true, codefs.GrepRequest{Pattern: "foo"})
	if err != nil {
		t.Fatal(err)
	}
	wantBase := []codefs.GrepMatch{
		{Path: "old.go", Line: 1, Column: 5, Text: "old foo here", IsHit: true},
	}
	if !reflect.DeepEqual(gotBase, wantBase) {
		t.Fatalf("base matches:\ngot  %#v\nwant %#v", gotBase, wantBase)
	}
}

func TestFallbackGrepErrorsAndEdgeCases(t *testing.T) {
	ctx := t.Context()

	if _, err := codefs.FallbackGrep(ctx, nil, false, codefs.GrepRequest{Pattern: "a"}); err == nil {
		t.Fatal("expected error for nil backend")
	}

	b := &stubBackend{
		headFiles: map[string]codefs.FileBlob{
			"keep.go": {Content: "hello\n", Size: 6},
		},
		// Over-returning backend with duplicate and non-existent entry.
		headList: []string{"", "keep.go", "keep.go", "vanished.go", "other.txt"},
	}

	_, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: "[unclosed"})
	if err == nil {
		t.Fatal("expected error for invalid regex")
	}
	for _, wantSub := range []string{
		`invalid regular expression "[unclosed"`,
		"grep uses extended regex",
		`escape literal metacharacters such as \(, \[, \{, \., or \+`,
	} {
		if !strings.Contains(err.Error(), wantSub) {
			t.Fatalf("invalid regex error %q missing %q", err.Error(), wantSub)
		}
	}

	// Vanished file (os.ErrNotExist) is skipped; glob filters out other.txt; duplicates collapsed.
	got, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: "hello", Glob: "*.go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "keep.go" {
		t.Fatalf("unexpected matches: %#v", got)
	}

	// Non-NotExist read error must propagate.
	sentinel := errors.New("backend failure")
	b.readErr = map[string]error{"keep.go": sentinel}
	if _, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: "hello", Glob: "*.go"}); !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}

	// FindFiles error must propagate.
	b.readErr = nil
	b.findErr = sentinel
	if _, err := codefs.FallbackGrep(ctx, b, false, codefs.GrepRequest{Pattern: "hello"}); !errors.Is(err, sentinel) {
		t.Fatalf("expected find error, got %v", err)
	}

	// Canceled context must fail immediately.
	b.findErr = nil
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := codefs.FallbackGrep(canceledCtx, b, false, codefs.GrepRequest{Pattern: "hello"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
