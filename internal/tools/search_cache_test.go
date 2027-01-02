package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/layerfs"
)

type searchBackend struct {
	*minimalBackend
	finds, greps, bases atomic.Int32
	live, fail          bool
}

func (b *searchBackend) IsFrozen() bool { return !b.live }

func (b *searchBackend) FindFiles(ctx context.Context, glob string) ([]string, error) {
	b.finds.Add(1)
	return b.minimalBackend.FindFiles(ctx, glob)
}

func (b *searchBackend) Grep(ctx context.Context, req GrepRequest) ([]GrepMatch, error) {
	b.greps.Add(1)
	if b.fail {
		return nil, errors.New("transient failure")
	}
	return testFallbackGrep(ctx, b, false, req)
}

func (b *searchBackend) GrepBase(ctx context.Context, req GrepRequest) ([]GrepMatch, error) {
	b.bases.Add(1)
	return testFallbackGrep(ctx, b, true, req)
}

func testFallbackGrep(ctx context.Context, b codefs.Backend, base bool, req GrepRequest) ([]GrepMatch, error) {
	pattern := req.Pattern
	if req.IgnoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	re.Longest()
	glob := req.Glob
	if glob == "" {
		glob = "**/*"
	}
	var rawFiles []string
	if base {
		rawFiles, err = b.FindBaseFiles(ctx, glob)
	} else {
		rawFiles, err = b.FindFiles(ctx, glob)
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, p := range rawFiles {
		if p == "" || (req.ExcludePath != nil && req.ExcludePath(p)) {
			continue
		}
		if req.Glob != "" && !codefs.MatchGlobSegments(req.Glob, p) {
			continue
		}
		files = append(files, p)
	}
	slices.Sort(files)
	files = slices.Compact(files)
	var matches []GrepMatch
	for _, rel := range files {
		var blob FileBlob
		if base {
			blob, err = b.ReadBase(ctx, rel)
		} else {
			blob, err = b.ReadHead(ctx, rel)
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(blob.Content, "\r\n", "\n"), "\n"), "\n")
		for i, line := range lines {
			if loc := re.FindStringIndex(line); loc != nil {
				matches = append(matches, GrepMatch{Path: rel, Line: i + 1, Column: loc[0] + 1, Text: line, IsHit: true})
			}
		}
	}
	return matches, nil
}

func newSearchBackend() *searchBackend {
	return &searchBackend{minimalBackend: &minimalBackend{
		head: map[string]string{"a.go": "marker A\nmarker B\n", "b.go": "marker C\n"},
		base: map[string]string{"old.go": "marker old\n"},
	}}
}

func TestSparseVisibleGrepNeverExpandsPastPageBudget(t *testing.T) {
	var units []grepUnit
	for i := 1; i <= 90; i++ {
		line := i * 2
		entry := grepEntry{path: "a", line: line, match: true, inDiff: i%9 != 0}
		units = append(units, grepUnit{path: "a", line: line, entries: []grepEntry{entry}})
	}
	got := renderGrepContent(grepOptions{maxResults: 100, contextExplicit: true}, units, nil, 630)
	if !strings.Contains(got, "showing 90") || !strings.Contains(got, ":180:") || strings.Contains(got, "truncated") {
		t.Fatalf("claimed a complete page but dropped the tail: %s", got)
	}
}

func TestVisibleGrepCacheSeparatesDiffViews(t *testing.T) {
	const path = "pkg/long-table.go"
	var lines []string
	shown := make(map[int]string)
	for i := 1; i <= 30; i++ {
		l := fmt.Sprintf("entry %02d with enough payload to make long searches repetitive", i)
		lines = append(lines, l)
		if i >= 3 && i <= 25 {
			shown[i] = l
		}
	}
	shown[13] = "another version"
	b := newSearchBackend()
	b.head = map[string]string{path: strings.Join(lines, "\n") + "\n"}
	b.base = b.head
	env := Env{FS: b, Base: "rev", VisibleHead: map[string]map[int]string{path: shown}}.WithReadCache()
	const args = `{"pattern":"entry","context":0,"max_results":25}`
	got := callTool(t, env, "grep", args)
	for _, want := range []string{"Found 30 matches", "Use offset=25", lines[0], lines[12], "[Matches in diff at head lines 3-12]", "[Matches in diff at head lines 14-25]"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, lines[4]) || strings.Contains(got, lines[26]) {
		t.Fatalf("repeated an abbreviated row or crossed a page: %s", got)
	}
	full := env
	full.VisibleHead = nil
	other := env
	other.VisibleHead = map[string]map[int]string{path: {1: lines[0]}}
	for _, view := range []Env{full, other} {
		plain := callTool(t, view, "grep", args)
		if strings.Count(plain, "entry ") != 25 || !strings.Contains(plain, "Use offset=25") || strings.Contains(plain, "[Matches in diff") {
			t.Fatalf("wrong diff view: %s", plain)
		}
	}
	if again := callTool(t, env, "grep", args); again != got || b.greps.Load() != 3 {
		t.Fatalf("view cache misses: %d", b.greps.Load())
	}
	if base := callTool(t, env, "grep", `{"pattern":"entry","context":0,"base":true}`); strings.Count(base, "entry ") != 30 || strings.Contains(base, "[Matches in diff") {
		t.Fatalf("base must be verbatim: %s", base)
	}
}

