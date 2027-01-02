package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/layerfs"
)

type layerStub func([]string) (string, error)

func (s layerStub) Call(_ context.Context, _ []byte, out any, args ...string) error {
	reply, err := s(args)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(reply), out)
}

func TestToolOutputIsDeterministicAcrossSnapshots(t *testing.T) {
	dir := initRepo(t)
	gitRun(t, dir, "config", "core.autocrlf", "false")
	const old = "package p\nfunc Old() {}\n"
	const head = "package p\nfunc Needle() {}\n// needle\n"
	writeFile(t, dir, "a.go", old)
	writeFile(t, dir, "z.go", "package p\n")
	writeFile(t, dir, "private.go", "needle secret\n")
	writeFile(t, dir, ".env", "needle hidden\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	writeFile(t, dir, "a.go", head)
	gitRun(t, dir, "commit", "-am", "head")
	sha := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	env := Env{RepoDir: dir, Base: base, SensitivePaths: []string{"PRIVATE.go"}, OutputCap: 220}
	cases := []struct{ name, args string }{
		{"read_file", `{"path":"a.go","start_line":2}`},
		{"read_file", `{"path":"a.go","outline":true}`},
		{"read_base_file", `{"path":"a.go"}`},
		{"grep", `{"pattern":"needle","glob":"**/*.go","ignore_case":true,"context":1,"max_results":1}`},
		{"grep", `{"pattern":"needle","ignore_case":true,"mode":"files"}`},
		{"grep", `{"pattern":"needle","ignore_case":true,"mode":"count"}`},
		{"find_files", `{"glob":"**/*"}`},
		{"git_log", `{"path":"a.go"}`},
		{"blame", `{"path":"a.go","start_line":2,"end_line":0}`},
		{"file_stats", `{"path":"a.go","start_line":1}`},
		{"read_files", `{"files":[{"path":"a.go"},{"path":"a.go","base":true},{"path":"z.go","base":true}]}`},
	}
	want := make([]string, len(cases))
	for i, c := range cases {
		want[i] = callTool(t, env, c.name, c.args)
	}
	writeFile(t, dir, "a.go", "unreviewed\n")
	writeFile(t, dir, "extra.go", "needle\n")
	gitRun(t, dir, "commit", "-am", "unreviewed")

	// Zero-disk git-tree backend must produce byte-identical tool output.
	gitTreeEnv := env
	gitTreeEnv.FS = NewGitTreeBackend(dir, base, sha, env.SensitivePaths)
	for i, c := range cases {
		if got := callTool(t, gitTreeEnv, c.name, c.args); got != want[i] {
			t.Errorf("git-tree %s %s got %q want %q", c.name, c.args, got, want[i])
		}
	}

	stub := layerStub(func(a []string) (string, error) {
		switch a[1] {
		case "read":
			data := head
			if a[3] == "base" {
				data = old
			}
			if a[4] == "/z.go" {
				data = "package p\n"
			}
			return fmt.Sprintf(`{"text":%q,"size":%d}`, data, len(data)), nil
		case "glob":
			if slices.Contains(a, "--cursor") {
				return `{"items":[{"path":"/a.go","type":"file"},{"path":"/.env","type":"file"}]}`, nil
			}
			return `{"items":[{"path":"/z.go","type":"file"},{"path":"/private.go","type":"file"},{"path":"/escape/../a.go","type":"file"},{"path":"/link","type":"symlink"}],"next_cursor":"more"}`, nil
		case "grep":
			if slices.Contains(a, "--count") {
				return `{"items":[{"path":"/a.go","count":2}]}`, nil
			}
			if slices.Contains(a, "--files-only") {
				return `{"items":[{"path":"/a.go"}]}`, nil
			}
			if !slices.Contains(a, "--include") || !slices.Contains(a, "-i") || !slices.Contains(a, "-C") {
				return "", fmt.Errorf("bad grep args %q", a)
			}
			return `{"items":[{"path":"/a.go","line":3,"text":"// needle"},{"path":"/a.go","line":2,"text":"func Needle() {}","context":true},{"path":"/private.go","line":1,"text":"secret"},{"path":"/a.go","line":1,"text":"package p","context":true},{"path":"/a.go","line":2,"text":"func Needle() {}"}]}`, nil
		}
		return "", fmt.Errorf("unexpected request %q", a)
	})
	for _, mode := range []string{"layerfs-strict", "layerfs"} {
		s := &layerfs.Snapshot{Backend: mode, Client: stub, Project: "s/p", Head: "head", Base: "base", GitDir: dir, HeadSHA: sha, BaseSHA: base}
		var fallback codefs.Backend
		if mode != "layerfs-strict" {
			s.Client = layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: "Busy"} })
			fallback = NewGitTreeBackend(dir, base, sha, env.SensitivePaths)
		}
		env.FS = NewLayerFSBackend(s, fallback, dir, env.SensitivePaths)
		for i, c := range cases {
			if got := callTool(t, env, c.name, c.args); got != want[i] {
				t.Errorf("%s %s %s got %q want %q", mode, c.name, c.args, got, want[i])
			}
		}
		if s.Err() != nil {
			t.Fatal(s.Err())
		}
	}
}

