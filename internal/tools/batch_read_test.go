package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFilesBatchHeadBaseOutlineAndPartialMissing(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package p\n\nfunc Alpha() int {\n\treturn 1\n}\n")
	writeFile(t, dir, "my missing", "old space line\n")
	writeFile(t, dir, "sub/c.txt", "c1\nc2\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	writeFile(t, dir, "a.go", "package p\n\nfunc Alpha() int {\n\treturn 2\n}\n\nfunc Beta() {}\n")
	writeFile(t, dir, "my missing", "new space line\n")

	env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true, OutputCap: 20000}
	out := callTool(t, env, "read_files", `{
		"files": [
			{"path": "a.go", "outline": true},
			{"path": "a.go", "base": true, "start_line": 3, "end_line": 5},
			{"path": "my missing", "base": true},
			{"path": "sub", "base": true},
			{"path": "does_not_exist.go"}
		]
	}`)

	wantParts := []string{
		"=== [1/5] ===\na.go [outline] (lines 1-7 of 7)\n",
		"func Beta() {}",
		"=== [2/5] ===\nbase version of a.go (lines 3-5 of 5)\n",
		"return 1",
		"=== [3/5] ===\nbase version of my missing (lines 1-1 of 1)\n    1  old space line\n",
		"=== [4/5] ===\nbase version of sub [error: read base sub: path is a tree, not a file]\n",
		"=== [5/5] ===\ndoes_not_exist.go [error: read does_not_exist.go:",
	}
	lastIdx := -1
	for _, want := range wantParts {
		idx := strings.Index(out, want)
		if idx < 0 {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
		if idx <= lastIdx {
			t.Fatalf("section %q appeared out of order in:\n%s", want, out)
		}
		lastIdx = idx
	}

	// If every requested item fails, read_files returns an error instead of a success string.
	if res, err := env.readFiles(context.Background(), json.RawMessage(`{"files":[{"path":"missing1.go"},{"path":"missing2.go","base":true}]}`)); err == nil || res != "" {
		t.Fatalf("expected all-error batch to fail, got %q, err=%v", res, err)
	}
}

func TestReadFilesWaterFillingPreservesSmallFilesAndCapsTotal(t *testing.T) {
	dir := initRepo(t)
	var huge strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&huge, "huge line %03d padding text to consume bytes\n", i)
	}
	writeFile(t, dir, "huge.txt", huge.String())
	writeFile(t, dir, "small1.txt", "small one\n")
	writeFile(t, dir, "small2.txt", "small two\n")

	const capBytes = 1800
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: capBytes}
	out := callTool(t, env, "read_files", `{
		"files": [
			{"path": "huge.txt"},
			{"path": "small1.txt"},
			{"path": "small2.txt"}
		]
	}`)
	if len(out) > capBytes {
		t.Fatalf("output exceeded cap: %d > %d", len(out), capBytes)
	}
	if !strings.Contains(out, "=== [2/3] ===\nsmall1.txt (lines 1-1 of 1)\n    1  small one\n(End of file - total 1 lines)\n") {
		t.Fatalf("small1.txt was starved or truncated:\n%s", out)
	}
	if !strings.Contains(out, "=== [3/3] ===\nsmall2.txt (lines 1-1 of 1)\n    1  small two\n(End of file - total 1 lines)\n") {
		t.Fatalf("small2.txt was starved or truncated:\n%s", out)
	}
	if !strings.Contains(out, "Output capped. Showing lines 1-") {
		t.Fatalf("expected huge.txt to carry clean continuation hint:\n%s", out)
	}
}

func TestReadFilesRejectsSymlinkEscapeInMixedBatch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "allowed.txt", "public\n")
	writeFile(t, dir, ".env-secret", "PRIVATE_KEY=1\n")
	if err := os.Symlink(".env-secret", filepath.Join(dir, "sneaky.txt")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.readFiles(context.Background(), json.RawMessage(`{"files":[{"path":"allowed.txt"},{"path":"sneaky.txt"}]}`))
	if err == nil || out != "" {
		t.Fatalf("read_files accepted symlink to denied target in mixed batch: out=%q, err=%v", out, err)
	}
}