func TestFrozenSearchCacheSharedAndScoped(t *testing.T) {
	b := newSearchBackend()
	env := Env{FS: b}.WithReadCache()
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			out, err := env.grep(t.Context(), json.RawMessage(`{"pattern":"marker"}`))
			if err != nil || !strings.Contains(out, "marker A") {
				t.Errorf("grep: %q, %v", out, err)
			}
		})
	}
	wg.Wait()
	callTool(t, env, "grep", `{"ignore_case":false,"pattern":"marker","mode":"content"}`)
	if n := b.greps.Load(); n != 1 {
		t.Fatalf("identical queries reached backend %d times", n)
	}
	for _, a := range []string{`{"pattern":"marker","offset":1}`, `{"pattern":"marker","context":0}`, `{"pattern":"marker","mode":"count"}`} {
		callTool(t, env, "grep", a)
	}
	if n := b.greps.Load(); n != 4 {
		t.Fatalf("distinct queries: %d", n)
	}
	for range 2 {
		if out := callTool(t, env, "grep", `{"pattern":"marker","base":true}`); !strings.Contains(out, "marker old") {
			t.Fatalf("base query shared head: %q", out)
		}
	}
	if n := b.bases.Load(); n != 1 {
		t.Fatalf("base queries: %d", n)
	}
	before := b.finds.Load()
	for range 2 {
		if out := callTool(t, env, "find_files", `{"glob":"*.go"}`); out != "a.go\nb.go\n" {
			t.Fatalf("paths %q", out)
		}
	}
	if n := b.finds.Load() - before; n != 1 {
		t.Fatalf("identical find: %d", n)
	}
	env.SensitivePaths = []string{"a.go"}
	if out := callTool(t, env, "grep", `{"pattern":"marker"}`); strings.Contains(out, "marker A") || !strings.Contains(out, "marker C") {
		t.Fatalf("sensitive scope reused: %q", out)
	}
	if out := callTool(t, env, "find_files", `{"glob":"*.go"}`); out != "b.go\n" {
		t.Fatalf("sensitive paths: %q", out)
	}
}

func TestGrepStartFailureAndCancellationAreNotMisses(t *testing.T) {
	dir, rev := treeCacheFixture(t, 2)
	frozen := Env{FS: NewGitTreeBackend(dir, rev, rev, nil)}.WithReadCache()
	local := NewLocalBackend(dir, dir, rev, false, nil)
	req := GrepRequest{Pattern: "Example1"}
	args := json.RawMessage(`{"pattern":"Example1"}`)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, backend := range []codefs.Backend{local, frozen.FS} {
		if _, err := backend.Grep(cancelled, req); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled grep returned %v", err)
		}
	}
	t.Run("missing git", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if _, err := local.Grep(t.Context(), req); err == nil || err.Error() == "" {
			t.Errorf("expected local start failure, got %v", err)
		}
		if page, err := frozen.grep(t.Context(), args); err == nil || err.Error() == "" {
			t.Errorf("expected git tree start failure, got %q, %v", page, err)
		}
	})
	if page, err := frozen.grep(t.Context(), args); err != nil || !strings.Contains(page, "Example1") {
		t.Fatalf("start failure cached as no matches: %q, %v", page, err)
	}
	if page, err := frozen.grep(t.Context(), json.RawMessage(`{"pattern":"absent"}`)); err != nil || !strings.Contains(page, "No matches") {
		t.Fatalf("expected a genuine miss, got %q, %v", page, err)
	}
}

