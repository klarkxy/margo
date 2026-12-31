package review

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestMetricsCollectorFullRunDimensionsAndJSON(t *testing.T) {
	c := NewMetricsCollector(RunMetricsInit{
		Mode:          "survey",
		DiffBytes:     12345,
		ReviewedLines: 420,
		ContextWindow: 200000,
	})
	c.RecordFailoverWait(1500 * time.Millisecond)
	c.RecordFailoverWait(500 * time.Millisecond)

	t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

	// Survey agent: 2 turns, reads a.go twice (same-agent reread) and b.go once.
	surveyObs := c.AgentObserver(AgentMeta{
		Name:   "survey",
		Kind:   "survey",
		Model:  "deepseek-reasoner",
		Effort: "high",
	})
	surveyObs.RecordQueueWait(120 * time.Millisecond)
	surveyObs.OnTurn(agent.TurnEvent{
		Turn:           1,
		TTFT:           800 * time.Millisecond,
		ActiveDuration: 4 * time.Second,
		ToolDuration:   200 * time.Millisecond,
		Usage:          llm.Usage{UncachedInput: 10000, CacheRead: 0, Output: 500, Reasoning: 300},
		ToolCalls: []agent.ToolCallRecord{
			{Name: "read_file", ReadPath: "pkg/a.go", ReadStart: 1, ReadEnd: 30},  // span 30 <= 40
			{Name: "read_file", ReadPath: "pkg/b.go", ReadStart: 1, ReadEnd: 100}, // span 100 > 40
			{Name: "grep", ZeroMatch: true},
			{Name: "grep", ZeroMatch: false},
		},
		Timestamp: t0,
	})
	surveyObs.OnTurn(agent.TurnEvent{
		Turn:           2,
		TTFT:           300 * time.Millisecond,
		ActiveDuration: 6 * time.Second,
		ToolDuration:   100 * time.Millisecond,
		Usage:          llm.Usage{UncachedInput: 2000, CacheRead: 9500, Output: 800, Reasoning: 400},
		ToolCalls: []agent.ToolCallRecord{
			{Name: "read_file", ReadPath: "pkg/a.go", ReadStart: 1, ReadEnd: 30, DedupHit: true},
			{Name: "read_file", ReadPath: "pkg/c.go", ReadStart: 50, ReadEnd: 10, RangeSwapped: true, IsError: true},
		},
		Timestamp: t0.Add(5 * time.Second),
	})
	surveyObs.RecordTiming(t0, t0.Add(10*time.Second))

	// Planner agent: 1 turn, 90% turn-1 cache hit rate.
	plannerObs := c.AgentObserver(AgentMeta{
		Name:   "planner",
		Kind:   "planner",
		Model:  "deepseek-reasoner",
		Effort: "high",
	})
	plannerObs.OnTurn(agent.TurnEvent{
		Turn:           1,
		TTFT:           450 * time.Millisecond,
		ActiveDuration: 3 * time.Second,
		Usage:          llm.Usage{UncachedInput: 1500, CacheRead: 13500, Output: 600},
		Timestamp:      t0.Add(11 * time.Second),
	})
	plannerObs.RecordTiming(t0.Add(10*time.Second), t0.Add(13*time.Second))

	// Three direction reviewers with durations 10s, 20s, 50s -> median 20s, max 50s -> straggler_ratio = 2.5.
	d1 := c.AgentObserver(AgentMeta{
		Name:        "reviewer-d1",
		Kind:        "reviewer",
		Model:       "deepseek-reasoner",
		Effort:      "high",
		DirectionID: "d:1",
	})
	d1.OnTurn(agent.TurnEvent{
		Turn:           1,
		TTFT:           500 * time.Millisecond,
		ActiveDuration: 10 * time.Second,
		Usage:          llm.Usage{UncachedInput: 1000, CacheRead: 19000, Output: 700, Reasoning: 200},
		ToolCalls: []agent.ToolCallRecord{
			{Name: "read_file", ReadPath: "pkg/a.go", ReadStart: 1, ReadEnd: 120}, // cross-agent reread with survey
		},
		Timestamp: t0.Add(14 * time.Second),
	})
	d1.RecordTiming(t0.Add(13*time.Second), t0.Add(23*time.Second))

	d2 := c.AgentObserver(AgentMeta{
		Name:        "reviewer-d2",
		Kind:        "reviewer",
		DirectionID: "d:2",
	})
	d2.SetModel("kimi-k2", "medium", true)
	d2.OnTurn(agent.TurnEvent{
		Turn:           1,
		TTFT:           900 * time.Millisecond,
		ActiveDuration: 20 * time.Second,
		Usage:          llm.Usage{UncachedInput: 12000, CacheRead: 0, Output: 400},
		ToolCalls: []agent.ToolCallRecord{
			{Name: "read_file", ReadPath: "pkg/b.go", ReadStart: 1, ReadEnd: 80}, // cross-agent reread with survey
			{Name: "read_base_file", ReadPath: "pkg/b.go", ReadStart: 1, ReadEnd: 80},
		},
		Timestamp: t0.Add(15 * time.Second),
	})
	d2.RecordTiming(t0.Add(13*time.Second), t0.Add(33*time.Second))

	d3 := c.AgentObserver(AgentMeta{
		Name:        "reviewer-d3",
		Kind:        "reviewer",
		Model:       "deepseek-reasoner",
		DirectionID: "d:3",
	})
	d3.OnTurn(agent.TurnEvent{
		Turn:                  1,
		ActiveDuration:        25 * time.Second,
		EstimatedPromptTokens: 45000, // zero-usage fallback!
		Timestamp:             t0.Add(16 * time.Second),
	})
	d3.OnTurn(agent.TurnEvent{
		Turn:           2,
		ActiveDuration: 25 * time.Second,
		Usage:          llm.Usage{UncachedInput: 2000, CacheRead: 28000, Output: 500},
		Timestamp:      t0.Add(40 * time.Second),
	})
	d3.RecordTiming(t0.Add(13*time.Second), t0.Add(63*time.Second))

	c.RecordDirectionResult("d:1", "Concurrency", "Check locking and goroutine leaks", 4, []finding.Finding{
		{Severity: finding.SeverityCritical},
		{Severity: finding.SeverityError},
		{Severity: finding.Severity("high")}, // legacy alias -> error
	})
	c.RecordDirectionResult("d:2", "Error handling", "Check edge cases", 2, []finding.Finding{
		{Severity: finding.SeverityWarning},
		{Severity: finding.SeverityInfo},
	})
	c.RecordDirectionResult("d:3", "API contract", "Check schema stability", 0, nil)

	// Record Survey messages containing reasoning, 0-match grep, errored tool, and superseded read.
	c.RecordSurveyMessages([]llm.Message{
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "L1 + L2 + survey task"}}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: strings.Repeat("thinking ", 40)}},
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t1", Name: "grep", Args: json.RawMessage(`{"pattern":"missing"}`)}},
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/a.go","start_line":1,"end_line":30}`)}},
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t3", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/missing.go"}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t1", Content: "Found 0 matches in 0 files (showing 0, offset 0)\n"}},
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t2", Content: "pkg/a.go (lines 1-30 of 200)\n" + strings.Repeat("line\n", 30)}},
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t3", Content: "file not found", IsError: true}},
		}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t4", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/a.go","start_line":1,"end_line":120}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t4", Content: "pkg/a.go (lines 1-120 of 200)\n" + strings.Repeat("line\n", 120)}},
		}},
	})

	m := c.Finalize(40 * time.Second)

	if m.SchemaVersion != MetricsSchemaVersion {
		t.Fatalf("SchemaVersion = %q, want %q", m.SchemaVersion, MetricsSchemaVersion)
	}
	if m.Mode != "survey" || m.DiffBytes != 12345 || m.ReviewedLines != 420 || m.ContextWindow != 200000 {
		t.Fatalf("unexpected run metadata: %+v", m)
	}
	if m.FailoverWaitMs != 2000 {
		t.Fatalf("FailoverWaitMs = %d, want 2000", m.FailoverWaitMs)
	}
	if !almostEqual(m.SurveyWallShare, 0.25, 1e-6) {
		t.Fatalf("SurveyWallShare = %v, want 0.25", m.SurveyWallShare)
	}
	if m.PlannerDurationMs != 3000 {
		t.Fatalf("PlannerDurationMs = %d, want 3000", m.PlannerDurationMs)
	}
	if !almostEqual(m.PlannerTurn1HitRate, 0.90, 1e-6) {
		t.Fatalf("PlannerTurn1HitRate = %v, want 0.90", m.PlannerTurn1HitRate)
	}
	if !almostEqual(m.StragglerRatio, 2.5, 1e-6) {
		t.Fatalf("StragglerRatio = %v, want 2.5", m.StragglerRatio)
	}
	// pkg/a.go (survey + d1) and pkg/b.go (survey + d2). base:pkg/b.go is only d2.
	if m.CrossAgentRereadFiles != 2 {
		t.Fatalf("CrossAgentRereadFiles = %d, want 2", m.CrossAgentRereadFiles)
	}
	if m.SurveyWasteEstTokens <= 0 {
		t.Fatalf("expected positive SurveyWasteEstTokens, got %d", m.SurveyWasteEstTokens)
	}

	if len(m.Agents) != 5 {
		t.Fatalf("len(Agents) = %d, want 5", len(m.Agents))
	}
	s := m.Agents[0]
	if s.Name != "survey" || s.Turns != 2 || s.QueuedMs != 120 || s.TTFTMs != 800 || s.ActiveMs != 10000 || s.ToolMs != 300 {
		t.Fatalf("unexpected survey agent metrics: %+v", s)
	}
	if s.ReadTotal != 4 || s.ReadSpanLE40 != 2 || s.RangeSwapCount != 1 || s.DedupHits != 1 || s.SameAgentRereadFiles != 1 {
		t.Fatalf("unexpected survey read metrics: %+v", s)
	}
	if s.GrepTotal != 2 || s.GrepZeroMatch != 1 || !almostEqual(s.ToolCallsPerTurnAvg, 3.0, 1e-6) {
		t.Fatalf("unexpected survey grep/tool avg metrics: %+v", s)
	}

	// d2 was spilled to kimi-k2 (measured 0% cache hit, usage present).
	if !m.Agents[3].Spilled || m.Agents[3].Model != "kimi-k2" || m.Agents[3].Effort != "medium" || m.Agents[3].Turn1UsageMissing {
		t.Fatalf("unexpected d2 model/spill metrics: %+v", m.Agents[3])
	}
	// d3 had 1 zero-usage turn on turn 1 with estimated 45000 > turn 2's 30000.
	if m.Agents[4].ZeroUsageTurns != 1 || m.Agents[4].MaxPromptTokens != 45000 || !m.Agents[4].Turn1UsageMissing {
		t.Fatalf("unexpected d3 zero-usage/max-prompt metrics: %+v", m.Agents[4])
	}

	if len(m.Directions) != 3 {
		t.Fatalf("len(Directions) = %d, want 3", len(m.Directions))
	}
	if m.Directions[0].DirectionID != "d:1" || m.Directions[0].Turns != 1 || m.Directions[0].DurationMs != 10000 ||
		m.Directions[0].CandidatesCount != 4 || m.Directions[0].KeptFindings != (SeverityCounts{Total: 3, Critical: 1, Error: 2}) ||
		m.Directions[0].Usage.CacheRead != 19000 || m.Directions[0].Usage.Reasoning != 200 {
		t.Fatalf("unexpected d:1 direction metrics: %+v", m.Directions[0])
	}
	if m.Directions[1].KeptFindings != (SeverityCounts{Total: 2, Warning: 1, Info: 1}) {
		t.Fatalf("unexpected d:2 direction severity counts: %+v", m.Directions[1].KeptFindings)
	}

	// Verify WriteTo writes compact metrics.json even when Debug == false.
	dir := t.TempDir()
	art := &Artifacts{Dir: dir, Debug: false}
	if err := c.WriteTo(art); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "metrics.json"))
	if err != nil {
		t.Fatalf("read metrics.json: %v", err)
	}
	if len(data) > 16*1024 {
		t.Fatalf("metrics.json unexpectedly large (%d bytes)", len(data))
	}
	var roundTrip RunMetrics
	if err := json.Unmarshal(data, &roundTrip); err != nil {
		t.Fatalf("unmarshal metrics.json: %v", err)
	}
	if roundTrip.SchemaVersion != MetricsSchemaVersion || len(roundTrip.Agents) != 5 || len(roundTrip.Directions) != 3 {
		t.Fatalf("unexpected round-trip metrics: %+v", roundTrip)
	}
}

