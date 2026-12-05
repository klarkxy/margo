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

func TestReadFileOutlineEdgeCases(t *testing.T) {
	dir := t.TempDir()
	env := Env{RepoDir: dir}

	// 1. Python comments must not be treated as Markdown headings.
	py := "# Copyright 2026\n# helpers\ndef load():\n    return 1\n"
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte(py), 0o600); err != nil {
		t.Fatal(err)
	}
	pyOut, err := env.readFile(context.Background(), json.RawMessage(`{"path":"app.py","outline":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(pyOut, "Copyright") || strings.Contains(pyOut, "# helpers") {
		t.Fatalf("python comments leaked into outline:\n%s", pyOut)
	}
	if !strings.Contains(pyOut, "def load():") {
		t.Fatalf("python def missing from outline:\n%s", pyOut)
	}

	// 2. Markdown headings outside code fences are included; inside code fences ignored.
	md := "# Title\n```python\n# not a heading\n```\n## Section\n"
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(md), 0o600); err != nil {
		t.Fatal(err)
	}
	mdOut, err := env.readFile(context.Background(), json.RawMessage(`{"path":"README.md","outline":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mdOut, "# Title") || !strings.Contains(mdOut, "## Section") {
		t.Fatalf("markdown headings missing:\n%s", mdOut)
	}
	if strings.Contains(mdOut, "# not a heading") {
		t.Fatalf("fenced comment leaked into markdown outline:\n%s", mdOut)
	}

	// 3. Modifiers (Java public class/method, Rust async fn & pub(crate)) and TOML section with inline comment.
	javaSrc := "public class User {\n    public void save() {}\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "User.java"), []byte(javaSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	javaOut, err := env.readFile(context.Background(), json.RawMessage(`{"path":"User.java","outline":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(javaOut, "public class User") || !strings.Contains(javaOut, "public void save()") {
		t.Fatalf("java declarations missing:\n%s", javaOut)
	}

	rsSrc := "async fn serve() {}\npub(crate) struct Pool {}\n"
	if err := os.WriteFile(filepath.Join(dir, "lib.rs"), []byte(rsSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	rsOut, err := env.readFile(context.Background(), json.RawMessage(`{"path":"lib.rs","outline":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rsOut, "async fn serve()") || !strings.Contains(rsOut, "pub(crate) struct Pool") {
		t.Fatalf("rust declarations missing:\n%s", rsOut)
	}

	tomlSrc := "[project] # package metadata\n[[tool.demo]] # array\n"
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(tomlSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	tomlOut, err := env.readFile(context.Background(), json.RawMessage(`{"path":"pyproject.toml","outline":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tomlOut, "[project]") || !strings.Contains(tomlOut, "[[tool.demo]]") {
		t.Fatalf("toml sections with trailing comments missing:\n%s", tomlOut)
	}

	// 4. >2000 lines without end_line includes Use start_line=2001.
	var big strings.Builder
	for i := 1; i <= 2500; i++ {
		if i == 1 || i == 2400 {
			big.WriteString("func F() {}\n")
		} else {
			big.WriteString("// pad\n")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "big.go"), []byte(big.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	bigOut, err := env.readFile(context.Background(), json.RawMessage(`{"path":"big.go","outline":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bigOut, "Use start_line=2001 to continue.") {
		t.Fatalf("missing continuation hint for >2000-line outline:\n%s", bigOut)
	}

	// 5. Byte-capped outline updates header end line to lastShown.
	var dense strings.Builder
	for i := 1; i <= 100; i++ {
		dense.WriteString("func LongFunctionNameToFillCapQuickly() {}\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "dense.go"), []byte(dense.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	capEnv := Env{RepoDir: dir, OutputCap: 500}
	capOut, err := capEnv.readFile(context.Background(), json.RawMessage(`{"path":"dense.go","outline":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(capOut, "(lines 1-100 of 100)") {
		t.Fatalf("byte-capped outline header should not claim full 1-100 range:\n%s", capOut)
	}
	if !strings.Contains(capOut, "Output capped. Outline shown through line ") {
		t.Fatalf("expected byte-capped footer:\n%s", capOut)
	}
}
