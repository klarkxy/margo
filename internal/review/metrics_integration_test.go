package review

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type metricsRoutingStreamer struct {
	mu      sync.Mutex
	scripts map[string][][]llm.Event
	counts  map[string]int
}

func (s *metricsRoutingStreamer) classify(req llm.Request) string {
	// Inspect the newest user prompt to determine which agent is calling.
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role != "user" {
			continue
		}
		var b strings.Builder
		for _, p := range req.Messages[i].Parts {
			if p.Kind == llm.PartText {
				b.WriteString(p.Text)
			}
		}
		txt := b.String()
		switch {
		case strings.Contains(txt, "review direction 1 of 2"):
			return "d1"
		case strings.Contains(txt, "review direction 2 of 2"):
			return "d2"
		case strings.Contains(txt, `"directions"`):
			return "planner"
		}
	}
	return "survey"
}

func (s *metricsRoutingStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	role := s.classify(req)
	s.mu.Lock()
	idx := s.counts[role]
	s.counts[role] = idx + 1
	turns := s.scripts[role]
	s.mu.Unlock()
	if len(turns) == 0 {
		return func(yield func(llm.Event, error) bool) {
			yield(llm.Event{}, fmt.Errorf("no script for role %q", role))
		}
	}
	if idx >= len(turns) {
		idx = len(turns) - 1
	}
	events := turns[idx]
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestRunSurveyDirectionsWritesMetricsAndSurvivesCleanup(t *testing.T) {
	cache := t.TempDir()
	restore := store.SetCacheDirForTest(cache)
	defer restore()

	repoDir := t.TempDir()
	initCmd := exec.Command("git", "init")
	initCmd.Dir = repoDir
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	authSrc := "package auth\n\nfunc Check(tok string) bool {\n\treturn tok != \"\"\n}\n"
	utilSrc := "package util\n\nfunc Helper() int {\n\treturn 42\n}\n"
	if err := os.WriteFile(filepath.Join(repoDir, "auth.go"), []byte(authSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "util.go"), []byte(utilSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	diffSet := &diff.Set{
		Files: []*diff.File{
			{
				Path:   "auth.go",
				Status: diff.StatusModified,
				Added:  3,
				Hunks: []*diff.Hunk{{
					HeadStart: 1,
					HeadCount: 5,
					Lines: []diff.Line{
						{Kind: diff.LineContext, Text: "package auth", HeadLine: 1},
						{Kind: diff.LineAdded, Text: "func Check(tok string) bool {", HeadLine: 3},
						{Kind: diff.LineAdded, Text: "\treturn tok != \"\"", HeadLine: 4},
						{Kind: diff.LineAdded, Text: "}", HeadLine: 5},
					},
				}},
			},
			{
				Path:   "util.go",
				Status: diff.StatusModified,
				Added:  2,
				Hunks: []*diff.Hunk{{
					HeadStart: 1,
					HeadCount: 5,
					Lines: []diff.Line{
						{Kind: diff.LineContext, Text: "package util", HeadLine: 1},
						{Kind: diff.LineAdded, Text: "func Helper() int {", HeadLine: 3},
						{Kind: diff.LineAdded, Text: "\treturn 42", HeadLine: 4},
					},
				}},
			},
		},
	}
	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: repoDir,
		MainDir: repoDir,
		Base:    "base",
		Diff:    diffSet,
	}

	planJSON := `{"directions":[{"name":"Concurrency audit","focus":"Check auth locking and races","questions":["Any races?"]},{"name":"Error path audit","focus":"Check util edge cases","questions":["Any nil derefs?"]}],"assessment":{"verdict":"changes-requested","summary":"Found issues"}}`
	d1Findings := `{"findings":[{"kind":"security","severity":"error","path":"auth.go","start_line":3,"end_line":4,"title":"Weak token check","scenario":"Empty check only","evidence":[{"path":"auth.go","start_line":3,"end_line":4,"note":"Check"}],"example":"tok=\"x\"","fix":"verify signature"}]}`
	d2Findings := `{"findings":[{"kind":"bug","severity":"warning","path":"util.go","start_line":3,"end_line":4,"title":"Hardcoded helper","scenario":"Constant return","evidence":[{"path":"util.go","start_line":3,"end_line":4,"note":"Helper"}],"example":"Helper()","fix":"compute value"}]}`

	streamer := &metricsRoutingStreamer{
		counts: map[string]int{},
		scripts: map[string][][]llm.Event{
			"survey": {
				// Turn 1: reasoning + 0-match grep + read_file (produces survey_waste_est_tokens > 0)
				{
					{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, TextDelta: strings.Repeat("investigating auth flow ", 20)}},
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "s1", Name: "grep"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"pattern":"nonexistent_symbol_xyz"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 1, ID: "s2", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 1, Args: `{"path":"auth.go","start_line":1,"end_line":5}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 1}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 4000, Output: 200, Reasoning: 100}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				},
				// Turn 2: survey summary
				{
					{Kind: llm.EventTextDelta, Text: "Survey complete: auth.go checks tokens, util.go has helper."},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 400, CacheRead: 3800, Output: 120}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
			},
			"planner": {
				{
					{Kind: llm.EventTextDelta, Text: planJSON},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 500, CacheRead: 4500, Output: 150}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
			},
			"d1": {
				// Turn 1: reads auth.go (cross-agent reread with survey) + triggers search_checkpoint (SearchCheckpointRounds=1)
				{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "d1-r1", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"auth.go","start_line":1,"end_line":5}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 500, CacheRead: 4500, Output: 80}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				},
				// Turn 2: simulated cache drop after search_checkpoint -> attributed to "search_checkpoint"
				{
					{Kind: llm.EventTextDelta, Text: d1Findings},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 5000, CacheRead: 500, Output: 160}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
			},
			"d2": {
				{
					{Kind: llm.EventTextDelta, Text: d2Findings},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 600, CacheRead: 4400, Output: 140}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
			},
		},
	}

	// NewArtifactsWithOptions creates a run log dir inside store's cache/logs dir so we can verify store.CleanupLogs retention.
	artifacts, err := NewArtifactsWithOptions(ArtifactsOptions{Debug: true})
	if err != nil {
		t.Fatal(err)
	}
	logsRoot := filepath.Join(cache, "logs")
	runLogDir := artifacts.Dir

	res, err := Run(context.Background(), Options{
		Input:         input,
		Client:        streamer,
		Model:         "fake-survey-model",
		Effort:        "high",
		Plan:          "survey",
		ContextWindow: 128000,
		FailoverWait:  250 * time.Millisecond,
		Artifacts:     artifacts,
		DebugLogs:     true,
		Experiments:   Experiments{SearchCheckpointRounds: 1},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(res.Findings) != 2 {
		t.Fatalf("got %d findings, want 2: %+v", len(res.Findings), res.Findings)
	}

	metricsPath := filepath.Join(runLogDir, "metrics.json")
	raw, err := os.ReadFile(metricsPath)
	if err != nil {
		t.Fatalf("read metrics.json: %v", err)
	}
	var m RunMetrics
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal metrics.json: %v", err)
	}
	if m.SchemaVersion != MetricsSchemaVersion {
		t.Fatalf("SchemaVersion = %q, want %q", m.SchemaVersion, MetricsSchemaVersion)
	}
	if m.Mode != "survey" {
		t.Fatalf("Mode = %q, want survey", m.Mode)
	}
	if m.DiffBytes <= 0 || m.ReviewedLines != 5 || m.ContextWindow != 128000 {
		t.Fatalf("unexpected run metadata: %+v", m)
	}
	if m.FailoverWaitMs != 250 {
		t.Fatalf("FailoverWaitMs = %d, want 250", m.FailoverWaitMs)
	}
	if !almostEqual(m.PlannerTurn1HitRate, 0.90, 1e-6) {
		t.Fatalf("PlannerTurn1HitRate = %v, want 0.90", m.PlannerTurn1HitRate)
	}
	if m.SurveyWasteEstTokens <= 0 {
		t.Fatalf("expected SurveyWasteEstTokens > 0, got %d", m.SurveyWasteEstTokens)
	}
	if m.CrossAgentRereadFiles < 1 {
		t.Fatalf("expected CrossAgentRereadFiles >= 1 (auth.go read by survey and d1), got %d", m.CrossAgentRereadFiles)
	}

	agentsByName := map[string]AgentMetrics{}
	for _, a := range m.Agents {
		agentsByName[a.Name] = a
	}
	for _, wantName := range []string{"survey", "planner", "reviewer-d1", "reviewer-d2"} {
		if _, ok := agentsByName[wantName]; !ok {
			t.Fatalf("missing agent %q in metrics.Agents: %+v", wantName, m.Agents)
		}
	}
	if agentsByName["survey"].GrepZeroMatch != 1 || agentsByName["survey"].GrepTotal != 1 {
		t.Fatalf("unexpected survey grep metrics: %+v", agentsByName["survey"])
	}
	d1Agent := agentsByName["reviewer-d1"]
	if !almostEqual(d1Agent.Turn1CacheHitRate, 0.90, 1e-6) {
		t.Fatalf("d1 Turn1CacheHitRate = %v, want 0.90", d1Agent.Turn1CacheHitRate)
	}
	if len(d1Agent.CacheDrops) != 1 || d1Agent.CacheDrops[0].Cause != "search_checkpoint" {
		t.Fatalf("expected 1 cache drop attributed to search_checkpoint, got %+v", d1Agent.CacheDrops)
	}

	if len(m.Directions) != 2 {
		t.Fatalf("len(Directions) = %d, want 2: %+v", len(m.Directions), m.Directions)
	}
	if m.Directions[0].DirectionID != "d:1" || m.Directions[0].CandidatesCount != 1 || m.Directions[0].KeptFindings.Error != 1 || m.Directions[0].KeptFindings.Total != 1 {
		t.Fatalf("unexpected d:1 metrics: %+v", m.Directions[0])
	}
	if m.Directions[1].DirectionID != "d:2" || m.Directions[1].CandidatesCount != 1 || m.Directions[1].KeptFindings.Warning != 1 || m.Directions[1].KeptFindings.Total != 1 {
		t.Fatalf("unexpected d:2 metrics: %+v", m.Directions[1])
	}

	// Verify metrics.json survives store.CleanupLogs past DefaultMaxDebugLogRuns while debug artifacts are pruned.
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	oldTS := now.Add(-4 * time.Hour)
	entries, _ := os.ReadDir(runLogDir)
	for _, e := range entries {
		_ = os.Chtimes(filepath.Join(runLogDir, e.Name()), oldTS, oldTS)
	}
	_ = os.Chtimes(runLogDir, oldTS, oldTS)

	for i := 0; i < store.DefaultMaxDebugLogRuns+3; i++ {
		newer := filepath.Join(logsRoot, fmt.Sprintf("20261224-01%02d00-newer", i))
		if err := os.MkdirAll(newer, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(newer, "usage.json"), []byte("{}"), 0o600)
		_ = os.WriteFile(filepath.Join(newer, "candidates.json"), []byte("[]"), 0o600)
		ts := now.Add(-time.Duration(store.DefaultMaxDebugLogRuns+3-i) * time.Minute)
		_ = os.Chtimes(newer, ts, ts)
	}

	store.CleanupLogs(now, store.LogSettings{KeepDays: 14, MaxDebugRuns: store.DefaultMaxDebugLogRuns})

	if _, err := os.Stat(metricsPath); err != nil {
		t.Fatalf("metrics.json should survive store.CleanupLogs: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runLogDir, "usage.json")); err != nil {
		t.Fatalf("usage.json should survive store.CleanupLogs: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runLogDir, "candidates.json")); !os.IsNotExist(err) {
		t.Fatalf("debug artifact candidates.json should have been pruned, stat err=%v", err)
	}
}

func TestRunSmallDiffSurveyWritesMetricsWithToolTelemetry(t *testing.T) {
	repoDir := t.TempDir()
	initCmd := exec.Command("git", "init")
	initCmd.Dir = repoDir
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	src := "package hello\n\nfunc Greet() string {\n\treturn \"hi\"\n}\n"
	if err := os.WriteFile(filepath.Join(repoDir, "hello.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &diff.File{
		Path:   "hello.go",
		Status: diff.StatusModified,
		Added:  2,
		Hunks: []*diff.Hunk{{
			HeadStart: 1,
			HeadCount: 5,
			Lines: []diff.Line{
				{Kind: diff.LineContext, Text: "package hello", HeadLine: 1},
				{Kind: diff.LineAdded, Text: "func Greet() string {", HeadLine: 3},
				{Kind: diff.LineAdded, Text: "\treturn \"hi\"", HeadLine: 4},
			},
		}},
	}
	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: repoDir,
		MainDir: repoDir,
		Base:    "base",
		Diff:    &diff.Set{Files: []*diff.File{file}},
	}
	streamer := &sequenceStreamer{
		responses: [][]llm.Event{
			// Survey
			{
				{Kind: llm.EventTextDelta, Text: "1. Purpose\nAdd Greet.\n2. Facts\nhello.go:3-4\n3. Open questions\nNone."},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 800, CacheRead: 200, Output: 50}},
				{Kind: llm.EventDone, StopReason: "stop"},
			},
			// Planner (1 direction)
			{
				{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"Looks good","direction":""},"directions":[{"name":"greet","focus":"check Greet","questions":["returns hi?"]}]}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, CacheRead: 1000, Output: 60}},
				{Kind: llm.EventDone, StopReason: "stop"},
			},
			// Reviewer-d1 Turn 1: swapped range read_file (error) + narrow read_file + 0-match grep
			{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "fp1", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"hello.go","start_line":5,"end_line":1}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 1, ID: "fp2", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 1, Args: `{"path":"hello.go","start_line":1,"end_line":5}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 1}},
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 2, ID: "fp3", Name: "grep"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 2, Args: `{"pattern":"does_not_exist_123"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 2}},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 1000, CacheRead: 1000, Output: 80}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			},
			// Reviewer-d1 Turn 2: final reply
			{
				{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 200, CacheRead: 2000, Output: 40}},
				{Kind: llm.EventDone, StopReason: "stop"},
			},
		},
	}

	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	artifacts, err := NewArtifactsWithOptions(ArtifactsOptions{Debug: false})
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{
		Input:         input,
		Client:        streamer,
		Model:         "fake-model",
		Effort:        "medium",
		Plan:          "survey",
		ContextWindow: 64000,
		Artifacts:     artifacts,
	})
	if err != nil {
		t.Fatalf("Small-diff survey Run failed: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(res.LogDir, "metrics.json"))
	if err != nil {
		t.Fatalf("read metrics.json: %v", err)
	}
	var m RunMetrics
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal metrics.json: %v", err)
	}
	if m.Mode != "survey" {
		t.Fatalf("Mode = %q, want survey", m.Mode)
	}
	if len(m.Directions) != 1 || m.Directions[0].DirectionID != "d:1" {
		t.Fatalf("expected 1 direction on small-diff survey, got %+v", m.Directions)
	}
	if len(m.Agents) != 3 {
		t.Fatalf("len(Agents) = %d, want 3 (survey, planner, reviewer-d1): %+v", len(m.Agents), m.Agents)
	}
	rev := m.Agents[2]
	if rev.Name != "reviewer-d1" || rev.Kind != "reviewer" || rev.Model != "fake-model" || rev.Effort != "medium" {
		t.Fatalf("unexpected reviewer-d1 agent meta: %+v", rev)
	}
	if rev.Turns != 2 || !almostEqual(rev.Turn1CacheHitRate, 0.50, 1e-6) {
		t.Fatalf("unexpected reviewer-d1 turns/cache hit: %+v", rev)
	}
	if rev.RangeSwapCount != 1 || rev.ReadTotal != 2 || rev.ReadSpanLE40 != 1 || rev.GrepTotal != 1 || rev.GrepZeroMatch != 1 {
		t.Fatalf("unexpected reviewer-d1 tool telemetry: %+v", rev)
	}
}
