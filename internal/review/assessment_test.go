package review

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

type routedTestStreamer struct {
	mu      sync.Mutex
	handler func(call int, req llm.Request) ([]llm.Event, error)
	calls   int
}

func (s *routedTestStreamer) Stream(_ context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	events, err := s.handler(call, req)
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

func multiFileSubstantiveInput(t *testing.T) *source.ReviewInput {
	t.Helper()
	dir := t.TempDir()
	var files []*diff.File
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, &diff.File{
			Path:   name,
			Status: diff.StatusModified,
			Added:  40,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, Text: "package p", HeadLine: 1}},
			}},
		})
	}
	return &source.ReviewInput{
		Mode:    source.ModePR,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Head:    "head",
		Diff:    &diff.Set{Files: files},
		PR:      &source.PRRef{Owner: "o", Repo: "r", Number: 42, Title: "feat: isolate credentials", Author: "alice"},
	}
}

func TestSurveyPlannerPropagatesAndCheckpointsAssessment(t *testing.T) {
	input := multiFileSubstantiveInput(t)
	cpDir := t.TempDir()
	cpStore := NewCheckpointStore(cpDir)

	failD2 := true
	streamer := &routedTestStreamer{
		handler: func(_ int, req llm.Request) ([]llm.Event, error) {
			last := req.Messages[len(req.Messages)-1].Parts
			prompt := last[len(last)-1].Text
			switch {
			case strings.Contains(prompt, "survey the change"):
				return terminalEvents("", "1. Purpose\nIsolate auth.\n2. Facts\na.go:1\n3. Open questions\nLocking?"), nil
			case strings.Contains(prompt, "plan the review"):
				return terminalEvents("", `{
					"assessment": {
						"verdict": "needs-decision",
						"summary": "Verified credential isolation across `+"`a.go`"+` through `+"`d.go`"+`.",
						"direction": "Consider reusing `+"`state.Book`"+` instead of introducing a second cache."
					},
					"directions": [
						{"name": "locking", "focus": "check mutex scope", "questions": ["any race?"]},
						{"name": "cleanup", "focus": "check temp cleanup", "questions": ["any leak?"]}
					]
				}`), nil
			case strings.Contains(prompt, "review direction 1"):
				return terminalEvents("", `{"findings":[]}`), nil
			case strings.Contains(prompt, "review direction 2"):
				if failD2 {
					return nil, &llm.HTTPError{StatusCode: 401, Body: "unauthorized"}
				}
				return terminalEvents("", `{"findings":[]}`), nil
			default:
				return nil, errors.New("unexpected prompt: " + prompt)
			}
		},
	}

	_, err := Run(context.Background(), Options{
		Input:              input,
		Client:             streamer,
		Model:              "primary",
		Plan:               "survey",
		Language:           "en",
		Checkpoints:        cpStore,
		FailoverIncomplete: true,
	})
	if err == nil {
		t.Fatal("expected retryable failure on direction 2")
	}

	failD2 = false
	artifacts, err := NewArtifactsWithOptions(ArtifactsOptions{Debug: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{
		Input:       input,
		Client:      streamer,
		Model:       "backup",
		Plan:        "survey",
		Language:    "en",
		Checkpoints: cpStore,
		Artifacts:   artifacts,
	})
	if err != nil {
		t.Fatalf("resumed Run failed: %v", err)
	}
	if res.Assessment == nil {
		t.Fatal("expected Assessment to survive checkpoint resume")
	}
	if res.Assessment.Verdict != finding.AssessmentNeedsDecision ||
		!strings.Contains(res.Assessment.Summary, "`a.go`") ||
		!strings.Contains(res.Assessment.Direction, "`state.Book`") {
		t.Fatalf("unexpected Assessment: %+v", res.Assessment)
	}
	if _, err := os.Stat(filepath.Join(res.LogDir, "assessment.json")); err != nil {
		t.Fatalf("expected debug assessment.json artifact: %v", err)
	}
}

func TestFastPathSingleGroupPropagatesAndCheckpointsAssessment(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &diff.File{
		Path:   "x.go",
		Status: diff.StatusModified,
		Added:  3,
		Hunks: []*diff.Hunk{{
			HeadStart: 1,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}},
		}},
	}
	input := &source.ReviewInput{
		Mode:    source.ModePR,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Head:    "head",
		Diff:    &diff.Set{Files: []*diff.File{file}},
	}
	cpStore := NewCheckpointStore(t.TempDir())
	failTurn2 := true
	var mu sync.Mutex
	reviewerCalls := 0
	missingAssessmentPrompt := false

	streamer := &routedTestStreamer{
		handler: func(call int, req llm.Request) ([]llm.Event, error) {
			first := req.Messages[0].Parts
			prompt := first[len(first)-1].Text
			mu.Lock()
			if !strings.Contains(prompt, `"assessment"`) {
				missingAssessmentPrompt = true
			}
			reviewerCalls++
			shouldFail := failTurn2
			mu.Unlock()
			if call == 1 {
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "r1", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"x.go"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}, nil
			}
			if shouldFail {
				return nil, &llm.HTTPError{StatusCode: 401, Body: "unauthorized"}
			}
			return terminalEvents("", `{
				"assessment": {
					"verdict": "approved",
					"summary": "Verified `+"`x.go`"+` initialization.",
					"direction": ""
				},
				"findings": []
			}`), nil
		},
	}

	_, err := Run(context.Background(), Options{
		Input:           input,
		Client:          streamer,
		Model:           "m1",
		Plan:            "survey",
		Language:        "en",
		Checkpoints:     cpStore,
		RetryIncomplete: true,
	})
	if err == nil {
		t.Fatal("expected retryable failure on turn 2")
	}

	failTurn2 = false
	res, err := Run(context.Background(), Options{
		Input:       input,
		Client:      streamer,
		Model:       "m1",
		Plan:        "survey",
		Language:    "en",
		Checkpoints: cpStore,
	})
	if err != nil {
		t.Fatalf("resumed fastPath Run failed: %v", err)
	}
	if missingAssessmentPrompt {
		t.Fatal("fastPath single-group prompt missed assessment instructions")
	}
	if reviewerCalls != 3 {
		t.Fatalf("expected 3 total calls (turn1 + failed turn2 + resumed turn2), got %d", reviewerCalls)
	}
	if res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentApproved || res.Assessment.Direction != "" {
		t.Fatalf("unexpected fastPath Assessment: %+v", res.Assessment)
	}
}

func TestIncrementalPriorFindingsBypassFastPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &diff.File{
		Path:   "x.go",
		Status: diff.StatusModified,
		Added:  3,
		Hunks: []*diff.Hunk{{
			HeadStart: 1,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}},
		}},
	}
	input := &source.ReviewInput{
		Mode:    source.ModePR,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Head:    "head",
		Diff:    &diff.Set{Files: []*diff.File{file}},
		Prior:   []source.PriorFinding{{Finding: finding.Finding{ID: "p1", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "x.go", StartLine: 1, EndLine: 1, Title: "old"}}},
	}
	var mu sync.Mutex
	var sawSurvey, sawPlanner bool
	streamer := &routedTestStreamer{
		handler: func(_ int, req llm.Request) ([]llm.Event, error) {
			last := req.Messages[len(req.Messages)-1].Parts
			prompt := last[len(last)-1].Text
			switch {
			case strings.Contains(prompt, "recheck previously reported findings"):
				return terminalEvents("", `{"rechecks":[{"id":"p1","status":"resolved","note":"fixed"}]}`), nil
			case strings.Contains(prompt, "survey the change"):
				mu.Lock()
				sawSurvey = true
				mu.Unlock()
				return terminalEvents("", "1. Purpose\nFix prior bug."), nil
			case strings.Contains(prompt, "plan the review"):
				mu.Lock()
				sawPlanner = true
				mu.Unlock()
				return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"Checked x.go.","direction":""},"directions":[{"name":"fix","focus":"check fix","questions":["fixed?"]}]}`), nil
			case strings.Contains(prompt, "review direction 1"):
				return terminalEvents("", `{"findings":[]}`), nil
			default:
				return nil, errors.New("unexpected prompt: " + prompt)
			}
		},
	}
	res, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "m1", Plan: "survey", Language: "en"})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !sawSurvey || !sawPlanner {
		t.Fatalf("expected prior open findings to bypass fast path into survey+planner, sawSurvey=%v sawPlanner=%v agents=%+v", sawSurvey, sawPlanner, res.Agents)
	}
}

func TestMultiGroupReviewOmitsAssessment(t *testing.T) {
	dir := t.TempDir()
	var files []*diff.File
	for _, rel := range []string{"pkg1/a.go", "pkg2/b.go"} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		text := strings.Repeat("x", 30000)
		files = append(files, &diff.File{
			Path:   rel,
			Status: diff.StatusModified,
			Added:  1,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, Text: text, HeadLine: 1}},
			}},
		})
	}
	input := &source.ReviewInput{Mode: source.ModeRange, RepoDir: dir, MainDir: dir, Base: "base", Head: "head", Diff: &diff.Set{Files: files}}

	var mu sync.Mutex
	sawAssessmentPrompt := false
	groupCalls := 0
	streamer := &routedTestStreamer{
		handler: func(_ int, req llm.Request) ([]llm.Event, error) {
			last := req.Messages[len(req.Messages)-1].Parts
			prompt := last[len(last)-1].Text
			mu.Lock()
			groupCalls++
			if strings.Contains(prompt, `"assessment"`) {
				sawAssessmentPrompt = true
			}
			mu.Unlock()
			return terminalEvents("", `{"assessment":"unexpected-non-object","findings":[]}`), nil
		},
	}
	res, err := Run(context.Background(), Options{
		Input:     input,
		Client:    streamer,
		Model:     "m1",
		Plan:      "groups",
		MaxGroups: 4,
		Language:  "en",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if groupCalls != 2 {
		t.Fatalf("expected 2 group reviewer calls, got %d", groupCalls)
	}
	if sawAssessmentPrompt {
		t.Fatal("partial-view group reviewer must not request assessment")
	}
	if res.Assessment != nil {
		t.Fatalf("expected nil Assessment on multi-group review, got %+v", res.Assessment)
	}
}

func TestPlanAndSingleGroupReviewTasksRenderCleanly(t *testing.T) {
	input := testInput()
	common := BuildCommon(input, "zh")
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)

	planPrompt := PlanTask(input, "zh")
	singleGroupPrompt := ReviewTask(groups[0], 1, true, "zh")
	multiGroupPrompt := ReviewTask(groups[0], 2, true, "zh")

	for name, prompt := range map[string]string{
		"plan":        planPrompt,
		"singleGroup": singleGroupPrompt,
		"multiGroup":  multiGroupPrompt,
	} {
		if strings.Contains(prompt, "{{") || strings.Contains(prompt, "}}") {
			for _, line := range strings.Split(prompt, "\n") {
				if strings.Contains(line, "{{") {
					t.Fatalf("%s has unresolved placeholder: %s", name, line)
				}
			}
		}
	}
	if !strings.Contains(planPrompt, "Simplified Chinese") || !strings.Contains(singleGroupPrompt, "Simplified Chinese") {
		t.Fatal("expected Simplified Chinese language instruction in assessment tasks")
	}
	if !strings.Contains(planPrompt, "never refer to downstream reviewers") {
		t.Fatal("PlanTask missing user-facing assessment guard against pipeline handoff prose")
	}
	if !strings.Contains(singleGroupPrompt, "BEFORE deciding any overall verdict or assessment") {
		t.Fatal("single-group ReviewTask missing adversarial-first instruction")
	}
	if strings.Contains(multiGroupPrompt, `"assessment"`) {
		t.Fatal("multi-group ReviewTask must not request assessment")
	}
	_ = common
}
