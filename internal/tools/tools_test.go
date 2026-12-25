package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/store"
)

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init")
	gitRun(t, dir, "config", "user.email", "margo@example.invalid")
	gitRun(t, dir, "config", "user.name", "Margo")
	return dir
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return string(out)
}

func writeFile(t *testing.T, dir, name, text string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func callTool(t *testing.T, env Env, name, args string) string {
	t.Helper()
	for _, tool := range All(env) {
		if tool.Name() == name {
			out, err := tool.Call(context.Background(), json.RawMessage(args))
			if err != nil {
				t.Fatalf("%s %s: %v", name, args, err)
			}
			return out
		}
	}
	t.Fatalf("unknown tool %s", name)
	return ""
}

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
	if !strings.HasPrefix(out, "ok.txt (lines 2-2 of 2)\n") {
		t.Fatalf("unexpected header %q", out)
	}
	if !strings.Contains(out, "    2  two\n") {
		t.Fatalf("unexpected body %q", out)
	}
	if !strings.HasSuffix(out, "(End of file - total 2 lines)\n") {
		t.Fatalf("unexpected footer %q", out)
	}
}

func TestGitToolsUseRelativePaths(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "alpha\nbeta\n")
	gitRun(t, dir, "add", "a.txt")
	gitRun(t, dir, "commit", "-m", "initial")
	writeFile(t, dir, "a.txt", "alpha\nbeta\ngamma\n")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	grepOut, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"gamma"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(grepOut, "a.txt:3:gamma") {
		t.Fatalf("unexpected grep output %q", grepOut)
	}
	if !strings.HasPrefix(grepOut, "Found 1 matches in 1 files (showing 1, offset 0)\n") {
		t.Fatalf("unexpected grep header %q", grepOut)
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
	want := []string{"read_file", "read_base_file", "grep", "find_files", "git_log", "blame", "file_stats", "read_files", "read_diff", "read_discussion"}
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
	if !strings.HasSuffix(out, "[output truncated]\n") || strings.Contains(out, "\ufffd") {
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
	found, err := env.findDependencyFiles(t.Context(), "node_modules/**/*.js")
	if err != nil || !strings.Contains(found, "node_modules/pkg/index.js") || strings.Contains(found, "other.txt") {
		t.Fatalf("find %q %v", found, err)
	}
	o, _, err := parseGrepArgs(json.RawMessage(`{"pattern":"needle","glob":"node_modules/**/*.js"}`))
	if err != nil {
		t.Fatal(err)
	}
	matches, err := env.grepDependencyFiles(t.Context(), o, nil)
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
		found, _ := env.findDependencyFiles(t.Context(), "node_modules/**")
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
	found, err := env.findDependencyFiles(t.Context(), "node_modules/symlink-pkg/**/*.d.ts")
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
		found, err := env.findDependencyFiles(t.Context(), "node_modules/junction-pkg/**/*.d.ts")
		if err != nil || !strings.Contains(found, "node_modules/junction-pkg/index.d.ts") {
			t.Fatalf("junction find %q %v", found, err)
		}
		read, err := env.readFile(context.Background(), json.RawMessage(`{"path":"node_modules/junction-pkg/package.json"}`))
		if err != nil || !strings.Contains(read, "{}") {
			t.Fatalf("junction read %q %v", read, err)
		}
	}
}

func TestNestedDependencyGlobAndCommittedFallback(t *testing.T) {
	main := initRepo(t)
	const pkg = "packages/app/node_modules/pkg/"
	writeFile(t, main, pkg+"index.js", "needle\n")
	writeFile(t, main, pkg+"index.d.ts", "export {}\n")
	writeFile(t, main, pkg+".env.js", "needle denied\n")
	gitRun(t, main, "add", "-f", "packages")
	blob := strings.TrimSpace(gitRun(t, main, "rev-parse", ":"+pkg+"index.js"))
	gitRun(t, main, "update-index", "--add", "--cacheinfo", "120000,"+blob+","+pkg+"link.js")
	gitRun(t, main, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, main, "rev-parse", "HEAD"))
	gitRun(t, main, "rm", "-rf", "packages")
	gitRun(t, main, "commit", "-m", "remove dependency")
	repo := filepath.Join(t.TempDir(), "review")
	gitRun(t, main, "worktree", "add", "--detach", repo, "HEAD")
	defer gitRun(t, main, "worktree", "remove", "--force", repo)
	writeFile(t, main, pkg+"index.js", "needle live edit\n")
	writeFile(t, main, pkg+"untracked.d.ts", "local only\n")
	env := Env{RepoDir: repo, MainDir: main, Base: base}
	for _, tc := range []struct{ tool, args, want string }{
		{"find_files", `{"glob":"packages/app/node_modules/pkg/**/*.d.ts"}`, pkg + "index.d.ts"},
		{"find_files", `{"glob":"packages/app/node_modules/**/*.js"}`, pkg + "index.js"},
		{"grep", `{"pattern":"needle","glob":"packages/app/node_modules/**/*.js"}`, pkg + "index.js:1:needle"},
		{"read_file", `{"path":"packages/app/node_modules/pkg/index.js"}`, "1  needle"},
		{"file_stats", `{"path":"packages/app/node_modules/pkg/index.js"}`, "1 lines, 7 characters, 7 bytes"},
	} {
		out := callTool(t, env, tc.tool, tc.args)
		if !strings.Contains(out, tc.want) || !strings.Contains(out, "[dependency fallback: committed base "+base+"]") {
			t.Errorf("%s did not return labeled committed data: %q", tc.tool, out)
		}
		for _, forbidden := range []string{"live edit", "untracked.d.ts", ".env.js", "link.js", "needle denied"} {
			if strings.Contains(out, forbidden) {
				t.Errorf("%s returned %q: %q", tc.tool, forbidden, out)
			}
		}
	}
	for _, rel := range []string{pkg + "link.js", pkg + ".env.js", pkg + "untracked.d.ts"} {
		if out, err := env.readFile(t.Context(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, rel))); err == nil || out != "" {
			t.Errorf("read_file accepted %s: %q, %v", rel, out, err)
		}
	}
	if out, err := env.blame(t.Context(), json.RawMessage(`{"path":"packages/app/node_modules/pkg/index.js"}`)); err == nil || !strings.Contains(err.Error(), "missing from the reviewed head") || out != "" {
		t.Errorf("blame accepted a base-only dependency: %q, %v", out, err)
	}
	if dependencyGlob("packages/app/**/*.js") {
		t.Fatal("wildcard before dependency segment must not be a dependency glob")
	}
	if !dependencyGlob("packages/app/node_modules/**/*.js") {
		t.Fatal("nested dependency glob not detected")
	}
}