func TestLayerSearchRecoversFromLiveFallback(t *testing.T) {
	dir, base := treeCacheFixture(t, 2)
	writeFile(t, dir, "pkg/live_only.go", "package pkg\n// live needle\n")
	down := true
	var baseCalls int
	snap := &layerfs.Snapshot{
		Backend: "layerfs", GitDir: dir, Project: "p", BaseSHA: base, Base: "base", Head: "work",
		Client: layerStub(func(args []string) (string, error) {
			if args[3] == "base" {
				baseCalls++
			} else if down {
				return "", errors.New("outage")
			}
			switch args[1] {
			case "glob":
				return `{"items":[{"type":"file","path":"/pkg/frozen.go"}]}`, nil
			case "grep":
				return `{"items":[{"path":"/pkg/frozen.go","line":1,"text":"frozen needle"}]}`, nil
			}
			return "", fmt.Errorf("unexpected call %v", args)
		}),
	}
	fs := NewLayerFSBackend(snap, NewLocalBackend(dir, dir, base, true, nil), dir, nil)
	env := Env{RepoDir: dir, MainDir: dir, Base: base, FS: fs}.WithReadCache()
	queries := map[string]string{"find_files": `{"glob":"**/*.go"}`, "grep": `{"pattern":"needle","context":0}`}
	for tool, args := range queries {
		if got := callTool(t, env, tool, args); !strings.Contains(got, "live_only.go") {
			t.Fatalf("%s did not use live fallback: %q", tool, got)
		}
	}
	down = false
	for tool, args := range queries {
		if got := callTool(t, env, tool, args); !strings.Contains(got, "frozen.go") || strings.Contains(got, "live_only.go") {
			t.Errorf("%s retained live fallback: %q", tool, got)
		}
	}
	for range 2 {
		callTool(t, env, "find_files", `{"glob":"**/*.go","base":true}`)
	}
	if baseCalls != 1 {
		t.Errorf("pinned base searches: %d", baseCalls)
	}
}

func TestPinnedGitSearchSeparatesSystemDependencyResults(t *testing.T) {
	isolateDepCacheEnv(t)
	dir, base := treeCacheFixture(t, 2)
	modCache, cargoHome := t.TempDir(), t.TempDir()
	t.Setenv("GOMODCACHE", modCache)
	t.Setenv("CARGO_HOME", cargoHome)
	writeFile(t, dir, "go.mod", "module example.com/root\n\nrequire example.com/library v1.0.0\n")
	writeFile(t, dir, "Cargo.lock", `version = 3

[[package]]
name = "serde"
version = "1.0.210"
source = "registry+https://github.com/rust-lang/crates.io-index"
`)
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "pin dependencies")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	env := Env{RepoDir: dir, MainDir: dir, Base: base, FS: NewGitTreeBackend(dir, base, head, nil)}.WithReadCache()
	for _, tc := range []struct{ root, physical, logical, ext string }{
		{modCache, "example.com/library@v1.0.0/", "gomod/example.com/library/", ".go"},
		{cargoHome, "registry/src/index.crates.io-6f17d22bba15001f/serde-1.0.210/src/", "cargo/serde/src/", ".rs"},
	} {
		writeFile(t, tc.root, tc.physical+"first"+tc.ext, "// marker from dependency\n")
		result := runTreeReads(t, t.Context(), env, "read_file", []string{"go.mod", "Cargo.lock", tc.logical + "first" + tc.ext})[2].ToolResult
		if result.IsError || !strings.Contains(result.Content, "[system cache:") || !strings.Contains(result.Content, "marker from dependency") {
			t.Fatalf("missing dependency origin after grouped Git read: %.250s", result.Content)
		}
		for _, added := range []bool{false, true} {
			if added {
				writeFile(t, tc.root, tc.physical+"second"+tc.ext, "// marker from dependency\n")
			}
			for name, args := range map[string]string{
				"find_files": fmt.Sprintf(`{"glob":"%s*%s"}`, tc.logical, tc.ext),
				"grep":       fmt.Sprintf(`{"pattern":"marker","glob":"%s*%s"}`, tc.logical, tc.ext),
			} {
				out := callTool(t, env, name, args)
				if !strings.Contains(out, "first"+tc.ext) || strings.Contains(out, "second"+tc.ext) != added {
					t.Errorf("%s added=%t: %.300s", name, added, out)
				}
			}
		}
	}
}

func TestSearchCacheTracksMovingGitRefs(t *testing.T) {
	dir, _ := treeCacheFixture(t, 2)
	env := Env{FS: NewGitTreeBackend(dir, "HEAD", "HEAD", nil)}.WithReadCache()
	for _, want := range []bool{false, true} {
		if want {
			writeFile(t, dir, "pkg/new.go", "package pkg\n// recent needle\n")
			gitRun(t, dir, "add", ".")
			gitRun(t, dir, "commit", "-m", "move head")
		}
		for _, base := range []bool{false, true} {
			for name, args := range map[string]string{
				"find_files": fmt.Sprintf(`{"glob":"**/*.go","base":%t}`, base),
				"grep":       fmt.Sprintf(`{"pattern":"needle","base":%t}`, base),
			} {
				if out := callTool(t, env, name, args); strings.Contains(out, "new.go") != want {
					t.Errorf("%s base=%t want new=%t: %q", name, base, want, out)
				}
			}
		}
	}
}

