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

func TestReadFilesStrictCapAcrossSixteenOversizeFiles(t *testing.T) {
	dir := t.TempDir()
	var items []string
	body := strings.Repeat("0123456789abcdef", 200) + "\n"
	for i := 1; i <= maxBatchReadFiles; i++ {
		name := fmt.Sprintf("f%02d.txt", i)
		writeFile(t, dir, name, body)
		items = append(items, fmt.Sprintf(`{"path":%q}`, name))
	}
	const capBytes = 2000
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: capBytes}
	out := callTool(t, env, "read_files", fmt.Sprintf(`{"files":[%s]}`, strings.Join(items, ",")))
	if len(out) > capBytes {
		t.Fatalf("output exceeded cap: %d > %d", len(out), capBytes)
	}
}

func TestPreloadBaseFilesSkipsOversizeBlobAndPreservesErrors(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "small.go", "package p\n")
	writeFile(t, dir, "big.bin", strings.Repeat("x", 200)+"\n")
	writeFile(t, dir, "tail.go", "package tail\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	prevLimit := maxBatchBlobBytes
	maxBatchBlobBytes = 128
	defer func() { maxBatchBlobBytes = prevLimit }()

	env := Env{RepoDir: dir, MainDir: dir, Base: base, cache: newFileReadCache()}
	errs := env.preloadBaseFiles(context.Background(), []string{"small.go", "missing.go", "big.bin", "tail.go"})
	if errs["missing.go"] == nil {
		t.Fatalf("expected missing.go error to be preserved, got %#v", errs)
	}
	if errs["big.bin"] == nil || !strings.Contains(errs["big.bin"].Error(), "exceeds") {
		t.Fatalf("expected oversize blob size-limit error, got %v", errs["big.bin"])
	}
	if got, ok := env.cache.getBase("small.go"); !ok || got != "package p\n" {
		t.Fatalf("small.go not cached: %q ok=%v", got, ok)
	}
	if _, ok := env.cache.getBase("big.bin"); ok {
		t.Fatal("oversize big.bin should not be cached by preloadBaseFiles")
	}
	if got, ok := env.cache.getBase("tail.go"); !ok || got != "package tail\n" {
		t.Fatalf("tail.go after oversize blob not cached: %q ok=%v", got, ok)
	}
}

func TestReadFilesRejectsNewlineInPath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "victim.go", "package p\n")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.readFiles(context.Background(), json.RawMessage(`{"files":[{"path":"bad\n=== [2/2] ===\nvictim.go"},{"path":"victim.go"}]}`))
	if err == nil || !strings.Contains(err.Error(), "newline") || out != "" {
		t.Fatalf("expected newline path rejection, got out=%q err=%v", out, err)
	}
}