func TestLayerExternalSnapshots(t *testing.T) {
	s := &layerfs.Snapshot{Project: "s/p", Head: "dev", Base: "main", HeadSHA: "head1234", BaseSHA: "base1234", Backend: "layerfs-strict"}
	s.Client = layerStub(func(a []string) (string, error) {
		pin := "head1234"
		if a[3] == "main" {
			pin = "base1234"
		}
		if i := slices.Index(a, "--at"); i < 0 || a[i+1] != pin {
			return "", fmt.Errorf("missing pin: %q", a)
		}
		switch a[1] {
		case "read":
			if a[4] == "/b.bin" {
				return `{"text":null,"binary":true,"size":142}`, nil
			}
			if a[3] == "main" {
				return `{"text":"base","size":4}`, nil
			}
			if slices.Contains(a, "--line") {
				return `{"text":"two\n","size":8}`, nil
			}
			return `{"text":"one\n","size":8,"next_line":2,"commit":"head1234"}`, nil
		case "history":
			return `{"items":[{"commit":"abcdef12345678","message":"edit\nbody"},{"commit":"def","change":"added"}]}`, nil
		case "blame":
			return `{"ranges":[{"start":2,"end":2,"commit":"abc"}],"commits":[{"commit":"abc"}]}`, nil
		}
		return "", fmt.Errorf("unexpected request %q", a)
	})
	env := Env{FS: NewLayerFSBackend(s, nil, "", nil)}
	for _, c := range []struct{ name, args, want string }{
		{"git_log", `{"path":"a"}`, "abcdef123456 edit\ndef added\n"},
		{"blame", `{"path":"a","start_line":2,"end_line":0}`, "abc (LayerFS 2) two\n"},
		{"file_stats", `{"path":"b.bin"}`, "b.bin: binary file, 142 bytes\n"},
		{"read_files", `{"files":[{"path":"a","base":true},{"path":"b","base":true}]}`, "base version of b"},
	} {
		if got := callTool(t, env, c.name, c.args); !strings.Contains(got, c.want) {
			t.Errorf("%s got %q", c.name, got)
		}
	}
	if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"b.bin"}`)); err == nil || s.Err() != nil {
		t.Fatalf("binary read = %v, failure %v", err, s.Err())
	}
}

func TestLayerBinaryGrepAndDependencyFallback(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "vendor/pkg/lib.js", "needle base\n")
	writeFile(t, dir, "asset.bin", "\x00needle\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	gitRun(t, dir, "rm", "-r", "vendor")
	gitRun(t, dir, "commit", "-m", "remove")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	stub := layerStub(func(a []string) (string, error) {
		if a[1] == "grep" {
			return `{"items":[],"skipped_binary":1}`, nil
		}
		return "", &layerfs.Error{Code: "NotFound"}
	})
	env := Env{RepoDir: dir, Base: base}
	snap := &layerfs.Snapshot{Backend: "layerfs", Client: stub, GitDir: dir, Base: "base", Head: "head", BaseSHA: base, HeadSHA: head}
	snapshot := env
	snapshot.FS = NewLayerFSBackend(snap, NewGitTreeBackend(dir, base, head, nil), "", nil)
	for _, c := range []struct{ name, args string }{
		{"read_file", `{"path":"vendor/pkg/lib.js"}`},
		{"find_files", `{"glob":"vendor/**/*.js"}`},
		{"grep", `{"pattern":"needle","glob":"vendor/**/*.js"}`},
		{"grep", `{"pattern":"needle","mode":"count"}`},
		{"grep", `{"pattern":"needle"}`},
	} {
		want := callTool(t, env, c.name, c.args)
		if got := callTool(t, snapshot, c.name, c.args); got != want {
			t.Errorf("%s %s got %q want %q", c.name, c.args, got, want)
		}
	}
	mainDir := t.TempDir()
	writeFile(t, mainDir, "vendor/pkg/lib.js", "installed\n")
	snapshot.MainDir = mainDir
	snapshot.FS = NewLayerFSBackend(snap, NewGitTreeBackend(dir, base, head, nil), mainDir, nil)
	if got := callTool(t, snapshot, "read_file", `{"path":"vendor/pkg/lib.js"}`); !strings.Contains(got, "installed") {
		t.Fatal(got)
	}
}

func TestLayerExternalInitialCommitHasNoBase(t *testing.T) {
	calls := 0
	s := &layerfs.Snapshot{Head: "main", Base: "main", HeadSHA: "head1234", Client: layerStub(func([]string) (string, error) { calls++; return `{"text":"head","size":4}`, nil })}
	lb := NewLayerFSBackend(s, nil, "", nil)
	got, err := All(Env{FS: lb})[1].Call(t.Context(), json.RawMessage(`{"path":"a"}`))
	if err == nil || got != "" {
		t.Fatalf("initial commit base returned %q, %v", got, err)
	}
	if line, ok := lb.(codefs.QuickPeeker).PeekFirstNonBlankLine(t.Context(), "a", true); ok || line != "" {
		t.Fatalf("initial commit base peek returned %q, %v", line, ok)
	}
	if calls != 0 {
		t.Fatalf("initial commit base should not invoke LayerFS client, got %d calls", calls)
	}
}

func TestLayerSnapshotSafetyAndStrictFailure(t *testing.T) {
	failure := &layerfs.Error{Code: "Busy"}
	calls := 0
	s := &layerfs.Snapshot{Backend: "layerfs-strict", Head: "dev", Client: layerStub(func(a []string) (string, error) { calls++; return "", failure })}
	env := Env{FS: NewLayerFSBackend(s, nil, "", []string{"private.go"}), SensitivePaths: []string{"private.go"}}
	read := All(env)[0]
	for _, p := range []string{".env.local", "a/.git/config", "../outside", "PRIVATE.go"} {
		if AllowedSnapshotPath(p, env.SensitivePaths) {
			t.Fatal(p)
		}
		if _, err := read.Call(t.Context(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, p))); !isPolicyError(err) {
			t.Errorf("%s: %v", p, err)
		}
	}
	if calls != 0 || !AllowedSnapshotPath("a.go", env.SensitivePaths) {
		t.Fatal("unexpected path filtering")
	}
	_, err := read.Call(t.Context(), json.RawMessage(`{"path":"a.go"}`))
	if !errors.Is(err, failure) || !errors.Is(s.Err(), failure) {
		t.Fatalf("got %v, recorded %v", err, s.Err())
	}
}

// minimalBackend implements ONLY codefs.Backend (no Searcher, HistoryProvider,
// Preloader, StrictController, or QuickPeeker) to verify fallback paths.
type minimalBackend struct {
	head map[string]string
	base map[string]string
}

func (m *minimalBackend) Name() string { return "minimal" }
func (m *minimalBackend) Identity() codefs.Identity {
	return codefs.Identity{Backend: "minimal", Base: "base-rev", Head: "head-rev", External: true}
}
func (m *minimalBackend) IsFrozen() bool { return true }
func (m *minimalBackend) ReadHead(_ context.Context, rel string) (codefs.FileBlob, error) {
	v, ok := m.head[rel]
	if !ok {
		return codefs.FileBlob{}, os.ErrNotExist
	}
	return codefs.FileBlob{Content: v, Size: int64(len(v))}, nil
}
func (m *minimalBackend) ReadBase(_ context.Context, rel string) (codefs.FileBlob, error) {
	v, ok := m.base[rel]
	if !ok {
		return codefs.FileBlob{}, os.ErrNotExist
	}
	return codefs.FileBlob{Content: v, Size: int64(len(v))}, nil
}
func (m *minimalBackend) FindFiles(_ context.Context, glob string) ([]string, error) {
	var out []string
	for k := range m.head {
		if codefs.MatchGlobSegments(glob, k) {
			out = append(out, k)
		}
	}
	return out, nil
}
func (m *minimalBackend) FindBaseFiles(_ context.Context, glob string) ([]string, error) {
	var out []string
	for k := range m.base {
		if codefs.MatchGlobSegments(glob, k) {
			out = append(out, k)
		}
	}
	return out, nil
}
func (m *minimalBackend) Grep(ctx context.Context, req GrepRequest) ([]GrepMatch, error) {
	return testFallbackGrep(ctx, m, false, req)
}
func (m *minimalBackend) GrepBase(ctx context.Context, req GrepRequest) ([]GrepMatch, error) {
	return testFallbackGrep(ctx, m, true, req)
}

func TestCodeFSFallbackGrepAndMissingHistory(t *testing.T) {
	mock := &minimalBackend{
		head: map[string]string{
			"a.go":   "package p\nfunc FindMe() {}\n",
			"b.txt":  "nothing here\nfindme lowercase\n",
			"sec.go": "FindMe secret\n",
		},
		base: map[string]string{
			"a.go": "package p\nfunc OldMe() {}\n",
		},
	}
	env := Env{FS: mock, SensitivePaths: []string{"sec.go"}}

	// Head grep falls back to codefs.FallbackGrep and respects sensitive paths.
	out := callTool(t, env, "grep", `{"pattern":"FindMe","ignore_case":true}`)
	if !strings.Contains(out, "a.go:2:func FindMe() {}") || !strings.Contains(out, "b.txt:2:findme lowercase") || strings.Contains(out, "sec.go") {
		t.Fatalf("fallback head grep: %q", out)
	}

	// Base grep falls back to codefs.FallbackGrep and preserves base headers.
	baseOut := callTool(t, env, "grep", `{"pattern":"OldMe","base":true}`)
	if !strings.Contains(baseOut, "SIDE: base\nREVISION: base-rev\n") || !strings.Contains(baseOut, "a.go:2:func OldMe() {}") {
		t.Fatalf("fallback base grep: %q", baseOut)
	}

	// History tools return clear unsupported error when backend lacks HistoryProvider.
	for _, tc := range []struct {
		index int
		name  string
		args  string
	}{
		{4, "git_log", `{"path":"a.go"}`},
		{5, "blame", `{"path":"a.go","start_line":1,"end_line":2}`},
	} {
		_, err := All(env)[tc.index].Call(t.Context(), json.RawMessage(tc.args))
		if err == nil || !strings.Contains(err.Error(), "not supported") {
			t.Errorf("%s expected unsupported error, got %v", tc.name, err)
		}
	}
}

func TestQuickPeekerAndStrictCloneIsolation(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "foo.m", "\n  \n#import <Foundation/Foundation.h>\n")
	writeFile(t, dir, ".env", "SECRET=1\n")
	gitRun(t, dir, "add", "-f", "foo.m", ".env")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	writeFile(t, dir, "foo.m", "\n% matlab comment\nfunction y = foo(x)\n")
	gitRun(t, dir, "commit", "-am", "head")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	local := NewLocalBackend(dir, dir, base, true, nil)
	qp := local.(codefs.QuickPeeker)
	if line, ok := qp.PeekFirstNonBlankLine(t.Context(), "foo.m", false); !ok || line != "% matlab comment" {
		t.Fatalf("local head peek = %q, %v", line, ok)
	}
	if line, ok := qp.PeekFirstNonBlankLine(t.Context(), "foo.m", true); !ok || line != "#import <Foundation/Foundation.h>" {
		t.Fatalf("local base peek = %q, %v", line, ok)
	}
	if _, ok := qp.PeekFirstNonBlankLine(t.Context(), ".env", false); ok {
		t.Fatal("local peek allowed denied .env")
	}

	// Symlink pointing outside repo must fail closed in local QuickPeeker.
	outside := filepath.Join(t.TempDir(), "escape.m")
	if err := os.WriteFile(outside, []byte("#import <UIKit/UIKit.h>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape.m")); err == nil {
		if _, ok := qp.PeekFirstNonBlankLine(t.Context(), "escape.m", false); ok {
			t.Fatal("local peek followed escaping symlink")
		}
	}

	gt := NewGitTreeBackend(dir, base, head, nil)
	gqp := gt.(codefs.QuickPeeker)
	if line, ok := gqp.PeekFirstNonBlankLine(t.Context(), "foo.m", false); !ok || line != "% matlab comment" {
		t.Fatalf("git-tree head peek = %q, %v", line, ok)
	}
	if line, ok := gqp.PeekFirstNonBlankLine(t.Context(), "foo.m", true); !ok || line != "#import <Foundation/Foundation.h>" {
		t.Fatalf("git-tree base peek = %q, %v", line, ok)
	}

	// StrictController CloneIsolated must not poison parent backend error.
	busy := &layerfs.Error{Code: "Busy"}
	snap := &layerfs.Snapshot{
		Backend: "layerfs-strict",
		Project: "s/p",
		Head:    "head",
		Base:    "base",
		HeadSHA: head,
		BaseSHA: base,
		Client: layerStub(func(a []string) (string, error) {
			if slices.Contains(a, "--start-line") || slices.Contains(a, "--max-lines") {
				return "", fmt.Errorf("legacy file.read flags %q", a)
			}
			if i := slices.Index(a, "--line"); i >= 0 && i+1 < len(a) && a[i+1] == "1" {
				if j := slices.Index(a, "--limit"); j >= 0 && j+1 < len(a) && a[j+1] == "32" {
					return `{"text":"\n@interface Foo\n"}`, nil
				}
			}
			return "", busy
		}),
	}
	lb := NewLayerFSBackend(snap, nil, "", nil)
	lqp := lb.(codefs.QuickPeeker)
	if line, ok := lqp.PeekFirstNonBlankLine(t.Context(), "foo.m", false); !ok || line != "@interface Foo" {
		t.Fatalf("layerfs peek = %q, %v", line, ok)
	}
	sc := lb.(codefs.StrictController)
	cloned := sc.CloneIsolated()
	_, err := cloned.ReadHead(t.Context(), "foo.m")
	if !errors.Is(err, busy) {
		t.Fatalf("expected busy error on clone, got %v", err)
	}
	if cloned.(codefs.StrictController).Err() == nil {
		t.Fatal("expected clone to record strict error")
	}
	if sc.Err() != nil {
		t.Fatalf("clone failure poisoned parent backend: %v", sc.Err())
	}

	// WithReadCache must NOT nil out Env.FS when Worktree is true.
	wtEnv := Env{RepoDir: dir, MainDir: dir, Worktree: true, FS: lb}.WithReadCache()
	if wtEnv.FS == nil || wtEnv.FS.Name() != "layerfs" || wtEnv.Base != base {
		t.Fatalf("WithReadCache mutated FS/Base unexpectedly: FS=%v Base=%q", wtEnv.FS, wtEnv.Base)
	}
}

func TestLayerWorktreeStrictNoLiveDiskFallbackOnSkippedBinaryGrep(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package p\n// base needle\n")
	writeFile(t, dir, "asset.bin", "\x00needle\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	// Mutate live disk working tree after snapshot creation.
	writeFile(t, dir, "a.go", "package p\n// live disk needle\n")
	writeFile(t, dir, "live_only.go", "package p\n// live disk needle\n")

	t.Run("skipped_binary on head returns frozen LayerFS matches without touching live disk", func(t *testing.T) {
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Base:    "base",
			Head:    "wt_1",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: "", // ModeWorktree projection
			Client: layerStub(func(a []string) (string, error) {
				if a[1] == "grep" && a[3] == "wt_1" {
					return `{"items":[{"path":"/a.go","line":2,"text":"// frozen snapshot needle"}],"skipped_binary":1}`, nil
				}
				if a[1] == "grep" && a[3] == "base" {
					return `{"items":[],"skipped_binary":1}`, nil
				}
				return "", fmt.Errorf("unexpected call %q", a)
			}),
		}
		env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true, FS: NewLayerFSBackend(snap, nil, dir, nil)}
		out := callTool(t, env, "grep", `{"pattern":"needle"}`)
		if !strings.Contains(out, "frozen snapshot needle") {
			t.Fatalf("expected frozen LayerFS match, got %q", out)
		}
		if strings.Contains(out, "live disk needle") || strings.Contains(out, "live_only.go") {
			t.Fatalf("strict worktree grep leaked live disk content: %q", out)
		}
		if snap.Err() != nil {
			t.Fatalf("unexpected strict snapshot error: %v", snap.Err())
		}

		// Base grep with skipped_binary still reads pinned base commit (never live disk).
		baseOut := callTool(t, env, "grep", `{"pattern":"needle","base":true}`)
		if !strings.Contains(baseOut, "base needle") || !strings.Contains(baseOut, "asset.bin") {
			t.Fatalf("expected pinned base grep matches, got %q", baseOut)
		}
		if strings.Contains(baseOut, "live disk needle") || strings.Contains(baseOut, "live_only.go") {
			t.Fatalf("base grep leaked live disk content: %q", baseOut)
		}
	})

	t.Run("skipped_binary with zero text items must not fall back to live disk", func(t *testing.T) {
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Base:    "base",
			Head:    "wt_1",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: "",
			Client: layerStub(func(a []string) (string, error) {
				if a[1] == "grep" {
					return `{"items":[],"skipped_binary":1}`, nil
				}
				return "", fmt.Errorf("unexpected call %q", a)
			}),
		}
		env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true, FS: NewLayerFSBackend(snap, nil, dir, nil)}
		out := callTool(t, env, "grep", `{"pattern":"needle"}`)
		if strings.Contains(out, "live disk needle") || strings.Contains(out, "live_only.go") {
			t.Fatalf("strict worktree grep leaked live disk content: %q", out)
		}
		if snap.Err() != nil {
			t.Fatalf("unexpected strict snapshot error: %v", snap.Err())
		}
	})

	t.Run("strict worktree grep backend error fails closed without touching live disk", func(t *testing.T) {
		busy := &layerfs.Error{Code: "Busy"}
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Base:    "base",
			Head:    "wt_1",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: "",
			Client:  layerStub(func([]string) (string, error) { return "", busy }),
		}
		env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true, FS: NewLayerFSBackend(snap, nil, dir, nil)}
		called := false
		for _, tool := range All(env) {
			if tool.Name() != "grep" {
				continue
			}
			called = true
			out, err := tool.Call(t.Context(), json.RawMessage(`{"pattern":"needle"}`))
			if !errors.Is(err, busy) || !errors.Is(snap.Err(), busy) || out != "" {
				t.Fatalf("expected strict Busy failure, got out=%q err=%v snapErr=%v", out, err, snap.Err())
			}
		}
		if !called {
			t.Fatal("grep tool not found")
		}
	})
}

func TestLayerWorktreeStrictReadHeadDependencyNoLiveDisk(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package p\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	// Write dependency files on live disk that are absent from the frozen worktree snapshot.
	writeFile(t, dir, "vendor/pkg/lib.js", "live disk vendor\n")
	writeFile(t, dir, "node_modules/pkg/index.js", "live disk node_modules\n")

	t.Run("strict worktree refuses live mainDir fallback when missing from LayerFS", func(t *testing.T) {
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Base:    "base",
			Head:    "wt_1",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: "", // ModeWorktree projection
			Client:  layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: "NotFound"} }),
		}
		lb := NewLayerFSBackend(snap, nil, dir, nil)
		for _, rel := range []string{"vendor/pkg/lib.js", "node_modules/pkg/index.js"} {
			blob, err := lb.ReadHead(t.Context(), rel)
			if err == nil || blob.Content != "" || blob.Local {
				t.Fatalf("%s: strict worktree leaked live disk: blob=%+v err=%v", rel, blob, err)
			}
			if !layerfs.IsCode(err, "NotFound") {
				t.Fatalf("%s: expected NotFound, got %v", rel, err)
			}
		}
		if snap.Err() != nil {
			t.Fatalf("missing dependency should not latch outage error, got %v", snap.Err())
		}
	})

	t.Run("strict worktree falls back to frozen LayerFS base instead of live mainDir", func(t *testing.T) {
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Base:    "base",
			Head:    "wt_1",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: "",
			Client: layerStub(func(a []string) (string, error) {
				if a[1] == "read" && a[3] == "base" && a[4] == "/vendor/pkg/lib.js" {
					return `{"text":"frozen base vendor\n","size":19}`, nil
				}
				return "", &layerfs.Error{Code: "NotFound"}
			}),
		}
		lb := NewLayerFSBackend(snap, nil, dir, nil)
		blob, err := lb.ReadHead(t.Context(), "vendor/pkg/lib.js")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if blob.Local || !blob.FromBase || blob.Content != "frozen base vendor\n" {
			t.Fatalf("expected frozen base dependency, got %+v", blob)
		}
	})

	t.Run("non-strict worktree still allows local dependency fallback", func(t *testing.T) {
		snap := &layerfs.Snapshot{
			Backend: "layerfs",
			Project: "margo/repo_1",
			Base:    "base",
			Head:    "wt_1",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: "",
			Client:  layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: "NotFound"} }),
		}
		// With localBackend fallback, ReadHead falls back to local worktree disk.
		lb := NewLayerFSBackend(snap, NewLocalBackend(dir, dir, base, true, nil), dir, nil)
		blob, err := lb.ReadHead(t.Context(), "vendor/pkg/lib.js")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if blob.Content != "live disk vendor\n" {
			t.Fatalf("expected local worktree fallback content, got %+v", blob)
		}
		// With nil fallback in non-strict mode, ReadHead falls back to mainDir with Local=true.
		lbMain := NewLayerFSBackend(snap, nil, dir, nil)
		blobMain, err := lbMain.ReadHead(t.Context(), "vendor/pkg/lib.js")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !blobMain.Local || blobMain.Content != "live disk vendor\n" {
			t.Fatalf("expected mainDir Local=true dependency fallback in non-strict worktree, got %+v", blobMain)
		}
	})
}

func TestLayerWorktreeStrictDependencyGlobsNoLiveDisk(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package p\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	// Write live disk dependency files that do NOT exist in the frozen LayerFS snapshot.
	writeFile(t, dir, "node_modules/live-pkg/index.js", "const x = 'live disk node_modules needle';\n")
	writeFile(t, dir, "vendor/live-pkg/lib.js", "const y = 'live disk vendor needle';\n")

	t.Run("find_files and grep on node_modules route through LayerFS without touching live MainDir", func(t *testing.T) {
		var ops []string
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Base:    "base",
			Head:    "wt_1",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: "", // ModeWorktree projection
			Client: layerStub(func(a []string) (string, error) {
				ops = append(ops, a[1])
				switch a[1] {
				case "glob":
					return `{"items":[{"path":"/node_modules/frozen-pkg/index.js","type":"file"}]}`, nil
				case "grep":
					return `{"items":[{"path":"/node_modules/frozen-pkg/index.js","line":1,"text":"const z = 'frozen snapshot needle';"}]}`, nil
				default:
					return "", fmt.Errorf("unexpected call %q", a)
				}
			}),
		}
		env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true, FS: NewLayerFSBackend(snap, nil, dir, nil)}

		found := callTool(t, env, "find_files", `{"glob":"node_modules/**"}`)
		if !strings.Contains(found, "node_modules/frozen-pkg/index.js") {
			t.Fatalf("expected frozen LayerFS node_modules file, got %q", found)
		}
		if strings.Contains(found, "live-pkg") || strings.Contains(found, localDependencyNote) {
			t.Fatalf("strict worktree find_files leaked live MainDir disk: %q", found)
		}

		grepped := callTool(t, env, "grep", `{"pattern":"needle","glob":"node_modules/**"}`)
		if !strings.Contains(grepped, "frozen snapshot needle") {
			t.Fatalf("expected frozen LayerFS grep match, got %q", grepped)
		}
		if strings.Contains(grepped, "live-pkg") || strings.Contains(grepped, "live disk") || strings.Contains(grepped, localDependencyNote) {
			t.Fatalf("strict worktree grep leaked live MainDir disk: %q", grepped)
		}

		// Direct helper calls must also stay on env.FS and never walk MainDir.
		directFound, err := env.findDependencyFiles(t.Context(), "node_modules/**")
		if err != nil || !strings.Contains(directFound, "node_modules/frozen-pkg/index.js") || strings.Contains(directFound, "live-pkg") || strings.Contains(directFound, localDependencyNote) {
			t.Fatalf("direct findDependencyFiles leaked live disk: out=%q err=%v", directFound, err)
		}
		directGrep, err := env.grepDependencyFiles(t.Context(), grepOptions{pattern: "needle", glob: "node_modules/**", maxResults: 10, mode: "content"}, nil)
		if err != nil || !strings.Contains(directGrep, "frozen snapshot needle") || strings.Contains(directGrep, "live-pkg") {
			t.Fatalf("direct grepDependencyFiles leaked live disk: out=%q err=%v", directGrep, err)
		}

		if !slices.Contains(ops, "glob") || !slices.Contains(ops, "grep") {
			t.Fatalf("expected LayerFS glob and grep calls, got %v", ops)
		}
		if snap.Err() != nil {
			t.Fatalf("unexpected snapshot error: %v", snap.Err())
		}
	})

	t.Run("strict worktree dependency glob outage fails closed without falling back to MainDir", func(t *testing.T) {
		busy := &layerfs.Error{Code: "Busy"}
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Base:    "base",
			Head:    "wt_1",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: "",
			Client:  layerStub(func([]string) (string, error) { return "", busy }),
		}
		env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true, FS: NewLayerFSBackend(snap, nil, dir, nil)}
		for _, tc := range []struct {
			name string
			args string
		}{
			{"find_files", `{"glob":"node_modules/**"}`},
			{"grep", `{"pattern":"needle","glob":"node_modules/**"}`},
		} {
			for _, tool := range All(env) {
				if tool.Name() != tc.name {
					continue
				}
				out, err := tool.Call(t.Context(), json.RawMessage(tc.args))
				if !errors.Is(err, busy) || !errors.Is(snap.Err(), busy) || out != "" {
					t.Fatalf("%s: expected strict Busy failure, got out=%q err=%v snapErr=%v", tc.name, out, err, snap.Err())
				}
			}
		}
	})
}

func TestLayerStrictQuickPeekerPropagatesBackendError(t *testing.T) {
	t.Run("backend outage latches strict snapshot failure", func(t *testing.T) {
		busy := &layerfs.Error{Code: "Busy", Message: "daemon busy"}
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Head:    "wt_1",
			Client:  layerStub(func([]string) (string, error) { return "", busy }),
		}
		qp := NewLayerFSBackend(snap, nil, "", nil).(codefs.QuickPeeker)
		if line, ok := qp.PeekFirstNonBlankLine(t.Context(), "foo.m", false); ok || line != "" {
			t.Fatalf("expected empty peek on outage, got %q, %v", line, ok)
		}
		if !errors.Is(snap.Err(), busy) {
			t.Fatalf("expected strict QuickPeeker to fail snapshot with %v, got %v", busy, snap.Err())
		}
	})

	t.Run("NotFound, InvalidInput, and canceled context do not fail strict snapshot", func(t *testing.T) {
		for _, code := range []string{"NotFound", "InvalidInput"} {
			snap := &layerfs.Snapshot{
				Backend: "layerfs-strict",
				Project: "margo/repo_1",
				Head:    "wt_1",
				Client:  layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: code} }),
			}
			qp := NewLayerFSBackend(snap, nil, "", nil).(codefs.QuickPeeker)
			if line, ok := qp.PeekFirstNonBlankLine(t.Context(), "foo.m", false); ok || line != "" {
				t.Fatalf("%s: expected empty peek, got %q, %v", code, line, ok)
			}
			if snap.Err() != nil {
				t.Fatalf("%s: unexpected strict snapshot failure: %v", code, snap.Err())
			}
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Head:    "wt_1",
			Client:  layerStub(func([]string) (string, error) { return "", context.Canceled }),
		}
		qp := NewLayerFSBackend(snap, nil, "", nil).(codefs.QuickPeeker)
		if line, ok := qp.PeekFirstNonBlankLine(ctx, "foo.m", false); ok || line != "" {
			t.Fatalf("canceled ctx: expected empty peek, got %q, %v", line, ok)
		}
		if snap.Err() != nil {
			t.Fatalf("canceled ctx: unexpected strict snapshot failure: %v", snap.Err())
		}
	})
}

func TestLayerWorktreeBlameAndGitLogUseLayerFS(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package p\nfunc Base() {}\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base commit")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	// Mutate live disk working tree after snapshot creation so any live git blame would see it.
	writeFile(t, dir, "a.go", "package p\nfunc LiveDiskMutation() {}\n")

	const frozenContent = "package p\nfunc FrozenSnapshot() {}\n"
	for _, mode := range []string{"layerfs-strict", "layerfs"} {
		t.Run(mode, func(t *testing.T) {
			var blameArgs, historyArgs []string
			snap := &layerfs.Snapshot{
				Backend: mode,
				Project: "margo/repo_1",
				Base:    "c_base",
				Head:    "wt_1",
				GitDir:  dir,
				BaseSHA: base,
				HeadSHA: "", // ModeWorktree projection
				Client: layerStub(func(a []string) (string, error) {
					switch a[1] {
					case "read":
						return fmt.Sprintf(`{"text":%q,"size":%d}`, frozenContent, len(frozenContent)), nil
					case "blame":
						blameArgs = slices.Clone(a)
						return `{"ranges":[{"start":1,"end":2,"commit":"abcdef1234567890"}]}`, nil
					case "history":
						historyArgs = slices.Clone(a)
						return `{"items":[{"commit":"abcdef1234567890","message":"sync worktree"}]}`, nil
					default:
						return "", fmt.Errorf("unexpected LayerFS call %q", a)
					}
				}),
			}
			var fallback codefs.Backend
			if mode != "layerfs-strict" {
				fallback = NewLocalBackend(dir, dir, base, true, nil)
			}
			env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true, FS: NewLayerFSBackend(snap, fallback, dir, nil)}

			blameOut := callTool(t, env, "blame", `{"path":"a.go","start_line":1,"end_line":2}`)
			if len(blameArgs) == 0 || blameArgs[1] != "blame" || blameArgs[3] != "wt_1" {
				t.Fatalf("expected worktree blame to call LayerFS blame on wt_1, got %v", blameArgs)
			}
			if !strings.Contains(blameOut, "abcdef123456 (LayerFS 2) func FrozenSnapshot() {}") {
				t.Fatalf("unexpected blame output: %q", blameOut)
			}
			if strings.Contains(blameOut, "LiveDiskMutation") {
				t.Fatalf("worktree blame leaked live disk content: %q", blameOut)
			}

			logOut := callTool(t, env, "git_log", `{"path":"a.go","max":5}`)
			if mode == "layerfs-strict" {
				if len(historyArgs) == 0 || historyArgs[1] != "history" || historyArgs[3] != "wt_1" {
					t.Fatalf("expected strict worktree git_log to call LayerFS history on wt_1, got %v", historyArgs)
				}
				if !strings.Contains(logOut, "abcdef123456 sync worktree") {
					t.Fatalf("unexpected strict worktree git_log output: %q", logOut)
				}
			} else if !strings.Contains(logOut, "base commit") {
				t.Fatalf("expected non-strict worktree git_log to read commit history, got %q", logOut)
			}
			if snap.Err() != nil {
				t.Fatalf("unexpected snapshot error: %v", snap.Err())
			}
		})
	}
}