func TestCacheDropDetectionAndCauseAttribution(t *testing.T) {
	c := NewMetricsCollector(RunMetricsInit{Mode: "survey"})
	obs := c.AgentObserver(AgentMeta{Name: "reviewer-d1", Kind: "reviewer"})

	base := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)

	// Turn 1: initial prime (20k), injects search_checkpoint at turn end.
	obs.OnTurn(agent.TurnEvent{
		Turn:          1,
		Usage:         llm.Usage{UncachedInput: 20000, CacheRead: 0},
		InjectedCause: "search_checkpoint",
		Timestamp:     base,
	})
	// Turn 2: KV cache preserved despite search_checkpoint (19.5k / 20k = 97.5%) -> NO drop!
	obs.OnTurn(agent.TurnEvent{
		Turn:      2,
		Usage:     llm.Usage{UncachedInput: 2500, CacheRead: 19500},
		Timestamp: base.Add(3 * time.Second),
	})
	// Turn 3: normal turn, injects limit_reminder at turn end.
	obs.OnTurn(agent.TurnEvent{
		Turn:          3,
		Usage:         llm.Usage{UncachedInput: 2000, CacheRead: 21500},
		InjectedCause: "limit_reminder",
		Timestamp:     base.Add(6 * time.Second),
	})
	// Turn 4: cache collapses to 1000 / 23500 -> attributed to limit_reminder!
	obs.OnTurn(agent.TurnEvent{
		Turn:      4,
		Usage:     llm.Usage{UncachedInput: 24000, CacheRead: 1000},
		Timestamp: base.Add(11 * time.Second),
	})
	// Turn 5: cache drops to 5000 / 25000 with no prior pendingCause while
	// injecting soft_turn at turn end -> turn 5 stays upstream_miss and saves
	// soft_turn for turn 6!
	obs.OnTurn(agent.TurnEvent{
		Turn:          5,
		Usage:         llm.Usage{UncachedInput: 10000, CacheRead: 5000},
		InjectedCause: "soft_turn",
		Timestamp:     base.Add(15 * time.Second),
	})
	// Turn 6: huge tool output (50k uncached) while retaining 14.5k / 15k (96.7%) -> NO drop, clears soft_turn!
	obs.OnTurn(agent.TurnEvent{
		Turn:      6,
		Usage:     llm.Usage{UncachedInput: 50000, CacheRead: 14500},
		Timestamp: base.Add(18 * time.Second),
	})
	// Turn 7: long idle gap (6m) with no injection -> cache collapses to 0 -> upstream_miss!
	obs.OnTurn(agent.TurnEvent{
		Turn:      7,
		Usage:     llm.Usage{UncachedInput: 66000, CacheRead: 0},
		Timestamp: base.Add(18*time.Second + 6*time.Minute),
	})
	// Turn 8: injects format_retry at turn end, followed by zero-usage turn 9, then drop on turn 10.
	obs.OnTurn(agent.TurnEvent{
		Turn:          8,
		Usage:         llm.Usage{UncachedInput: 2000, CacheRead: 65000},
		InjectedCause: "format_retry",
		Timestamp:     base.Add(20*time.Second + 6*time.Minute),
	})
	obs.OnTurn(agent.TurnEvent{
		Turn:                  9,
		EstimatedPromptTokens: 68000,
		Timestamp:             base.Add(22*time.Second + 6*time.Minute),
	})
	obs.OnTurn(agent.TurnEvent{
		Turn:      10,
		Usage:     llm.Usage{UncachedInput: 67000, CacheRead: 1000},
		Timestamp: base.Add(25*time.Second + 6*time.Minute),
	})

	m := c.Finalize(10 * time.Minute)
	drops := m.Agents[0].CacheDrops
	if len(drops) != 4 {
		t.Fatalf("len(CacheDrops) = %d, want 4: %+v", len(drops), drops)
	}

	if drops[0].Turn != 4 || drops[0].Cause != "limit_reminder" || drops[0].PrevPromptTokens != 23500 || drops[0].CacheRead != 1000 || drops[0].GapMs != 5000 {
		t.Fatalf("unexpected drop[0]: %+v", drops[0])
	}
	if drops[1].Turn != 5 || drops[1].Cause != "upstream_miss" || drops[1].PrevPromptTokens != 25000 || drops[1].GapMs != 4000 {
		t.Fatalf("unexpected drop[1]: %+v", drops[1])
	}
	if drops[2].Turn != 7 || drops[2].Cause != "upstream_miss" || drops[2].PrevPromptTokens != 64500 || drops[2].GapMs != 360000 {
		t.Fatalf("unexpected drop[2]: %+v", drops[2])
	}
	if drops[3].Turn != 10 || drops[3].Cause != "format_retry" || drops[3].PrevPromptTokens != 67000 || drops[3].GapMs != 3000 {
		t.Fatalf("unexpected drop[3]: %+v", drops[3])
	}
}

