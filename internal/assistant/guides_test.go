package assistant

import (
	"encoding/json"
	"io/fs"
	"path"
	"strings"
	"testing"
	"unicode"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestGuideCatalogIntegrity(t *testing.T) {
	entries, err := fs.ReadDir(guideFS, "guides")
	if err != nil {
		t.Fatalf("read embedded guides dir: %v", err)
	}
	embedded := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || path.Ext(entry.Name()) != ".md" {
			continue
		}
		embedded["guides/"+entry.Name()] = true
	}

	seenIDs := make(map[string]bool, len(guideCatalog))
	for _, g := range guideCatalog {
		if g.ID == "" || g.File == "" || g.Summary == "" {
			t.Fatalf("incomplete guide catalog entry: %+v", g)
		}
		if seenIDs[g.ID] {
			t.Fatalf("duplicate guide ID %q", g.ID)
		}
		seenIDs[g.ID] = true
		if !embedded[g.File] {
			t.Fatalf("guide %q references missing embedded file %q", g.ID, g.File)
		}
		delete(embedded, g.File)

		_, content, ok := lookupGuide(g.ID)
		if !ok || content == "" {
			t.Fatalf("failed to load guide %q", g.ID)
		}
		if !strings.HasPrefix(content, "# ") {
			t.Fatalf("guide %q must start with a markdown h1 heading", g.ID)
		}
		for _, r := range content {
			if unicode.Is(unicode.So, r) && r >= 0x2600 {
				t.Fatalf("guide %q contains disallowed symbol/emoji rune %U", g.ID, r)
			}
		}
	}
	if len(embedded) > 0 {
		t.Fatalf("unregistered embedded guide files: %v", embedded)
	}
}

func TestReadGuideToolAllTopicsFitWithoutTruncation(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"topics": guideTopicIDs()})
	if err != nil {
		t.Fatalf("marshal topics: %v", err)
	}
	session := toolSession{}
	out := session.executeTool(t.Context(), "m1", "t1", "read_guide", raw)
	if out.IsError || out.Err != nil {
		t.Fatalf("read_guide all topics failed: %+v", out)
	}
	if strings.HasSuffix(out.Output, "...(truncated)") {
		t.Fatalf("read_guide output truncated at %d bytes; keep guides concise", len(out.Output))
	}
	var payload struct {
		Guides []struct {
			Topic   string `json:"topic"`
			Content string `json:"content"`
		} `json:"guides"`
	}
	if err := json.Unmarshal([]byte(out.Output), &payload); err != nil {
		t.Fatalf("unmarshal read_guide output: %v", err)
	}
	if len(payload.Guides) != len(guideCatalog) {
		t.Fatalf("loaded %d guides, want %d", len(payload.Guides), len(guideCatalog))
	}
	if !strings.Contains(out.Output, "Sync fork") {
		t.Fatalf("expected watch_scope guide to document Sync fork behavior")
	}
}

func TestReadGuideToolEdgeCases(t *testing.T) {
	session := toolSession{}

	t.Run("deduplicates and normalizes topics", func(t *testing.T) {
		out := session.executeTool(t.Context(), "m1", "t1", "read_guide", json.RawMessage(`{"topics":[" WATCH_SCOPE ","watch_scope","auto_post"]}`))
		if out.IsError {
			t.Fatalf("unexpected error: %+v", out)
		}
		if out.Summary != "Loaded guides: watch_scope, auto_post" {
			t.Fatalf("summary = %q", out.Summary)
		}
	})

	t.Run("accepts singular topic fallback", func(t *testing.T) {
		out := session.executeTool(t.Context(), "m1", "t1", "read_guide", json.RawMessage(`{"topic":"rules_routing"}`))
		if out.IsError {
			t.Fatalf("unexpected error: %+v", out)
		}
		if out.Summary != "Loaded guide: rules_routing" {
			t.Fatalf("summary = %q", out.Summary)
		}
	})

	t.Run("rejects empty topics", func(t *testing.T) {
		out := session.executeTool(t.Context(), "m1", "t1", "read_guide", json.RawMessage(`{}`))
		if !out.IsError || !strings.Contains(out.Output, "watch_scope") {
			t.Fatalf("expected error listing available topics, got: %+v", out)
		}
	})

	t.Run("rejects unknown topic", func(t *testing.T) {
		out := session.executeTool(t.Context(), "m1", "t1", "read_guide", json.RawMessage(`{"topics":["watch_scope","nonexistent"]}`))
		if !out.IsError || !strings.Contains(out.Output, "nonexistent") || !strings.Contains(out.Output, "available topics") {
			t.Fatalf("expected unknown topic error, got: %+v", out)
		}
	})
}

func TestPromptsAndToolSchemaExposeProgressiveGuideIndex(t *testing.T) {
	var found *llm.ToolDef
	for _, d := range toolDefs() {
		if d.Name == "read_guide" {
			cp := d
			found = &cp
			break
		}
	}
	if found == nil {
		t.Fatal("read_guide tool not registered in toolDefs")
	}
	if !json.Valid(found.Schema) {
		t.Fatalf("invalid read_guide schema JSON: %s", string(found.Schema))
	}

	directPrompt := systemPrompt("zh")
	desktopSession := toolSession{plan: &draftPlan{input: store.DefaultConfig(), work: store.DefaultConfig()}}
	desktopPrompt := desktopSession.prompt("zh")

	for label, p := range map[string]string{"direct": directPrompt, "desktop": desktopPrompt} {
		if !strings.Contains(p, "read_guide") {
			t.Fatalf("%s prompt missing read_guide guidance", label)
		}
		for _, g := range guideCatalog {
			if !strings.Contains(p, "- "+g.ID+":") {
				t.Fatalf("%s prompt missing guide index entry for %q", label, g.ID)
			}
			if !strings.Contains(string(found.Schema), `"`+g.ID+`"`) {
				t.Fatalf("read_guide schema missing enum entry for %q", g.ID)
			}
		}
	}
}

func TestDesktopComposeReadGuideLeavesDraftUntouched(t *testing.T) {
	b := newFakeBackend()
	s := NewService(Options{
		Backend:  b,
		StateDir: t.TempDir(),
		Stream:   scriptedStream(desktopCall("read_guide", `{"topics":["watch_scope","auto_post"]}`)),
	})
	if _, err := s.Compose(ComposeRequest{Text: "Will syncing a fork trigger reviews?"}); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, s)
	if snap.Error != "" {
		t.Fatalf("unexpected error: %s", snap.Error)
	}
	if snap.Proposal != nil || b.savedCount != 0 {
		t.Fatalf("read_guide unexpectedly created a proposal or saved config: proposal=%+v saved=%d", snap.Proposal, b.savedCount)
	}
	tb := snap.Messages[1].Blocks[0].Tool
	if tb == nil || tb.Name != "read_guide" || tb.Status != ToolStatusDone || tb.Proposed || !strings.Contains(tb.Output, "Sync fork") {
		t.Fatalf("unexpected read_guide tool block: %+v", tb)
	}
}
