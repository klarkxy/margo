package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

type checkpointTestStreamer struct {
	mu          sync.Mutex
	surveyCalls int
	planCalls   int
	d1Calls     int
	d2Turns     int
	failD2Turn2 bool
	d2Failure   error
	protocol    string
	requests    []llm.Request
}

func (s *checkpointTestStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	last := req.Messages[len(req.Messages)-1]
	text := ""
	hasToolResult := false
	for _, p := range last.Parts {
		text += p.Text
		if p.Kind == llm.PartToolResult {
			hasToolResult = true
		}
	}

	var events []llm.Event
	var streamErr error
	switch {
	case strings.Contains(text, "plan the review"):
		s.planCalls++
		out := `{"directions":[{"name":"data flow","focus":"check data flow","questions":["q1?"]},{"name":"concurrency","focus":"check locks","questions":["q2?"]}]}`
		events = terminalEvents("", out)
	case strings.Contains(text, "review direction 1"):
		s.d1Calls++
		out := `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"d1 bug","scenario":"broken x","evidence":[]}]}`
		events = terminalEvents("", out)
	case strings.Contains(text, "review direction 2") || hasToolResult:
		s.d2Turns++
		if !hasToolResult {
			events = []llm.Event{
				{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: s.protocol, Text: "d2-think", Signature: "sig-d2", Complete: true}},
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "d2-read", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"caller.go"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 40, Output: 10}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		} else if s.d2Failure != nil {
			streamErr = s.d2Failure
		} else if s.failD2Turn2 {
			streamErr = &llm.HTTPError{StatusCode: 503, Body: "upstream overloaded"}
		} else {
			out := `{"findings":[{"kind":"security","severity":"warning","path":"y.go","start_line":1,"end_line":1,"title":"d2 sec","scenario":"broken y","evidence":[]}]}`
			events = terminalEvents("", out)
		}
	default:
		s.surveyCalls++
		events = []llm.Event{
			{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: s.protocol, Text: "survey-think", Signature: "sig-survey", Complete: true}},
			{Kind: llm.EventTextDelta, Text: "survey architectural summary for downstream reviewers"},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, CacheWrite: 80, Output: 20}},
			{Kind: llm.EventDone, StopReason: "end_turn"},
		}
	}
	s.mu.Unlock()

	return func(yield func(llm.Event, error) bool) {
		if streamErr != nil {
			yield(llm.Event{}, streamErr)
			return
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestCheckpointSameModelResumesFailedDirectionAtTurn2AndCleansUp(t *testing.T) {
	cpDir := t.TempDir()
	cpStore := NewCheckpointStore(cpDir)
	input := surveyTestInput(t)

	// Run 1: survey, planner, direction 1, and direction 2 turn 1 succeed; direction 2 turn 2 hits 503.
	s1 := &checkpointTestStreamer{failD2Turn2: true, protocol: llm.ProtocolAnthropic}
	_, err := Run(context.Background(), Options{
		Input:           input,
		Client:          s1,
		Model:           "claude-sonnet-4-5",
		EndpointModel:   "anthropic/claude-sonnet-4-5",
		Plan:            "survey",
		Checkpoints:     cpStore,
		RetryIncomplete: true,
	})
	var incErr *IncompleteRetryableError
	if !errors.As(err, &incErr) || !llm.IsFailoverEligibleError(err) {
		t.Fatalf("expected failover-eligible IncompleteRetryableError, got %v", err)
	}
	if s1.surveyCalls != 1 || s1.planCalls != 1 || s1.d1Calls != 1 {
		t.Fatalf("unexpected run 1 stage counts: survey=%d plan=%d d1=%d", s1.surveyCalls, s1.planCalls, s1.d1Calls)
	}
	entries, _ := os.ReadDir(cpDir)
	if len(entries) != 1 {
		t.Fatalf("expected 1 checkpoint file on disk after partial failure, got %d", len(entries))
	}

	// Run 2 on SAME EndpointModel: must skip survey, planner, direction 1, AND direction 2 turn 1,
	// running ONLY direction 2 turn 2!
	s2 := &checkpointTestStreamer{failD2Turn2: false, protocol: llm.ProtocolAnthropic}
	s2.d2Turns = 1
	res2, err := Run(context.Background(), Options{
		Input:           input,
		Client:          s2,
		Model:           "claude-sonnet-4-5",
		EndpointModel:   "anthropic/claude-sonnet-4-5",
		Plan:            "survey",
		Checkpoints:     cpStore,
		RetryIncomplete: true,
	})
	if err != nil {
		t.Fatalf("run 2 resume failed: %v", err)
	}
	if s2.surveyCalls != 0 || s2.planCalls != 0 || s2.d1Calls != 0 {
		t.Fatalf("run 2 re-ran completed stages: survey=%d plan=%d d1=%d", s2.surveyCalls, s2.planCalls, s2.d1Calls)
	}
	if len(s2.requests) != 1 {
		t.Fatalf("run 2 issued %d LLM requests, want exactly 1 (direction 2 turn 2)", len(s2.requests))
	}
	if len(res2.Findings) != 2 || len(res2.IncompleteDirections) != 0 {
		t.Fatalf("merged findings = %+v, incomplete = %v", res2.Findings, res2.IncompleteDirections)
	}
	entriesAfter, _ := os.ReadDir(cpDir)
	if len(entriesAfter) != 0 {
		t.Fatalf("expected checkpoint deleted after clean completion, got %d files", len(entriesAfter))
	}
}

func TestCheckpointKeepsColdPlannerHistoryOnRetry(t *testing.T) {
	first := &checkpointTestStreamer{protocol: llm.ProtocolAnthropic, d2Failure: &llm.HTTPError{StatusCode: 503, RetryAfter: 2 * time.Minute}}
	opts := Options{Input: surveyTestInput(t), Client: first, Language: "zh", Model: "home", EndpointModel: "p/home", ContextWindow: 256000, Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir()), RetryIncomplete: true}
	common := BuildCommonWithBudget(opts.Input, opts.Language, opts.ContextWindow)
	survey := largeCitedSurvey(common)
	key := ComputeInputFingerprint(common, opts)
	cp := newCheckpointCoordinator(opts.Checkpoints, key, opts.checkpointEndpoint(), false)
	cp.recordSurveyDone(survey, AgentReport{Name: "survey", Kind: "survey"}, "task")
	// The planner reports fully uncached input. The active reviewer saves
	// its first turn against a short handoff without the raw read turn.
	_, err := Run(t.Context(), opts)
	var incomplete *IncompleteRetryableError
	if !errors.As(err, &incomplete) || first.surveyCalls != 0 || first.planCalls != 1 {
		t.Fatalf("seed: survey=%d plan=%d err=%v", first.surveyCalls, first.planCalls, err)
	}
	saved, err := opts.Checkpoints.Load(key)
	if err != nil || saved == nil || len(saved.InProgressAgents) != 1 {
		t.Fatalf("missing saved reviewer: %v", err)
	}
	for _, turn := range saved.InProgressAgents {
		if turn.BaseHistoryLen != 2 || turn.CompletedTurns != 1 {
			t.Fatalf("saved base=%d turn=%d", turn.BaseHistoryLen, turn.CompletedTurns)
		}
	}
	retry := &checkpointTestStreamer{protocol: llm.ProtocolAnthropic, d2Turns: 1}
	opts.Client = retry
	if _, err := Run(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	if len(retry.requests) != 1 || retry.d2Turns != 2 {
		t.Fatalf("replayed completed work: requests=%d turns=%d", len(retry.requests), retry.d2Turns)
	}
}

func TestCheckpointCrossModelFailoverReusesCompletedStagesAndSanitizesSurveyHistory(t *testing.T) {
	cpDir := t.TempDir()
	cpStore := NewCheckpointStore(cpDir)
	input := surveyTestInput(t)

	if err := os.WriteFile(filepath.Join(input.RepoDir, "caller.go"), []byte("package caller\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Run 1 on Anthropic primary: survey (with Anthropic thinking signature), planner, d1 succeed; d2 turn 2 fails 503.
	s1 := &checkpointTestStreamer{failD2Turn2: true, protocol: llm.ProtocolAnthropic}
	_, err := Run(context.Background(), Options{
		Input:           input,
		Client:          s1,
		Model:           "claude-sonnet-4-5",
		EndpointModel:   "anthropic/claude-sonnet-4-5",
		Plan:            "survey",
		Checkpoints:     cpStore,
		RetryIncomplete: true,
	})
	if err == nil {
		t.Fatal("expected run 1 partial failure")
	}

	// Run 2 fails over to OpenAI backup ("openai/gpt-5"):
	// - Must NOT re-run survey, planner, or d1!
	// - Must NOT send Anthropic PartReasoning blocks to OpenAI!
	// - Must continue d2 from its completed tool round on the new survey summary.
	s2 := &checkpointTestStreamer{failD2Turn2: false, protocol: llm.ProtocolOpenAIResponses}
	res2, err := Run(context.Background(), Options{
		Input:           input,
		Client:          s2,
		Model:           "gpt-5",
		EndpointModel:   "openai/gpt-5",
		Plan:            "survey",
		Checkpoints:     cpStore,
		RetryIncomplete: false,
	})
	if err != nil {
		t.Fatalf("cross-model resume failed: %v", err)
	}
	if s2.surveyCalls != 0 || s2.planCalls != 0 || s2.d1Calls != 0 {
		t.Fatalf("cross-model failover re-ran completed stages: survey=%d plan=%d d1=%d", s2.surveyCalls, s2.planCalls, s2.d1Calls)
	}
	if len(s2.requests) != 1 {
		t.Fatalf("expected only d2 turn 2 on backup model, got %d requests", len(s2.requests))
	}
	msgs := s2.requests[0].Messages
	if result := msgs[len(msgs)-1].Parts[0].ToolResult; result == nil || result.IsError || !strings.Contains(result.Content, "package caller") {
		t.Fatalf("backup did not receive the completed tool result: %+v", result)
	}
	for _, msg := range s2.requests[0].Messages {
		for _, p := range msg.Parts {
			if p.Kind == llm.PartReasoning {
				t.Fatalf("foreign Anthropic PartReasoning leaked into OpenAI backup request: %+v", p.Reasoning)
			}
		}
	}
	if len(res2.Findings) != 2 {
		t.Fatalf("expected both d1 (from primary) and d2 (from backup) findings, got %+v", res2.Findings)
	}
}

func TestCheckpointInvalidatesOnDiffChangeAndRespectsFreshFlag(t *testing.T) {
	cpDir := t.TempDir()
	cpStore := NewCheckpointStore(cpDir)
	input1 := surveyTestInput(t)

	s1 := &checkpointTestStreamer{failD2Turn2: true, protocol: llm.ProtocolAnthropic}
	_, _ = Run(context.Background(), Options{
		Input:           input1,
		Client:          s1,
		Model:           "claude-sonnet-4-5",
		EndpointModel:   "anthropic/claude-sonnet-4-5",
		Plan:            "survey",
		Checkpoints:     cpStore,
		RetryIncomplete: true,
	})

	// Fresh: true forces a clean-slate run even on identical input!
	sFresh := &checkpointTestStreamer{failD2Turn2: false, protocol: llm.ProtocolAnthropic}
	if _, err := Run(context.Background(), Options{
		Input:         input1,
		Client:        sFresh,
		Model:         "claude-sonnet-4-5",
		EndpointModel: "anthropic/claude-sonnet-4-5",
		Plan:          "survey",
		Checkpoints:   cpStore,
		Fresh:         true,
	}); err != nil {
		t.Fatalf("fresh run failed: %v", err)
	}
	if sFresh.surveyCalls != 1 || sFresh.planCalls != 1 || sFresh.d1Calls != 1 {
		t.Fatalf("Fresh:true did not rerun from scratch: survey=%d plan=%d d1=%d", sFresh.surveyCalls, sFresh.planCalls, sFresh.d1Calls)
	}

	// Changing diff produces a distinct fingerprint.
	input2 := surveyTestInput(t)
	input2.Diff.Files[0].Hunks[0].Lines[0].Text = "package x_modified"
	fp1 := ComputeInputFingerprint(BuildCommon(input1, "zh"), Options{Plan: "survey", Language: "zh"})
	fp2 := ComputeInputFingerprint(BuildCommon(input2, "zh"), Options{Plan: "survey", Language: "zh"})
	if fp1 == fp2 {
		t.Fatalf("expected distinct fingerprints when diff changes, both=%s", fp1)
	}
}

func TestRecheckRestoresMixedBatchEvidenceFromHistory(t *testing.T) {
	line := strings.Repeat("guard ", 90)
	prior := "caller.go (lines 1-2 of 2)\n    1  first\n    2  " + line + "\n"
	receipt := "[Unchanged in context: caller.go lines 2-2 (of 2 lines) are identical to the earlier read of lines 1-2 above.]\n"
	call := func(id, name, args string) llm.Message {
		return llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: name, Args: json.RawMessage(args)}}}}
	}
	result := func(id, output string) llm.Message {
		return llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: id, Content: output}}}}
	}
	batch := `{"files":[{"path":"caller.go","start_line":2},{"path":"other.go"},{"path":"caller.go","base":true},{"path":"missing.go"}]}`
	mixed := "=== [1/4] ===\n" + receipt + "=== [2/4] ===\nother.go (lines 1-1 of 1)\n    1  other\n=== [3/4] ===\nbase version of caller.go (lines 1-1 of 1)\n    1  base only\n=== [4/4] ===\n[error] file missing\n"
	cp := &agent.TurnCheckpoint{BaseHistoryLen: 2, Messages: []llm.Message{
		call("s", "read_file", `{"path":"caller.go"}`), result("s", prior),
		call("b", "read_files", batch), result("b", mixed),
	}}
	var reader recheckFileReader
	reader.seedFromResumedTurnCheckpoint(cp)
	for _, tc := range []struct {
		path string
		line float64
		want bool
	}{
		{"caller.go", 2, true}, {"caller.go", 1, false}, {"other.go", 1, true}, {"missing.go", 1, false},
	} {
		got := (rebuttalEvidence{Path: tc.path, Line: tc.line}).readPath(reader.reads)
		if (got != "") != tc.want {
			t.Errorf("%s:%v accepted=%v want=%v", tc.path, tc.line, got != "", tc.want)
		}
	}
	cp.Messages[3] = result("b", strings.Replace(mixed, "1-2 above", "1-3 above", 1))
	var invalid recheckFileReader
	invalid.seedFromResumedTurnCheckpoint(cp)
	if (rebuttalEvidence{Path: "caller.go", Line: 2}).readPath(invalid.reads) != "" {
		t.Fatal("accepted receipt without matching earlier read")
	}
}

