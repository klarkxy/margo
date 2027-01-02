package review

import (
	"encoding/json"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

func TestRecheckFileReaderRecordsReadFilesToolResults(t *testing.T) {
	reader := newRecheckFileReader("head-a", nil)
	calls := []*llm.ToolUse{{
		ID:   "call-1",
		Name: "read_files",
		Args: json.RawMessage(`{"files":[{"path":"foo.go","start":1,"end":2}]}`),
	}}
	results := []llm.Part{{
		Kind: llm.PartToolResult,
		ToolResult: &llm.ToolResult{
			ToolUseID: "call-1",
			Content:   "=== [1/1] ===\nfoo.go (lines 1-2 of 2)\n    1  package foo\n    2  func Bar() {}\n",
		},
	}}
	reader.recordToolResults(nil, calls, results)
	ev := rebuttalEvidence{Path: "foo.go", Line: 2}
	if got := ev.readPath(reader.reads); got != "foo.go" {
		t.Fatalf("expected foo.go recorded from read_files, got %q (reads=%+v)", got, reader.reads)
	}
}
