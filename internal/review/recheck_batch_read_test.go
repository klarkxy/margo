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
func (fakeBatchReadTool) ReadOnly() bool          { return true }
func (fakeBatchReadTool) Call(context.Context, json.RawMessage) (string, error) {
	return "=== [1/1] ===\nfoo.go (lines 1-2 of 2)\n    1  package foo\n    2  func Bar() {}\n", nil
}

type fakePreloadReadTool struct {
	preloaded []json.RawMessage
}

func (*fakePreloadReadTool) Name() string            { return "read_file" }
func (*fakePreloadReadTool) Description() string     { return "read file" }
func (*fakePreloadReadTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (*fakePreloadReadTool) ReadOnly() bool          { return true }
func (f *fakePreloadReadTool) PreloadReads(_ context.Context, args []json.RawMessage) {
	f.preloaded = append([]json.RawMessage(nil), args...)
}
func (*fakePreloadReadTool) Call(context.Context, json.RawMessage) (string, error) {
	return "foo.go (lines 1-2 of 2)\n    1  package foo\n    2  func Bar() {}\n", nil
}

func TestTrackRecheckReadsRecordsReadFilesCalls(t *testing.T) {
	single := &fakePreloadReadTool{}
	wrapped, reader := trackRecheckReads([]agent.Tool{single, fakeBatchReadTool{}})

	if ro, ok := wrapped[1].(interface{ ReadOnly() bool }); !ok || !ro.ReadOnly() {
		t.Fatalf("expected wrapped read_files to preserve ReadOnly()")
	}
	preloader, ok := wrapped[0].(interface {
		PreloadReads(context.Context, []json.RawMessage)
	})
	if !ok {
		t.Fatalf("expected wrapped read_file to preserve PreloadReads()")
	}
	wantArgs := []json.RawMessage{
		json.RawMessage(`{"path":"a.go"}`),
		json.RawMessage(`{"path":"b.go"}`),
	}
	preloader.PreloadReads(context.Background(), wantArgs)
	if len(single.preloaded) != len(wantArgs) {
		t.Fatalf("preloaded = %d args, want %d", len(single.preloaded), len(wantArgs))
	}

	_, err := wrapped[1].Call(context.Background(), json.RawMessage(`{"files":[{"path":"foo.go","start":1,"end":2}]}`))
	if err != nil {
		t.Fatal(err)
	}
	ev := rebuttalEvidence{Path: "foo.go", Line: 2}
	if got := ev.readPath(reader.reads); got != "foo.go" {
		t.Fatalf("expected foo.go recorded from read_files, got %q (reads=%+v)", got, reader.reads)
	}
}
