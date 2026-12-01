package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCleanRelRejectsEscapeAndDenyList(t *testing.T) {
	bad := []string{
		"../secret.txt",
		"sub/../../secret.txt",
		".git/config",
		".env",
		"config/.env.local",
		"certs/server.pem",
		"certs/server.key",
		".ssh/id_rsa",
		".ssh/id_rsa.pub",
		".npmrc",
		"home/.netrc",
		"/absolute/path",
	}
	for _, path := range bad {
		if _, err := cleanRel(path); err == nil {
			t.Fatalf("%s was not rejected", path)
		}
	}
	for _, path := range []string{"src/main.go", "keys/public.pem.txt"} {
		if got, err := cleanRel(path); err != nil || got != path {
			t.Fatalf("%s: got %q, %v", path, got, err)
		}
	}
}

func TestReadFileDoesNotLeakOutsideRepository(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ok.txt"), []byte("one\ntwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	if _, err := env.readFile(context.Background(), json.RawMessage(`{"path":"../outside.txt"}`)); err == nil {
		t.Fatal("path escape was accepted")
	}
	out, err := env.readFile(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":2,"end_line":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSuffix(out, "\n") != "    2  two" {
		t.Fatalf("unexpected output %q", out)
	}
}

func TestGitToolsUseRelativePaths(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run("init")
	run("config", "user.email", "margo@example.invalid")
	run("config", "user.name", "Margo")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	grepOut, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"gamma"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(grepOut) != "a.txt:3:gamma" {
		t.Fatalf("unexpected grep output %q", grepOut)
	}
	findOut, err := env.findFiles(context.Background(), json.RawMessage(`{"glob":"*.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(findOut) != "a.txt" {
		t.Fatalf("unexpected find output %q", findOut)
	}
}

func TestToolOrderAndSchemas(t *testing.T) {
	tools := All(Env{})
	want := []string{"read_file", "read_base_file", "grep", "find_files", "git_log", "blame", "submit_findings", "submit_verdicts"}
	if len(tools) != len(want) {
		t.Fatalf("got %d tools", len(tools))
	}
	for i, tool := range tools {
		if tool.Name() != want[i] {
			t.Fatalf("tool %d: got %s want %s", i, tool.Name(), want[i])
		}
		var schema any
		if err := json.Unmarshal(tool.Schema(), &schema); err != nil {
			t.Fatalf("%s schema is invalid JSON: %v", tool.Name(), err)
		}
		if tool.Description() == "" {
			t.Fatalf("%s description is empty", tool.Name())
		}
	}
}

func TestCapOutputUTF8Boundary(t *testing.T) {
	out := capOutput("ab界面", 4)
	if !strings.HasSuffix(out, "[output truncated]\n") || strings.Contains(out, "�") {
		t.Fatalf("bad truncation %q", out)
	}
}

func TestDependencyFindAndGrep(t *testing.T) {
	root := t.TempDir()
	write := func(p, text string) {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("node_modules/pkg/index.js", "alpha\nbeta needle\n")
	write("node_modules/pkg/other.txt", "needle\n")
	env := Env{RepoDir: root, MainDir: root, Worktree: true}
	found, err := env.findDependencyFiles("node_modules/**/*.js")
	if err != nil || !strings.Contains(found, "node_modules/pkg/index.js") || strings.Contains(found, "other.txt") {
		t.Fatalf("find %q %v", found, err)
	}
	matches, err := env.grepDependencyFiles("node_modules/**/*.js", "needle", 100)
	if err != nil || !strings.Contains(matches, "node_modules/pkg/index.js:2:beta needle") {
		t.Fatalf("grep %q %v", matches, err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "node_modules", "outside-link")
	if err := os.Symlink(outside, link); err == nil {
		write("node_modules/pkg/keep.js", "")
		found, _ := env.findDependencyFiles("node_modules/**")
		if strings.Contains(found, "outside-link") {
			t.Fatalf("outside symlink was followed: %q", found)
		}
	}
}

func TestDependencySymlinkFollowed(t *testing.T) {
	root := t.TempDir()
	targetFile := filepath.Join(root, "node_modules", ".pnpm", "target-pkg", "node_modules", "target-pkg", "index.d.ts")
	if err := os.MkdirAll(filepath.Dir(targetFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetFile, []byte("export {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Dir(targetFile)
	symlink := filepath.Join(root, "node_modules", "symlink-pkg")
	if err := os.Symlink(target, symlink); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	env := Env{RepoDir: root, MainDir: root, Worktree: true}
	found, err := env.findDependencyFiles("node_modules/symlink-pkg/**/*.d.ts")
	if err != nil || !strings.Contains(found, "node_modules/symlink-pkg/index.d.ts") {
		t.Fatalf("symlink find %q %v", found, err)
	}
}

func TestDependencyGlobMatcher(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"node_modules/**/*.js", "node_modules/pkg/index.js", true},
		{"node_modules/**/*.js", "node_modules/index.js", true},
		{"node_modules/*", "node_modules/pkg", true},
		{"node_modules/*", "node_modules/pkg/index.js", false},
		{"vendor/?oo/bar.go", "vendor/foo/bar.go", true},
	}
	for _, tc := range cases {
		if got := matchGlobSegments(tc.pattern, tc.path); got != tc.want {
			t.Fatalf("match %q %q = %v want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestDependencyJunctionFollowed(t *testing.T) {
	root := t.TempDir()
	write := func(p, text string) {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("node_modules/.pnpm/target-pkg/node_modules/target-pkg/index.d.ts", "export {}\n")
	write("node_modules/.pnpm/target-pkg/node_modules/target-pkg/package.json", "{}\n")
	target := filepath.Join(root, "node_modules", ".pnpm", "target-pkg", "node_modules", "target-pkg")
	env := Env{RepoDir: root, MainDir: root, Worktree: true}
	link := filepath.Join(root, "node_modules", "junction-pkg")
	if runtime.GOOS == "windows" {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Skipf("cannot create junction: %v: %s", err, out)
		}
		found, err := env.findDependencyFiles("node_modules/junction-pkg/**/*.d.ts")
		if err != nil || !strings.Contains(found, "node_modules/junction-pkg/index.d.ts") {
			t.Fatalf("junction find %q %v", found, err)
		}
		read, err := env.readFile(context.Background(), json.RawMessage(`{"path":"node_modules/junction-pkg/package.json"}`))
		if err != nil || !strings.Contains(read, "{}") {
			t.Fatalf("junction read %q %v", read, err)
		}
	}

}

func TestNestedDependencyGlobAndMainFallback(t *testing.T) {
	main := t.TempDir()
	repo := t.TempDir()
	write := func(root, p, text string) {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(main, "packages/app/node_modules/pkg/index.js", "needle\n")
	write(main, "packages/app/node_modules/pkg/index.d.ts", "export {}\n")
	env := Env{RepoDir: repo, MainDir: main, Worktree: false, OutputCap: 20000}
	found, err := env.findDependencyFiles("packages/app/node_modules/pkg/**/*.d.ts")
	if err != nil || !strings.Contains(found, "[read from the main working tree]") || !strings.Contains(found, "packages/app/node_modules/pkg/index.d.ts") {
		t.Fatalf("nested fallback find %q %v", found, err)
	}
	matches, err := env.grepDependencyFiles("packages/app/node_modules/**/*.js", "needle", 100)
	if err != nil || !strings.Contains(matches, "packages/app/node_modules/pkg/index.js:1:needle") {
		t.Fatalf("nested fallback grep %q %v", matches, err)
	}
	if dependencyGlob("packages/app/**/*.js") {
		t.Fatal("wildcard before dependency segment must not be a dependency glob")
	}
	if !dependencyGlob("packages/app/node_modules/**/*.js") {
		t.Fatal("nested dependency glob not detected")
	}
}