func TestModelFileToolsEnforceDependencyRootPolicy(t *testing.T) {
	linkers := map[string]func(target, link string) error{"junction": linkDir}
	if runtime.GOOS != "windows" {
		linkers = map[string]func(target, link string) error{"symlink": linkDir}
	} else {
		linkers["symlink"] = os.Symlink
	}
	for kind, linker := range linkers {
		for _, mode := range []string{"worktree", "snapshot"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				repo, main, outside := t.TempDir(), t.TempDir(), t.TempDir()
				env := Env{RepoDir: repo, MainDir: main, Worktree: mode == "worktree"}
				root := repo
				writeFile(t, root, "vendor/allowed/index.js", "public fixture\n")
				writeFile(t, root, ".env-fixture/index.js", "private fixture\n")
				writeFile(t, outside, "index.js", "external fixture\n")
				for _, link := range []struct{ target, name string }{
					{outside, "vendor/outside"},
					{filepath.Join(root, ".env-fixture"), "vendor/internal"},
					{filepath.Join(root, "vendor", "allowed"), "vendor/.env-alias"},
				} {
					if err := linker(link.target, filepath.Join(root, filepath.FromSlash(link.name))); err != nil {
						if kind == "symlink" {
							t.Skipf("cannot create symlink: %v", err)
						}
						t.Skipf("cannot create directory link: %v", err)
					}
				}
				for _, denied := range []string{"vendor/outside", "vendor/internal", "vendor/.env-alias"} {
					for _, tool := range All(env) {
						var args string
						switch tool.Name() {
						case "read_file", "file_stats":
							args = fmt.Sprintf(`{"path":%q}`, denied+"/index.js")
						case "read_files":
							args = fmt.Sprintf(`{"files":[{"path":"vendor/allowed/index.js"},{"path":%q}]}`, denied+"/index.js")
						case "grep":
							args = fmt.Sprintf(`{"glob":%q,"pattern":"fixture"}`, denied+"/**/*.js")
						case "find_files":
							args = fmt.Sprintf(`{"glob":%q}`, denied+"/**/*.js")
						default:
							continue
						}
						out, err := tool.Call(context.Background(), json.RawMessage(args))
						if err == nil || out != "" {
							t.Errorf("%s accepted %s: output %q, error %v", tool.Name(), denied, out, err)
						}
					}
				}
				for _, tc := range []struct{ tool, args, want string }{
					{"find_files", `{"glob":"vendor/**/*.js"}`, "vendor/allowed/index.js"},
					{"grep", `{"glob":"vendor/**/*.js","pattern":"fixture"}`, "vendor/allowed/index.js:1:public fixture"},
					{"read_file", `{"path":"vendor/allowed/index.js"}`, "public fixture"},
				} {
					out := callTool(t, env, tc.tool, tc.args)
					if !strings.Contains(out, tc.want) || strings.Contains(out, "private fixture") || strings.Contains(out, "external fixture") || strings.Contains(out, "vendor/internal") || strings.Contains(out, "vendor/outside") || strings.Contains(out, "vendor/.env-alias") {
						t.Errorf("%s returned unexpected output: %q", tc.tool, out)
					}
					if strings.Contains(out, "[dependency fallback:") {
						t.Errorf("%s did not identify the selected root: %q", tc.tool, out)
					}
				}
			})
		}
	}
}

func TestReadFileChecksLogicalAndResolvedLinkPaths(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, repo, "allowed.txt", "public fixture\n")
	writeFile(t, repo, ".env-fixture", "private fixture\n")
	for _, link := range []struct{ name, target string }{
		{"allowed-alias.txt", "allowed.txt"},
		{"alias.txt", ".env-fixture"},
		{".env-alias", "allowed.txt"},
	} {
		if err := os.Symlink(link.target, filepath.Join(repo, link.name)); err != nil {
			t.Skipf("cannot create file link: %v", err)
		}
	}
	env := Env{RepoDir: repo, Worktree: true}
	for _, name := range []string{"alias.txt", ".env-alias"} {
		for _, input := range []string{name, filepath.Join(repo, name)} {
			args := json.RawMessage(fmt.Sprintf(`{"path":%q}`, input))
			out, err := env.readFile(context.Background(), args)
			if err == nil || out != "" {
				t.Errorf("read_file accepted %q: output %q, error %v", input, out, err)
			}
		}
	}
	out := callTool(t, env, "read_file", `{"path":"allowed-alias.txt"}`)
	if !strings.Contains(out, "public fixture") {
		t.Errorf("read_file rejected an allowed target: %q", out)
	}
}

func grepRepo(t *testing.T) string {
	t.Helper()
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "alpha\nbeta needle\ngamma\n")
	writeFile(t, dir, "b.txt", "needle one\nsecond\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	return dir
}

func TestGrepOrdersMatchesByLineNumber(t *testing.T) {
	dir := initRepo(t)
	lines := make([]string, 12)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i+1)
	}
	lines[1] = "needle two"
	lines[9] = "needle ten"
	writeFile(t, dir, "f.txt", strings.Join(lines, "\n")+"\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle"}`))
	if err != nil {
		t.Fatal(err)
	}
	first := strings.Index(out, "f.txt:2:needle two")
	second := strings.Index(out, "f.txt:10:needle ten")
	if first < 0 || second < 0 {
		t.Fatalf("missing matches %q", out)
	}
	if first > second {
		t.Fatalf("matches are not ordered by line number %q", out)
	}
}

func TestGrepAddsContextLines(t *testing.T) {
	dir := grepRepo(t)
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","glob":"a.txt","context":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "a.txt:2:beta needle") {
		t.Fatalf("match missing %q", out)
	}
	if !strings.Contains(out, "a.txt-1-alpha") || !strings.Contains(out, "a.txt-3-gamma") {
		t.Fatalf("context lines missing %q", out)
	}
	if strings.Contains(out, "a.txt-1:alpha") {
		t.Fatalf("context line uses the match separator %q", out)
	}
	if !strings.Contains(out, "Found 1 matches in 1 files (showing 1, offset 0)") {
		t.Fatalf("unexpected header %q", out)
	}
}

func TestGrepIgnoreCase(t *testing.T) {
	dir := grepRepo(t)
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"NEEDLE","glob":"a.txt","ignore_case":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "a.txt:2:beta needle") {
		t.Fatalf("case-insensitive match missing %q", out)
	}
	out, err = env.grep(context.Background(), json.RawMessage(`{"pattern":"NEEDLE","glob":"a.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "a.txt:2:beta needle") {
		t.Fatalf("case-sensitive search matched %q", out)
	}
}

func TestToolsDenyReviewSensitivePaths(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "settings.txt", "needle private fixture\n")
	writeFile(t, dir, "vendor/settings.txt", "needle private dependency\n")
	writeFile(t, dir, "normal.txt", "needle public fixture\n")
	writeFile(t, dir, "vendor/normal.txt", "needle public dependency\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "fixture")
	env := Env{RepoDir: dir, Base: "HEAD", Worktree: true, SensitivePaths: []string{"settings.txt", "vendor/settings.txt"}}
	tools := All(env)
	for _, tool := range tools {
		switch tool.Name() {
		case "read_file", "read_base_file", "file_stats", "blame", "git_log":
			out, err := tool.Call(t.Context(), json.RawMessage(`{"path":"settings.txt"}`))
			if err == nil || !strings.Contains(err.Error(), "denied") || out != "" {
				t.Errorf("%s admitted a sensitive review path: %q, %v", tool.Name(), out, err)
			}
		case "read_files":
			for _, batchArgs := range []string{
				`{"files":[{"path":"settings.txt"}]}`,
				`{"files":[{"path":"normal.txt"},{"path":"settings.txt","base":true}]}`,
			} {
				out, err := tool.Call(t.Context(), json.RawMessage(batchArgs))
				if err == nil || !strings.Contains(err.Error(), "denied") || out != "" {
					t.Errorf("read_files admitted a sensitive review path (%s): %q, %v", batchArgs, out, err)
				}
			}
		case "read_diff":
			for _, diffArgs := range []string{
				`{"paths":["settings.txt"]}`,
				`{"paths":["normal.txt","settings.txt"]}`,
			} {
				out, err := tool.Call(t.Context(), json.RawMessage(diffArgs))
				if err == nil || !strings.Contains(err.Error(), "denied") || out != "" {
					t.Errorf("read_diff admitted a sensitive review path (%s): %q, %v", diffArgs, out, err)
				}
			}
		}
	}
	if err := os.Symlink("settings.txt", filepath.Join(dir, "alias.txt")); err == nil {
		out, err := tools[0].Call(t.Context(), json.RawMessage(`{"path":"alias.txt"}`))
		if err == nil || !strings.Contains(err.Error(), "denied") || out != "" {
			t.Errorf("read_file admitted a link to a sensitive review path: %q, %v", out, err)
		}
	}
	for _, glob := range []string{"**/*.txt", "vendor/**/*.txt"} {
		for _, mode := range []string{"content", "count", "files"} {
			out := callTool(t, env, "grep", fmt.Sprintf(`{"pattern":"needle","mode":%q,"glob":%q}`, mode, glob))
			if !strings.Contains(out, "normal.txt") || strings.Contains(out, "settings.txt") || strings.Contains(out, "private") {
				t.Errorf("grep %s %s returned %q", mode, glob, out)
			}
		}
		out := callTool(t, env, "find_files", fmt.Sprintf(`{"glob":%q}`, glob))
		if !strings.Contains(out, "normal.txt") || strings.Contains(out, "settings.txt") {
			t.Errorf("find_files %s returned %q", glob, out)
		}
	}
}

