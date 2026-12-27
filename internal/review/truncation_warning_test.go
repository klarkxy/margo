package review

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type contextLimitStreamer struct{}

func (s *contextLimitStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	hasToolResult := false
	isPlanner := false
	isDirection := false
	for _, msg := range req.Messages {
		for _, p := range msg.Parts {
			if p.ToolResult != nil || strings.Contains(p.Text, "close to the limit") {
				hasToolResult = true
			}
			if strings.Contains(p.Text, "plan the review") {
				isPlanner = true
			}
			if strings.Contains(p.Text, "review direction ") || strings.Contains(p.Text, "## Direction") {
				isDirection = true
			}
		}
	}
	return func(yield func(llm.Event, error) bool) {
		switch {
		case isPlanner:
			yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"Looks ok","direction":"ok"},"directions":[{"name":"flow","focus":"a.go","questions":["ok?"]}]}`}, nil)
			yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 20}}, nil)
			yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
		case !isDirection:
			yield(llm.Event{Kind: llm.EventTextDelta, Text: "Survey summary."}, nil)
			yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 20}}, nil)
			yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
		case !hasToolResult:
			yield(llm.Event{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}}, nil)
			yield(llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}}, nil)
			yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}}, nil)
			// 950 prompt tokens >= 0.9 * ContextWindow(1000) triggers grace round.
			yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 950, Output: 20}}, nil)
			yield(llm.Event{Kind: llm.EventDone, StopReason: "tool_use"}, nil)
		default:
			// Grace round returns completely valid findings JSON.
			yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"findings":[]}`}, nil)
			yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 20}}, nil)
			yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
		}
	}
}

func truncationTestInput(t *testing.T) *source.ReviewInput {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &diff.File{
		Path:   "a.go",
		Status: diff.StatusModified,
		Added:  1,
		Hunks: []*diff.Hunk{{
			HeadStart: 1,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, Text: "package a", HeadLine: 1}},
		}},
	}
	return &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Diff:    &diff.Set{Files: []*diff.File{file}},
	}
}

