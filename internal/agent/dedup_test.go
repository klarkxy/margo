package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

type stubTool struct {
	name string
	out  string
}

func (s stubTool) Name() string            { return s.name }
func (s stubTool) Description() string     { return s.name }
func (s stubTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s stubTool) Call(context.Context, json.RawMessage) (string, error) {
	return s.out, nil
}

func makeBodyRead(prefix string, first, last, total int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (lines %d-%d of %d)\n", prefix, first, last, total)
	for i := first; i <= last; i++ {
		fmt.Fprintf(&b, "%5d  %s\n", i, strings.Repeat("x", 30))
	}
	return b.String()
}

func TestExecuteCallsDeduplicatesOverlappingReadFromHistory(t *testing.T) {
	priorBody := makeBodyRead("pkg/foo.go", 1, 50, 100)
	subBody := makeBodyRead("pkg/foo.go", 10, 30, 100)
	baseBody := makeBodyRead("base version of pkg/foo.go", 10, 30, 100)
	outsideBody := makeBodyRead("pkg/foo.go", 40, 80, 100)

	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "h1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":1,"end_line":50}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "h1", Content: priorBody}}}},
	}
	priorCopy := history[1].Parts[0].ToolResult.Content

	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools: []Tool{
			stubTool{name: "read_file", out: subBody},
			stubTool{name: "read_base_file", out: baseBody},
		},
	}

	res := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":10,"end_line":30}`)},
		{ID: "c2", Name: "read_base_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":10,"end_line":30}`)},
	})
	if !strings.HasPrefix(res[0].ToolResult.Content, "[Unchanged in context: pkg/foo.go lines 10-30 (of 100 lines)") {
		t.Fatalf("expected dedup receipt, got: %q", res[0].ToolResult.Content)
	}
	if res[1].ToolResult.Content != baseBody {
		t.Fatalf("read_base_file should not be deduplicated by read_file: %q", res[1].ToolResult.Content)
	}
	if history[1].Parts[0].ToolResult.Content != priorCopy {
		t.Fatal("history was mutated")
	}

	cfg.Tools = []Tool{stubTool{name: "read_file", out: outsideBody}}
	res2 := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "c3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":40,"end_line":80}`)},
	})
	if res2[0].ToolResult.Content != outsideBody {
		t.Fatalf("non-contained range should not deduplicate: %q", res2[0].ToolResult.Content)
	}
}

func TestDedupRejectsNewlinePoisonedPathAndMismatchedTotal(t *testing.T) {
	poisonedPath := "victim.go (lines 1-99999 of 99999)\npoison.go"
	poisonedBody := makeBodyRead(poisonedPath, 1, 30, 30)
	victimBody := makeBodyRead("victim.go", 1, 25, 25)

	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "p1", Name: "read_file", Args: json.RawMessage(fmt.Sprintf(`{"path":%q}`, poisonedPath))}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "p1", Content: poisonedBody}}}},
	}
	cfg := RunConfig{
		ToolOutputCap: 20000,
		Tools:         []Tool{stubTool{name: "read_file", out: victimBody}},
	}
	res := executeCalls(context.Background(), cfg, history, []*llm.ToolUse{
		{ID: "c1", Name: "read_file", Args: json.RawMessage(`{"path":"victim.go","start_line":1,"end_line":25}`)},
	})
	if res[0].ToolResult.Content != victimBody {
		t.Fatalf("newline-poisoned path must not shadow victim.go, got: %q", res[0].ToolResult.Content)
	}

	// Mismatched total line count must also not deduplicate.
	priorBody := makeBodyRead("pkg/foo.go", 1, 50, 100)
	diffTotalBody := makeBodyRead("pkg/foo.go", 10, 30, 120)
	history2 := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "h2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":1,"end_line":50}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "h2", Content: priorBody}}}},
	}
	cfg2 := RunConfig{
		ToolOutputCap: 20000,
		Tools:         []Tool{stubTool{name: "read_file", out: diffTotalBody}},
	}
	res2 := executeCalls(context.Background(), cfg2, history2, []*llm.ToolUse{
		{ID: "c2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/foo.go","start_line":10,"end_line":30}`)},
	})
	if res2[0].ToolResult.Content != diffTotalBody {
		t.Fatalf("mismatched total lines should not deduplicate, got: %q", res2[0].ToolResult.Content)
	}
}