func TestGrepFilesAndCountModes(t *testing.T) {
	dir := grepRepo(t)
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	files, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","mode":"files"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(files, "Found 2 files (showing 2, offset 0)\n") {
		t.Fatalf("unexpected files header %q", files)
	}
	if !strings.Contains(files, "a.txt\n") || !strings.Contains(files, "b.txt\n") {
		t.Fatalf("unexpected files body %q", files)
	}
	counts, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","mode":"count"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(counts, "Found 2 matches in 2 files (showing 2 files, offset 0)\n") {
		t.Fatalf("unexpected count header %q", counts)
	}
	if !strings.Contains(counts, "a.txt:1\n") || !strings.Contains(counts, "b.txt:1\n") {
		t.Fatalf("unexpected count body %q", counts)
	}
}

func TestGrepOffsetPagination(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "f.txt", "needle one\nneedle two\nneedle three\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	first, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","max_results":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first, "Found 3 matches in 1 files (showing 2, offset 0)\n") {
		t.Fatalf("unexpected header %q", first)
	}
	if !strings.Contains(first, "Showing matches 1-2 of 3. Use offset=2 to continue.") {
		t.Fatalf("missing continuation hint %q", first)
	}
	if strings.Contains(first, "needle three") {
		t.Fatalf("page holds too many matches %q", first)
	}
	second, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","max_results":2,"offset":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(second, "Found 3 matches in 1 files (showing 1, offset 2)\n") {
		t.Fatalf("unexpected header %q", second)
	}
	if !strings.Contains(second, "needle three") {
		t.Fatalf("second page missing the third match %q", second)
	}
	if strings.Contains(second, "continue") {
		t.Fatalf("last page carries a continuation hint %q", second)
	}
}

func TestReadShowsWindowAndContinuation(t *testing.T) {
	dir := initRepo(t)
	var b strings.Builder
	for i := 1; i <= 2500; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	writeFile(t, dir, "big.txt", b.String())
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: 100000}
	out, err := env.readFile(context.Background(), json.RawMessage(`{"path":"big.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "big.txt (lines 1-2000 of 2500)\n") {
		t.Fatalf("unexpected header %q", strings.SplitN(out, "\n", 2)[0])
	}
	if !strings.HasSuffix(out, "Output capped. Showing lines 1-2000 of 2500. Use start_line=2001 to continue.\n") {
		t.Fatalf("unexpected footer %q", out[len(out)-120:])
	}
	small := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: 500}
	capped, err := small.readFile(context.Background(), json.RawMessage(`{"path":"big.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(capped, "big.txt (lines 1-") {
		t.Fatalf("unexpected header %q", strings.SplitN(capped, "\n", 2)[0])
	}
	if !strings.Contains(capped, "Output capped. Showing lines 1-") || !strings.Contains(capped, "Use start_line=") {
		t.Fatalf("unexpected footer %q", capped[len(capped)-120:])
	}
	env = Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: 100000}
	window, err := env.readFile(context.Background(), json.RawMessage(`{"path":"big.txt","start_line":10,"end_line":12}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(window, "big.txt (lines 10-12 of 2500)\n") {
		t.Fatalf("unexpected header %q", window)
	}
	if strings.Contains(window, "continue") {
		t.Fatalf("a requested window is not a capped read %q", window)
	}
}

func TestReadTruncatesLongLines(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "long.txt", strings.Repeat("x", 2500)+"\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.readFile(context.Background(), json.RawMessage(`{"path":"long.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "... (line truncated to 2000 chars)") {
		t.Fatalf("long line was not cut %q", out)
	}
}

func TestRepairsOutOfRangeArguments(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "ok.txt", "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.readFile(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":0}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "[adjusted: start_line 0 -> 1]\n") {
		t.Fatalf("missing repair note %q", out)
	}
	if !strings.Contains(out, "ok.txt (lines 1-10 of 10)") {
		t.Fatalf("unexpected header %q", out)
	}
	out, err = env.readFile(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":9,"end_line":5}`))
	if err == nil {
		t.Fatalf("expected error for end_line < start_line, got output %q", out)
	}
	wantErr := "end_line (5) < start_line (9): end_line is a 1-based inclusive line number, not a line count; to read 5 lines from 9 use end_line=13"
	if err.Error() != wantErr {
		t.Fatalf("unexpected error %q, want %q", err.Error(), wantErr)
	}
	grepOut, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"one","max_results":0}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(grepOut, "[adjusted: max_results 0 -> 100]\n") {
		t.Fatalf("missing repair note %q", grepOut)
	}
	grepOut, err = env.grep(context.Background(), json.RawMessage(`{"pattern":"one","max_results":900}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(grepOut, "[adjusted: max_results 900 -> 500]\n") {
		t.Fatalf("missing repair note %q", grepOut)
	}
	grepOut, err = env.grep(context.Background(), json.RawMessage(`{"pattern":"one","context":99}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(grepOut, "[adjusted: context 99 -> 10]\n") {
		t.Fatalf("missing repair note %q", grepOut)
	}
	grepOut, err = env.grep(context.Background(), json.RawMessage(`{"pattern":"one","mode":"bogus"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(grepOut, "[adjusted: mode bogus -> content]\n") {
		t.Fatalf("missing repair note %q", grepOut)
	}
	grepOut, err = env.grep(context.Background(), json.RawMessage(`{"pattern":"one","offset":-1}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(grepOut, "[adjusted: offset -1 -> 0]\n") {
		t.Fatalf("missing repair note %q", grepOut)
	}
	absolute := filepath.Join(dir, "ok.txt")
	out, err = env.readFile(context.Background(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, absolute)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "[adjusted: path ") || !strings.Contains(out, "-> ok.txt]\n") {
		t.Fatalf("missing repair note %q", out)
	}
	if strings.Contains(out, dir) {
		t.Fatalf("absolute path leaked %q", out)
	}
	if _, err := env.readFile(context.Background(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, filepath.Join(t.TempDir(), "outside.txt")))); err == nil {
		t.Fatal("a path outside the repository was accepted")
	}
}

func TestFileStats(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "ok.txt", "one\ntwo\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.fileStats(context.Background(), json.RawMessage(`{"path":"ok.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if out != "ok.txt: 2 lines, 8 characters, 8 bytes, longest line 3 chars\n" {
		t.Fatalf("unexpected output %q", out)
	}
	out, err = env.fileStats(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":1,"end_line":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "ok.txt: 2 lines, 8 characters, 8 bytes, longest line 3 chars\n") {
		t.Fatalf("unexpected header %q", out)
	}
	if !strings.HasSuffix(out, "1:3\n2:3\n") {
		t.Fatalf("unexpected per-line counts %q", out)
	}
}

func TestToolOutputIsDeterministic(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "alpha\nbeta\ngamma\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	writeFile(t, dir, "b.txt", "delta\n")
	env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true, OutputCap: 20000}
	cases := []struct {
		name string
		args string
	}{
		{"read_file", `{"path":"a.txt"}`},
		{"read_base_file", `{"path":"a.txt"}`},
		{"grep", `{"pattern":"a","context":1}`},
		{"find_files", `{"glob":"*.txt"}`},
		{"git_log", `{"path":"a.txt"}`},
		{"blame", `{"path":"a.txt","start_line":1,"end_line":2}`},
		{"file_stats", `{"path":"a.txt"}`},
		{"read_files", `{"files":[{"path":"a.txt"},{"path":"a.txt","base":true},{"path":"b.txt"}]}`},
	}
	for _, tc := range cases {
		first := callTool(t, env, tc.name, tc.args)
		second := callTool(t, env, tc.name, tc.args)
		if first != second {
			t.Fatalf("%s is not deterministic:\n%q\n%q", tc.name, first, second)
		}
	}
}

func TestDependencyGrepSupportsEveryParameter(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "node_modules/pkg/index.js", "alpha\nNEEDLE here\nlast\n")
	env := Env{RepoDir: root, MainDir: root, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","glob":"node_modules/**/*.js","ignore_case":true,"context":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "node_modules/pkg/index.js:2:NEEDLE here") {
		t.Fatalf("match missing %q", out)
	}
	if !strings.Contains(out, "node_modules/pkg/index.js-1-alpha") {
		t.Fatalf("context line missing %q", out)
	}
	files, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","glob":"node_modules/**/*.js","ignore_case":true,"mode":"files"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(files, "Found 1 files (showing 1, offset 0)\n") {
		t.Fatalf("unexpected files header %q", files)
	}
	counts, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","glob":"node_modules/**/*.js","ignore_case":true,"mode":"count"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(counts, "Found 1 matches in 1 files (showing 1 files, offset 0)\n") {
		t.Fatalf("unexpected count header %q", counts)
	}
	if !strings.Contains(counts, "node_modules/pkg/index.js:1\n") {
		t.Fatalf("unexpected count body %q", counts)
	}
	paged, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","glob":"node_modules/**/*.js","ignore_case":true,"offset":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(paged, "Found 1 matches in 1 files (showing 0, offset 1)\n") {
		t.Fatalf("unexpected paged header %q", paged)
	}
}

