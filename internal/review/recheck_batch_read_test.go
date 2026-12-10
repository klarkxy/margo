package review

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
)

type fakeBatchReadTool struct{}

func (fakeBatchReadTool) Name() string            { return "read_files" }
func (fakeBatchReadTool) Description() string     { return "batch read" }
func (fakeBatchReadTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (fakeBatchReadTool) Call(context.Context, json.RawMessage) (string, error) {
	return "=== [1/1] ===\nfoo.go (lines 1-2 of 2)\n    1  package foo\n    2  func Bar() {}\n", nil
}

func TestTrackRecheckReadsRecordsReadFilesCalls(t *testing.T) {
	wrapped, reader := trackRecheckReads([]agent.Tool{fakeBatchReadTool{}})
	_, err := wrapped[0].Call(context.Background(), json.RawMessage(`{"files":[{"path":"foo.go","start":1,"end":2}]}`))
	if err != nil {
		t.Fatal(err)
	}
	ev := rebuttalEvidence{Path: "foo.go", Line: 2}
	if got := ev.readPath(reader.reads); got != "foo.go" {
		t.Fatalf("expected foo.go recorded from read_files, got %q (reads=%+v)", got, reader.reads)
	}
}