func TestBudgetLimitGraceRoundEmitsTruncationWarning(t *testing.T) {
	res, err := Run(context.Background(), Options{
		Input:         truncationTestInput(t),
		Client:        &contextLimitStreamer{},
		Model:         "fake",
		Plan:          "groups",
		Language:      "en",
		ContextWindow: 1000,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(res.Agents) != 3 {
		t.Fatalf("agents = %+v, want 3 (survey, planner, reviewer-d1)", res.Agents)
	}
	a := res.Agents[2]
	if a.Failed || !a.Stats.LimitReminderFired || a.Stats.StopReason != agent.StopReasonContextWindow {
		t.Fatalf("agent report = %+v, want Failed=false LimitReminderFired=true StopReason=context_window", a)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %#v, want 1 truncation warning", res.Warnings)
	}
	if !strings.Contains(res.Warnings[0], a.Name) || !strings.Contains(res.Warnings[0], "context window limit") {
		t.Fatalf("warning = %q, want agent name and context window limit", res.Warnings[0])
	}
}

func TestCleanReviewEmitsNoTruncationWarnings(t *testing.T) {
	input := truncationTestInput(t)
	input.Diff.Files = append(input.Diff.Files, &diff.File{Path: "generated.go", ExcludedReason: diff.ExclusionGenerated})
	streamer := &sequenceStreamer{responses: [][]llm.Event{
		{
			{Kind: llm.EventTextDelta, Text: "Survey summary."},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
			{Kind: llm.EventDone, StopReason: "end_turn"},
		},
		{
			{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"Clean","direction":"ok"},"directions":[{"name":"flow","focus":"a.go","questions":["ok?"]}]}`},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
			{Kind: llm.EventDone, StopReason: "end_turn"},
		},
		{
			{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
			{Kind: llm.EventDone, StopReason: "end_turn"},
		},
	}}
	res, err := Run(context.Background(), Options{
		Input:         input,
		Client:        streamer,
		Model:         "fake",
		Plan:          "groups",
		Language:      "en",
		ContextWindow: 10000,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("expected no warnings on clean review, got %#v", res.Warnings)
	}
	if res.Coverage == nil || res.Coverage.Status != store.CoverageComplete || len(res.Excluded) != 1 ||
		res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentApproved {
		t.Fatalf("legitimate exclusion changed the assessment: coverage=%+v assessment=%+v", res.Coverage, res.Assessment)
	}
}

func TestPlannerToolCallDoesNotEmitCoverageIncompleteWarning(t *testing.T) {
	// Survey finishes cleanly; planner makes 1 tool call (triggers turnsLeft<=2 on MaxTurns:3)
	// then outputs a valid direction; direction reviewer completes cleanly.
	streamer := &sequenceStreamer{responses: [][]llm.Event{
		// Survey
		{
			{Kind: llm.EventTextDelta, Text: "Survey summary."},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
			{Kind: llm.EventDone, StopReason: "end_turn"},
		},
		// Planner turn 1: tool call (MaxTurns=3 -> turnsLeft=2 -> LimitReminderFired=true)
		{
			{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "p1", Name: "read_file"}},
			{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
			{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
			{Kind: llm.EventDone, StopReason: "tool_use"},
		},
		// Planner turn 2: valid directions plan
		{
			{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":"ok"},"directions":[{"name":"core","focus":"check a.go","questions":["ok?"]}]}`},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
			{Kind: llm.EventDone, StopReason: "end_turn"},
		},
		// Direction 1 reviewer: clean
		{
			{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
			{Kind: llm.EventDone, StopReason: "end_turn"},
		},
	}}
	input := truncationTestInput(t)
	input.Diff.Files[0].Added = 200
	res, err := Run(context.Background(), Options{
		Input:    input,
		Client:   streamer,
		Model:    "fake",
		Plan:     "survey",
		Language: "en",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	planner := agentReportByName(t, res, "planner")
	if !planner.Stats.LimitReminderFired || planner.Stats.StopReason != agent.StopReasonTurns {
		t.Fatalf("expected planner to record turns stop reason, got %+v", planner.Stats)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("planner limit reminder must not emit coverage-incomplete warning when reviewers completed cleanly: %#v", res.Warnings)
	}
}

func TestBudgetTimeoutSetsDeadlineStopReason(t *testing.T) {
	const timeout = 250 * time.Millisecond
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	res, err := Run(context.Background(), Options{
		Input:     surveyTestInput(t),
		Client:    &blockDirectionStreamer{},
		Model:     "fake",
		Plan:      "survey",
		Timeout:   timeout,
		Artifacts: artifacts,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	d2 := agentReportByName(t, res, "reviewer-d2")
	if d2.Stats.StopReason != agent.StopReasonDeadline {
		t.Fatalf("reviewer-d2 StopReason = %q, want %q", d2.Stats.StopReason, agent.StopReasonDeadline)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "time deadline") {
		t.Fatalf("expected time deadline warning for timed-out reviewer, got %#v", res.Warnings)
	}
}

func TestTargetOnlyContextLimitRejectsDecisionAndWritesAgentsAndWarnings(t *testing.T) {
	input := truncationTestInput(t)
	input.Head = "headsha"
	input.Prior = []source.PriorFinding{{
		Finding: finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 1, EndLine: 1, Title: "bug"},
	}}
	var turn int
	client := &scriptedStreamer{
		fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
			turn++
			if turn == 1 {
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 950, Output: 20}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}, nil
			}
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `{"rechecks":[{"id":"f1","status":"resolved","note":"fixed","evidence":{"path":"a.go","line":1}}]}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 20}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		},
	}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	artifacts.Debug = true
	defer artifacts.Close()
	res, err := Run(context.Background(), Options{
		Input:         input,
		Client:        client,
		Model:         "fake",
		Language:      "en",
		TargetOnly:    true,
		ContextWindow: 1000,
		Artifacts:     artifacts,
	})
	if !errors.Is(err, errTruncatedRecheck) || len(res.Rechecks) != 0 || len(res.Failures) != 1 ||
		res.Coverage == nil || res.Coverage.RunFailure == nil || res.Coverage.RunFailure.Classification != store.FailureBudget {
		t.Fatalf("truncated target decision escaped: err=%v rechecks=%+v coverage=%+v", err, res.Rechecks, res.Coverage)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "context window limit") {
		t.Fatalf("TargetOnly warnings = %#v, want context window limit warning", res.Warnings)
	}
	data, err := os.ReadFile(filepath.Join(artifacts.Dir, "agents.json"))
	if err != nil {
		t.Fatalf("expected agents.json in debug TargetOnly artifacts: %v", err)
	}
	var reports []AgentReport
	if err := json.Unmarshal(data, &reports); err != nil || len(reports) != 1 || reports[0].Stats.StopReason != agent.StopReasonContextWindow {
		t.Fatalf("agents.json = %s (err=%v)", data, err)
	}
}

func TestRecheckResumePreservesEvidenceFromNormalizedToolArgs(t *testing.T) {
	input := truncationTestInput(t)
	input.Head = "headsha"
	input.Prior = []source.PriorFinding{{
		Finding: finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 1, EndLine: 1, Title: "bug"},
		Replies: []source.ThreadReply{{Author: "dev", Body: "Line 1 is just the package declaration"}},
	}}
	cpDir := t.TempDir()

	// Run 1: reviewer-g1 succeeds; recheck calls read_file with trailing control tokens and stringified start_line, then fails with 503 on turn 2.
	recheckTurn := 0
	run1Client := &scriptedStreamer{
		fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			isRecheck := false
			for _, m := range req.Messages {
				for _, p := range m.Parts {
					if strings.Contains(p.Text, "f1") {
						isRecheck = true
					}
				}
			}
			if !isRecheck {
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":"ok"},"findings":[]}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			}
			recheckTurn++
			if recheckTurn == 1 {
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "r1", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go","start_line":"1","outline":"false"}<|start|><|channel|>final`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}, nil
			}
			return nil, &llm.HTTPError{StatusCode: 503, Body: "overloaded"}
		},
	}
	_, err := Run(context.Background(), Options{
		Input:           input,
		Client:          run1Client,
		Model:           "fake",
		Plan:            "groups",
		Language:        "en",
		Checkpoints:     NewCheckpointStore(cpDir),
		RetryIncomplete: true,
	})
	if err == nil {
		t.Fatal("expected run 1 to fail with retryable error on recheck turn 2")
	}

	// Run 2: resumes recheck from checkpoint and submits rebutted verdict citing a.go:1 without re-reading.
	run2Client := &scriptedStreamer{
		fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			// Reviewer-g1 already done or runs cleanly; detect recheck prompt by looking for f1.
			for _, m := range req.Messages {
				for _, p := range m.Parts {
					if strings.Contains(p.Text, "f1") {
						return []llm.Event{
							{Kind: llm.EventTextDelta, Text: `{"rechecks":[{"id":"f1","status":"rebutted","note":"a.go:1 is only a package statement","evidence":{"path":"a.go","line":1}}]}`},
							{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
							{Kind: llm.EventDone, StopReason: "end_turn"},
						}, nil
					}
				}
			}
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":"ok"},"findings":[]}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		},
	}
	res2, err := Run(context.Background(), Options{
		Input:       input,
		Client:      run2Client,
		Model:       "fake",
		Plan:        "groups",
		Language:    "en",
		Checkpoints: NewCheckpointStore(cpDir),
	})
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if len(res2.Rechecks) != 1 || res2.Rechecks[0].Status != finding.RecheckRebutted {
		t.Fatalf("resumed recheck lost evidence from normalized read_file args: %+v", res2.Rechecks)
	}
}