func TestRecheckTurnCheckpointPreservesDeduplicatedReadEvidence(t *testing.T) {
	ctx := context.Background()
	cpDir := t.TempDir()
	cpStore := NewCheckpointStore(cpDir)
	repoDir := t.TempDir()
	content := "if ok { // " + strings.Repeat("guard", 100) + "\n"
	if err := os.WriteFile(filepath.Join(repoDir, "caller.go"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	readArgs, _ := json.Marshal(map[string]any{"path": "caller.go", "start_line": 1, "end_line": 1})

	file := &diff.File{Path: "caller.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: content, HeadLine: 1}}}}}
	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: repoDir,
		MainDir: repoDir,
		Base:    "base",
		Diff:    &diff.Set{Files: []*diff.File{file}},
		Prior: []source.PriorFinding{{
			Finding: finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "caller.go", StartLine: 1, EndLine: 1, Title: "t", Scenario: "s"},
			Replies: []source.ThreadReply{{Author: "dev", Body: "caller already checks ok"}},
		}},
	}

	// Run 1: survey + planner + direction reviewer succeed; recheck Turn 1 calls read_file("caller.go"), Turn 2 fails 503.
	failRecheck := true
	directionCalls, readCalls := 0, 0
	streamer := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		last := req.Messages[len(req.Messages)-1]
		isRecheck := false
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if strings.Contains(p.Text, "rechecker") {
					isRecheck = true
				}
			}
		}
		if !isRecheck {
			task := last.Parts[len(last.Parts)-1].Text
			switch {
			case strings.Contains(task, "# Your task: survey the change"):
				return terminalEvents("", "1. Purpose\nCheck guard.\n2. Facts\ncaller.go checks ok.\n3. Open questions\nNone."), nil
			case strings.Contains(task, "# Next task: plan the review"):
				return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"guard","focus":"check guard","questions":["is ok checked?"]}]}`), nil
			default:
				directionCalls++
				return terminalEvents("submit_findings", `{"findings":[]}`), nil
			}
		}
		if last.Parts[0].Kind != llm.PartToolResult {
			readCalls++
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "rc-1", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: string(readArgs)}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}, nil
		}
		if failRecheck {
			return nil, &llm.HTTPError{StatusCode: 503, Body: "recheck turn 2 failed"}
		}
		return terminalEvents("submit_rechecks", `{"rechecks":[{"id":"f1","status":"rebutted","note":"Guarded at caller.go:1.","evidence":{"path":"caller.go","line":1}}]}`), nil
	}}

	_, err := Run(ctx, Options{
		Input:           input,
		Client:          streamer,
		Model:           "m1",
		EndpointModel:   "p1/m1",
		Plan:            "groups",
		Checkpoints:     cpStore,
		RetryIncomplete: true,
	})
	if err == nil {
		t.Fatal("expected run 1 to fail on recheck turn 2")
	}

	// A fallback may reuse the read, but an incomplete decision must not
	// displace the original endpoint's checkpoint during validation.
	backup := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"rechecks":[]}`)}}
	_, err = Run(ctx, Options{
		Input: input, Client: backup, Model: "m2", EndpointModel: "p2/m2",
		Plan: "groups", Checkpoints: cpStore, RetryIncomplete: true,
	})
	if !errors.Is(err, errIncompleteRecheck) || len(backup.requests) != 3 {
		t.Fatalf("unexpected fallback validation: calls=%d err=%v", len(backup.requests), err)
	}
	for _, req := range backup.requests {
		reads := 0
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if r := p.ToolResult; r != nil && !r.IsError && strings.Contains(r.Content, "caller.go") {
					reads++
				}
			}
		}
		if reads != 1 {
			t.Fatalf("expected one inherited caller.go read during recheck, got %d", reads)
		}
	}

	// The original endpoint must still resume at turn 2 and validate caller.go:1.
	failRecheck = false
	res2, err := Run(ctx, Options{
		Input:           input,
		Client:          streamer,
		Model:           "m1",
		EndpointModel:   "p1/m1",
		Plan:            "groups",
		Checkpoints:     cpStore,
		RetryIncomplete: true,
	})
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if directionCalls != 1 || readCalls != 1 {
		t.Fatalf("repeated completed work: reviewer calls=%d read_file calls=%d, want one each", directionCalls, readCalls)
	}
	if len(res2.Rechecks) != 1 || res2.Rechecks[0].Status != finding.RecheckRebutted {
		t.Fatalf("expected rebutted status preserved across turn checkpoint resume, got %+v", res2.Rechecks)
	}
}