func TestCacheDropNextTurnSoftTurnAttributionAndTrueIdleGap(t *testing.T) {
	c := NewMetricsCollector(RunMetricsInit{Mode: "survey"})
	obs := c.AgentObserver(AgentMeta{Name: "reviewer-d1", Kind: "reviewer"})

	base := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)

	// Turn 1: initial request [0s..5s], tools finish at 6s, no injection.
	obs.OnTurn(agent.TurnEvent{
		Turn:         1,
		RequestStart: base,
		ResponseEnd:  base.Add(5 * time.Second),
		Timestamp:    base.Add(6 * time.Second),
		Usage:        llm.Usage{UncachedInput: 20000, CacheRead: 0},
	})
	// Turn 2: starts 200ms after Turn 1's tools (1200ms after Turn 1 ResponseEnd),
	// takes 6m to stream/execute tools, drops cache, AND injects soft_turn at turn end.
	// Turn 2 must stay "upstream_miss" with small IdleGapMs (1200ms) despite huge GapMs (360200ms)!
	obs.OnTurn(agent.TurnEvent{
		Turn:          2,
		RequestStart:  base.Add(6*time.Second + 200*time.Millisecond),
		ResponseEnd:   base.Add(6*time.Minute + 5*time.Second),
		Timestamp:     base.Add(6*time.Minute + 6*time.Second + 200*time.Millisecond),
		Usage:         llm.Usage{UncachedInput: 21000, CacheRead: 1000},
		InjectedCause: "soft_turn",
	})
	// Turn 3: truly sits idle for 5m30s after Turn 2 ResponseEnd, then drops cache ->
	// attributed to Turn 2's "soft_turn" with IdleGapMs = 330000ms!
	obs.OnTurn(agent.TurnEvent{
		Turn:         3,
		RequestStart: base.Add(11*time.Minute + 35*time.Second),
		ResponseEnd:  base.Add(11*time.Minute + 38*time.Second),
		Timestamp:    base.Add(11*time.Minute + 38*time.Second),
		Usage:        llm.Usage{UncachedInput: 23000, CacheRead: 500},
	})

	m := c.Finalize(12 * time.Minute)
	ag := m.Agents[0]
	if ag.MaxIdleGapMs != 330000 {
		t.Fatalf("MaxIdleGapMs = %d, want 330000", ag.MaxIdleGapMs)
	}
	if len(ag.CacheDrops) != 2 {
		t.Fatalf("len(CacheDrops) = %d, want 2: %+v", len(ag.CacheDrops), ag.CacheDrops)
	}
	if ag.CacheDrops[0].Turn != 2 || ag.CacheDrops[0].Cause != "upstream_miss" ||
		ag.CacheDrops[0].IdleGapMs != 1200 || ag.CacheDrops[0].GapMs != 360200 {
		t.Fatalf("turn 2 drop misattributed or wrong idle gap: %+v", ag.CacheDrops[0])
	}
	if ag.CacheDrops[1].Turn != 3 || ag.CacheDrops[1].Cause != "soft_turn" ||
		ag.CacheDrops[1].IdleGapMs != 330000 {
		t.Fatalf("turn 3 drop missing soft_turn cause or idle gap: %+v", ag.CacheDrops[1])
	}
}