// linkDir creates a link to a directory, as a junction on Windows where a
// junction needs no privilege and as a symlink elsewhere.
func linkDir(target, link string) error {
	if runtime.GOOS == "windows" {
		return linkJunction(target, link)
	}
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("cannot create a symlink: %w", err)
	}
	return nil
}

func linkJunction(target, link string) error {
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}

func grepLineNumbers(t *testing.T, out, path string) []int {
	t.Helper()
	var got []int
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(line, path) {
			continue
		}
		rest := line[len(path):]
		if rest == "" || (rest[0] != ':' && rest[0] != '-') {
			continue
		}
		rest = rest[1:]
		end := 0
		for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}
		n, err := strconv.Atoi(rest[:end])
		if err != nil {
			t.Fatalf("unexpected line %q", line)
		}
		got = append(got, n)
	}
	return got
}

func TestGrepIgnoresGitColourAndKeepsFileEscapes(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "alpha\nbeta needle\ngamma\n")
	writeFile(t, dir, "ansi.txt", "prefix \x1b[31mneedle\x1b[0m suffix\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	gitRun(t, dir, "config", "color.ui", "always")
	gitRun(t, dir, "config", "color.grep", "always")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","glob":"a.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "a.txt:2:beta needle") {
		t.Fatalf("match missing %q", out)
	}
	if strings.ContainsRune(out, '\x1b') {
		t.Fatalf("colour code leaked %q", out)
	}
	ansiOut, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","glob":"ansi.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ansiOut, "ansi.txt:1:prefix \x1b[31mneedle\x1b[0m suffix\n") {
		t.Fatalf("literal escape sequence was altered %q", ansiOut)
	}
	countsOut, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","mode":"count"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(countsOut, "a.txt:1") || !strings.Contains(countsOut, "ansi.txt:1") {
		t.Fatalf("count missing %q", countsOut)
	}
}

func TestGrepKeepsAdjacentMatchesInOrder(t *testing.T) {
	dir := initRepo(t)
	lines := []string{"one", "two", "needle three", "needle four", "five", "six", "seven"}
	writeFile(t, dir, "f.txt", strings.Join(lines, "\n")+"\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","context":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Found 2 matches in 1 files (showing 2, offset 0)") {
		t.Fatalf("unexpected header %q", out)
	}
	got := grepLineNumbers(t, out, "f.txt")
	want := []int{1, 2, 3, 4, 5, 6}
	if len(got) != len(want) {
		t.Fatalf("got lines %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got lines %v want %v", got, want)
		}
	}
}

func TestGrepKeepsAMatchThatDoesNotFit(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "f.txt", "needle "+strings.Repeat("x", 30000)+"\nordinary needle\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: 300}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > env.cap() {
		t.Fatalf("the result is longer than the cap: %d", len(out))
	}
	if strings.Contains(out, "showing 0") {
		t.Fatalf("the page is empty %q", out)
	}
	if !strings.Contains(out, "f.txt:1:") {
		t.Fatalf("the match is missing %q", out)
	}
	if !strings.Contains(out, "[note: the match at f.txt:1 does not fit into one page") {
		t.Fatalf("the note is missing %q", out)
	}
	if !strings.Contains(out, "Use offset=1 to continue.") {
		t.Fatalf("the continuation hint is missing %q", out)
	}
}

func TestRepoRelativeResolvesTheTarget(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "ok.txt", "one\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	parent := t.TempDir()
	alias := filepath.Join(parent, "alias")
	if err := linkDir(dir, alias); err != nil {
		t.Skipf("cannot create a link: %v", err)
	}
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	for _, name := range []string{"ok.txt", "missing.txt"} {
		rel, ok := env.repoRelative(filepath.Join(alias, name))
		if !ok || rel != name {
			t.Fatalf("%s: got %q %v", name, rel, ok)
		}
	}
	if rel, ok := env.repoRelative(filepath.Join(parent, "outside.txt")); ok {
		t.Fatalf("a path outside the repository was accepted: %q", rel)
	}
}

func TestRepoRelativeIgnoresTheCaseOfAName(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "RepoCase")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	upper := filepath.Join(parent, strings.ToUpper("RepoCase"))
	caseInsensitive := false
	if _, err := os.Stat(upper); err == nil {
		caseInsensitive = true
	}
	env := Env{RepoDir: repo, MainDir: repo, Worktree: true}
	rel, ok := env.repoRelative(filepath.Join(upper, "ok.txt"))
	if caseInsensitive {
		if !ok || rel != "ok.txt" {
			t.Fatalf("a path inside the repository was rejected: %q %v", rel, ok)
		}
		return
	}
	if ok {
		t.Fatalf("a path outside the repository was accepted: %q", rel)
	}
}

