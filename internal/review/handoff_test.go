package review

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestShouldSlimSurveyHistoryGating(t *testing.T) {
	opts := Options{Model: "home-model", EndpointModel: "home"}
	homeEp := Endpoint{Name: "home", ContextWindow: 256_000}
	spareEp := Endpoint{Name: "spare", ContextWindow: 256_000}

	smallSurvey := agent.Result{
		Text: "survey summary",
		Messages: []llm.Message{
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "L1"}, {Kind: llm.PartText, Text: "L2", Cache: true}, {Kind: llm.PartText, Text: "task"}}},
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartText, Text: "survey summary"}}},
		},
	}

	// Warm home cache + small survey -> keep full transcript (do not slim).
	if shouldSlimSurveyHistory(opts, smallSurvey, homeEp, 2, true) {
		t.Fatal("warm home cache with small survey should not slim")
	}
	// Overflow endpoint -> always slim (cold cache).
	if !shouldSlimSurveyHistory(opts, smallSurvey, spareEp, 2, true) {
		t.Fatal("overflow endpoint should always slim")
	}
	// Cold planner cache on home -> slim.
	if !shouldSlimSurveyHistory(opts, smallSurvey, homeEp, 2, false) {
		t.Fatal("cold planner cache on home should slim")
	}

	// Large fanout payoff (e.g. 50k survey * 6 workers = 300k > 250k) -> slim even when warm.
	medSurvey := agent.Result{
		Text: "survey summary",
		Messages: []llm.Message{
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: strings.Repeat("a", 200_000)}}}, // ~50k tokens
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartText, Text: "survey summary"}}},
		},
	}
	if !shouldSlimSurveyHistory(opts, medSurvey, homeEp, 6, true) {
		t.Fatal("high survey*workerCount fanout should trigger slimming")
	}
	if shouldSlimSurveyHistory(opts, medSurvey, homeEp, 2, true) {
		t.Fatal("moderate survey with 2 workers should stay unslimmed when cache is warm")
	}
}

func TestIsPlannerCacheWarm(t *testing.T) {
	if !isPlannerCacheWarm(llm.Usage{}, 5*time.Second, false) {
		t.Fatal("zero usage fast planner should default to warm")
	}
	if !isPlannerCacheWarm(llm.Usage{UncachedInput: 100, CacheRead: 900}, 5*time.Second, false) {
		t.Fatal("90% hit rate should be warm")
	}
	if isPlannerCacheWarm(llm.Usage{UncachedInput: 800, CacheRead: 200}, 5*time.Second, false) {
		t.Fatal("20% hit rate should be cold")
	}
	if isPlannerCacheWarm(llm.Usage{UncachedInput: 100, CacheRead: 900}, 2*time.Minute, false) {
		t.Fatal("slow planner (>90s) should be treated as cold")
	}
	if isPlannerCacheWarm(llm.Usage{}, 5*time.Second, true) {
		t.Fatal("planner fallback should be treated as cold")
	}
}

func TestSlimSurveyHistoryPreservesL0L2StripsNoiseAndKeepsCitedReads(t *testing.T) {
	common := CommonPrompts{
		System:     "L0 system",
		Repository: "L1 repo rules",
		Change:     "L2 numbered diff",
	}
	initial := surveyInitialParts(common, "survey task")
	narrowOut := "internal/auth/token.go (lines 1-2 of 3)\n    1  package auth\n    2  func Narrow() {}\n"
	wideOut := "internal/auth/token.go (lines 1-3 of 3)\n    1  package auth\n    2  func Narrow() {}\n    3  func CheckToken() error { return nil }\n"
	uncitedOut := "internal/util/unused.go (lines 1-2 of 2)\n    1  package util\n    2  func UnusedHelper() {}\n"

	survey := agent.Result{
		Text: "Key finding area: internal/auth/token.go CheckToken handles auth validation.",
		Messages: []llm.Message{
			{Role: "user", Parts: initial},
			// Turn 1: reasoning + narrow read + 0-match grep + errored call
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: "SECRET_REASONING_THOUGHT"}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t1", Name: "read_file", Args: json.RawMessage(`{"path":"internal/auth/token.go","start_line":1,"end_line":2}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t2", Name: "grep", Args: json.RawMessage(`{"pattern":"NO_MATCH_TOKEN"}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t3", Name: "read_file", Args: json.RawMessage(`{"path":"missing.go"}`)}},
			}},
			{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t1", Content: narrowOut}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t2", Content: "no matches found"}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t3", Content: "ERROR_MISSING_FILE", IsError: true}},
			}},
			// Turn 2: wider read superseding t1 + uncited read
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t4", Name: "read_file", Args: json.RawMessage(`{"path":"internal/auth/token.go","start_line":1,"end_line":3}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t5", Name: "read_file", Args: json.RawMessage(`{"path":"internal/util/unused.go","start_line":1,"end_line":2}`)}},
			}},
			{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t4", Content: wideOut}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t5", Content: uncitedOut}},
			}},
			// Final assistant survey summary
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: "FINAL_REASONING"}},
				{Kind: llm.PartText, Text: "Key finding area: internal/auth/token.go CheckToken handles auth validation."},
			}},
		},
	}

	slim := slimSurveyHistory(common, "survey task", survey, 256_000)
	if len(slim) != 2 {
		t.Fatalf("expected 2-message slimmed history, got %d", len(slim))
	}
	// Message 0 must be byte-identical to original L1 + L2 + surveyTask.
	if slim[0].Role != "user" || len(slim[0].Parts) != 3 {
		t.Fatalf("unexpected msg 0: %+v", slim[0])
	}
	for i := 0; i < 3; i++ {
		if slim[0].Parts[i].Text != initial[i].Text || slim[0].Parts[i].Cache != initial[i].Cache {
			t.Fatalf("msg0 part %d drifted: got %+v want %+v", i, slim[0].Parts[i], initial[i])
		}
	}
	// Message 1 must be assistant, Cache=true, zero reasoning/tool_use/tool_result parts.
	if slim[1].Role != "assistant" || len(slim[1].Parts) != 1 || !slim[1].Parts[0].Cache {
		t.Fatalf("unexpected msg 1: %+v", slim[1])
	}
	body := slim[1].Parts[0].Text
	if !strings.Contains(body, "CheckToken handles auth validation") {
		t.Fatalf("missing survey summary in slimmed handoff:\n%s", body)
	}
	if !strings.Contains(body, "func CheckToken() error") {
		t.Fatalf("missing cited wider read in slimmed handoff:\n%s", body)
	}
	if strings.Count(body, "func Narrow()") != 1 {
		t.Fatalf("superseded narrow read was not deduplicated:\n%s", body)
	}
	for _, forbidden := range []string{"SECRET_REASONING_THOUGHT", "FINAL_REASONING", "NO_MATCH_TOKEN", "ERROR_MISSING_FILE", "UnusedHelper"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("slimmed handoff leaked stripped content %q:\n%s", forbidden, body)
		}
	}
}
