package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolsSharedHeadReadCache(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "hello.txt")
	if err := os.WriteFile(file, []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	toolset := All(Env{RepoDir: dir})
	var readTool = toolset[0]
	args := json.RawMessage(`{"path":"hello.txt"}`)
	out1, err := readTool.Call(context.Background(), args)
	if err != nil || !strings.Contains(out1, "line1") {
		t.Fatalf("unexpected first read: %q, err=%v", out1, err)
	}
	// Remove file from disk; shared read-only cache serves repeated reads without touching disk.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	out2, err := readTool.Call(context.Background(), args)
	if err != nil || out2 != out1 {
		t.Fatalf("expected cached read to match first read, got %q, err=%v", out2, err)
	}
}
