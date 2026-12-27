package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

func TestVerifiedLegacySourcesFromCompactedRead(t *testing.T) {
	s := ResumeOutputs(t.TempDir(), strings.Repeat("a", 64), "head", nil)
	defer s.Close()
	read := &llm.ToolUse{ID: "reader", Name: "read_file", Args: json.RawMessage(`{"path":"x.go"}`)}
	cfg := RunConfig{Tools: []Tool{s}, ToolOutputCap: 256}
	payload := "x.go (lines 1-2 of 2)\n    1  first\n    2  " + strings.Repeat("large", 1024) + "\n"
	part := modelOutput(t.Context(), cfg, read, payload)
	msgs := []llm.Message{{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: read}}}, {Role: "user", Parts: []llm.Part{part}}}
	if len(s.Sources()) != 1 {
		t.Fatal("expected real paged output")
	}
	for id := range s.Sources() {
		check := func(want int) {
			t.Helper()
			if got := len(s.VerifiedLegacySources(msgs, nil)[id].Windows); got != want {
				t.Fatalf("got %d windows, want %d", got, want)
			}
		}
		check(1)
		read.Args = json.RawMessage(`{"path":"other.go"}`)
		check(0)
		read.Args = json.RawMessage(`{"path":"x.go"}`)
		part.ToolResult.IsError = true
		check(0)
		part.ToolResult.IsError = false
		part.ToolResult.ToolUseID = "different"
		check(0)
	}
}