func TestSurveyWasteEstTokensBreakdownAndNoDoubleCount(t *testing.T) {
	// Identical reads [1..100] and [1..100] should count only ONE copy as waste, not both.
	body100 := "pkg/x.go (lines 1-100 of 100)\n" + strings.Repeat("func foo() {}\n", 100)
	msgs := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "r1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":1,"end_line":100}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "r1", Content: body100}},
		}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "r2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":1,"end_line":100}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "r2", Content: body100}},
		}},
	}
	oneCopy := estimateToolUseTokens(msgs[0].Parts[0].ToolUse) + estimateToolResultTokens(msgs[1].Parts[0].ToolResult)
	got := estimateSurveyWasteTokens(msgs)
	if got != oneCopy {
		t.Fatalf("identical read waste = %d, want exactly one copy (%d)", got, oneCopy)
	}

	// Narrow later read covered by earlier wider read should count the later narrow read as waste.
	bodyNarrow := "pkg/x.go (lines 20-30 of 100)\n" + strings.Repeat("x\n", 11)
	msgs2 := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "w1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":1,"end_line":100}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "w1", Content: body100}},
		}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "w2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":20,"end_line":30}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "w2", Content: bodyNarrow}},
		}},
	}
	wantNarrow := estimateToolUseTokens(msgs2[2].Parts[0].ToolUse) + estimateToolResultTokens(msgs2[3].Parts[0].ToolResult)
	if got2 := estimateSurveyWasteTokens(msgs2); got2 != wantNarrow {
		t.Fatalf("covered narrow read waste = %d, want %d", got2, wantNarrow)
	}

	// Non-overlapping reads and hit greps produce 0 waste.
	cleanMsgs := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "g1", Name: "grep", Args: json.RawMessage(`{"pattern":"Run"}`)}},
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "p1", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":1,"end_line":50}`)}},
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "p2", Name: "read_file", Args: json.RawMessage(`{"path":"pkg/x.go","start_line":51,"end_line":100}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "g1", Content: "Found 1 matches in 1 files (showing 1, offset 0)\npkg/x.go:1:Run\n"}},
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "p1", Content: "pkg/x.go (lines 1-50 of 100)\nline\n"}},
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "p2", Content: "pkg/x.go (lines 51-100 of 100)\nline\n"}},
		}},
	}
	if gotClean := estimateSurveyWasteTokens(cleanMsgs); gotClean != 0 {
		t.Fatalf("clean survey waste = %d, want 0", gotClean)
	}
}

func TestMetricsCollectorConcurrencyAndNilSafety(t *testing.T) {
	// Nil safety.
	var nilCollector *MetricsCollector
	nilCollector.RecordFailoverWait(time.Second)
	nilCollector.RecordSurveyMessages(nil)
	nilCollector.RecordDirectionResult("d:1", "n", "f", 1, nil)
	nilCollector.RecordDirectionStats("d:1", 1, time.Second, llm.Usage{})
	if err := nilCollector.WriteTo(nil); err != nil {
		t.Fatalf("nil WriteTo returned err: %v", err)
	}
	var nilAgent *AgentMetricsCollector
	nilAgent.SetModel("m", "high", true)
	nilAgent.RecordQueueWait(time.Second)
	nilAgent.RecordTiming(time.Now(), time.Now().Add(time.Second))
	nilAgent.OnTurn(agent.TurnEvent{Turn: 1})

	// Concurrent updates under -race.
	c := NewMetricsCollector(RunMetricsInit{Mode: "survey", ContextWindow: 128000})
	var wg sync.WaitGroup
	for i := 1; i <= 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			dirID := DirectionIDForIndex(i)
			obs := c.AgentObserver(AgentMeta{
				Name:        "reviewer-d" + string(rune('0'+i)),
				Kind:        "reviewer",
				DirectionID: dirID,
			})
			obs.RecordQueueWait(time.Duration(i) * 10 * time.Millisecond)
			obs.SetModel("model-a", "high", i%2 == 0)
			for turn := 1; turn <= 5; turn++ {
				obs.OnTurn(agent.TurnEvent{
					Turn:           turn,
					TTFT:           50 * time.Millisecond,
					ActiveDuration: 100 * time.Millisecond,
					Usage:          llm.Usage{UncachedInput: 1000, CacheRead: 9000, Output: 100},
					ToolCalls: []agent.ToolCallRecord{
						{Name: "read_file", ReadPath: "shared.go", ReadStart: 1, ReadEnd: 20},
					},
				})
			}
			c.RecordDirectionResult(dirID, "Dir", "Focus", i, nil)
			c.RecordFailoverWait(5 * time.Millisecond)
		}()
	}
	wg.Wait()

	m := c.Finalize(2 * time.Second)
	if len(m.Agents) != 8 || len(m.Directions) != 8 {
		t.Fatalf("got %d agents, %d directions, want 8 each", len(m.Agents), len(m.Directions))
	}
	if m.CrossAgentRereadFiles != 1 {
		t.Fatalf("CrossAgentRereadFiles = %d, want 1 (shared.go)", m.CrossAgentRereadFiles)
	}
	if m.FailoverWaitMs != 40 {
		t.Fatalf("FailoverWaitMs = %d, want 40", m.FailoverWaitMs)
	}
}

func TestStragglerRatioEdgeCases(t *testing.T) {
	if r := computeStragglerRatio(nil); r != 0 {
		t.Fatalf("empty straggler ratio = %v, want 0", r)
	}
	if r := computeStragglerRatio([]time.Duration{5 * time.Second}); r != 1 {
		t.Fatalf("single straggler ratio = %v, want 1", r)
	}
	// Even count: 10s, 20s, 30s, 60s -> median = (20+30)/2 = 25s, max = 60s -> 2.4.
	got := computeStragglerRatio([]time.Duration{60 * time.Second, 10 * time.Second, 30 * time.Second, 20 * time.Second})
	if !almostEqual(got, 2.4, 1e-6) {
		t.Fatalf("even straggler ratio = %v, want 2.4", got)
	}
}

func TestWriteToAutoFinalizesAndBatchReadMetrics(t *testing.T) {
	c := NewMetricsCollector(RunMetricsInit{Mode: "survey", DiffBytes: 512, ReviewedLines: 20})
	obs := c.AgentObserver(AgentMeta{Name: "reviewer-d1", Kind: "reviewer", Model: "m1"})
	obs.OnTurn(agent.TurnEvent{
		Turn:           1,
		ActiveDuration: 2 * time.Second,
		Usage:          llm.Usage{UncachedInput: 500, CacheRead: 1500},
		ToolCalls: []agent.ToolCallRecord{
			{
				Name: "read_files",
				BatchReads: []agent.ReadRecord{
					{Path: "a.go", Start: 1, End: 20, DedupHit: true},
					{Path: "a.go", Start: 21, End: 40, RangeSwapped: true},
					{Path: "b.go", Start: 1, End: 10, FullFile: true}, // whole-file read: not narrow chunk
				},
			},
		},
	})
	dir := t.TempDir()
	art := &Artifacts{Dir: dir, Debug: false}
	if err := c.WriteTo(art); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "metrics.json"))
	if err != nil {
		t.Fatalf("read metrics.json: %v", err)
	}
	var got RunMetrics
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.SchemaVersion != MetricsSchemaVersion || got.Mode != "survey" || len(got.Agents) != 1 {
		t.Fatalf("unexpected auto-finalized metrics: %+v", got)
	}
	a := got.Agents[0]
	if a.ReadTotal != 3 || a.ReadSpanLE40 != 2 || a.RangeSwapCount != 1 || a.DedupHits != 1 || a.SameAgentRereadFiles != 1 {
		t.Fatalf("unexpected batch read metrics: %+v", a)
	}
}

func TestBatchReadPartialFailureExcludesFailedItemAndCountsSurveyWaste(t *testing.T) {
	c := NewMetricsCollector(RunMetricsInit{Mode: "survey"})
	surveyObs := c.AgentObserver(AgentMeta{Name: "survey", Kind: "survey"})
	revObs := c.AgentObserver(AgentMeta{Name: "reviewer-d1", Kind: "reviewer", DirectionID: "d:1"})

	batchCall := &llm.ToolUse{
		ID:   "b1",
		Name: "read_files",
		Args: json.RawMessage(`{"files":[{"path":"ok.go","start_line":1,"end_line":80},{"path":"bad.go","start_line":40,"end_line":15}]}`),
	}
	errSec := "[adjusted: path ./bad.go -> bad.go]\nbad.go [error: end_line (15) < start_line (40): end_line is a 1-based inclusive line number]\n"
	batchResult := llm.Part{
		Kind: llm.PartToolResult,
		ToolResult: &llm.ToolResult{
			ToolUseID: "b1",
			Content:   "=== [1/2] ===\nok.go (lines 1-80 of 200)\n    1  package ok\n\n=== [2/2] ===\n" + errSec,
			IsError:   false,
		},
	}

	// Survey executes the partial-failure batch, then succeeds reading bad.go with corrected range.
	surveyObs.OnTurn(agent.TurnEvent{
		Turn:           1,
		ActiveDuration: 2 * time.Second,
		Usage:          llm.Usage{UncachedInput: 5000},
		ToolCalls:      agent.ExtractToolCallRecords([]*llm.ToolUse{batchCall}, []llm.Part{batchResult}, nil),
	})
	surveyObs.OnTurn(agent.TurnEvent{
		Turn:           2,
		ActiveDuration: 2 * time.Second,
		Usage:          llm.Usage{UncachedInput: 1000, CacheRead: 4800},
		ToolCalls: []agent.ToolCallRecord{
			{Name: "read_file", ReadPath: "bad.go", ReadStart: 40, ReadEnd: 100},
		},
	})

	// Reviewer reads only bad.go (not ok.go): cross-agent reread should be 1 (bad.go),
	// and survey's failed attempt on bad.go must not count as a same-agent reread or read_span_le_40.
	revObs.OnTurn(agent.TurnEvent{
		Turn:           1,
		ActiveDuration: 2 * time.Second,
		Usage:          llm.Usage{UncachedInput: 1000, CacheRead: 5000},
		ToolCalls: []agent.ToolCallRecord{
			{Name: "read_file", ReadPath: "bad.go", ReadStart: 1, ReadEnd: 120},
		},
	})

	// In Survey transcript, the failed batch section (errSec) must be counted as waste
	// and must not act as a read window covering any subsequent read of bad.go.
	c.RecordSurveyMessages([]llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: batchCall}}},
		{Role: "user", Parts: []llm.Part{batchResult}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "r2", Name: "read_file", Args: json.RawMessage(`{"path":"bad.go","start_line":20,"end_line":30}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "r2", Content: "bad.go (lines 20-30 of 200)\n   20  line\n"}},
		}},
	})

	m := c.Finalize(6 * time.Second)
	s := m.Agents[0]
	if s.ReadTotal != 3 {
		t.Fatalf("ReadTotal = %d, want 3 (2 batch items + 1 follow-up read)", s.ReadTotal)
	}
	if s.RangeSwapCount != 1 {
		t.Fatalf("RangeSwapCount = %d, want 1", s.RangeSwapCount)
	}
	if s.ReadSpanLE40 != 0 {
		t.Fatalf("ReadSpanLE40 = %d, want 0 (failed swapped item 15-40 must be excluded)", s.ReadSpanLE40)
	}
	if s.SameAgentRereadFiles != 0 {
		t.Fatalf("SameAgentRereadFiles = %d, want 0 (failed batch read of bad.go must not count as reread)", s.SameAgentRereadFiles)
	}
	if m.CrossAgentRereadFiles != 1 {
		t.Fatalf("CrossAgentRereadFiles = %d, want 1", m.CrossAgentRereadFiles)
	}
	wantWaste := (len(errSec) + 3) / 4
	if m.SurveyWasteEstTokens != wantWaste {
		t.Fatalf("SurveyWasteEstTokens = %d, want %d (only failed batch section, not valid follow-up read)", m.SurveyWasteEstTokens, wantWaste)
	}
}

