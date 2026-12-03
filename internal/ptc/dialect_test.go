package ptc

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
)

func TestPythonismHint(t *testing.T) {
	cases := []struct {
		name string
		code string
		want string
	}{
		{"import", "import os\nemit(\"x\")", "no import statement"},
		{"indented import", "  import os\nemit(\"x\")", "no import statement"},
		{"from import", "from os import path\nemit(\"x\")", "no from ... import statement"},
		{"while", "while True:\n    emit(\"x\")", "no while loop"},
		{"try", "try:\n    emit(\"x\")", "no try/except"},
		{"except", "except ValueError:\n    pass", "no try/except"},
		{"class", "class A:\n    pass", "no classes"},
		{"fstring", "emit(f\"{x}\")", "no f-strings"},
		{"clean script", "hits = grep({\"pattern\": \"TODO\"})\nemit(hits)", ""},
		{"keyword inside a string", "emit(\"the import statement is missing\")", ""},
		{"identifier that starts with import", "imports = []\nemit(str(imports))", ""},
		{"function definition", "def f(x):\n    return x\nemit(f(\"y\"))", ""},
		{"import inside a triple quoted string", "text = \"\"\"\nimport os\nwhile True:\n    pass\n\"\"\"\nemit(text)", ""},
		{"class inside a triple quoted string", "text = \"\"\"\nclass A:\n    pass\n\"\"\"\nemit(text)", ""},
		{"python words inside a comment", "# import os\n# while True:\n# try:\n# class A:\nemit(\"x\")", ""},
		{"f string inside a comment", "# f\"{x}\"\nemit(\"x\")", ""},
		{"f string inside a string", "emit(\"the f\\\" prefix\")", ""},
		{"real import after a string", "text = \"hello\"\nimport os\nemit(text)", "no import statement"},
		{"real while after a comment", "# a comment\nwhile True:\n    pass", "no while loop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pythonismHint(tc.code)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("hint = %q, want none", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("hint = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}

func TestPythonismStopsTheScriptBeforeAnyToolCall(t *testing.T) {
	fake := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{fake}, Options{})
	got := call(t, context.Background(), tool, "import os\nemit(grep({\"pattern\": \"x\"}))")
	if !strings.HasPrefix(got, "script error: ") {
		t.Fatalf("result = %q, want a script error", got)
	}
	if !strings.Contains(got, "no import statement") {
		t.Fatalf("result = %q, want the import hint", got)
	}
	if fake.calls() != 0 {
		t.Fatalf("the script made %d tool calls", fake.calls())
	}
}
