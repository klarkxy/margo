package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
)

func TestOutputHistoryAndReadback(t *testing.T) {
	store := &OutputStore{Dir: t.TempDir()}
	defer store.Close()
	full := "first" + strings.Repeat("界", 50000) + "last"
	stream := &fakeStreamer{responses: [][]llm.Event{toolEvents("large", "{}"), textEvents("done", "stop")}}
	cfg := runCfg()
	cfg.Tools = []Tool{stubTool{"large", full}, store}
	result, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	history := result.Messages[2].Parts[0].ToolResult.Content
	preview, hint, ok := strings.Cut(history, "\n[read_result id=")
	if !ok || len(history) > 65536 || !strings.HasPrefix(preview, "first") || !strings.HasSuffix(preview, "last") {
		t.Fatalf("invalid preview (%d bytes)", len(history))
	}
	id, _, _ := strings.Cut(hint, " ")
	var got strings.Builder
	for offset := 0; ; {
		raw, _ := json.Marshal(map[string]any{"id": id, "offset": offset})
		page := executeOne(t.Context(), cfg, &llm.ToolUse{ID: "page", Name: "read_result", Args: raw}).ToolResult
		if page.IsError || len(page.Content) > 65536 || !utf8.ValidString(page.Content) {
			t.Fatal("invalid result page")
		}
		body, next, more := strings.Cut(page.Content, "\n[next_offset=")
		got.WriteString(body)
		if !more {
			break
		}
		if _, err := fmt.Sscanf(next, "%d]", &offset); err != nil || offset != got.Len() || len(body) == 0 {
			t.Fatal("page did not advance")
		}
	}
	if got.String() != full {
		t.Fatal("readback lost data")
	}
	for _, args := range []string{fmt.Sprintf(`{"id":%q,"offset":6}`, id), `{"id":"../../anything"}`, fmt.Sprintf(`{"id":%q,"offset":-1}`, id)} {
		if _, err := store.Call(t.Context(), json.RawMessage(args)); err == nil {
			t.Fatal("accepted invalid page")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.Call(ctx, json.RawMessage(`{}`)); err != context.Canceled {
		t.Fatal(err)
	}
	store.Close()
	entries, err := os.ReadDir(store.Dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("temporary results left behind")
	}
}

func TestOutputLimitsAreLocalToEachCall(t *testing.T) {
	store := &OutputStore{Dir: t.TempDir()}
	defer store.Close()
	cfg := RunConfig{Tools: []Tool{store, stubTool{"huge", strings.Repeat("x", 16<<20+1)}, stubTool{"binary", "private\x00binary"}, stubTool{"ok", "done"}}}
	results := executeCalls(t.Context(), cfg, nil, schedulerCalls("huge", "binary", "ok"))
	if !results[0].ToolResult.IsError || !results[1].ToolResult.IsError || strings.Contains(results[1].ToolResult.Content, "private") || results[2].ToolResult.Content != "done" {
		t.Fatal("oversize or binary error escaped call")
	}
	entries, err := os.ReadDir(store.Dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("persisted a rejected result")
	}
}
