package review

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

func TestInitialPartsCacheL1(t *testing.T) {
	common := CommonPrompts{Repository: "repo-rules", Change: "diff-body"}

	survey := surveyInitialParts(common, "survey-task")
	if survey[0].Cache {
		t.Fatal("surveyInitialParts should not mark L1 Cache=true")
	}
	if !survey[1].Cache {
		t.Fatal("surveyInitialParts should mark L2 Cache=true")
	}

	group := initialParts(common, "group-task")
	if !group[0].Cache || !group[1].Cache {
		t.Fatalf("initialParts should mark both L1 and L2 Cache=true, got L1=%v L2=%v", group[0].Cache, group[1].Cache)
	}
}

func TestMarkLastPartCacheSkipsThinking(t *testing.T) {
	msgs := []llm.Message{
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "hi"}}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartText, Text: "summary"},
			{Kind: llm.PartReasoning, Text: "internal"},
		}},
	}
	marked := markLastPartCache(msgs)
	if !marked[1].Parts[0].Cache {
		t.Fatal("expected last non-reasoning part to be marked Cache=true")
	}
	if marked[1].Parts[1].Cache {
		t.Fatal("reasoning part must not be marked Cache=true")
	}
	if msgs[1].Parts[0].Cache {
		t.Fatal("markLastPartCache must not mutate caller slice")
	}
}

func TestDifferentLanguageGroupsShareByteIdenticalL0ToL2Prefixes(t *testing.T) {
	goFile := &diff.File{
		Path: "api/server.go", Status: diff.StatusModified, Added: 2,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "package api"}}}},
	}
	sqlFile := &diff.File{
		Path: "db/001_migrate.sql", Status: diff.StatusAdded, Added: 2,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "CREATE INDEX idx ON t(a);"}}}},
	}
	input := &source.ReviewInput{
		Mode:  source.ModeWorktree,
		Base:  "base",
		Rules: []source.RuleFile{{Path: "AGENTS.md", Content: "Repository rules always win."}},
		Diff:  &diff.Set{Files: []*diff.File{goFile, sqlFile}},
	}
	common := BuildCommon(input, "en")

	// L0-L2 must NEVER contain built-in checklist markers.
	for name, prefix := range map[string]string{"L0": common.System, "L1": common.Repository, "L2": common.Change} {
		if strings.Contains(prefix, "## Language and domain checklists") ||
			strings.Contains(prefix, "# Go review checklist") ||
			strings.Contains(prefix, "# SQL and migration review checklist") {
			t.Fatalf("%s must not contain language checklists:\n%s", name, prefix)
		}
	}

	groupGo := plan.Group{Index: 1, Items: []plan.Item{{File: goFile}}}
	groupSQL := plan.Group{Index: 2, Items: []plan.Item{{File: sqlFile}}}

	goParts := initialParts(common, ReviewTask(groupGo, 2, common.FullDiff, "en"))
	sqlParts := initialParts(common, ReviewTask(groupSQL, 2, common.FullDiff, "en"))
	surveyParts := surveyInitialParts(common, SurveyTask(input, "en"))

	if goParts[0].Text != sqlParts[0].Text || goParts[0].Text != surveyParts[0].Text {
		t.Fatal("L1 prefix differs across language groups and survey")
	}
	if goParts[1].Text != sqlParts[1].Text || goParts[1].Text != surveyParts[1].Text {
		t.Fatal("L2 prefix differs across language groups and survey")
	}
	if !strings.Contains(goParts[2].Text, "# Go review checklist") || strings.Contains(goParts[2].Text, "# SQL and migration review checklist") {
		t.Fatalf("Go group L3 task has wrong checklist:\n%s", goParts[2].Text)
	}
	if !strings.Contains(sqlParts[2].Text, "# SQL and migration review checklist") || strings.Contains(sqlParts[2].Text, "# Go review checklist") {
		t.Fatalf("SQL group L3 task has wrong checklist:\n%s", sqlParts[2].Text)
	}
	if !strings.Contains(surveyParts[2].Text, `<rules for="api/server.go">`) || !strings.Contains(surveyParts[2].Text, `<rules for="db/001_migrate.sql">`) {
		t.Fatalf("Survey L3 task missing multi-language <rules> blocks:\n%s", surveyParts[2].Text)
	}
}

type staticReadTool struct{ out string }

