package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

func TestRebaseReadReceiptsPreservesDependencySource(t *testing.T) {
	const path = "vendor/example.com/lib/a.go"
	for _, note := range []string{"[system cache: example.com/lib@v1.4.0]", "[dependency replace: example.com/lib -> local/lib]", "[dependency fallback: local installation]", "[unknown source]"} {
		text := path + " (lines 1-2 of 2)\n" + note + "\n    1  hidden\n    2  " + strings.Repeat("x", 450) + "\n"
		w, ok := extractReadWindow("read_file", path, false, text)
		if !ok {
			t.Fatal("invalid fixture")
		}
		got, ok := w.numberedExcerpt(2, 2)
		if strings.HasPrefix(note, "[dependency fallback:") || note == "[unknown source]" {
			if ok {
				t.Fatal("reconstructed unverified source")
			}
			continue
		}
		if !ok || !strings.Contains(got, note+"\n    2  ") || strings.Contains(got, "hidden") {
			t.Fatalf("lost origin: %q", got)
		}
		call := &llm.ToolUse{Name: "read_file", Args: json.RawMessage(`{"path":"vendor/example.com/lib/a.go"}`)}
		if len(sourceWindows(call, got)) != 0 {
			t.Fatal("dependency credited as head evidence")
		}
	}
}

func TestRebaseReadReceiptsUsesEarlierResultsInDeliveryOrder(t *testing.T) {
	const path = "file.go"
	raw := json.RawMessage(`{"path":"file.go"}`)
	body := "file.go (lines 1-2 of 2)\n    1  " + strings.Repeat("x", 450) + "\n    2  other\n"
	w, ok := extractReadWindow("read_file", path, false, body)
	if !ok {
		t.Fatal("fixture is not a read window")
	}
	for _, batch := range []bool{false, true} {
		a := llm.ToolUse{ID: "a", Name: "read_file", Args: raw}
		b := llm.ToolUse{ID: "b", Name: "read_file", Args: raw}
		uses := []llm.Part{{Kind: llm.PartToolUse, ToolUse: &a}, {Kind: llm.PartToolUse, ToolUse: &b}}
		results := []llm.Part{toolResultPart(a, body, false), toolResultPart(b, w.receipt(1, 1), false)}
		if batch {
			a.Name = "read_files"
			a.Args = json.RawMessage(`{"files":[{"path":"file.go"},{"path":"file.go"}]}`)
			uses = uses[:1]
			results = []llm.Part{toolResultPart(a, "=== [1/2] ===\n"+body+"=== [2/2] ===\n"+w.receipt(1, 1), false)}
		}
		tail := []llm.Message{llm.TextMessage("user", "task"), {Role: "assistant", Parts: uses}, {Role: "user", Parts: results}}
		old := TurnCheckpoint{BaseHistoryLen: 2, Messages: append([]llm.Message{llm.TextMessage("user", "prefix"), llm.TextMessage("assistant", "summary")}, tail...)}
		next := TurnCheckpoint{Messages: CloneMessagesWithCacheMarks(tail, nil)}
		if !RebaseReadReceipts(&old, &next) || !strings.Contains(next.Messages[2].Parts[len(results)-1].ToolResult.Content, w.receipt(1, 1)) {
			t.Fatalf("batch=%t lost valid same-turn receipt", batch)
		}
		// A receipt cannot refer forward or to a different path.
		results[0].ToolResult.Content = strings.Replace(results[0].ToolResult.Content, "file.go", "wrong.go", 1)
		next.Messages = CloneMessagesWithCacheMarks(tail, nil)
		if RebaseReadReceipts(&old, &next) {
			t.Fatalf("batch=%t accepted unrelated source", batch)
		}
	}
}