func TestFrozenSearchCacheBypassesLiveAndFailures(t *testing.T) {
	b := newSearchBackend()
	env := Env{FS: b}.WithReadCache()
	args := json.RawMessage(`{"pattern":"marker"}`)
	b.fail = true
	if _, err := env.grep(t.Context(), args); err == nil {
		t.Fatal("expected transient failure")
	}
	b.fail = false
	for range 2 {
		if _, err := env.grep(t.Context(), args); err != nil {
			t.Fatal(err)
		}
	}
	if n := b.greps.Load(); n != 2 {
		t.Fatalf("expected a retry then hit, got %d backend calls", n)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := env.grep(ctx, args); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled hit: %v", err)
	}
	b.live = true
	for range 2 {
		if _, err := env.grep(t.Context(), args); err != nil {
			t.Fatal(err)
		}
	}
	if n := b.greps.Load(); n != 4 {
		t.Fatalf("live search incorrectly cached: %d", n)
	}
}

type strictSearchBackend struct {
	*searchBackend
	err error
}

func (b *strictSearchBackend) Bind(context.CancelCauseFunc) func() { return func() {} }
func (b *strictSearchBackend) Err() error                          { return b.err }
func (b *strictSearchBackend) CloneIsolated() codefs.Backend       { return newSearchBackend() }

func TestFrozenSearchCacheLimitsAndStrictFailure(t *testing.T) {
	b := &strictSearchBackend{searchBackend: newSearchBackend()}
	env := Env{FS: b, MainDir: t.TempDir()}.WithReadCache()
	key := searchKey{grepOptions: grepOptions{pattern: "marker"}}
	var calls atomic.Int32
	load := func(context.Context) (string, error) { calls.Add(1); return "value", nil }
	check := func(env Env, key searchKey, want int32) {
		t.Helper()
		for range 2 {
			if out, err := env.cachedSearch(t.Context(), key, load); err != nil || out != "value" {
				t.Fatalf("page: %q, %v", out, err)
			}
		}
		if calls.Load() != want {
			t.Fatalf("loads = %d, want %d", calls.Load(), want)
		}
	}
	check(env, key, 1)
	short := env
	short.OutputCap = 10
	check(short, key, 2)
	deps := key
	deps.glob = "vendor/**/*.go"
	check(env, deps, 4)
	large := key
	large.pattern = strings.Repeat("x", maxSearchKey+1)
	check(env, large, 6)
	huge := strings.Repeat("x", maxSearchPage+1)
	for range 2 {
		out, err := env.cachedSearch(t.Context(), searchKey{find: true}, func(context.Context) (string, error) { calls.Add(1); return huge, nil })
		if out != huge || err != nil {
			t.Fatalf("large page was not delivered, length %d, %v", len(out), err)
		}
	}
	if calls.Load() != 8 {
		t.Fatal("oversized output was retained")
	}
	for i := range maxSearchEntries + 10 {
		if _, err := env.cachedSearch(t.Context(), searchKey{grepOptions: grepOptions{pattern: fmt.Sprint(i)}}, load); err != nil {
			t.Fatal(err)
		}
	}
	if len(env.cache.search.pages) != maxSearchEntries || env.cache.search.size > maxSearchBytes {
		t.Fatal("cache exceeded its bounds")
	}
	b.err = errors.New("strict snapshot no longer usable")
	if _, err := env.cachedSearch(t.Context(), key, load); !errors.Is(err, b.err) {
		t.Fatalf("cached hit hid a sticky failure: %v", err)
	}
}

func BenchmarkFrozenGitSearch(b *testing.B) {
	dir, rev := treeCacheFixture(b, 120)
	newEnv := func() Env { return Env{FS: NewGitTreeBackend(dir, rev, rev, nil)}.WithReadCache() }
	for _, reuse := range []bool{false, true} {
		b.Run(fmt.Sprintf("reuse=%v", reuse), func(b *testing.B) {
			env := newEnv()
			search := func() {
				if !reuse {
					env = newEnv()
				}
				out, err := env.grep(b.Context(), json.RawMessage(`{"pattern":"Example11","glob":"**/*.go"}`))
				if err != nil || !strings.Contains(out, "Example119") {
					b.Fatalf("grep %q, %v", out, err)
				}
				out, err = env.findFiles(b.Context(), json.RawMessage(`{"glob":"**/*.go"}`))
				if err != nil || !strings.Contains(out, "file119.go") {
					b.Fatalf("find %q, %v", out, err)
				}
			}
			search()
			b.ReportAllocs()
			for b.Loop() {
				search()
			}
		})
	}
}
