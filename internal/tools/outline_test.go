package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFileOutlineMode(t *testing.T) {
	dir := t.TempDir()
	sample := strings.Join([]string{
		"package demo",
		"",
		"type Widget struct {",
		"\tName string",
		"}",
		"",
		"func (w Widget) Render() string {",
		"\treturn w.Name",
		"}",
		"",
		"func Helper(x int) int {",
		"\treturn x + 1",
		"}",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "widget.go"), []byte(sample), 0o600); err != nil {
		t.Fatal(err)
	}
	env := Env{RepoDir: dir}
	out, err := env.readFile(context.Background(), json.RawMessage(`{"path":"widget.go","outline":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "widget.go [outline] (lines 1-13 of 13)") {
		t.Fatalf("unexpected outline header:\n%s", out)
	}
	for _, want := range []string{"type Widget struct", "func (w Widget) Render()", "func Helper(x int) int"} {
		if !strings.Contains(out, want) {
			t.Fatalf("outline missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "return x + 1") {
		t.Fatalf("outline should not include function body:\n%s", out)
	}
}