func TestCacheDropWireFingerprintTelemetryDistinguishesUpstreamFromLocalDrift(t *testing.T) {
	c := NewMetricsCollector(RunMetricsInit{Mode: "survey"})
	obs := c.AgentObserver(AgentMeta{Name: "reviewer-d1", Kind: "reviewer", Model: "acme/model"})
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	fp1, ok := llm.ComputeWireFingerprint(llm.ProtocolOpenAIChat, []byte(
		`{"model":"acme/model","reasoning_effort":"high","prompt_cache_key":"k1","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u1"}]}`,
	))
	if !ok {
		t.Fatal("fp1")
	}
	// Turn 2: byte-identical prefix & controls -> pure upstream miss!
	fp2, ok := llm.ComputeWireFingerprint(llm.ProtocolOpenAIChat, []byte(
		`{"model":"acme/model","reasoning_effort":"high","prompt_cache_key":"k1","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`,
	))
	if !ok {
		t.Fatal("fp2")
	}
	// Turn 3: identical prefix, but control changed (tool_choice="none", reasoning_effort="low").
	fp3, ok := llm.ComputeWireFingerprint(llm.ProtocolOpenAIChat, []byte(
		`{"model":"acme/model","reasoning_effort":"low","tool_choice":"none","prompt_cache_key":"k1","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"},{"role":"assistant","content":"a2"},{"role":"user","content":"u3"}]}`,
	))
	if !ok {
		t.Fatal("fp3")
	}
	// Turn 4: earlier message mutated (wire prefix drift).
	fp4, ok := llm.ComputeWireFingerprint(llm.ProtocolOpenAIChat, []byte(
		`{"model":"acme/model","reasoning_effort":"low","tool_choice":"none","prompt_cache_key":"k1","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u1-mutated"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"},{"role":"assistant","content":"a2"},{"role":"user","content":"u3"},{"role":"assistant","content":"a3"},{"role":"user","content":"u4"}]}`,
	))
	if !ok {
		t.Fatal("fp4")
	}

	obs.OnTurn(agent.TurnEvent{
		Turn:            1,
		Usage:           llm.Usage{UncachedInput: 20000},
		WireFingerprint: &fp1,
		Timestamp:       base,
	})
	obs.OnTurn(agent.TurnEvent{
		Turn:            2,
		Usage:           llm.Usage{UncachedInput: 21000, CacheRead: 1000},
		WireFingerprint: &fp2,
		Timestamp:       base.Add(5 * time.Second),
	})
	obs.OnTurn(agent.TurnEvent{
		Turn:            3,
		Usage:           llm.Usage{UncachedInput: 23000, CacheRead: 500},
		WireFingerprint: &fp3,
		Timestamp:       base.Add(10 * time.Second),
	})
	obs.OnTurn(agent.TurnEvent{
		Turn:            4,
		Usage:           llm.Usage{UncachedInput: 25000, CacheRead: 0},
		WireFingerprint: &fp4,
		Timestamp:       base.Add(15 * time.Second),
	})

	m := c.Finalize(20 * time.Second)
	if m.SchemaVersion != MetricsSchemaVersion {
		t.Fatalf("SchemaVersion = %q, want %q", m.SchemaVersion, MetricsSchemaVersion)
	}
	ag := m.Agents[0]
	if ag.WireSystemToolsHash != fp1.SystemToolsHash || ag.WireSharedPrefixHash != fp1.SharedPrefixHash() || ag.WireControlHash != fp1.ControlHash {
		t.Fatalf("unexpected agent wire hashes: %+v", ag)
	}
	if ag.WirePrefixDrifts != 1 || ag.WireControlDrifts != 1 {
		t.Fatalf("WirePrefixDrifts=%d WireControlDrifts=%d, want 1 and 1", ag.WirePrefixDrifts, ag.WireControlDrifts)
	}
	if len(ag.CacheDrops) != 3 {
		t.Fatalf("len(CacheDrops) = %d, want 3: %+v", len(ag.CacheDrops), ag.CacheDrops)
	}

	// Drop 0 (Turn 2): pure upstream miss (both false, non-nil).
	d0 := ag.CacheDrops[0]
	if d0.WirePrefixChanged == nil || *d0.WirePrefixChanged || d0.WireControlChanged == nil || *d0.WireControlChanged {
		t.Fatalf("drop[0] want wire_prefix_changed=false & wire_control_changed=false, got %+v", d0)
	}
	// Drop 1 (Turn 3): control shift only.
	d1 := ag.CacheDrops[1]
	if d1.WirePrefixChanged == nil || *d1.WirePrefixChanged || d1.WireControlChanged == nil || !*d1.WireControlChanged {
		t.Fatalf("drop[1] want control-only change, got %+v", d1)
	}
	if len(d1.WireControlDiff) != 2 {
		t.Fatalf("drop[1] WireControlDiff = %v, want [effort tool_choice]", d1.WireControlDiff)
	}
	// Drop 2 (Turn 4): prefix drift ("messages") only.
	d2 := ag.CacheDrops[2]
	if d2.WirePrefixChanged == nil || !*d2.WirePrefixChanged || d2.WirePrefixDrift != "messages" || d2.WireControlChanged == nil || *d2.WireControlChanged {
		t.Fatalf("drop[2] want messages prefix drift only, got %+v", d2)
	}

	// Verify serialized metrics.json remains compact and leaks no raw text/keys.
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal metrics: %v", err)
	}
	if strings.Contains(string(raw), "u1-mutated") || strings.Contains(string(raw), `"k1"`) {
		t.Fatalf("metrics.json leaked raw prompt or cache key: %s", string(raw))
	}
}

func TestPartialReceiptIsNotAWholeWastedRead(t *testing.T) {
	msgs := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "r1", Name: "read_file", Args: json.RawMessage(`{"path":"x.go","start_line":1,"end_line":8}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "r1", Content: "x.go (lines 1-8 of 8)\n[Unchanged in context: x.go lines 1-7 (of 8) already shown above]\n    8  new content\n"}}}},
	}
	if got := estimateSurveyWasteTokens(msgs); got != 0 {
		t.Fatalf("partial read counted as %d wasted tokens", got)
	}
}
