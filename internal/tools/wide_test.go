package tools

import (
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
