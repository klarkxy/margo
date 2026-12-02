package review

import (
	"context"
	"encoding/json"
	"errors"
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
)

type sequenceStreamer struct {
	mu        sync.Mutex
	responses [][]llm.Event
	requests  []llm.Request
	deadlines []bool
}

func (f *sequenceStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	f.mu.Lock()
	idx := len(f.requests)
	f.requests = append(f.requests, req)
	_, hasDeadline := ctx.Deadline()
	f.deadlines = append(f.deadlines, hasDeadline)
	f.mu.Unlock()
	if idx >= len(f.responses) {
		idx = len(f.responses) - 1
	}
	events := f.responses[idx]
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func terminalEvents(name, args string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventTextDelta, Text: args},
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 2}},
		{Kind: llm.EventDone, StopReason: "stop"},
	}
}

func TestRunPipelineWithFakeModel(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}
	findingArgs := `{"findings":[{"kind":"bug","severity":"low","path":"x.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"note"}],"example":"example","fix":"fix"}]}`
	streamer := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("submit_findings", findingArgs),
	}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].ID != "c1" {
		t.Fatalf("bad candidates: %#v", result.Candidates)
	}
	if len(result.Findings) != 1 || !result.Findings[0].Inline {
		t.Fatalf("bad findings: %#v", result.Findings)
	}
	if result.Usage.UncachedInput != 10 {
		t.Fatalf("usage not accumulated: %#v", result.Usage)
	}
	for _, name := range []string{"candidates.json", "findings.json", "usage.json", "reviewer-g1.jsonl"} {
		if _, err := os.Stat(filepath.Join(result.LogDir, name)); err != nil {
			t.Fatalf("artifact %s missing: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(result.LogDir, "verdicts.json")); !os.IsNotExist(err) {
		t.Fatalf("verdicts.json unexpectedly exists: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(result.LogDir, "candidates.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded []struct {
		Example string `json:"example"`
		Fix     string `json:"fix"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 1 || decoded[0].Example != "example" || decoded[0].Fix != "fix" {
		t.Fatalf("candidate JSON does not include example/fix: %s", data)
	}
}

type selectiveFailStreamer struct{}

func (s *selectiveFailStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	group2 := false
	if len(req.Messages) > 0 && len(req.Messages[0].Parts) > 0 {
		group2 = strings.Contains(req.Messages[0].Parts[len(req.Messages[0].Parts)-1].Text, "review group 2 of ")
	}
	return func(yield func(llm.Event, error) bool) {
		if group2 {
			yield(llm.Event{}, errors.New("api down"))
			return
		}
		for _, ev := range terminalEvents("submit_findings", `{"findings":[]}`) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestReviewerFailureIsIsolated(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	makeFile := func(path string) *diff.File {
		f := &diff.File{Path: path, Status: diff.StatusModified, Added: 1100}
		h := &diff.Hunk{HeadStart: 1, HeadCount: 1100}
		for i := 1; i <= 1100; i++ {
			h.Lines = append(h.Lines, diff.Line{Kind: diff.LineAdded, Text: "line of test content", HeadLine: i})
		}
		f.Hunks = []*diff.Hunk{h}
		return f
	}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{makeFile("a/a.go"), makeFile("z/z.go")}}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: input, Client: &selectiveFailStreamer{}, Model: "fake", Plan: "groups", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Failures) != 1 || result.Failures[0].Group != 2 {
		t.Fatalf("failures: %#v", result.Failures)
	}
	var excluded bool
	for _, x := range result.Excluded {
		if x.Path == "z/z.go" && x.Reason == "agent failed" {
			excluded = true
		}
	}
	if !excluded {
		t.Fatalf("failed group not excluded: %#v", result.Excluded)
	}
	if len(result.Agents) != 2 || !result.Agents[1].Failed {
		t.Fatalf("agents: %#v", result.Agents)
	}
}

type surveyRoleStreamer struct {
	mu       sync.Mutex
	requests []llm.Request
}

func (s *surveyRoleStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	out := "survey facts and open questions"
	switch {
	case strings.Contains(text, "plan the review"):
		out = `{"directions":[{"name":"data flow","focus":"check data flow","questions":["does input reach output?"]},{"name":"errors","focus":"check errors","questions":["are errors handled?"]}]}`
	case strings.Contains(text, "review direction 1"):
		out = `{"findings":[{"kind":"bug","severity":"low","path":"x.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[]}]}`
	case strings.Contains(text, "review direction 2"):
		out = `{"findings":[]}`
	}
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range terminalEvents("", out) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func surveyTestInput(t *testing.T) *source.ReviewInput {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}}
	return &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}
}

func TestSurveyPipelineAndForkedPrefixes(t *testing.T) {
	streamer := &surveyRoleStreamer{}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Artifacts: artifacts})
	if err != nil {
		t.Fatalf("%v failures=%v agents=%v", err, result.Failures, result.Agents)
	}
	if len(result.Findings) != 1 || len(result.IncompleteDirections) != 0 {
		t.Fatalf("findings=%v incomplete=%v", result.Findings, result.IncompleteDirections)
	}
	if len(streamer.requests) != 4 {
		t.Fatalf("requests %d", len(streamer.requests))
	}
	planner := streamer.requests[1].Messages
	aLen := len(planner) - 1
	planTask := planner[len(planner)-1]
	for _, idx := range []int{2, 3} {
		messages := streamer.requests[idx].Messages
		if len(messages) < aLen+1 {
			t.Fatalf("direction request %d too short", idx)
		}
		for i := 0; i < aLen; i++ {
			got, _ := json.Marshal(messages[i])
			want, _ := json.Marshal(planner[i])
			if string(got) != string(want) {
				t.Fatalf("direction request %d message %d differs from survey transcript", idx, i)
			}
		}
		for _, m := range messages[:aLen] {
			for _, p := range m.Parts {
				if strings.Contains(p.Text, "plan the review") {
					t.Fatalf("direction request %d contains planner task", idx)
				}
			}
		}
	}
	_ = planTask
}

func TestSurveyPlannerInvalidFallsBackToGroups(t *testing.T) {
	responses := [][]llm.Event{
		terminalEvents("", "survey facts"),
		terminalEvents("", "bad"),
		terminalEvents("", "bad"),
		terminalEvents("", "bad"),
		terminalEvents("", `{"findings":[]}`),
	}
	streamer := &sequenceStreamer{responses: responses}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	var plannerFailed, groupReviewer bool
	for _, a := range result.Agents {
		if a.Kind == "planner" && a.Failed {
			plannerFailed = true
		}
		if a.Name == "reviewer-g1" {
			groupReviewer = true
		}
	}
	if !plannerFailed || !groupReviewer {
		t.Fatalf("plannerFailed=%v groupReviewer=%v agents=%v", plannerFailed, groupReviewer, result.Agents)
	}
}

type surveyFailStreamer struct {
	calls int
}

func (s *surveyFailStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.calls++
	first := s.calls == 1
	return func(yield func(llm.Event, error) bool) {
		if first {
			yield(llm.Event{}, errors.New("survey api down"))
			return
		}
		for _, ev := range terminalEvents("", `{"findings":[]}`) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestSurveyFailureFallsBackToGroups(t *testing.T) {
	streamer := &surveyFailStreamer{}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	var surveyFailure, groupReviewer bool
	for _, failure := range result.Failures {
		if failure.Agent == "survey" {
			surveyFailure = true
		}
	}
	for _, agentReport := range result.Agents {
		if agentReport.Name == "reviewer-g1" {
			groupReviewer = true
		}
	}
	if !surveyFailure || !groupReviewer {
		t.Fatalf("surveyFailure=%v groupReviewer=%v failures=%v agents=%v", surveyFailure, groupReviewer, result.Failures, result.Agents)
	}
}

func largeDiffInput(t *testing.T) *source.ReviewInput {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	h := &diff.Hunk{HeadStart: 1, HeadCount: 9000}
	for i := 1; i <= 9000; i++ {
		h.Lines = append(h.Lines, diff.Line{Kind: diff.LineAdded, Text: "line of test content with enough bytes", HeadLine: i})
	}
	file := &diff.File{Path: "large.go", Status: diff.StatusModified, Added: 9000, Hunks: []*diff.Hunk{h}}
	return &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}
}

func hasSurveyRequest(streamer *sequenceStreamer) bool {
	for _, req := range streamer.requests {
		if len(req.Messages) == 0 {
			continue
		}
		for _, part := range req.Messages[len(req.Messages)-1].Parts {
			if strings.Contains(part.Text, "survey the change") {
				return true
			}
		}
	}
	return false
}

func TestOversizedDiffUsesGroupsWithoutSurvey(t *testing.T) {
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: largeDiffInput(t), Client: streamer, Model: "fake", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if hasSurveyRequest(streamer) {
		t.Fatal("oversized diff requested a survey agent")
	}
	var groupReviewer bool
	for _, agentReport := range result.Agents {
		if agentReport.Name == "reviewer-g1" {
			groupReviewer = true
		}
		if agentReport.Kind == "survey" {
			t.Fatalf("survey agent ran for oversized diff: %#v", agentReport)
		}
	}
	if !groupReviewer {
		t.Fatalf("groups pipeline did not run: %#v", result.Agents)
	}
}

func TestIdleTimeoutPassedToReviewers(t *testing.T) {
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Plan: "groups", IdleTimeout: 333 * time.Millisecond, Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(streamer.requests) == 0 || streamer.requests[0].IdleTimeout != 333*time.Millisecond {
		t.Fatalf("request idle timeout: %#v", streamer.requests)
	}
}

func TestDefaultIdleTimeoutPassedToReviewers(t *testing.T) {
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Plan: "groups", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(streamer.requests) == 0 || streamer.requests[0].IdleTimeout != 120*time.Second {
		t.Fatalf("request idle timeout: %#v", streamer.requests)
	}
}

func TestReviewTimeoutCreatesContextDeadline(t *testing.T) {
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Plan: "groups", Timeout: time.Second, Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(streamer.requests) == 0 {
		t.Fatal("no model request")
	}
	if len(streamer.deadlines) == 0 || !streamer.deadlines[0] {
		t.Fatal("review timeout did not create a context deadline")
	}
}

func TestExplicitGroupsPlanSkipsSurvey(t *testing.T) {
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Plan: "groups", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if hasSurveyRequest(streamer) {
		t.Fatal("groups plan requested a survey agent")
	}
	for _, agentReport := range result.Agents {
		if agentReport.Kind == "survey" || agentReport.Kind == "planner" {
			t.Fatalf("survey pipeline agent ran with groups plan: %#v", agentReport)
		}
	}
	if len(result.Agents) == 0 || result.Agents[0].Name != "reviewer-g1" {
		t.Fatalf("groups agents missing: %#v", result.Agents)
	}
}

type http503ReviewerStreamer struct{}

func (s *http503ReviewerStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	reviewer := false
	if len(req.Messages) > 0 && len(req.Messages[0].Parts) > 0 {
		reviewer = strings.Contains(req.Messages[0].Parts[len(req.Messages[0].Parts)-1].Text, "review group")
	}
	return func(yield func(llm.Event, error) bool) {
		if reviewer {
			yield(llm.Event{}, &llm.HTTPError{StatusCode: 503})
			return
		}
		for _, ev := range terminalEvents("submit_findings", `{"findings":[]}`) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestEveryReviewerFailedWrapsModelError(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	f := &diff.File{Path: "a.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{f}}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), Options{Input: input, Client: &http503ReviewerStreamer{}, Model: "fake", Plan: "groups", Artifacts: artifacts})
	if err == nil || !strings.HasPrefix(err.Error(), "every reviewer failed") {
		t.Fatalf("err %v", err)
	}
	var httpErr *llm.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 503 {
		t.Fatalf("wrapped err %v", err)
	}
}