func (s staticReadTool) Name() string        { return "read_file" }
func (s staticReadTool) Description() string { return "read a file" }
func (s staticReadTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`)
}
func (s staticReadTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	return s.out, nil
}

func writeAnthropicSSE(w http.ResponseWriter, data string) {
	fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func countWireCacheBreakpoints(payload map[string]any) int {
	n := 0
	if sys, ok := payload["system"].([]any); ok {
		for _, item := range sys {
			if m, ok := item.(map[string]any); ok {
				if _, has := m["cache_control"]; has {
					n++
				}
			}
		}
	}
	if msgs, ok := payload["messages"].([]any); ok {
		for _, msg := range msgs {
			m, ok := msg.(map[string]any)
			if !ok {
				continue
			}
			blocks, _ := m["content"].([]any)
			for _, blk := range blocks {
				if bm, ok := blk.(map[string]any); ok {
					if _, has := bm["cache_control"]; has {
						n++
					}
				}
			}
		}
	}
	return n
}

func TestCompactionPreservesAnthropicCachePrefixBytes(t *testing.T) {
	common := CommonPrompts{
		System:     "L0 review system prompt",
		Repository: "L1 repository rules body",
		Change:     "L2 numbered diff body",
	}

	// Build a realistic Survey history with L2 + Survey tail cache breakpoints.
	surveyHistory := markLastPartCache([]llm.Message{
		{Role: "user", Parts: surveyInitialParts(common, "survey task")},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolAnthropic, Text: "survey reasoning", Signature: "sig-s"}},
			{Kind: llm.PartText, Text: "survey summary"},
		}},
	})

	var mu sync.Mutex
	var mainPayloads []map[string]any
	mainTurn := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")

		// Check if this is the compaction summarization call.
		sysBlocks, _ := body["system"].([]any)
		isCompact := false
		if len(sysBlocks) > 0 {
			if txt, _ := sysBlocks[0].(map[string]any)["text"].(string); strings.Contains(txt, "compaction assistant") {
				isCompact = true
			}
		}
		if isCompact {
			writeAnthropicSSE(w, `{"type":"message_start","usage":{"input_tokens":50}}`)
			writeAnthropicSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			writeAnthropicSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"### Completed\n- Checked f1.go"}}`)
			writeAnthropicSSE(w, `{"type":"content_block_stop","index":0}`)
			writeAnthropicSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12}}`)
			writeAnthropicSSE(w, `{"type":"message_stop"}`)
			return
		}

		mu.Lock()
		mainTurn++
		turn := mainTurn
		mainPayloads = append(mainPayloads, body)
		mu.Unlock()

		switch turn {
		case 1, 2, 3:
			inputTok := 300
			if turn == 3 {
				inputTok = 850 // 85% >= 80% hard compaction threshold
			}
			writeAnthropicSSE(w, fmt.Sprintf(`{"type":"message_start","usage":{"input_tokens":%d,"cache_read_input_tokens":0}}`, inputTok))
			writeAnthropicSSE(w, fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call-%d","name":"read_file"}}`, turn))
			writeAnthropicSSE(w, fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"f%d.go\"}"}}`, turn))
			writeAnthropicSSE(w, `{"type":"content_block_stop","index":0}`)
			writeAnthropicSSE(w, `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`)
			writeAnthropicSSE(w, `{"type":"message_stop"}`)
		default:
			writeAnthropicSSE(w, `{"type":"message_start","usage":{"input_tokens":200,"cache_read_input_tokens":150}}`)
			writeAnthropicSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			writeAnthropicSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"findings\":[]}"}}`)
			writeAnthropicSSE(w, `{"type":"content_block_stop","index":0}`)
			writeAnthropicSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}`)
			writeAnthropicSSE(w, `{"type":"message_stop"}`)
		}
	}))
	defer srv.Close()

	client := &llm.Client{
		Provider:    llm.Provider{Name: "test", Protocol: llm.ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"},
		IdleTimeout: 5 * time.Second,
	}
	cfg := agent.RunConfig{
		Model:         "claude-sonnet-4",
		System:        common.System,
		Tools:         []agent.Tool{staticReadTool{out: strings.Repeat("source line for compaction test\n", 80)}},
		History:       surveyHistory,
		MaxTurns:      10,
		ContextWindow: 1000,
	}
	res, err := agent.Run(context.Background(), client, cfg, []llm.Part{{Kind: llm.PartText, Text: "direction task prompt"}})
	if err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}
	if res.Stats.Compactions != 1 {
		t.Fatalf("expected 1 compaction, got %d", res.Stats.Compactions)
	}
	if len(mainPayloads) != 4 {
		t.Fatalf("expected 4 main Anthropic requests, got %d", len(mainPayloads))
	}

	// Compare wire-level JSON of system + frozen prefix messages[0..2] between Turn 2 (pre-compaction)
	// and Turn 4 (post-compaction). Turn 2 and Turn 4 both have subsequent messages after the frozen
	// prefix, so the rolling lastCacheable breakpoint sits at the tail in both requests.
	frozenCount := len(surveyHistory) + 1 // Survey[0], Survey[1](Cache), DirectionTask[2]
	wireHash := func(payload map[string]any) [sha256.Size]byte {
		msgs := payload["messages"].([]any)
		raw, err := json.Marshal(map[string]any{
			"system":   payload["system"],
			"tools":    payload["tools"],
			"messages": msgs[:frozenCount],
		})
		if err != nil {
			t.Fatalf("marshal wire prefix: %v", err)
		}
		return sha256.Sum256(raw)
	}

	preHash := wireHash(mainPayloads[1])
	postHash := wireHash(mainPayloads[3])
	if preHash != postHash {
		t.Fatalf("Anthropic wire prefix (L0 + L1 + L2 + Survey + DirectionTask) changed after compaction!")
	}
	if got := countWireCacheBreakpoints(mainPayloads[3]); got > 4 {
		t.Fatalf("post-compaction Anthropic request exceeded 4 cache breakpoints: got %d", got)
	}
	postMsgs := mainPayloads[3]["messages"].([]any)
	// Assert strict Anthropic role alternation across all wire messages after compaction.
	for i := 1; i < len(postMsgs); i++ {
		prevRole := postMsgs[i-1].(map[string]any)["role"]
		currRole := postMsgs[i].(map[string]any)["role"]
		if prevRole == currRole {
			t.Fatalf("post-compaction Anthropic request has adjacent %v roles at indices %d and %d", currRole, i-1, i)
		}
	}
	ackMsg := postMsgs[frozenCount].(map[string]any)
	if ackMsg["role"] != "assistant" {
		t.Fatalf("expected synthetic assistant ack at index %d, got role=%v", frozenCount, ackMsg["role"])
	}
	ackBlocks := ackMsg["content"].([]any)
	if _, hasCache := ackBlocks[0].(map[string]any)["cache_control"]; hasCache {
		t.Fatalf("synthetic ack must not consume an Anthropic cache_control breakpoint")
	}
	summaryMsg := postMsgs[frozenCount+1].(map[string]any)
	if summaryMsg["role"] != "user" {
		t.Fatalf("expected new user summary message at index %d, got role=%v", frozenCount+1, summaryMsg["role"])
	}
	summaryBlocks := summaryMsg["content"].([]any)
	if _, hasCache := summaryBlocks[0].(map[string]any)["cache_control"]; hasCache {
		t.Fatalf("summary message must not consume an Anthropic cache_control breakpoint")
	}
}

func TestRecheckRetainsCompactedReadProvenanceAcrossCheckpoint(t *testing.T) {
	reader := &recheckFileReader{head: "deadbeef"}
	cp := &agent.TurnCheckpoint{
		CompletedTurns: 4,
		BaseHistoryLen: 0,
		Messages: []llm.Message{
			llm.TextMessage("user", "recheck task"),
		},
		CompactedReads: []agent.CompactedRead{
			{Path: "internal/auth/token.go", First: 10, Last: 45},
		},
		CompactedPages: []agent.ReadPage{
			{
				ID:    "p1",
				Head:  "deadbeef",
				Start: 0,
				End:   20,
				Windows: []agent.ReadWindow{
					{Path: "internal/auth/session.go", First: 5, Bounds: []int{0, 10, 20}},
				},
			},
		},
	}

	reader.seedFromResumedTurnCheckpoint(context.Background(), cp)

	ev1 := rebuttalEvidence{Path: "internal/auth/token.go", Line: 25}
	if got := ev1.readPath(reader.reads); got != "internal/auth/token.go" {
		t.Fatalf("expected compacted read_file provenance to validate line 25, got %q", got)
	}
	ev2 := rebuttalEvidence{Path: "internal/auth/session.go", Line: 6}
	if got := ev2.readPath(reader.reads); got != "internal/auth/session.go" {
		t.Fatalf("expected compacted ReadPage provenance to validate line 6, got %q", got)
	}
}

func TestWorkerPoolTryAcquireEnforcesLimit(t *testing.T) {
	pool := NewWorkerPool(1)
	_, releaseMain, err := acquireWorkerSlot(context.Background(), pool, slotRequest{home: "m1"})
	if err != nil {
		t.Fatalf("acquireWorkerSlot failed: %v", err)
	}
	if extra := pool.TryAcquire("m1"); extra != nil {
		extra()
		t.Fatal("TryAcquire must return nil when max_concurrency=1 slot is occupied")
	}
	releaseMain()

	extra := pool.TryAcquire("m1")
	if extra == nil {
		t.Fatal("TryAcquire should succeed when a slot is free")
	}
	if second := pool.TryAcquire("m1"); second != nil {
		second()
		t.Fatal("TryAcquire must not exceed limit=1")
	}
	extra()
	if pool.InUse() != 0 {
		t.Fatalf("expected InUse=0 after release, got %d", pool.InUse())
	}
}
