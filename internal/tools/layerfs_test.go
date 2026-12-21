package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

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
	for _, mode := range []string{"layerfs-strict", "auto", "layerfs"} {
		s := &layerfs.Snapshot{Backend: mode, Client: stub, Project: "s/p", Head: "head", Base: "base", GitDir: dir, HeadSHA: sha, BaseSHA: base}
		if mode != "layerfs-strict" {
			s.Client = layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: "Busy"} })
		}
		env.Snapshot = s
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
	env := Env{Snapshot: s}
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
	snapshot := env
	snapshot.Snapshot = &layerfs.Snapshot{Backend: "auto", Client: stub, GitDir: dir, Base: "base", Head: "head", BaseSHA: base, HeadSHA: head}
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
	snapshot.MainDir = t.TempDir()
	writeFile(t, snapshot.MainDir, "vendor/pkg/lib.js", "installed\n")
	if got := callTool(t, snapshot, "read_file", `{"path":"vendor/pkg/lib.js"}`); !strings.Contains(got, "installed") {
		t.Fatal(got)
	}
}

func TestLayerExternalInitialCommitHasNoBase(t *testing.T) {
	s := &layerfs.Snapshot{Head: "main", Base: "main", HeadSHA: "head1234", Client: layerStub(func([]string) (string, error) { return `{"text":"head","size":4}`, nil })}
	got, err := All(Env{Snapshot: s})[1].Call(t.Context(), json.RawMessage(`{"path":"a"}`))
	if err == nil || got != "" {
		t.Fatalf("initial commit base returned %q, %v", got, err)
	}
}

func TestLayerSnapshotSafetyAndStrictFailure(t *testing.T) {
	failure := &layerfs.Error{Code: "Busy"}
	calls := 0
	s := &layerfs.Snapshot{Backend: "layerfs-strict", Head: "dev", Client: layerStub(func(a []string) (string, error) { calls++; return "", failure })}
	env := Env{Snapshot: s, SensitivePaths: []string{"private.go"}}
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