func TestAdjustedPathKeepsTheAbsolutePathOut(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "ok.txt", "one\ntwo\n")
	writeFile(t, dir, "sub/keep.txt", "x\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	parent := t.TempDir()
	spellings := []string{
		filepath.Join(dir, "ok.txt"),
		filepath.Join(dir, "sub", "..", "ok.txt"),
	}
	alias := filepath.Join(parent, "alias")
	if linkDir(dir, alias) == nil {
		spellings = append(spellings, filepath.Join(alias, "ok.txt"))
	}
	for _, spelling := range spellings {
		out, err := env.readFile(context.Background(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, spelling)))
		if err != nil {
			t.Fatalf("%s: %v", spelling, err)
		}
		if !strings.HasPrefix(out, "[adjusted: path -> ok.txt]\n") {
			t.Fatalf("%s: unexpected note %q", spelling, out)
		}
		for _, secret := range []string{dir, parent, filepath.VolumeName(dir)} {
			if secret == "" {
				continue
			}
			if strings.Contains(out, secret) {
				t.Fatalf("%s: an absolute path leaked %q", spelling, out)
			}
		}
	}
}

func TestNegativeEndLineIsClamped(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "ok.txt", "one\ntwo\nthree\nfour\nfive\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.readFile(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":3,"end_line":-2}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "[adjusted: end_line -2 -> 3]\n") {
		t.Fatalf("missing repair note %q", out)
	}
	if !strings.Contains(out, "ok.txt (lines 3-3 of 5)") {
		t.Fatalf("unexpected header %q", out)
	}
	if strings.Contains(out, "four") || strings.Contains(out, "five") {
		t.Fatalf("the read ran to the end of the file %q", out)
	}
	stats, err := env.fileStats(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":3,"end_line":-2}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stats, "[adjusted: end_line -2 -> 3]\n") {
		t.Fatalf("missing repair note %q", stats)
	}
	if !strings.HasSuffix(stats, "3:5\n") {
		t.Fatalf("unexpected per-line counts %q", stats)
	}
}

func TestBlameAcceptsAnOpenEndedRange(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "ok.txt", "one\ntwo\nthree\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.blame(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":1,"end_line":0}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "one") || !strings.Contains(out, "three") {
		t.Fatalf("the whole file was not blamed %q", out)
	}
	out, err = env.blame(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":1,"end_line":99}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "[adjusted: end_line 99 -> 3]\n") {
		t.Fatalf("missing repair note %q", out)
	}
	out, err = env.blame(context.Background(), json.RawMessage(`{"path":"ok.txt","start_line":99,"end_line":99}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "[adjusted: start_line 99 -> 3]\n") {
		t.Fatalf("missing repair note %q", out)
	}
}

func TestGrepResolvesPathsWithSeparators(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "my-2-star.txt", "needle here\n")
	writeFile(t, dir, "my", "other\n")
	writeFile(t, dir, "clock.txt", "needle at 12:30:00 sharp\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "my-2-star.txt:1:needle here") {
		t.Fatalf("path with a separator was split wrong %q", out)
	}
	if !strings.Contains(out, "clock.txt:1:needle at 12:30:00 sharp") {
		t.Fatalf("text with a separator was split wrong %q", out)
	}
}

func TestReadStartLineOnlyCapsContinuationWindow(t *testing.T) {
	dir := initRepo(t)
	var b strings.Builder
	for i := 1; i <= 4500; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	writeFile(t, dir, "big.txt", b.String())
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: 100000}
	out, err := env.readFile(context.Background(), json.RawMessage(`{"path":"big.txt","start_line":2001}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "big.txt (lines 2001-4000 of 4500)\n") {
		t.Fatalf("unexpected header %q", strings.SplitN(out, "\n", 2)[0])
	}
	if !strings.HasSuffix(out, "Output capped. Showing lines 2001-4000 of 4500. Use start_line=4001 to continue.\n") {
		t.Fatalf("unexpected footer %q", out[len(out)-120:])
	}
}

func TestGrepSkipsDeniedPathsAndReportsBinaryMatches(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, ".env", "DB_PASSWORD=needle\nAPI_TOKEN=secret\n")
	writeFile(t, dir, "my-2-secret.pem", "needle in key\n")
	writeFile(t, dir, "my", "other\n")
	writeFile(t, dir, "ok.txt", "safe needle\n")
	writeFile(t, dir, "assets/logo.bin", "header\x00needle\n")
	gitRun(t, dir, "add", "-f", ".env", "my-2-secret.pem", "my", "ok.txt", "assets/logo.bin")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	for _, mode := range []string{"content", "files", "count"} {
		out, err := env.grep(context.Background(), json.RawMessage(fmt.Sprintf(`{"pattern":"needle","context":2,"mode":%q}`, mode)))
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if strings.Contains(out, ".env") || strings.Contains(out, "API_TOKEN") || strings.Contains(out, "secret.pem") {
			t.Fatalf("%s leaked denied file: %q", mode, out)
		}
		if !strings.Contains(out, "assets/logo.bin") || !strings.Contains(out, "ok.txt") {
			t.Fatalf("%s missed allowed match: %q", mode, out)
		}
	}
}

func TestParseGrepCountsReadsBinaryMatchNotices(t *testing.T) {
	got := parseGrepCounts("Binary file assets/logo.bin matches\nok.txt:1\n")
	if len(got) != 2 || got[0] != (pathCount{path: "assets/logo.bin", count: 1}) || got[1] != (pathCount{path: "ok.txt", count: 1}) {
		t.Fatalf("binary notice was dropped: %#v", got)
	}
	got = parseGrepCounts("Binary file assets/logo.bin matches\nassets/logo.bin:3\n")
	if len(got) != 1 || got[0] != (pathCount{path: "assets/logo.bin", count: 3}) {
		t.Fatalf("path:count should replace the notice: %#v", got)
	}
}

func TestRepoRootWithTrailingSlashIsRejected(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "myapp")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, repo, "myapp", "wrong file\n")
	env := Env{RepoDir: repo, MainDir: repo, Worktree: true}
	for _, candidate := range []string{repo + string(filepath.Separator), repo + "/"} {
		if _, err := env.readFile(context.Background(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, candidate))); err == nil {
			t.Fatalf("repository root %q was accepted as a file path", candidate)
		}
	}
	alias := filepath.Join(parent, "alias")
	if linkDir(repo, alias) == nil {
		aliasRoot := alias + string(filepath.Separator)
		if _, err := env.readFile(context.Background(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, aliasRoot))); err == nil {
			t.Fatal("aliased repository root with trailing separator was accepted")
		}
	}
}

func TestSingleNewlineFileHasOneLine(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "blank.txt", "\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	readOut, err := env.readFile(context.Background(), json.RawMessage(`{"path":"blank.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(readOut, "blank.txt (lines 1-1 of 1)\n") {
		t.Fatalf("unexpected read output %q", readOut)
	}
	blameOut, err := env.blame(context.Background(), json.RawMessage(`{"path":"blank.txt","start_line":1,"end_line":1}`))
	if err != nil || blameOut == "" {
		t.Fatalf("blame failed on single-newline file: %q %v", blameOut, err)
	}
}

func TestGrepKeepsShortMatchAndTruncatesOversizeContext(t *testing.T) {
	dir := initRepo(t)
	content := "before\nneedle\n" + strings.Repeat("x", 30000) + "\nsecond needle\n"
	writeFile(t, dir, "f.txt", content)
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: 2000}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","context":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > env.cap() {
		t.Fatalf("output exceeded cap: %d > %d", len(out), env.cap())
	}
	if !strings.Contains(out, "f.txt-1-before\n") || !strings.Contains(out, "f.txt:2:needle\n") {
		t.Fatalf("short match or preceding context missing: %q", out)
	}
	if !strings.Contains(out, "[note: context around f.txt:2 truncated to fit one page") {
		t.Fatalf("missing context truncation note: %q", out)
	}
	if !strings.Contains(out, "Use offset=1 to continue.") {
		t.Fatalf("missing continuation hint: %q", out)
	}
}

