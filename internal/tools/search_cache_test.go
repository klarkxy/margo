package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/codefs"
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
	return codefs.FallbackGrep(ctx, b, false, req)
}

func (b *searchBackend) GrepBase(ctx context.Context, req GrepRequest) ([]GrepMatch, error) {
	b.bases.Add(1)
	return codefs.FallbackGrep(ctx, b, true, req)
}

func newSearchBackend() *searchBackend {
	return &searchBackend{minimalBackend: &minimalBackend{
		head: map[string]string{"a.go": "marker A\nmarker B\n", "b.go": "marker C\n"},
		base: map[string]string{"old.go": "marker old\n"},
	}}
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
	local := NewLocalBackend(dir, dir, rev, false, nil).(codefs.Searcher)
	req := GrepRequest{Pattern: "Example1"}
	args := json.RawMessage(`{"pattern":"Example1"}`)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, backend := range []codefs.Searcher{local, frozen.FS.(codefs.Searcher)} {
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
