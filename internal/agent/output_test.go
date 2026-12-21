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
	const marker = "\n[next_offset=123]"
	full := "first界" + strings.Repeat("界\"\n<\\"+marker, 6500) + marker
	stream := &fakeStreamer{responses: [][]llm.Event{toolEvents("large", "{}"), textEvents("done", "stop")}}
	cfg := runCfg()
	cfg.Tools = []Tool{stubTool{"large", full}, store}
	result, err := Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	history := result.Messages[2].Parts[0].ToolResult.Content
	preview, hint, ok := strings.Cut(history, "\n[read_result id=")
	if !ok || len(history) > 65536 || !strings.HasPrefix(preview, "first") || !strings.HasSuffix(preview, marker) {
		t.Fatalf("invalid preview (%d bytes)", len(history))
	}
	id, _, _ := strings.Cut(hint, " ")
	for _, limit := range []int{65536, 2048} {
		cfg.ToolOutputCap = limit
		var got strings.Builder
		middleMarker := false
		for offset := 0; ; {
			raw, _ := json.Marshal(map[string]any{"id": id, "offset": offset})
			page := executeOne(t.Context(), cfg, &llm.ToolUse{ID: "page", Name: "read_result", Args: raw}).ToolResult
			if page.IsError || len(page.Content) > limit || !utf8.ValidString(page.Content) {
				t.Fatal("invalid result page")
			}
			var frame struct {
				Body string          `json:"body"`
				Next json.RawMessage `json:"next_offset"`
			}
			if err := json.Unmarshal([]byte(page.Content), &frame); err != nil || len(frame.Body) == 0 {
				t.Fatalf("invalid page envelope: %v", err)
			}
			got.WriteString(frame.Body)
			if string(frame.Next) == "null" {
				if !strings.HasSuffix(frame.Body, marker) {
					t.Fatal("missing literal cursor at EOF")
				}
				break
			}
			if offset > 0 && strings.Contains(frame.Body, marker) {
				middleMarker = true
			}
			if err := json.Unmarshal(frame.Next, &offset); err != nil || offset != got.Len() || offset >= len(full) {
				t.Fatal("invalid byte cursor")
			}
		}
		if !middleMarker || got.String() != full {
			t.Fatal("readback lost data")
		}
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

func TestOutputResumeScopesAndExpiredPayload(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("a", 64)
	s := ResumeOutputs(dir, key, "head", nil)
	id := s.save(t.Context(), &llm.ToolUse{Name: "read_file", Args: json.RawMessage(`{"path":"x.go"}`)}, "x.go (lines 1-1 of 1)\n    1  guard\n")
	if id == "" {
		t.Fatal("save failed")
	}
	sources := s.Sources()
	args := json.RawMessage(fmt.Sprintf(`{"id":%q}`, id))
	s.CloseKeeping(sources)
	if _, err := ResumeOutputs(dir, key, "other", sources).Call(t.Context(), args); err == nil {
		t.Fatal("cross-head read")
	}
	if _, err := ResumeOutputs(dir, strings.Repeat("b", 64), "head", sources).Call(t.Context(), args); err == nil {
		t.Fatal("cross-checkpoint read")
	}
	page, err := ResumeOutputs(dir, key, "head", sources).Call(t.Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	DeleteResults(dir, key, sources)
	expired := ResumeOutputs(dir, key, "head", sources)
	if _, err := expired.Call(t.Context(), args); err == nil {
		t.Fatal("expired payload still readable")
	}
	if got, ok := expired.DeliveredPage(args, page); !ok || len(got.Windows) != 1 {
		t.Fatal("lost previously delivered evidence")
	}
}