func TestGrepFilesAndCountCapOversizeSingleEntry(t *testing.T) {
	opts := grepOptions{maxResults: 10, mode: "files"}
	longPath := strings.Repeat("a", 5000) + ".go"
	filesOut := renderGrepFiles(opts, []string{longPath, "b.go"}, nil, 400)
	if len(filesOut) > 400 {
		t.Fatalf("files output exceeded limit: %d", len(filesOut))
	}
	if !strings.Contains(filesOut, "Use offset=1 to continue.") {
		t.Fatalf("files continuation hint missing: %q", filesOut)
	}
	opts.mode = "count"
	countOut := renderGrepCount(opts, []pathCount{{path: longPath, count: 3}, {path: "b.go", count: 1}}, nil, 400)
	if len(countOut) > 400 {
		t.Fatalf("count output exceeded limit: %d", len(countOut))
	}
	if !strings.Contains(countOut, "Use offset=1 to continue.") {
		t.Fatalf("count continuation hint missing: %q", countOut)
	}
}

func TestCutLinesPreservesEarlierLinesAfterInvalidUTF8(t *testing.T) {
	text := "bad\xffpath.bin: 5 lines\n1:3\n2:3\n3:3\n"
	budget := len(text) - 2
	out, cut := cutLines(text, budget)
	if !cut {
		t.Fatal("expected cutLines to report truncation")
	}
	if !strings.HasPrefix(out, "bad\xffpath.bin: 5 lines\n1:3\n") {
		t.Fatalf("cutLines dropped earlier lines: %q", out)
	}
}

func TestRepairRangeRejectsEndBeforeStartAcrossTools(t *testing.T) {
	dir := initRepo(t)
	var b strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	writeFile(t, dir, "code.go", b.String())
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true}

	want := "end_line (16) < start_line (228): end_line is a 1-based inclusive line number, not a line count; to read 16 lines from 228 use end_line=243"
	for _, tc := range []struct {
		name string
		args string
	}{
		{"read_file", `{"path":"code.go","start_line":228,"end_line":16}`},
		{"read_base_file", `{"path":"code.go","start_line":228,"end_line":16}`},
		{"blame", `{"path":"code.go","start_line":228,"end_line":16}`},
		{"file_stats", `{"path":"code.go","start_line":228,"end_line":16}`},
		{"read_files", `{"files":[{"path":"code.go","start_line":228,"end_line":16}]}`},
	} {
		for _, tool := range All(env) {
			if tool.Name() != tc.name {
				continue
			}
			out, err := tool.Call(context.Background(), json.RawMessage(tc.args))
			if err == nil || err.Error() != want || out != "" {
				t.Errorf("%s: got out=%q err=%v, want err=%q", tc.name, out, err, want)
			}
		}
	}

	// Partial batch read reports corrective error inline for the bad item while keeping valid items.
	mixed := callTool(t, env, "read_files", `{"files":[{"path":"code.go","start_line":1,"end_line":2},{"path":"code.go","start_line":228,"end_line":16}]}`)
	if !strings.Contains(mixed, "code.go (lines 1-2 of 300)") || !strings.Contains(mixed, want) {
		t.Fatalf("mixed read_files unexpected output:\n%s", mixed)
	}

	// end_line=0 remains valid open-ended range, and start_line==end_line reads 1 line.
	openOut := callTool(t, env, "read_file", `{"path":"code.go","start_line":299,"end_line":0}`)
	if !strings.Contains(openOut, "code.go (lines 299-300 of 300)") {
		t.Fatalf("open-ended read unexpected:\n%s", openOut)
	}
	singleOut := callTool(t, env, "read_file", `{"path":"code.go","start_line":228,"end_line":228}`)
	if !strings.Contains(singleOut, "code.go (lines 228-228 of 300)") {
		t.Fatalf("single-line read unexpected:\n%s", singleOut)
	}
}

func TestGrepAdaptiveContextBehavior(t *testing.T) {
	dir := initRepo(t)
	// File with 2 matches spaced far apart (<= 20 matches -> adaptive context=2).
	var small strings.Builder
	for i := 1; i <= 15; i++ {
		if i == 4 || i == 12 {
			fmt.Fprintf(&small, "needle_small line %d\n", i)
		} else {
			fmt.Fprintf(&small, "ctx line %d\n", i)
		}
	}
	writeFile(t, dir, "small.txt", small.String())
	writeFile(t, dir, "vendor/pkg/dep.txt", small.String())

	// File with 20 matches (exact adaptive threshold) and 21 matches (> threshold).
	var at20, over20 strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&at20, "before_%d\nhit20_%d\nafter_%d\n", i, i, i)
	}
	for i := 1; i <= 21; i++ {
		fmt.Fprintf(&over20, "before_%d\nhit21_%d\nafter_%d\n", i, i, i)
	}
	writeFile(t, dir, "twenty.txt", at20.String())
	writeFile(t, dir, "twentyone.txt", over20.String())
	gitRun(t, dir, "add", "-f", "small.txt", "twenty.txt", "twentyone.txt")
	gitRun(t, dir, "commit", "-m", "initial")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true}

	// 1. Omitted context with <= 20 matches attaches context=2 on head, base, and dependency grep.
	for _, tc := range []struct {
		name string
		args string
		path string
	}{
		{"head", `{"pattern":"needle_small","glob":"small.txt"}`, "small.txt"},
		{"base", `{"pattern":"needle_small","glob":"small.txt","base":true}`, "small.txt"},
		{"dep", `{"pattern":"needle_small","glob":"vendor/**/*.txt"}`, "vendor/pkg/dep.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := callTool(t, env, "grep", tc.args)
			for _, want := range []string{"ctx line 2", "ctx line 3", "needle_small line 4", "ctx line 5", "ctx line 6", "ctx line 10", "ctx line 11", "needle_small line 12", "ctx line 13", "ctx line 14"} {
				if !strings.Contains(out, want) {
					t.Errorf("%s missing adaptive context line %q:\n%s", tc.name, want, out)
				}
			}
			if strings.Contains(out, "ctx line 1\n") || strings.Contains(out, "ctx line 7\n") {
				t.Errorf("%s attached more than 2 context lines:\n%s", tc.name, out)
			}
		})
	}

	// 2. Explicit context=0 MUST be respected (zero context lines).
	for _, args := range []string{
		`{"pattern":"needle_small","glob":"small.txt","context":0}`,
		`{"pattern":"needle_small","glob":"small.txt","base":true,"context":0}`,
		`{"pattern":"needle_small","glob":"vendor/**/*.txt","context":0}`,
	} {
		out := callTool(t, env, "grep", args)
		if strings.Contains(out, "ctx line") {
			t.Fatalf("explicit context=0 emitted context lines for %s:\n%s", args, out)
		}
		if !strings.Contains(out, "needle_small line 4") || !strings.Contains(out, "needle_small line 12") {
			t.Fatalf("explicit context=0 lost matches for %s:\n%s", args, out)
		}
	}

	// 3. Exact boundary 20 matches gets adaptive context; 21 matches drops adaptive context.
	out20 := callTool(t, env, "grep", `{"pattern":"hit20_","glob":"twenty.txt"}`)
	if !strings.Contains(out20, "before_1") || !strings.Contains(out20, "after_20") {
		t.Fatalf("20 matches should attach adaptive context:\n%s", out20)
	}
	out21 := callTool(t, env, "grep", `{"pattern":"hit21_","glob":"twentyone.txt"}`)
	if strings.Contains(out21, "before_1") || strings.Contains(out21, "after_21") {
		t.Fatalf("21 matches should NOT attach adaptive context:\n%s", out21)
	}
	if !strings.Contains(out21, "Found 21 matches in 1 files (showing 21, offset 0)") {
		t.Fatalf("21 matches header unexpected:\n%s", out21)
	}

	// 4. Tight output budget falls back cleanly to match-only when adaptive context would push matches off the page.
	tightEnv := env
	tightEnv.OutputCap = 120
	tightOut := callTool(t, tightEnv, "grep", `{"pattern":"needle_small","glob":"small.txt"}`)
	if len(tightOut) > tightEnv.cap() {
		t.Fatalf("tight grep exceeded cap %d: %d", tightEnv.cap(), len(tightOut))
	}
	if !strings.Contains(tightOut, "needle_small line 4") || !strings.Contains(tightOut, "needle_small line 12") {
		t.Fatalf("tight adaptive grep lost matches that fit without context:\n%s", tightOut)
	}
}

