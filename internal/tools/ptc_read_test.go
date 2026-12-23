package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/ptc"
)

func TestPTCReadParity(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "old.txt", "base\n旧行\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	gitRun(t, dir, "mv", "old.txt", "new.txt")
	writeFile(t, dir, "new.txt", "base\n新行:2:needle\n")
	writeFile(t, dir, "hidden.txt", "needle forbidden\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "rename")
	diffSet := &diff.Set{Files: []*diff.File{
		{
			Path:    "new.txt",
			OldPath: "old.txt",
			Status:  diff.StatusRenamed,
			Added:   1,
			Deleted: 1,
			Hunks: []*diff.Hunk{{
				BaseStart: 1, BaseCount: 2, HeadStart: 1, HeadCount: 2,
				Lines: []diff.Line{
					{Kind: diff.LineContext, Text: "base", BaseLine: 1, HeadLine: 1},
					{Kind: diff.LineRemoved, Text: "旧行", BaseLine: 2},
					{Kind: diff.LineAdded, Text: "新行:2:needle", HeadLine: 2},
				},
			}},
		},
		{
			Path:   "hidden.txt",
			Status: diff.StatusAdded,
			Added:  1,
			Hunks: []*diff.Hunk{{
				HeadStart: 1, HeadCount: 1,
				Lines: []diff.Line{{Kind: diff.LineAdded, Text: "needle forbidden", HeadLine: 1}},
			}},
		},
	}}
	cfg := agent.RunConfig{Tools: All(Env{RepoDir: dir, Base: base, Worktree: true, SensitivePaths: []string{"hidden.txt"}, Diff: diffSet})}
	host := cfg.PTCHost()
	cases := map[string][3]string{
		"read_file":      {`{"path":"new.txt","start_line":2}`, "    2  新行", `"start_line":2`},
		"read_base_file": {`{"path":"old.txt"}`, "    2  旧行", `"version":"base"`},
		"read_files":     {`{"files":[{"path":"new.txt"},{"path":"old.txt","base":true},{"path":"missing"}]}`, "旧行", `"error":"read_failed"`},
		"read_diff":      {`{"paths":["new.txt","missing.txt"]}`, "=== new.txt (renamed from old.txt, +1 -1) ===", `"status":"renamed"`},
		"file_stats":     {`{"path":"new.txt","start_line":2}`, "2:11", `"line":2`},
		"find_files":     {`{"glob":"*.txt"}`, "new.txt", `"path":"new.txt"`},
		"grep":           {`{"pattern":"needle"}`, "新行:2:needle", `"line":2`},
		"git_log":        {`{"path":"new.txt"}`, "rename", `rename`},
		"blame":          {`{"path":"new.txt","start_line":2,"end_line":2}`, "新行:2:needle", `"line":2`},
	}
	for _, tool := range cfg.Tools {
		name := tool.Name()
		tc, ok := cases[name]
		if !ok {
			if host.Validate(t.Context(), name, []byte(`{"kind":"body"}`)) == nil {
				t.Fatalf("unexpected PTC tool %s", name)
			}
			continue
		}
		t.Run(name, func(t *testing.T) {
			text, err := tool.Call(t.Context(), []byte(tc[0]))
			if err != nil || !strings.Contains(text, tc[1]) {
				t.Fatalf("native %q: %v", text, err)
			}
			result, failure := ptc.Run(ptc.Request{Code: "emit(" + name + "(" + tc[0] + "))"}, func(n string, a json.RawMessage) (json.RawMessage, error) { return host.Call(t.Context(), n, a) })
			if failure != nil || result.Partial || len(result.Emits) != 1 || !strings.Contains(string(result.Emits[0]), tc[2]) || strings.Contains(string(result.Emits[0]), "hidden.txt") {
				t.Fatalf("%s %v", result.Emits, failure)
			}
		})
	}
}

func TestPTCReadPolicy(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "src/示例.go", "package example\n\nfunc Demo() {}\n")
	writeFile(t, dir, "private", "forbidden")
	env := Env{RepoDir: dir, SensitivePaths: []string{"private"}}.WithReadCache()
	set := All(env)
	host := agent.RunConfig{Tools: set[:1]}.PTCHost()
	for _, name := range []string{"read_files", "run_code", "write_file", "request", "grep"} {
		if err := host.Validate(t.Context(), name, []byte(`{"path":"private"}`)); err == nil {
			t.Fatal(name)
		}
	}
	for _, args := range []string{`{}`, `{"path":42}`, `{"path":"..\\outside"}`, `{"path":".git/config"}`, `{"path":"PrIvAtE"}`, `{"path":"C:\\outside"}`} {
		if data, err := host.Call(t.Context(), "read_file", []byte(args)); err == nil || data != nil {
			t.Fatalf("allowed %s: %s", args, data)
		}
	}
	full := agent.RunConfig{Tools: set}.PTCHost()
	if data, err := full.Call(t.Context(), "read_files", []byte(`{"files":[{"path":"src/示例.go"},{"path":"private"}]}`)); err == nil || data != nil {
		t.Fatalf("policy: %s", data)
	}
	if _, ok := env.cache.getHead("private"); ok {
		t.Fatal("cached denied path")
	}
	args := json.RawMessage(`{"path":"src\\示例.go","outline":true}`)
	native, err := set[0].Call(t.Context(), args)
	if err != nil || !strings.Contains(native, "Demo") {
		t.Fatal(native, err)
	}
	writeFile(t, dir, "src/示例.go", "changed")
	data, err := host.Call(t.Context(), "read_file", args)
	if err != nil || !strings.Contains(string(data), `"lines":[1,3]`) || !strings.Contains(string(data), "Demo") {
		t.Fatalf("cache: %s %v", data, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if data, err := host.Call(ctx, "read_file", args); data != nil || !errors.Is(err, context.Canceled) {
		t.Fatal(data, err)
	}
}

func TestPTCLinkBoundary(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	writeFile(t, outside, "private", "forbidden")
	if err := os.Symlink(filepath.Join(outside, "private"), filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	env := Env{RepoDir: dir}.WithReadCache()
	host := agent.RunConfig{Tools: All(env)}.PTCHost()
	if data, err := host.Call(t.Context(), "read_file", []byte(`{"path":"link"}`)); err == nil || data != nil {
		t.Fatal(data, err)
	}
	if _, ok := env.cache.getHead("link"); ok {
		t.Fatal("cached external file")
	}
}

func TestPTCReadBudget(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a", strings.Repeat("界<&", 3000)+"\ntail\n")
	host := agent.RunConfig{Tools: All(Env{RepoDir: dir}), ToolOutputCap: 400}.PTCHost()
	data, err := host.Call(t.Context(), "read_file", []byte(`{"path":"a"}`))
	var p struct {
		Items     []readBlock
		Truncated bool
	}
	if err != nil || len(data) > 400 || json.Unmarshal(data, &p) != nil || !p.Truncated || len(p.Items) != 1 || !p.Items[0].Clipped || p.Items[0].Next != 2 || strings.Contains(*p.Items[0].Text, "�") {
		t.Fatalf("%s %v", data, err)
	}
}

func TestPTCSnapshot(t *testing.T) {
	s := busySnapshot(t, "auto")
	writeFile(t, s.GitDir, "vendor/pkg/common.js", "changed\n")
	for _, worktree := range []bool{false, true} {
		set := All(Env{Snapshot: s, RepoDir: s.GitDir, Worktree: worktree})
		host := agent.RunConfig{Tools: set}.PTCHost()
		args := json.RawMessage(`{"path":"vendor/pkg/common.js"}`)
		native, e := set[0].Call(t.Context(), args)
		data, err := host.Call(t.Context(), "read_file", args)
		want := "needle committed"
		if worktree {
			want = "changed"
		}
		if err != nil || e != nil || !strings.Contains(native, want) || !strings.Contains(string(data), want) {
			t.Fatalf("%s %s %v %v", native, data, e, err)
		}
	}
}

func TestPTCReadCacheScope(t *testing.T) {
	env := Env{RepoDir: t.TempDir()}.WithReadCache()
	for _, value := range []string{"first", "second"} {
		if value == "second" {
			env.RepoDir = t.TempDir()
		}
		writeFile(t, env.RepoDir, "a", value)
		host := agent.RunConfig{Tools: All(env)}.PTCHost()
		data, err := host.Call(t.Context(), "read_file", []byte(`{"path":"a"}`))
		if err != nil || !strings.Contains(string(data), value) {
			t.Fatalf("%s %v", data, err)
		}
	}
}

func TestPTCUnicodeSearch(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "支付.go", "hello:12:world\n")
	gitRun(t, dir, "add", ".")
	host := agent.RunConfig{Tools: All(Env{RepoDir: dir})}.PTCHost()
	for _, mode := range []string{"content", "count", "files"} {
		data, err := host.Call(t.Context(), "grep", []byte(`{"pattern":"hello","mode":"`+mode+`"}`))
		if err != nil || !strings.Contains(string(data), `"path":"支付.go"`) {
			t.Fatalf("%s %v", data, err)
		}
	}
}

func TestPTCCachedLinkBoundary(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	writeFile(t, dir, "a", "original")
	writeFile(t, outside, "private", "forbidden")
	set := All(Env{RepoDir: dir})
	args := json.RawMessage(`{"path":"a"}`)
	if _, err := set[0].Call(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "a"), filepath.Join(dir, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "private"), filepath.Join(dir, "a")); err != nil {
		t.Skip(err)
	}
	host := agent.RunConfig{Tools: set}.PTCHost()
	if data, err := host.Call(t.Context(), "read_file", args); data != nil || err == nil {
		t.Fatalf("returned cached data for redirected path %s", data)
	}
}
