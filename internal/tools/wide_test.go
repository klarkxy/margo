package tools

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
)

func TestWideReadRetainsLongLinesAndRespectsProgramCap(t *testing.T) {
	dir := t.TempDir()
	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}
	text := strings.Repeat("a", 100000) + "tail"
	writeFile(t, dir, "wide.txt", text)
	out := callTool(t, env, "read_file", `{"path":"wide.txt"}`)
	if !strings.Contains(out, text) {
		t.Fatal("long line cut before agent output processing")
	}
	batch := callTool(t, env, "read_files", `{"files":[{"path":"wide.txt"}]}`)
	if !strings.Contains(batch, text) {
		t.Fatal("batch clipped long lines before compaction")
	}
	writeFile(t, dir, "many.txt", strings.Repeat(text+"\n", 90))
	out = callTool(t, env, "read_file", `{"path":"many.txt"}`)
	if len(out) > 8<<20 || len(out) < 8<<20-len(text)-256 || !strings.Contains(out, "Use start_line=84 to continue.") {
		t.Fatalf("unexpected page: %d bytes, tail %q", len(out), out[max(0, len(out)-100):])
	}
}

func TestReadFilesSharedMaterializationBudget(t *testing.T) {
	dir := t.TempDir()
	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}.WithReadCache()
	writeFile(t, dir, "big.txt", strings.Repeat(strings.Repeat("x", 8192)+"\n", 1024))
	if _, err := env.readFile(t.Context(), json.RawMessage(`{"path":"big.txt","end_line":1}`)); err != nil {
		t.Fatal(err)
	}
	items := make([]string, 16)
	for i := range items {
		items[i] = `{"path":"big.txt"}`
	}
	measure := func(count int) uint64 {
		args := json.RawMessage(`{"files":[` + strings.Join(items[:count], ",") + `]}`)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out, err := env.readFiles(t.Context(), args)
		runtime.ReadMemStats(&after)
		if err != nil || len(out) > 8<<20 || len(out) < 7<<20 || strings.Count(out, "Use start_line=") != count {
			t.Fatalf("%d ranges: batch bytes=%d err=%v", count, len(out), err)
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	single, batch := measure(1), measure(16)
	if batch >= 128<<20 || batch > 2*single {
		t.Fatalf("allocated bytes for one range=%d, sixteen ranges=%d", single, batch)
	}
}

func TestReadFilesSparseOutlineSharesBudget(t *testing.T) {
	dir := t.TempDir()
	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}
	writeFile(t, dir, "body.txt", strings.Repeat(strings.Repeat("x", 8191)+"\n", 768))
	writeFile(t, dir, "sparse.go", strings.Repeat("//"+strings.Repeat("x", 8189)+"\n", 768)+"func Last() {}\n")
	out := callTool(t, env, "read_files", `{"files":[{"path":"body.txt"},{"path":"sparse.go","outline":true}]}`)
	if len(out) > 8<<20 || !strings.Contains(out, "body.txt (lines 1-768 of 768)") || !strings.Contains(out, "  769  func Last() {}") || strings.Contains(out, "Output capped") {
		t.Fatalf("sparse outline starved a sibling (%d bytes)", len(out))
	}
}