func TestQueryDependencyGrepBatchedCommittedFiles(t *testing.T) {
	dir := initRepo(t)
	for i := 0; i < 12; i++ {
		var body strings.Builder
		fmt.Fprintf(&body, "line1 pkg %02d\n", i)
		fmt.Fprintf(&body, "ctx_before_%02d\n", i)
		if i%3 == 0 {
			fmt.Fprintf(&body, "target_symbol_%02d\n", i)
		} else {
			fmt.Fprintf(&body, "other_line_%02d\n", i)
		}
		fmt.Fprintf(&body, "ctx_after_%02d\n", i)
		writeFile(t, dir, fmt.Sprintf("vendor/pkg%02d/lib.go", i), body.String())
	}
	gitRun(t, dir, "add", "-f", "vendor")
	gitRun(t, dir, "commit", "-m", "add vendor")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	gitRun(t, dir, "rm", "-r", "vendor")
	gitRun(t, dir, "commit", "-m", "remove vendor")

	env := Env{RepoDir: dir, Base: base, Worktree: false}
	o, _, err := parseGrepArgs(json.RawMessage(`{"pattern":"target_symbol_","glob":"vendor/**/*.go"}`))
	if err != nil {
		t.Fatal(err)
	}
	var job perf.Job
	ctx := perf.WithJob(t.Context(), &job)
	res, err := env.queryDependencyGrep(ctx, o, nil)
	if err != nil {
		t.Fatalf("queryDependencyGrep: %v", err)
	}
	if s := job.Summary(); s.Subprocs > 2 {
		t.Fatalf("expected at most 2 subprocesses, got %d", s.Subprocs)
	}
	out := res.render(o, env.cap())
	if !strings.Contains(out, env.dependencyFallbackNote()) {
		t.Fatalf("missing fallback note in output:\n%s", out)
	}
	for _, i := range []int{0, 3, 6, 9} {
		wantMatch := fmt.Sprintf("target_symbol_%02d", i)
		wantBefore := fmt.Sprintf("ctx_before_%02d", i)
		wantAfter := fmt.Sprintf("ctx_after_%02d", i)
		if !strings.Contains(out, wantMatch) || !strings.Contains(out, wantBefore) || !strings.Contains(out, wantAfter) {
			t.Fatalf("missing expected match/context for pkg%02d:\n%s", i, out)
		}
	}
	if len(res.counts) != 4 {
		t.Fatalf("expected 4 matched files, got %d: %+v", len(res.counts), res.counts)
	}
}

func TestQueryDependencyGrepLocalOnlySkipsBatch(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "vendor/local/a.go", "hello local_needle\n")
	writeFile(t, root, "vendor/local/b.go", "nothing here\n")
	env := Env{RepoDir: root, MainDir: root, Worktree: true}
	o, _, err := parseGrepArgs(json.RawMessage(`{"pattern":"local_needle","glob":"vendor/**/*.go"}`))
	if err != nil {
		t.Fatal(err)
	}
	var job perf.Job
	ctx := perf.WithJob(t.Context(), &job)
	res, err := env.queryDependencyGrep(ctx, o, nil)
	if err != nil {
		t.Fatalf("queryDependencyGrep: %v", err)
	}
	if s := job.Summary(); s.Subprocs != 0 {
		t.Fatalf("local-only dependency grep should spawn 0 subprocesses, got %d", s.Subprocs)
	}
	out := res.render(o, env.cap())
	if !strings.Contains(out, "vendor/local/a.go:1:hello local_needle") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

func TestQueryDependencyGrepMixedCommittedAndLocal(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "vendor/a_committed/lib.go", "package a\nconst x = \"mixed_needle_a\"\n")
	writeFile(t, dir, "vendor/c_committed/lib.go", "package c\nconst z = \"mixed_needle_c\"\n")
	gitRun(t, dir, "add", "-f", "vendor")
	gitRun(t, dir, "commit", "-m", "committed vendor")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	mainDir := t.TempDir()
	writeFile(t, mainDir, "vendor/b_local/lib.go", "package b\nconst y = \"mixed_needle_b\"\n")

	env := Env{
		RepoDir: dir,
		MainDir: mainDir,
		FS:      NewGitTreeBackend(dir, "", head, nil),
	}
	o, _, err := parseGrepArgs(json.RawMessage(`{"pattern":"mixed_needle_","glob":"vendor/**/*.go","context":0}`))
	if err != nil {
		t.Fatal(err)
	}
	var job perf.Job
	ctx := perf.WithJob(t.Context(), &job)
	res, err := env.queryDependencyGrep(ctx, o, nil)
	if err != nil {
		t.Fatalf("queryDependencyGrep: %v", err)
	}
	if s := job.Summary(); s.Subprocs > 2 {
		t.Fatalf("expected at most 2 subprocesses, got %d", s.Subprocs)
	}
	if len(res.counts) != 3 {
		t.Fatalf("expected 3 matched files, got %d: %+v", len(res.counts), res.counts)
	}
	wantPaths := []string{
		"vendor/a_committed/lib.go",
		localDependencyNote + " vendor/b_local/lib.go",
		"vendor/c_committed/lib.go",
	}
	for i, want := range wantPaths {
		if res.counts[i].path != want {
			t.Fatalf("count[%d].path = %q, want %q", i, res.counts[i].path, want)
		}
	}
}

func TestQueryDependencyGrepCommittedOver1MiBLineDrainsStream(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "vendor/01_before/a.js", "before_match\n")
	hugeLine := strings.Repeat("x", 1024*1024+128) + "\nafter_huge_line\n"
	writeFile(t, dir, "vendor/02_huge/min.js", "first_line_match\n"+hugeLine)
	writeFile(t, dir, "vendor/03_after/b.js", "after_match\n")
	gitRun(t, dir, "add", "-f", "vendor")
	gitRun(t, dir, "commit", "-m", "add vendor with huge line")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	gitRun(t, dir, "rm", "-r", "vendor")
	gitRun(t, dir, "commit", "-m", "remove vendor")

	env := Env{RepoDir: dir, Base: base, Worktree: false}
	o, _, err := parseGrepArgs(json.RawMessage(`{"pattern":"_match","glob":"vendor/**/*.js","context":0}`))
	if err != nil {
		t.Fatal(err)
	}
	var job perf.Job
	ctx := perf.WithJob(t.Context(), &job)
	res, err := env.queryDependencyGrep(ctx, o, nil)
	if err != nil {
		t.Fatalf("queryDependencyGrep: %v", err)
	}
	if !res.hit {
		t.Fatalf("expected res.hit=true when encountering >1MiB line")
	}
	if s := job.Summary(); s.Subprocs > 2 {
		t.Fatalf("expected at most 2 subprocesses, got %d", s.Subprocs)
	}
	out := res.render(o, env.cap())
	for _, want := range []string{
		"vendor/01_before/a.js:1:before_match",
		"vendor/02_huge/min.js:1:first_line_match",
		"vendor/03_after/b.js:1:after_match",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
}