func TestLoadLegacyPTCCheckpointJSON(t *testing.T) {
	dir := t.TempDir()
	cpStore := NewCheckpointStore(dir)
	key := strings.Repeat("a", 64)
	base := Checkpoint{
		Version: checkpointFormatVersion,
		Key:     key,
		InProgressAgents: map[string]agent.TurnCheckpoint{
			"group-1": {
				Model:          "p1/m1",
				CompletedTurns: 1,
				BaseHistoryLen: 1,
				Messages: []llm.Message{
					llm.TextMessage("user", "initial"),
					llm.TextMessage("assistant", "checking"),
				},
			},
		},
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	agents := doc["in_progress_agents"].(map[string]any)
	g1 := agents["group-1"].(map[string]any)
	g1["ptc"] = map[string]any{
		"version":     1,
		"permissions": "ptc-v1",
		"values":      map[string]any{"saved": map[string]any{"line": 42}},
	}
	g1["inline_reads"] = []map[string]any{
		{
			"Message": 1,
			"Part":    0,
			"CallID":  "c1",
			"Digest":  make([]int, 32),
			"Page":    map[string]any{"ID": "inline", "Head": "head1", "Start": 0, "End": 10},
		},
	}
	legacy, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, key+".json"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := cpStore.Load(key)
	if err != nil {
		t.Fatalf("Load legacy PTC checkpoint: %v", err)
	}
	if loaded == nil || loaded.Key != key {
		t.Fatalf("unexpected loaded checkpoint: %+v", loaded)
	}
	turnCP, ok := loaded.InProgressAgents["group-1"]
	if !ok {
		t.Fatalf("missing group-1 turn checkpoint: %+v", loaded.InProgressAgents)
	}
	if !turnCP.ValidFor("p1/m1", 1) || turnCP.CompletedTurns != 1 || len(turnCP.Messages) != 2 {
		t.Fatalf("unexpected turn checkpoint after legacy PTC load: %+v", turnCP)
	}
}

type routeErrStreamer struct {
	handler func(req llm.Request) ([]llm.Event, error)
}

func (s *routeErrStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	events, err := s.handler(req)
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

func TestSingleModelRetryIncompletePreservesFindingsOnNonTransient4xx(t *testing.T) {
	cpDir := t.TempDir()
	cpStore := NewCheckpointStore(cpDir)
	input := surveyTestInput(t)

	streamer := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		last := req.Messages[len(req.Messages)-1]
		var text strings.Builder
		for _, p := range last.Parts {
			text.WriteString(p.Text)
		}
		switch {
		case strings.Contains(text.String(), "plan the review"):
			return terminalEvents("", `{"directions":[{"name":"data flow","focus":"check x","questions":["q1?"]},{"name":"concurrency","focus":"check y","questions":["q2?"]}]}`), nil
		case strings.Contains(text.String(), "review direction 1"):
			return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"d1 bug","scenario":"broken x","evidence":[]}]}`), nil
		case strings.Contains(text.String(), "review direction 2"):
			return nil, &llm.HTTPError{StatusCode: 400, Body: "content blocked"}
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	// Single model (FailoverIncomplete=false, RetryIncomplete=true): non-transient 400 on d2
	// must retain the completed work and report why the review is incomplete.
	res, err := Run(context.Background(), Options{
		Input:              input,
		Client:             streamer,
		Model:              "m1",
		EndpointModel:      "p1/m1",
		Plan:               "survey",
		Checkpoints:        cpStore,
		FailoverIncomplete: false,
		RetryIncomplete:    true,
	})
	var incomplete *IncompleteRetryableError
	var rejected *llm.HTTPError
	if !errors.As(err, &incomplete) || !errors.As(err, &rejected) || rejected.StatusCode != 400 {
		t.Fatalf("expected incomplete review with single-model 400, got %v", err)
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "d1 bug" {
		t.Fatalf("findings = %+v, want d1 bug preserved", res.Findings)
	}
	if len(res.IncompleteDirections) != 1 {
		t.Fatalf("incomplete directions = %v, want 1", res.IncompleteDirections)
	}
	entries, globErr := filepath.Glob(filepath.Join(cpDir, "*.json"))
	if globErr != nil || len(entries) != 1 {
		t.Fatalf("expected checkpoint retained after partial failure, got %v, err=%v", entries, globErr)
	}
	savedKey := strings.TrimSuffix(filepath.Base(entries[0]), ".json")
	saved, loadErr := cpStore.Load(savedKey)
	if loadErr != nil || saved == nil || len(saved.CompletedReviewers) != 1 || saved.CompletedReviewers["d:1"].Report.Name != "reviewer-d1" || saved.CompletedReviewers["d:1"].Report.Failed {
		t.Fatalf("lost completed direction after rejection: %v", loadErr)
	}

	// Pool mode (FailoverIncomplete=true): the same 400 MUST return IncompleteRetryableError
	// so ExecuteReview can fail over to a backup model.
	_, err = Run(context.Background(), Options{
		Input:              input,
		Client:             streamer,
		Model:              "m1",
		EndpointModel:      "p1/m1",
		Plan:               "survey",
		Checkpoints:        cpStore,
		FailoverIncomplete: true,
		RetryIncomplete:    false,
	})
	var incErr *IncompleteRetryableError
	if !errors.As(err, &incErr) {
		t.Fatalf("expected IncompleteRetryableError when FailoverIncomplete=true, got %v", err)
	}
	// Only a completed retry may retire the standalone checkpoint.
	retry := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	res, err = Run(t.Context(), Options{Input: input, Client: retry, Model: "m1", EndpointModel: "p1/m1", Plan: "survey", Checkpoints: cpStore})
	if err != nil || len(retry.requests) != 1 || len(res.Findings) != 1 || res.Findings[0].Title != "d1 bug" || res.Coverage == nil || res.Coverage.ReusedDirections != 1 {
		t.Fatalf("failed to reuse successful direction: calls=%d err=%v", len(retry.requests), err)
	}
	if saved, err := cpStore.Load(savedKey); err != nil || saved != nil {
		t.Fatalf("terminal review retained its checkpoint: %+v, %v", saved, err)
	}
}

func TestFreshCheckpointRequiresSuccessfulSave(t *testing.T) {
	parent := t.Context()
	attempt := TrackFreshCheckpoint(parent)
	other := TrackFreshCheckpoint(parent)
	candidate := TrackFreshCheckpoint(attempt)
	key := strings.Repeat("c", 64)
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	save := func(ctx context.Context, s *CheckpointStore) {
		cp := newCheckpointCoordinator(s, key, "p/m", true)
		cp.freshSaved = freshCheckpointSaved(ctx)
		cp.recordSurveyDone(agent.Result{Text: "new survey"}, AgentReport{}, "survey")
	}
	save(candidate, NewCheckpointStore(blocked))
	if !FreshCheckpointPending(candidate) || !FreshCheckpointPending(attempt) {
		t.Fatal("failed save consumed --fresh")
	}
	store := NewCheckpointStore(t.TempDir())
	save(TrackFreshCheckpoint(attempt), store)
	if loaded, err := store.Load(key); err != nil || loaded == nil || !loaded.SurveyDone {
		t.Fatalf("missing new survey: checkpoint=%+v err=%v", loaded, err)
	}
	if FreshCheckpointPending(attempt) || FreshCheckpointPending(candidate) {
		t.Fatal("later candidate did not share the first successful save")
	}
	if FreshCheckpointPending(parent) || !FreshCheckpointPending(other) {
		t.Fatal("checkpoint state leaked outside the attempt")
	}
}

func TestCheckpointCoordinatorConcurrentPersistAndErrorLogging(t *testing.T) {
	cpDir := t.TempDir()
	cpStore := NewCheckpointStore(cpDir)
	key := strings.Repeat("b", 64)
	cp := newCheckpointCoordinator(cpStore, key, "p1/m1", false)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("reviewer-d%d", i+1)
			cfg := agent.RunConfig{CheckpointModel: "p1/m1"}
			_, onCP := cp.agentHooks(name, cfg)
			for turn := 1; turn <= 5; turn++ {
				onCP(agent.TurnCheckpoint{
					Model:          "p1/m1",
					CompletedTurns: turn,
					BaseHistoryLen: 0,
					Messages:       []llm.Message{llm.TextMessage("user", fmt.Sprintf("t%d", turn))},
				})
			}
			cp.recordReviewerDone(fmt.Sprintf("d:%d", i+1), name, nil, nil, AgentReport{Name: name, Kind: "reviewer"})
		}()
	}
	wg.Wait()

	loaded, err := cpStore.Load(key)
	if err != nil || loaded == nil {
		t.Fatalf("Load after concurrent saves: loaded=%v err=%v", loaded, err)
	}
	if len(loaded.CompletedReviewers) != 8 || len(loaded.InProgressAgents) != 0 {
		t.Fatalf("completed=%d inProgress=%d, want 8 and 0", len(loaded.CompletedReviewers), len(loaded.InProgressAgents))
	}
	cp.clear()
	if afterClear, err := cpStore.Load(key); err != nil || afterClear != nil {
		t.Fatalf("expected checkpoint deleted after clear, got %+v err=%v", afterClear, err)
	}

	// Verify persistence errors are logged instead of silently swallowed.
	blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	badCP := newCheckpointCoordinator(NewCheckpointStore(blockingFile), key, "p1/m1", false)
	var logged []string
	var logMu sync.Mutex
	badCP.logf = func(format string, args ...any) {
		logMu.Lock()
		logged = append(logged, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	badCP.recordReviewerDone("d:1", "reviewer-d1", nil, nil, AgentReport{Name: "reviewer-d1"})
	logMu.Lock()
	defer logMu.Unlock()
	if len(logged) == 0 || !strings.Contains(logged[0], "save checkpoint") {
		t.Fatalf("expected save checkpoint warning log, got %v", logged)
	}
}
