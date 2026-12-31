package review

import (
	"context"
	"encoding/json"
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
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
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
					"decision_basis": {"path":"a.go","head_start":1},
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

func TestSmallDiffRunsSurveyAndPlannerWithPriorRecheck(t *testing.T) {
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
		t.Fatalf("expected small diff to run survey+planner, sawSurvey=%v sawPlanner=%v agents=%+v", sawSurvey, sawPlanner, res.Agents)
	}
}

func TestPlanAndDirectionTasksRenderCleanly(t *testing.T) {
	input := testInput()
	common := BuildCommon(input, "zh")

	planPrompt := PlanTask(input, "zh")
	dirPrompt := DirectionTask([]Direction{{Name: "逻辑核查", Focus: "检查 x.go", Questions: []string{"是否存在边界错误？"}}}, 1, "zh")

	for name, prompt := range map[string]string{
		"plan":      planPrompt,
		"direction": dirPrompt,
	} {
		if strings.Contains(prompt, "{{") || strings.Contains(prompt, "}}") {
			for _, line := range strings.Split(prompt, "\n") {
				if strings.Contains(line, "{{") {
					t.Fatalf("%s has unresolved placeholder: %s", name, line)
				}
			}
		}
	}
	if !strings.Contains(common.System, "Simplified Chinese") || !strings.Contains(planPrompt, "Simplified Chinese") {
		t.Fatal("expected Simplified Chinese language instruction in system and plan prompts")
	}
	if !strings.Contains(planPrompt, "never refer to downstream reviewers") {
		t.Fatal("PlanTask missing user-facing assessment guard against pipeline handoff prose")
	}
	_ = common
}

func TestCoverageConstrainsAssessmentAndArtifact(t *testing.T) {
	for _, tc := range []struct {
		name            string
		providerFailure bool
		status          store.CoverageStatus
		completed       int
	}{
		{"four truncated directions", false, store.CoverageFailed, 0},
		{"one complete direction", false, store.CoveragePartial, 1},
		{"three provider errors and a truncated direction", true, store.CoverageFailed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := makeDiffInput(t, 59, 2)
			client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
				task := lastText(req)
				switch {
				case strings.Contains(task, "survey the change"):
					return terminalEvents("", "Survey facts."), nil
				case strings.Contains(task, "plan the review"):
					return terminalEvents("", strings.Replace(directionsJSON(4), "{", `{"assessment":{"verdict":"approved","summary":"Summary.","direction":"Design."},`, 1)), nil
				case req.ToolChoice == llm.ToolChoiceNone:
					return terminalEvents("", `{"findings":[]}`), nil
				case tc.providerFailure && !strings.Contains(task, "review direction 4"):
					return nil, &llm.StreamError{Type: "invalid_request_error", Summary: "provider rejected reply"}
				case tc.completed > 0 && strings.Contains(task, "review direction 1"):
					return terminalEvents("", `{"findings":[]}`), nil
				default:
					return wrapUpRead("read", llm.Usage{UncachedInput: 1900}), nil
				}
			}}
			res, err := Run(t.Context(), Options{Input: input, Client: client, Model: "fake", ContextWindow: 2000, DebugLogs: true})
			if (err != nil) != tc.providerFailure || res.Coverage == nil || res.Coverage.Status != tc.status ||
				res.Coverage.ReviewedDirections() != tc.completed || res.Coverage.FailedDirections != 4-tc.completed || res.Coverage.FailedFiles != 59 {
				t.Fatalf("unexpected outcome: err=%v coverage=%+v", err, res.Coverage)
			}
			if tc.providerFailure {
				var incomplete *IncompleteRetryableError
				if !errors.As(err, &incomplete) || len(incomplete.FailedAgents) != 3 ||
					!isTruncatedStop(agentReportByName(t, res, "reviewer-d4").Stats) {
					t.Fatalf("expected three upstream failures and one truncated reply: %v", err)
				}
			}
			want := finding.Assessment{Verdict: finding.AssessmentNeedsDecision, Summary: "Summary.", Direction: "Design."}
			if res.Assessment == nil || *res.Assessment != want {
				t.Errorf("assessment=%+v, want %+v", res.Assessment, want)
			}
			raw, err := os.ReadFile(filepath.Join(res.LogDir, "assessment.json"))
			if err != nil {
				t.Fatal(err)
			}
			var saved finding.Assessment
			if err := json.Unmarshal(raw, &saved); err != nil || saved != want {
				t.Errorf("debug assessment=%+v err=%v", saved, err)
			}
		})
	}
}