type scriptedStreamer struct {
	fn func(context.Context, llm.Request) ([]llm.Event, error)
}

func (s *scriptedStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	events, err := s.fn(ctx, req)
	return func(yield func(llm.Event, error) bool) {
		if err != nil {
			yield(llm.Event{}, err)
			return
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestTruncatedDirectionRetriesViaCheckpointAndDropsWhenExhausted(t *testing.T) {
	// The real worker prefix must fit on resume. Trigger the fuse with
	// reported usage after the tool call, keeping the original 95% ratio.
	const window, nearLimit = 32000, 30400
	cpDir := t.TempDir()
	input := truncationTestInput(t)
	d1Calls := 0
	d2Calls := 0
	makeClient := func() *scriptedStreamer {
		return &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			hasToolResult := false
			isPlanner := false
			isD1 := false
			isD2 := false
			for _, m := range req.Messages {
				for _, p := range m.Parts {
					if p.ToolResult != nil || strings.Contains(p.Text, "close to the limit") {
						hasToolResult = true
					}
					if strings.Contains(p.Text, "plan the review") {
						isPlanner = true
					}
					if strings.Contains(p.Text, "review direction 1") {
						isD1 = true
					}
					if strings.Contains(p.Text, "review direction 2") {
						isD2 = true
					}
				}
			}
			switch {
			case isPlanner:
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":"ok"},"directions":[{"name":"dir-clean","focus":"a.go","questions":["ok?"]},{"name":"dir-truncated","focus":"a.go","questions":["ok?"]}]}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			case isD1 && !isD2:
				d1Calls++
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"findings":[{"kind":"bug","severity":"warning","path":"a.go","start_line":1,"end_line":1,"title":"clean bug","scenario":"real issue","evidence":[{"path":"a.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			case isD2:
				d2Calls++
				if !hasToolResult {
					return []llm.Event{
						{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
						{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
						{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
						{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: nearLimit, Output: 20}},
						{Kind: llm.EventDone, StopReason: "tool_use"},
					}, nil
				}
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"findings":[{"kind":"bug","severity":"error","path":"a.go","start_line":1,"end_line":1,"title":"truncated bug","scenario":"half baked","evidence":[{"path":"a.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			default:
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "Survey summary."},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			}
		}}
	}

	// A standalone run reports truncation directly. A service attempt
	// prepares the verified partial for the engine's deadline decision.
	live := NewLiveTracker()
	var stages []string
	progress := func(stage string) {
		if strings.HasPrefix(stage, "directions ") {
			stages = append(stages, stage)
		}
	}
	checkProgress := func(attempt string, want ...string) {
		t.Helper()
		if !slices.Equal(stages, want) {
			t.Fatalf("attempt %q: truncated direction counted as complete: %v, want %v", attempt, stages, want)
		}
		if !slices.ContainsFunc(live.Snapshot(), func(w LiveWorker) bool {
			return w.AttemptID == attempt && w.Name == "reviewer-d2" && w.State == WorkerFailed && strings.Contains(w.Error, "wrapped up early")
		}) {
			t.Fatalf("attempt %q: live activity omitted truncation: %+v", attempt, live.Snapshot())
		}
	}
	partial, err := Run(t.Context(), Options{
		Live:            live,
		Progress:        progress,
		Input:           input,
		Client:          makeClient(),
		Model:           "fake",
		Plan:            "survey",
		Language:        "en",
		ContextWindow:   window,
		Checkpoints:     NewCheckpointStore(cpDir),
		RetryIncomplete: true,
	})
	var incErr *IncompleteRetryableError
	if !errors.As(err, &incErr) {
		t.Fatalf("attempt 1 err = %v, want *IncompleteRetryableError", err)
	}
	if d1Calls != 1 || d2Calls == 0 {
		t.Fatalf("attempt 1 calls: d1=%d d2=%d", d1Calls, d2Calls)
	}
	checkProgress("", "directions 0/2", "directions 1/2")
	if partial.Coverage == nil || partial.Coverage.ReviewedDirections() != 1 || partial.Coverage.FailedDirections != 1 ||
		!slices.Equal(partial.IncompleteDirections, []string{"2. dir-truncated"}) ||
		len(partial.Findings) != 1 || partial.Findings[0].Title != "clean bug" ||
		partial.Assessment == nil || partial.Assessment.Verdict != finding.AssessmentNeedsDecision {
		t.Fatalf("retry lost partial coverage or allowed approval: coverage=%+v incomplete=%v findings=%+v assessment=%+v",
			partial.Coverage, partial.IncompleteDirections, partial.Findings, partial.Assessment)
	}

	// When the service may run out of time during handoff, the checkpoint
	// must support both outcomes: keep the verified partial locally now,
	// or retry again without re-running the clean direction.
	stages = nil
	fallback, err := Run(t.Context(), Options{
		Input: input, Client: makeClient(), Model: "fake", Plan: "survey", Language: "en",
		AttemptID: "shortened", Live: live, Progress: progress, ContextWindow: window, Checkpoints: NewCheckpointStore(cpDir), RetryIncomplete: true,
	})
	checkProgress("shortened", "directions 1/2")
	if err != nil || fallback.RetryIfTime == nil || !slices.Equal(fallback.RetryIfTime.FailedAgents, []string{"reviewer-d2"}) ||
		!slices.Equal(incErr.FailedAgents, fallback.RetryIfTime.FailedAgents) || fallback.EvidenceCheck == nil || d1Calls != 1 ||
		len(fallback.Findings) != 1 || fallback.Findings[0].Title != "clean bug" || len(fallback.IncompleteDirections) != 1 ||
		fallback.Coverage == nil || fallback.Coverage.ReusedDirections != 1 {
		t.Fatalf("unusable checkpoint fallback: clean calls=%d retry=%v coverage=%+v findings=%v err=%v", d1Calls, fallback.RetryIfTime, fallback.Coverage, fallback.Findings, err)
	}

	// Final attempt with RetryIncomplete=false: dir-clean is reused from checkpoint (d1Calls stays 1),
	// dir-truncated runs again, still hits budget limit, and is dropped cleanly without polluting findings.
	d2Before := d2Calls
	stages = nil
	res, err := Run(context.Background(), Options{
		Progress:        progress,
		Input:           input,
		Client:          makeClient(),
		Model:           "fake",
		Plan:            "survey",
		Language:        "en",
		ContextWindow:   window,
		Checkpoints:     NewCheckpointStore(cpDir),
		RetryIncomplete: false,
	})
	if err != nil {
		t.Fatalf("final attempt err = %v, want nil", err)
	}
	if d1Calls != 1 {
		t.Fatalf("expected dir-clean to be reused from checkpoint, got d1Calls=%d", d1Calls)
	}
	if d2Calls <= d2Before {
		t.Fatalf("expected dir-truncated to re-run on retry, d2Calls=%d before=%d", d2Calls, d2Before)
	}
	if !slices.Equal(stages, []string{"directions 1/2"}) {
		t.Fatalf("expected only the restored direction to count: %v", stages)
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "clean bug" {
		t.Fatalf("expected truncated direction findings to be dropped and clean findings kept, got %+v", res.Findings)
	}
	if len(res.IncompleteDirections) != 1 || res.IncompleteDirections[0] != "2. dir-truncated" {
		t.Fatalf("expected dropped truncated direction in IncompleteDirections, got %+v", res.IncompleteDirections)
	}

	// Verify that a truncated direction clears its stale turn checkpoint so a
	// subsequent retry (RetryIncomplete=true) that finishes cleanly is accepted.
	cpDirRecover := t.TempDir()
	truncateD2 := true
	d1RecoverCalls, d2RecoverCalls := 0, 0
	makeRecoverClient := func() *scriptedStreamer {
		return &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			hasToolResult := false
			isPlanner := false
			isD1 := false
			isD2 := false
			for _, m := range req.Messages {
				for _, p := range m.Parts {
					if p.ToolResult != nil || strings.Contains(p.Text, "close to the limit") {
						hasToolResult = true
					}
					if strings.Contains(p.Text, "plan the review") {
						isPlanner = true
					}
					if strings.Contains(p.Text, "review direction 1") {
						isD1 = true
					}
					if strings.Contains(p.Text, "review direction 2") {
						isD2 = true
					}
				}
			}
			switch {
			case isPlanner:
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":"ok"},"directions":[{"name":"dir-clean","focus":"a.go","questions":["ok?"]},{"name":"dir-flaky","focus":"a.go","questions":["ok?"]}]}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			case isD1 && !isD2:
				d1RecoverCalls++
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"findings":[{"kind":"bug","severity":"error","path":"a.go","start_line":1,"end_line":1,"title":"clean bug","scenario":"real","evidence":[{"path":"a.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			case isD2:
				d2RecoverCalls++
				if truncateD2 && !hasToolResult {
					return []llm.Event{
						{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
						{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
						{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
						{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: nearLimit, Output: 20}},
						{Kind: llm.EventDone, StopReason: "tool_use"},
					}, nil
				}
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"findings":[{"kind":"security","severity":"warning","path":"a.go","start_line":1,"end_line":1,"title":"recovered bug","scenario":"recovered cleanly","evidence":[{"path":"a.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			default:
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "Survey summary."},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}, nil
			}
		}}
	}
	if _, err := Run(context.Background(), Options{
		Input:           input,
		Client:          makeRecoverClient(),
		Model:           "fake",
		Plan:            "survey",
		Language:        "en",
		ContextWindow:   window,
		Checkpoints:     NewCheckpointStore(cpDirRecover),
		RetryIncomplete: true,
	}); !errors.As(err, &incErr) {
		t.Fatalf("recovery attempt 1 err = %v, want *IncompleteRetryableError", err)
	}
	truncateD2 = false
	stages = nil
	recovered, err := Run(context.Background(), Options{
		Progress:        progress,
		Input:           input,
		Client:          makeRecoverClient(),
		Model:           "fake",
		Plan:            "survey",
		Language:        "en",
		ContextWindow:   window,
		Checkpoints:     NewCheckpointStore(cpDirRecover),
		RetryIncomplete: true,
	})
	if err != nil {
		t.Fatalf("recovery attempt 2 err = %v, want clean completion", err)
	}
	if d1RecoverCalls != 1 || d2RecoverCalls < 2 {
		t.Fatalf("expected d1 reused and d2 retried cleanly: d1=%d d2=%d", d1RecoverCalls, d2RecoverCalls)
	}
	if !slices.Equal(stages, []string{"directions 1/2", "directions 2/2"}) || recovered.Coverage == nil ||
		recovered.Coverage.ReusedDirections != 1 || recovered.Coverage.CompletedDirections != 1 ||
		recovered.Coverage.Status != store.CoverageComplete || len(recovered.IncompleteDirections) != 0 {
		t.Fatalf("recovery progress=%v coverage=%+v incomplete=%v", stages, recovered.Coverage, recovered.IncompleteDirections)
	}
	if len(recovered.Findings) != 2 {
		t.Fatalf("expected both clean and recovered findings, got %+v", recovered.Findings)
	}

	if res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentNeedsDecision ||
		recovered.Assessment == nil || recovered.Assessment.Verdict != finding.AssessmentApproved {
		t.Fatalf("partial=%+v recovered=%+v", res.Assessment, recovered.Assessment)
	}

	// A valid final answer after hard wrap-up still returns a local result.
	allTruncClient := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		hasToolResult := false
		isPlanner := false
		isD1 := false
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if p.ToolResult != nil || strings.Contains(p.Text, "close to the limit") {
					hasToolResult = true
				}
				if strings.Contains(p.Text, "plan the review") {
					isPlanner = true
				}
				if strings.Contains(p.Text, "review direction 1") {
					isD1 = true
				}
			}
		}
		switch {
		case isPlanner:
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":"ok"},"directions":[{"name":"only-dir","focus":"a.go","questions":["ok?"]}]}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		case isD1:
			if !hasToolResult {
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"a.go"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 950, Output: 20}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}, nil
			}
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `{"findings":[]}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		default:
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "Survey summary."},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		}
	}}
	// Verify that when EVERY direction truncates on the final attempt (0 surviving directions),
	// findings are dropped and CoverageFailed prevents a bogus approved verdict.
	allTruncRes, err := Run(context.Background(), Options{
		Input:           input,
		Client:          allTruncClient,
		Model:           "fake",
		Plan:            "survey",
		Language:        "en",
		ContextWindow:   1000,
		RetryIncomplete: false,
	})
	if err != nil {
		t.Fatalf("all-truncated final attempt err = %v, want nil with CoverageFailed", err)
	}
	if allTruncRes.Coverage == nil || allTruncRes.Coverage.Status != store.CoverageFailed {
		t.Fatalf("all-truncated coverage = %+v, want CoverageFailed", allTruncRes.Coverage)
	}
	if allTruncRes.Assessment == nil || allTruncRes.Assessment.Verdict != finding.AssessmentNeedsDecision {
		t.Fatalf("all-truncated assessment = %+v", allTruncRes.Assessment)
	}
	if got := sink.Verdict(store.Draft{Coverage: allTruncRes.Coverage, Findings: allTruncRes.Findings, Assessment: allTruncRes.Assessment}, nil); got != sink.VerdictNeedsDecision {
		t.Fatalf("all-truncated verdict = %q, want %q", got, sink.VerdictNeedsDecision)
	}

	// Verify that a single-direction plan failing with a format error still returns
	// *IncompleteRetryableError when RetryIncomplete=true instead of short-circuiting
	// on everyReviewerFailedError.
	singleFormatFailClient := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		isPlanner, isD1 := false, false
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if strings.Contains(p.Text, "plan the review") {
					isPlanner = true
				}
				if strings.Contains(p.Text, "review direction 1") {
					isD1 = true
				}
			}
		}
		switch {
		case isPlanner:
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":"ok"},"directions":[{"name":"only-dir","focus":"a.go","questions":["ok?"]}]}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		case isD1:
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `not valid json at all`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		default:
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "Survey summary."},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}, nil
		}
	}}
	_, err = Run(context.Background(), Options{
		Input:           input,
		Client:          singleFormatFailClient,
		Model:           "fake",
		Plan:            "survey",
		Language:        "en",
		RetryIncomplete: true,
	})
	if !errors.As(err, &incErr) {
		t.Fatalf("single-direction format error with RetryIncomplete=true: err = %v, want *IncompleteRetryableError", err)
	}
}