func TestQueryDependencyGrepContextCanceledMidStream(t *testing.T) {
	dir := initRepo(t)
	var blob strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&blob, "line %03d content payload padding for pipe buffer\n", i)
	}
	writeFile(t, dir, "vendor/pkg00/file.txt", blob.String())
	gitRun(t, dir, "add", "-f", "vendor")
	gitRun(t, dir, "commit", "-m", "add vendor")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	env := Env{RepoDir: dir, Base: head, Worktree: false}
	files, err := env.treeBlobs(t.Context(), head, true, "vendor")
	if err != nil || len(files) != 1 {
		t.Fatalf("treeBlobs: len=%d err=%v", len(files), err)
	}
	oids := make([]string, 32)
	for i := range oids {
		oids[i] = files[0].oid
	}

	t.Run("next_after_cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		batch, err := env.openGitBlobBatch(ctx, dir, oids)
		if err != nil {
			t.Fatalf("openGitBlobBatch: %v", err)
		}
		defer batch.abort()

		r, err := batch.next(oids[0])
		if err != nil {
			t.Fatalf("batch.next(0): %v", err)
		}
		if _, err := r.Read(make([]byte, 16)); err != nil {
			t.Fatalf("read first blob: %v", err)
		}
		if err := batch.finishBlob(); err != nil {
			t.Fatalf("finishBlob(0): %v", err)
		}
		cancel()

		if _, err := batch.next(oids[1]); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from batch.next after cancel, got %v", err)
		}
		if !batch.closed {
			t.Fatalf("expected batch to be closed after canceled next")
		}
	})

	t.Run("finishBlob_after_cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		batch, err := env.openGitBlobBatch(ctx, dir, oids)
		if err != nil {
			t.Fatalf("openGitBlobBatch: %v", err)
		}
		defer batch.abort()

		r, err := batch.next(oids[0])
		if err != nil {
			t.Fatalf("batch.next(0): %v", err)
		}
		if _, err := r.Read(make([]byte, 16)); err != nil {
			t.Fatalf("read first blob: %v", err)
		}
		cancel()

		if err := batch.finishBlob(); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from batch.finishBlob after cancel, got %v", err)
		}
		if !batch.closed {
			t.Fatalf("expected batch to be closed after canceled finishBlob")
		}
	})

	t.Run("queryDependencyGrep_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		o, _, err := parseGrepArgs(json.RawMessage(`{"pattern":"line","glob":"vendor/**/*.txt"}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.queryDependencyGrep(ctx, o, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestLimitedBufferCapsStderr(t *testing.T) {
	b := limitedBuffer{limit: 16}
	n, err := b.Write([]byte("0123456789"))
	if err != nil || n != 10 {
		t.Fatalf("first write: n=%d err=%v", n, err)
	}
	n, err = b.Write([]byte("abcdefghij"))
	if err != nil || n != 10 {
		t.Fatalf("second write: n=%d err=%v", n, err)
	}
	n, err = b.Write([]byte("extra"))
	if err != nil || n != 5 {
		t.Fatalf("third write: n=%d err=%v", n, err)
	}
	want := "0123456789abcdef\n[stderr truncated]"
	if got := b.String(); got != want {
		t.Fatalf("limitedBuffer.String() = %q, want %q", got, want)
	}
}

func TestGitBlobBatchErrors(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "vendor/pkg/a.txt", "hello\n")
	gitRun(t, dir, "add", "-f", "vendor")
	gitRun(t, dir, "commit", "-m", "add vendor")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	env := Env{RepoDir: dir, Base: head}

	t.Run("missing_oid", func(t *testing.T) {
		missingOID := strings.Repeat("0", 40)
		batch, err := env.openGitBlobBatch(t.Context(), dir, []string{missingOID})
		if err != nil {
			t.Fatalf("openGitBlobBatch: %v", err)
		}
		defer batch.abort()
		_, err = batch.next(missingOID)
		var gerr *gitError
		if !errors.As(err, &gerr) {
			t.Fatalf("expected *gitError for missing oid, got %T (%v)", err, err)
		}
		if !strings.Contains(gerr.Output, "missing") {
			t.Fatalf("unexpected error output: %q", gerr.Output)
		}
	})

	t.Run("non_blob_oid", func(t *testing.T) {
		batch, err := env.openGitBlobBatch(t.Context(), dir, []string{head})
		if err != nil {
			t.Fatalf("openGitBlobBatch: %v", err)
		}
		defer batch.abort()
		_, err = batch.next(head)
		var gerr *gitError
		if !errors.As(err, &gerr) {
			t.Fatalf("expected *gitError for commit oid, got %T (%v)", err, err)
		}
		if !strings.Contains(gerr.Output, "unexpected header") {
			t.Fatalf("unexpected error output: %q", gerr.Output)
		}
	})
}

func BenchmarkQueryDependencyGrepCatFileWaterfall(b *testing.B) {
	for _, fileCount := range []int{50, 250} {
		b.Run(fmt.Sprintf("files=%d", fileCount), func(b *testing.B) {
			dir := b.TempDir()
			runGit := func(args ...string) string {
				b.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				if err != nil {
					b.Fatalf("git %v: %s", args, out)
				}
				return string(out)
			}
			runGit("init")
			runGit("config", "user.email", "margo@example.invalid")
			runGit("config", "user.name", "Margo")
			for i := 0; i < fileCount; i++ {
				p := filepath.Join(dir, "vendor", fmt.Sprintf("pkg%03d", i), "lib.go")
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					b.Fatal(err)
				}
				var sb strings.Builder
				fmt.Fprintf(&sb, "package pkg%03d\n", i)
				for line := 0; line < 20; line++ {
					if i%10 == 0 && line == 10 {
						fmt.Fprintf(&sb, "// benchmark_target_symbol_%03d\n", i)
					} else {
						fmt.Fprintf(&sb, "var v%d = %d\n", line, line)
					}
				}
				if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
					b.Fatal(err)
				}
			}
			runGit("add", "-f", "vendor")
			runGit("commit", "-m", "add vendor")
			base := strings.TrimSpace(runGit("rev-parse", "HEAD"))
			runGit("rm", "-r", "vendor")
			runGit("commit", "-m", "remove vendor")

			env := Env{RepoDir: dir, Base: base, Worktree: false}
			o, _, err := parseGrepArgs(json.RawMessage(`{"pattern":"benchmark_target_symbol_","glob":"vendor/**/*.go","context":0}`))
			if err != nil {
				b.Fatal(err)
			}

			var totalSubprocs int64
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var job perf.Job
				ctx := perf.WithJob(b.Context(), &job)
				res, err := env.queryDependencyGrep(ctx, o, nil)
				if err != nil {
					b.Fatalf("queryDependencyGrep: %v", err)
				}
				if len(res.counts) != fileCount/10 {
					b.Fatalf("got %d matched files, want %d", len(res.counts), fileCount/10)
				}
				totalSubprocs += job.Summary().Subprocs
			}
			b.StopTimer()
			b.ReportMetric(float64(totalSubprocs)/float64(b.N), "subprocs/op")
		})
	}
}
