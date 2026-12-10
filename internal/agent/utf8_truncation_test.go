package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

type nonUTF8Tool struct{ payload string }

func (t nonUTF8Tool) Name() string            { return "read_file" }
func (t nonUTF8Tool) Description() string     { return "test" }
func (t nonUTF8Tool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t nonUTF8Tool) Call(context.Context, json.RawMessage) (string, error) {
	return t.payload, nil
}

func TestExecuteOneTruncatesNonUTF8WithoutWipingOutput(t *testing.T) {
	payload := "\xff" + strings.Repeat("a", 25000)
	cfg := RunConfig{ToolOutputCap: 20000, Tools: []Tool{nonUTF8Tool{payload: payload}}}
	part := executeOne(context.Background(), cfg, &llm.ToolUse{
		ID:   "tc-1",
		Name: "read_file",
		Args: json.RawMessage(`{}`),
	})
	if part.ToolResult == nil || len(part.ToolResult.Content) < 20000 {
		t.Fatalf("expected ~20000 bytes preserved, got len=%d", len(part.ToolResult.Content))
	}
}
