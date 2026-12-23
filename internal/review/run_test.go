package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"os/exec"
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
	"github.com/klarkxy/margo/internal/tools"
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
	findingArgs := `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"note"}],"example":"example","fix":"fix"}]}`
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
	if _, err := os.Stat(filepath.Join(result.LogDir, "usage.json")); err != nil {
		t.Fatalf("artifact usage.json missing: %v", err)
	}
	for _, name := range []string{"candidates.json", "findings.json", "reviewer-g1.jsonl", "verdicts.json"} {
		if _, err := os.Stat(filepath.Join(result.LogDir, name)); !os.IsNotExist(err) {
			t.Fatalf("artifact %s unexpectedly exists in default minimal mode: %v", name, err)
		}
	}
}

func TestRunPipelineWithDebugArtifactsAndBoundedJSONL(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}
	findingArgs := `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"note"}],"example":"example","fix":"fix"}]}`
	streamer := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("submit_findings", findingArgs),
	}}
	artifacts, err := NewArtifactsWithOptions(ArtifactsOptions{Debug: true, MaxDebugFileBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"candidates.json", "findings.json", "usage.json", "reviewer-g1.jsonl"} {
		if _, err := os.Stat(filepath.Join(result.LogDir, name)); err != nil {
			t.Fatalf("debug artifact %s missing: %v", name, err)
		}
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
	jsonlData, err := os.ReadFile(filepath.Join(result.LogDir, "reviewer-g1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(jsonlData), `"type":"truncated"`) {
		t.Fatalf("expected bounded JSONL truncation marker, got: %s", jsonlData)
	}
}

type staticErrStreamer struct{ err error }

func (s *staticErrStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		yield(llm.Event{}, s.err)
	}
}

func TestRunRedactsFailureErrorSummary(t *testing.T) {
	dir := t.TempDir()
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}
	streamer := &staticErrStreamer{err: &llm.HTTPError{StatusCode: 400, Body: `{"error":{"type":"invalid_request","message":"bad token Bearer topsecret123456"},"prompt":"PRIVATE_CODE"}`}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups", Artifacts: artifacts})
	if err == nil {
		t.Fatal("expected review error")
	}
	if len(result.Failures) != 1 {
		t.Fatalf("expected 1 failure, got %d", len(result.Failures))
	}
	if strings.Contains(result.Failures[0].Error, "topsecret123456") || strings.Contains(result.Failures[0].Error, "PRIVATE_CODE") {
		t.Fatalf("failure error leaked sensitive text: %q", result.Failures[0].Error)
	}
	data, rerr := os.ReadFile(filepath.Join(result.LogDir, "failures.json"))
	if rerr != nil {
		t.Fatalf("expected failures.json summary: %v", rerr)
	}
	if strings.Contains(string(data), "topsecret123456") || strings.Contains(string(data), "PRIVATE_CODE") {
		t.Fatalf("failures.json leaked sensitive text: %s", data)
	}
}

func TestRunKeepsUnverifiedFindings(t *testing.T) {
	streamer := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", `{"findings":[{"kind":"investigate","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"Binary matches may be undercounted","scenario":"The Git output format for binary matches was not verified.","evidence":[]}]}`),
	}}
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Kind != finding.KindInvestigate || result.Findings[0].Severity != finding.SeverityError {
		t.Fatalf("expected an error-severity investigate finding, got %#v", result.Findings)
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
	planSize int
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
		if s.planSize > 0 {
			out = directionsJSON(s.planSize)
		}
	case strings.Contains(text, "review direction 1"):
		out = `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[]}]}`
	case strings.Contains(text, "review direction "):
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
	files := []*diff.File{
		{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}},
		{Path: "y.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package y", HeadLine: 1}}}}},
		{Path: "z.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package z", HeadLine: 1}}}}},
		{Path: "w.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package w", HeadLine: 1}}}}},
	}
	return &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: files}}
}

func TestSurveyDirectionsIndependentOfGroupLimit(t *testing.T) {
	const directions = 8
	streamer := &surveyRoleStreamer{planSize: directions}
	result, err := Run(t.Context(), Options{
		Input: surveyTestInput(t), Client: streamer, Model: "fake", MaxGroups: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	// One survey, one planner, then a reviewer for each planned direction.
	if len(streamer.requests) != directions+2 || len(result.IncompleteDirections) != 0 {
		t.Fatalf("requests=%d incomplete=%v", len(streamer.requests), result.IncompleteDirections)
	}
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

type cappedPeakStreamer struct {
	mu        sync.Mutex
	active    int
	peak      int
	target    int
	targetHit chan struct{}
	hitOnce   sync.Once
	releaseCh chan struct{}
}

func (s *cappedPeakStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.mu.Lock()
	s.active++
	if s.active > s.peak {
		s.peak = s.active
	}
	if s.target > 0 && s.active == s.target {
		s.hitOnce.Do(func() { close(s.targetHit) })
	}
	s.mu.Unlock()
	return func(yield func(llm.Event, error) bool) {
		defer func() {
			s.mu.Lock()
			s.active--
			s.mu.Unlock()
		}()
		if s.releaseCh != nil {
			select {
			case <-s.releaseCh:
			case <-ctx.Done():
				yield(llm.Event{}, ctx.Err())
				return
			}
		}
		for _, ev := range terminalEvents("", `{"findings":[]}`) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestDirectionReviewersRespectWorkerPool(t *testing.T) {
	directions := make([]Direction, 5)
	for i := range directions {
		directions[i] = Direction{Name: fmt.Sprintf("direction %d", i+1), Focus: "focus", Questions: []string{"question"}}
	}
	pool := NewWorkerPool(2)
	streamer := &cappedPeakStreamer{target: 2, targetHit: make(chan struct{}), releaseCh: make(chan struct{})}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, failures, _, err := runDirectionReviewersWithCheckpoint(ctx, Options{Client: streamer, Model: "fake", Pool: pool}, CommonPrompts{}, directions, agent.Result{}, nil, artifacts, nil, false, func(string, llm.Usage) {}, func(string) {})
		if err != nil {
			done <- err
			return
		}
		if len(failures) != 0 {
			done <- fmt.Errorf("failures: %v", failures)
			return
		}
		done <- nil
	}()
	select {
	case <-streamer.targetHit:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 2 active workers")
	}
	time.Sleep(30 * time.Millisecond)
	streamer.mu.Lock()
	peak := streamer.peak
	streamer.mu.Unlock()
	if peak != 2 {
		t.Fatalf("peak concurrency = %d, want 2", peak)
	}
	close(streamer.releaseCh)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if pool.InUse() != 0 {
		t.Fatalf("pool leaked slots: InUse=%d", pool.InUse())
	}
}

func TestSharedWorkerPoolMultiJobDirectionsA2B3Cap5(t *testing.T) {
	pool := NewWorkerPool(5)
	streamer := &cappedPeakStreamer{target: 5, targetHit: make(chan struct{}), releaseCh: make(chan struct{})}
	dirsA := []Direction{
		{Name: "a1", Focus: "f", Questions: []string{"q"}},
		{Name: "a2", Focus: "f", Questions: []string{"q"}},
	}
	dirsB := []Direction{
		{Name: "b1", Focus: "f", Questions: []string{"q"}},
		{Name: "b2", Focus: "f", Questions: []string{"q"}},
		{Name: "b3", Focus: "f", Questions: []string{"q"}},
		{Name: "b4", Focus: "f", Questions: []string{"q"}},
		{Name: "b5", Focus: "f", Questions: []string{"q"}},
	}
	artA, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artA.Close()
	artB, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artB.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	errCh := make(chan error, 2)
	go func() {
		_, _, _, err := runDirectionReviewersWithCheckpoint(ctx, Options{Client: streamer, Model: "fake", Pool: pool}, CommonPrompts{}, dirsA, agent.Result{}, nil, artA, nil, false, func(string, llm.Usage) {}, func(string) {})
		errCh <- err
	}()
	go func() {
		_, _, _, err := runDirectionReviewersWithCheckpoint(ctx, Options{Client: streamer, Model: "fake", Pool: pool}, CommonPrompts{}, dirsB, agent.Result{}, nil, artB, nil, false, func(string, llm.Usage) {}, func(string) {})
		errCh <- err
	}()
	select {
	case <-streamer.targetHit:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for combined 5 workers across Job A + Job B")
	}
	time.Sleep(30 * time.Millisecond)
	streamer.mu.Lock()
	peak := streamer.peak
	streamer.mu.Unlock()
	if peak != 5 {
		t.Fatalf("combined peak concurrency = %d, want 5", peak)
	}
	close(streamer.releaseCh)
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}
	if pool.InUse() != 0 {
		t.Fatalf("final pool state InUse=%d, want 0", pool.InUse())
	}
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
	var plannerFailed, directionReviewer bool
	for _, a := range result.Agents {
		if a.Kind == "planner" && a.Failed {
			plannerFailed = true
		}
		if a.Name == "reviewer-d1" {
			directionReviewer = true
		}
	}
	if !plannerFailed || !directionReviewer {
		t.Fatalf("plannerFailed=%v directionReviewer=%v agents=%v", plannerFailed, directionReviewer, result.Agents)
	}
	if len(streamer.requests) < 5 {
		t.Fatalf("expected 5 requests, got %d", len(streamer.requests))
	}
	if streamer.requests[1].ToolChoice != streamer.requests[0].ToolChoice {
		t.Fatalf("planner ToolChoice = %q, want survey's %q so the cached prefix is reused", streamer.requests[1].ToolChoice, streamer.requests[0].ToolChoice)
	}
	fallbackMsgs := streamer.requests[len(streamer.requests)-1].Messages
	if len(fallbackMsgs) < 3 {
		t.Fatalf("expected fallback reviewer to inherit survey messages, got %d messages", len(fallbackMsgs))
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

func TestReviewTimeoutFinishesWithinActiveBudget(t *testing.T) {
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Plan: "groups", Timeout: time.Minute, Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(streamer.requests) == 0 {
		t.Fatal("no model request")
	}
}

func timeoutTestInput(t *testing.T) *source.ReviewInput {
	t.Helper()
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
	return &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{makeFile("a/a.go"), makeFile("z/z.go")}}}
}

type selectiveBlockStreamer struct{}

func (s *selectiveBlockStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	group2 := false
	if len(req.Messages) > 0 && len(req.Messages[0].Parts) > 0 {
		group2 = strings.Contains(req.Messages[0].Parts[len(req.Messages[0].Parts)-1].Text, "review group 2 of ")
	}
	return func(yield func(llm.Event, error) bool) {
		if group2 {
			<-ctx.Done()
			yield(llm.Event{}, ctx.Err())
			return
		}
		for _, ev := range terminalEvents("submit_findings", `{"findings":[{"kind":"bug","severity":"warning","path":"a/a.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[]}]}`) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

type blockAllStreamer struct{}

func (s *blockAllStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		<-ctx.Done()
		yield(llm.Event{}, ctx.Err())
	}
}

func TestReviewTimeoutWaitingForSlotDoesNotCount(t *testing.T) {
	pool := NewWorkerPool(1)
	other := &poolLane{}
	if _, err := pool.acquire(context.Background(), slotRequest{lane: other, home: "fake"}); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(400 * time.Millisecond)
		pool.release(other, "fake")
	}()
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	result, err := Run(context.Background(), Options{Input: timeoutTestInput(t), Client: streamer, Model: "fake", Plan: "groups", Timeout: 150 * time.Millisecond, Pool: pool, Artifacts: artifacts})
	if err != nil {
		t.Fatalf("queueing time counted toward timeout: %v", err)
	}
	if result.TimedOut {
		t.Fatal("review marked timed out")
	}
}

func TestReviewTimeoutKeepsPartialResults(t *testing.T) {
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: timeoutTestInput(t), Client: &selectiveBlockStreamer{}, Model: "fake", Plan: "groups", Timeout: 300 * time.Millisecond, Artifacts: artifacts})
	if err != nil {
		t.Fatalf("partial timeout review returned error: %v", err)
	}
	if !result.TimedOut {
		t.Fatal("result not marked TimedOut")
	}
	if len(result.Findings) != 1 || result.Findings[0].Path != "a/a.go" {
		t.Fatalf("findings from finished group missing: %#v", result.Findings)
	}
	var excluded bool
	for _, x := range result.Excluded {
		if x.Path == "z/z.go" && x.Reason == diff.ExclusionTimedOut {
			excluded = true
		}
	}
	if !excluded {
		t.Fatalf("unfinished group files not excluded as timed out: %#v", result.Excluded)
	}
}

func TestReviewTimeoutAllGroupsBlocked(t *testing.T) {
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), Options{Input: timeoutTestInput(t), Client: &blockAllStreamer{}, Model: "fake", Plan: "groups", Timeout: 200 * time.Millisecond, Artifacts: artifacts})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, ErrReviewTimeout) {
		t.Fatalf("error %v does not wrap ErrReviewTimeout", err)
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

type surveyThenHTTP503DirectionStreamer struct{}

func (s *surveyThenHTTP503DirectionStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	return func(yield func(llm.Event, error) bool) {
		switch {
		case strings.Contains(text, "plan the review"):
			out := `{"directions":[{"name":"single risk","focus":"check the single risk","questions":["can it break?"]}]}`
			for _, ev := range terminalEvents("", out) {
				if !yield(ev, nil) {
					return
				}
			}
		case strings.Contains(text, "review direction"):
			yield(llm.Event{}, &llm.HTTPError{StatusCode: 503})
		default:
			for _, ev := range terminalEvents("", "survey facts and open questions") {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}

func TestSurveyEveryReviewerFailedWrapsModelError(t *testing.T) {
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), Options{Input: surveyTestInput(t), Client: &surveyThenHTTP503DirectionStreamer{}, Model: "fake", Plan: "survey", Artifacts: artifacts})
	if err == nil || !strings.HasPrefix(err.Error(), "every reviewer failed") {
		t.Fatalf("err %v", err)
	}
	var httpErr *llm.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 503 {
		t.Fatalf("wrapped err %v", err)
	}
}

type routeStreamer struct {
	handler func(req llm.Request) []llm.Event
}

func (s *routeStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	events := s.handler(req)
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestRecheckRunsWhenDiffHasNoGroups(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	priorFinding := findingForTest("f1")
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{}, Prior: []source.PriorFinding{{Finding: priorFinding}}}
	streamer := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		text := req.Messages[len(req.Messages)-1].Parts[len(req.Messages[len(req.Messages)-1].Parts)-1].Text
		if !strings.Contains(text, "rechecker") {
			t.Errorf("unexpected agent prompt %.100s", text)
		}
		return terminalEvents("submit_rechecks", `{"rechecks":[{"id":"f1","status":"resolved","note":"fixed"}]}`)
	}}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rechecks) != 1 || result.Rechecks[0].Status != "resolved" || result.Rechecks[0].Title != priorFinding.Title || result.Rechecks[0].Severity != priorFinding.Severity {
		t.Fatalf("rechecks %#v", result.Rechecks)
	}
	if len(result.Failures) != 0 {
		t.Fatalf("failures %#v", result.Failures)
	}
}

func TestRecheckRebuttedRequiresReplyAndVerifiedEvidence(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	if err := os.WriteFile(filepath.Join(dir, "caller.go"), []byte(strings.Repeat("\n", 11)+"if ok {\n\tcall()\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reply := []source.ThreadReply{{Author: "alice", Body: "The caller guards this with ok."}}
	input := &source.ReviewInput{
		Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{},
		Prior: []source.PriorFinding{
			{Finding: findingForTest("verified"), Replies: reply},
			{Finding: findingForTest("unsupported"), Replies: reply},
			{Finding: findingForTest("no-reply")},
			{Finding: findingForTest("no-note"), Replies: reply},
			{Finding: findingForTest("blank-reply"), Replies: []source.ThreadReply{{Author: "alice", Body: " "}}},
			{Finding: findingForTest("no-evidence"), Replies: reply},
			{Finding: findingForTest("unread-line"), Replies: reply},
			{Finding: findingForTest("failed-read"), Replies: reply},
			{Finding: findingForTest("longer-line"), Replies: reply},
		},
	}
	final := terminalEvents("submit_rechecks", `{"rechecks":[
			{"id":"verified","status":"rebutted","note":"The caller already checks the precondition.","evidence":{"path":"./caller.go","line":12.0}},
			{"id":"unsupported","status":"open","note":"A second caller skips the guard at entry.go:42."},
			{"id":"no-reply","status":"rebutted","note":"Guarded.","evidence":{"path":"caller.go","line":12}},
			{"id":"blank-reply","status":"rebutted","note":"Guarded.","evidence":{"path":"caller.go","line":12}},
			{"id":"unread-line","status":"rebutted","note":"Guarded.","evidence":{"path":"caller.go","line":13}},
			{"id":"failed-read","status":"rebutted","note":"Guarded.","evidence":{"path":"missing.go","line":12}},
			{"id":"longer-line","status":"rebutted","note":"Unlike caller.go:120, this branch is guarded.","evidence":{"path":"caller.go","line":12}}
		]}`)
	read := func(id, args string) []llm.Event {
		return []llm.Event{
			{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: id, Name: "read_file"}},
			{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: args}},
			{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
			{Kind: llm.EventDone, StopReason: "tool_use"},
		}
	}
	streamer := &sequenceStreamer{responses: [][]llm.Event{
		read("ok", `{"path":"./caller.go","start_line":12,"end_line":12}`),
		read("fail", `{"path":"missing.go","start_line":12,"end_line":12}`),
		terminalEvents("submit_rechecks", `{"rechecks":[{"id":"no-note","status":"rebutted","note":" ","evidence":{"path":"caller.go","line":12}}]}`),
		terminalEvents("submit_rechecks", `{"rechecks":[{"id":"no-evidence","status":"rebutted","note":"Acknowledged as intentional."}]}`),
		final,
	}}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		finding.RecheckRebutted, finding.RecheckOpen, finding.RecheckUnclear, finding.RecheckUnclear,
		finding.RecheckUnclear, finding.RecheckUnclear, finding.RecheckUnclear, finding.RecheckUnclear,
		finding.RecheckRebutted,
	}
	if len(result.Rechecks) != len(want) || len(result.Failures) != 0 {
		t.Fatalf("rechecks %#v, failures %#v", result.Rechecks, result.Failures)
	}
	if len(result.Agents) != 1 || result.Agents[0].Stats.FormatRetries != 2 {
		t.Fatalf("expected retries for missing note and missing evidence: %#v", result.Agents)
	}
	for i, status := range want {
		got := result.Rechecks[i]
		if got.ID != input.Prior[i].Finding.ID || got.Status != status || got.Severity != finding.SeverityError {
			t.Errorf("recheck %d: got %#v, want status %q", i, got, status)
		}
	}
	if note := result.Rechecks[0].Note; !strings.Contains(note, "caller.go:12") {
		t.Fatalf("missing evidence in note %q", note)
	}
	if note := result.Rechecks[8].Note; !strings.HasSuffix(note, " (caller.go:12)") {
		t.Fatalf("longer line number suppressed the verified citation in %q", note)
	}
	withoutRead, err := Run(context.Background(), Options{Input: input, Client: &sequenceStreamer{responses: [][]llm.Event{final}}, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if len(withoutRead.Rechecks) != len(want) || withoutRead.Rechecks[0].Status != finding.RecheckUnclear {
		t.Fatalf("rebutted without reading evidence: %#v", withoutRead.Rechecks)
	}
}

func TestRecheckPreservesValidItemsAfterRebuttalRetries(t *testing.T) {
	final := terminalEvents("submit_rechecks", `{"rechecks":[
		{"id":"bad","status":"rebutted","note":"Missing evidence."},
		{"id":"fixed","status":"resolved","note":"Guard added."}
	]}`)
	input := &source.ReviewInput{Prior: []source.PriorFinding{
		{Finding: findingForTest("bad"), Replies: []source.ThreadReply{{Body: "Already guarded."}}},
		{Finding: findingForTest("fixed")},
	}}
	client := &sequenceStreamer{responses: [][]llm.Event{final, final, final}}
	result := runRecheckWithCheckpoint(context.Background(), Options{Input: input, Client: client, Model: "fake"}, CommonPrompts{}, nil, &Artifacts{}, nil, func(string, llm.Usage) {}, nil)
	if result.failure != nil || result.report.Stats.FormatRetries != 2 || len(result.rechecks) != 2 {
		t.Fatalf("expected a successful batch after two retries: %#v", result)
	}
	if bad, fixed := result.rechecks[0], result.rechecks[1]; bad.Status != finding.RecheckUnclear || !strings.Contains(bad.Note, "supporting the rebuttal") || strings.Contains(bad.Note, "Missing evidence.") || fixed.Status != finding.RecheckResolved || fixed.Note != "Guard added." {
		t.Fatalf("expected only the malformed rebuttal to be downgraded: %#v", result.rechecks)
	}
}

func TestContainsRebuttalCitationRequiresPathBoundary(t *testing.T) {
	for _, tc := range []struct {
		note string
		want bool
	}{
		{note: "Guarded at data.go:12."},
		{note: "Guarded at src/a.go:12."},
		{note: "Guarded at src\\a.go:12."},
		{note: "Guarded at 護a.go:12."},
		{note: "a.go:12 is guarded.", want: true},
		{note: "See data.go:12 vs. `a.go:12`.", want: true},
	} {
		if got := containsRebuttalCitation(tc.note, "a.go:12"); got != tc.want {
			t.Errorf("note %q: found citation = %t, want %t", tc.note, got, tc.want)
		}
	}
}

func TestValidateRebuttalsBoundsEvidenceLine(t *testing.T) {
	for _, tc := range []struct {
		line string
		ok   bool
	}{
		{line: "1000000000", ok: true},
		{line: "1000000001"},
		{line: "9223372036854775808.0"},
	} {
		err := validateRebuttals(json.RawMessage(fmt.Sprintf(`{"rechecks":[{"id":"f1","status":"rebutted","note":"Guarded.","evidence":{"path":"caller.go","line":%s}}]}`, tc.line)))
		if (err == nil) != tc.ok {
			t.Errorf("line %s: error %v, want valid = %t", tc.line, err, tc.ok)
		}
	}
}

func TestRecheckAcceptsReadDeduplicatedAgainstSurvey(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "caller.go"), []byte("if ok { // "+strings.Repeat("guard", 100)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	toolset := tools.All(tools.Env{RepoDir: dir, Worktree: true})
	args := json.RawMessage(fmt.Sprintf(`{"path":%q,"start_line":1,"end_line":1}`, filepath.Join(dir, "caller.go")))
	surveyOutput, err := toolset[0].Call(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	history := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "survey", Name: "read_file", Args: args}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "survey", Content: surveyOutput}}}},
	}
	client := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		part := req.Messages[len(req.Messages)-1].Parts[0]
		if part.Kind != llm.PartToolResult {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "recheck", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: string(args)}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		}
		if !strings.HasPrefix(part.ToolResult.Content, "[Unchanged in context:") {
			t.Errorf("expected deduplicated read, got %q", part.ToolResult.Content)
		}
		return terminalEvents("submit_rechecks", `{"rechecks":[{"id":"f1","status":"rebutted","note":"The caller is guarded at caller.go:1.","evidence":{"path":"caller.go","line":1}}]}`)
	}}
	input := &source.ReviewInput{Prior: []source.PriorFinding{{
		Finding: findingForTest("f1"), Replies: []source.ThreadReply{{Body: "The caller already checks ok."}},
	}}}
	result := runRecheckWithCheckpoint(ctx, Options{Input: input, Client: client, Model: "fake"}, CommonPrompts{}, toolset, &Artifacts{}, nil, func(string, llm.Usage) {}, func(Endpoint) []llm.Message { return history })
	if len(result.rechecks) != 1 || result.rechecks[0].Status != finding.RecheckRebutted {
		t.Fatalf("deduplicated read rejected: %#v; failure: %#v", result.rechecks, result.failure)
	}
	if note := result.rechecks[0].Note; strings.Count(note, "caller.go:1") != 1 {
		t.Fatalf("duplicated citation in note %q", note)
	}
}

func findingForTest(id string) finding.Finding {
	return finding.Finding{ID: id, Kind: finding.KindBug, Severity: finding.SeverityError, Path: "x.go", StartLine: 1, EndLine: 1, Title: "title", Scenario: "scenario"}
}

type errorStreamer struct{ err error }

func (s *errorStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) { yield(llm.Event{}, s.err) }
}

func TestRecheckFailureMarksAllUnclear(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	_ = cmd.Run()
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{}, Prior: []source.PriorFinding{{Finding: findingForTest("f1")}}}
	streamer := &errorStreamer{err: errors.New("boom")}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rechecks) != 1 || result.Rechecks[0].Status != "unclear" || result.Rechecks[0].Severity != finding.SeverityError {
		t.Fatalf("rechecks %#v", result.Rechecks)
	}
	if len(result.Failures) == 0 || result.Failures[len(result.Failures)-1].Agent != "recheck" {
		t.Fatalf("failures %#v", result.Failures)
	}
}

func TestKnownFindingsFilterAfterReview(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "x", HeadLine: 1}}}}}
	known := findingForTest(finding.Fingerprint(finding.KindBug, "x.go", "title"))
	known.StartLine = 1
	known.EndLine = 1
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}, Known: []finding.Finding{known}}
	args := `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"note"}]}]}`
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("submit_findings", args)}}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 0 {
		t.Fatalf("known finding not filtered: %#v", result.Findings)
	}
}

func TestDuplicateFindingIDsGetSuffixes(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 20}
	hunk := &diff.Hunk{HeadStart: 1, HeadCount: 20}
	for i := 1; i <= 20; i++ {
		hunk.Lines = append(hunk.Lines, diff.Line{Kind: diff.LineAdded, Text: "x", HeadLine: i})
	}
	file.Hunks = []*diff.Hunk{hunk}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}
	args := `{"findings":[
		{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":2,"title":"same title","scenario":"one","evidence":[{"path":"x.go","start_line":1,"end_line":2,"note":"one"}]},
		{"kind":"bug","severity":"warning","path":"x.go","start_line":10,"end_line":11,"title":"same title","scenario":"two","evidence":[{"path":"x.go","start_line":10,"end_line":11,"note":"two"}]}
	]}`
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("submit_findings", args)}}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 2 {
		t.Fatalf("findings %#v", result.Findings)
	}
	if result.Findings[0].ID == result.Findings[1].ID || !strings.HasSuffix(result.Findings[1].ID, "-2") {
		t.Fatalf("duplicate IDs not suffixed: %#v", result.Findings)
	}
}

type blockingRecheckStreamer struct{}

func (s *blockingRecheckStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	isRecheck := false
	if len(req.Messages) > 0 && len(req.Messages[len(req.Messages)-1].Parts) > 0 {
		isRecheck = strings.Contains(req.Messages[len(req.Messages)-1].Parts[len(req.Messages[len(req.Messages)-1].Parts)-1].Text, "rechecker")
	}
	return func(yield func(llm.Event, error) bool) {
		if isRecheck {
			<-ctx.Done()
			yield(llm.Event{}, ctx.Err())
			return
		}
		yield(llm.Event{}, errors.New("reviewer failed"))
	}
}

func TestReviewerFailureCancelsRecheck(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	_ = cmd.Run()
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}, Prior: []source.PriorFinding{{Finding: findingForTest("f1")}}}
	started := time.Now()
	_, err := Run(context.Background(), Options{Input: input, Client: &blockingRecheckStreamer{}, Model: "fake", Plan: "groups"})
	if err == nil || !strings.Contains(err.Error(), "every reviewer failed") {
		t.Fatalf("err %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("recheck was not canceled promptly: %s", elapsed)
	}
}

func TestAnchorExcludedFilesAreReportedInIncrementalReview(t *testing.T) {
	anchorFile := &diff.File{Path: "package-lock.json", ExcludedReason: "lockfile"}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: t.TempDir(), MainDir: t.TempDir(), Base: "base", Diff: &diff.Set{}, Anchor: &diff.Set{Files: []*diff.File{anchorFile}}}
	result, err := Run(context.Background(), Options{Input: input, Client: &sequenceStreamer{responses: [][]llm.Event{terminalEvents("submit_findings", `{"findings":[]}`)}}, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Excluded) != 1 || result.Excluded[0].Path != "package-lock.json" {
		t.Fatalf("excluded %#v", result.Excluded)
	}
}

func TestUniquifyFindingIDsAssignsSuffixesInLineOrder(t *testing.T) {
	findings := []finding.Finding{
		{ID: "abc123def456", Kind: finding.KindBug, Severity: finding.SeverityCritical, Path: "x.go", StartLine: 80, EndLine: 82, Title: "same"},
		{ID: "abc123def456", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "x.go", StartLine: 10, EndLine: 11, Title: "same"},
		{ID: "abc123def456", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "x.go", StartLine: 40, EndLine: 41, Title: "same"},
	}
	uniquifyFindingIDs(findings)
	byLine := map[int]string{}
	for _, f := range findings {
		byLine[f.StartLine] = f.ID
	}
	if byLine[10] != "abc123def456" {
		t.Fatalf("earliest line did not keep the bare fingerprint: %q", byLine[10])
	}
	if byLine[40] != "abc123def456-2" {
		t.Fatalf("middle line suffix: %q", byLine[40])
	}
	if byLine[80] != "abc123def456-3" {
		t.Fatalf("latest line suffix: %q", byLine[80])
	}
}

func TestUniquifyFindingIDsLeavesUniqueIDsAlone(t *testing.T) {
	findings := []finding.Finding{
		{ID: "abc123def456", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "x.go", StartLine: 10, EndLine: 11},
		{ID: "fedcba654321", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "x.go", StartLine: 20, EndLine: 21},
	}
	uniquifyFindingIDs(findings)
	if findings[0].ID != "abc123def456" || findings[1].ID != "fedcba654321" {
		t.Fatalf("unique IDs were suffixed: %#v", findings)
	}
}

func directionsJSON(count int) string {
	parts := make([]string, 0, count)
	for i := 0; i < count; i++ {
		parts = append(parts, fmt.Sprintf(`{"name":"d%d","focus":"focus","questions":["q"]}`, i+1))
	}
	return `{"directions":[` + strings.Join(parts, ",") + `]}`
}

func TestDirectionsAcceptOneDirection(t *testing.T) {
	raw := directionsJSON(1)
	directions, err := decodeDirections(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("one direction rejected: %v", err)
	}
	if len(directions) != 1 || directions[0].Name != "d1" {
		t.Fatalf("directions %#v", directions)
	}
	if _, err := directionsFinish(nil)(raw); err != nil {
		t.Fatalf("finish rejected one direction: %v", err)
	}
}

func TestDirectionsRejectEmptyPlan(t *testing.T) {
	raw := `{"directions":[]}`
	_, err := decodeDirections(json.RawMessage(raw))
	if err == nil {
		t.Fatal("empty plan accepted")
	}
	if !strings.Contains(err.Error(), "between 1 and 12") {
		t.Fatalf("unclear error: %v", err)
	}
	if _, err := directionsFinish(nil)(raw); err == nil {
		t.Fatal("finish accepted empty plan")
	}
}

func TestDirectionsRejectTooManyDirections(t *testing.T) {
	raw := directionsJSON(13)
	_, err := decodeDirections(json.RawMessage(raw))
	if err == nil {
		t.Fatal("13 directions accepted")
	}
	if !strings.Contains(err.Error(), "between 1 and 12") {
		t.Fatalf("unclear error: %v", err)
	}
	if _, err := directionsFinish(nil)(raw); err == nil {
		t.Fatal("finish accepted 13 directions")
	}
}

type singleDirectionStreamer struct {
	mu       sync.Mutex
	requests int
}

func (s *singleDirectionStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.mu.Lock()
	s.requests++
	s.mu.Unlock()
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	out := `{"findings":[]}`
	switch {
	case strings.Contains(text, "plan the review"):
		out = `{"directions":[{"name":"single risk","focus":"check the single risk","questions":["can it break?"]}]}`
	case strings.Contains(text, "survey the change"):
		out = "survey facts and open questions"
	}
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range terminalEvents("", out) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestSingleDirectionPlanRunsOneReviewer(t *testing.T) {
	streamer := &singleDirectionStreamer{}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Artifacts: artifacts})
	if err != nil {
		t.Fatalf("%v failures=%v agents=%v", err, result.Failures, result.Agents)
	}
	if len(result.Failures) != 0 {
		t.Fatalf("failures %#v", result.Failures)
	}
	var planner, reviewer bool
	for _, agentReport := range result.Agents {
		if agentReport.Kind == "planner" {
			planner = true
			if agentReport.Failed {
				t.Fatalf("planner failed: %#v", agentReport)
			}
		}
		if agentReport.Name == "reviewer-d1" {
			reviewer = true
		}
	}
	if !planner || !reviewer {
		t.Fatalf("agents %#v", result.Agents)
	}
	if streamer.requests != 3 {
		t.Fatalf("requests %d", streamer.requests)
	}
}

func TestSmallChangeHitsFastPath(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 2, Deleted: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}

	streamer := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", `{"findings":[]}`),
	}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "survey", Artifacts: artifacts})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(streamer.requests) != 1 {
		t.Fatalf("expected 1 LLM request on fast-path, got %d", len(streamer.requests))
	}
	if len(result.Agents) != 1 || result.Agents[0].Name != "reviewer-g1" {
		t.Fatalf("expected single reviewer-g1 on fast-path, got %+v", result.Agents)
	}
}

func TestShouldUseFastPathTightening(t *testing.T) {
	makeFile := func(path string, added, deleted int) *diff.File {
		return &diff.File{Path: path, Status: diff.StatusModified, Added: added, Deleted: deleted}
	}
	tests := []struct {
		name      string
		opts      Options
		diffBytes int
		want      bool
	}{
		{
			name:      "tiny benign code diff",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("pkg/format/text.go", 10, 5)}}}},
			diffBytes: 800,
			want:      true,
		},
		{
			name:      "code diff over 30 lines bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("pkg/format/text.go", 20, 11)}}}},
			diffBytes: 1200,
			want:      false,
		},
		{
			name: "code diff over 2 files bypasses fast path",
			opts: Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{
				makeFile("a.go", 1, 0), makeFile("b.go", 1, 0), makeFile("c.go", 1, 0),
			}}}},
			diffBytes: 300,
			want:      false,
		},
		{
			name:      "diff bytes over 4000 bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("a.go", 10, 0)}}}},
			diffBytes: 4001,
			want:      false,
		},
		{
			name:      "incremental since push bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Since: "abc1234", Diff: &diff.Set{Files: []*diff.File{makeFile("x.go", 2, 1)}}}},
			diffBytes: 100,
			want:      false,
		},
		{
			name: "prior open findings bypass fast path",
			opts: Options{Plan: "survey", Input: &source.ReviewInput{
				Diff:  &diff.Set{Files: []*diff.File{makeFile("x.go", 2, 1)}},
				Prior: []source.PriorFinding{{Finding: finding.Finding{ID: "p1"}}},
			}},
			diffBytes: 100,
			want:      false,
		},
		{
			name:      "approvals path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("app/approvals.js", 5, 2)}}}},
			diffBytes: 200,
			want:      false,
		},
		{
			name:      "privacy path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("src/privacy.js", 3, 1)}}}},
			diffBytes: 200,
			want:      false,
		},
		{
			name:      "camelCase auth path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("web/authMiddleware.ts", 4, 2)}}}},
			diffBytes: 200,
			want:      false,
		},
		{
			name:      "policy state machine path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("internal/policy/decide.go", 1, 1)}}}},
			diffBytes: 100,
			want:      false,
		},
		{
			name:      "engine path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("internal/engine/attempt.go", 2, 1)}}}},
			diffBytes: 100,
			want:      false,
		},
		{
			name:      "github workflow path bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile(".github/workflows/ci.yml", 3, 1)}}}},
			diffBytes: 150,
			want:      false,
		},
		{
			name:      "non-risk words author and statement still allow fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("pkg/author.go", 4, 1), makeFile("pkg/statement.go", 3, 1)}}}},
			diffBytes: 300,
			want:      true,
		},
		{
			name: "pure docs up to 3 files and 80 lines allow fast path",
			opts: Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{
				makeFile("README.md", 25, 5), makeFile("docs/guide.md", 20, 5), makeFile("config.json", 10, 5),
			}}}},
			diffBytes: 2500,
			want:      true,
		},
		{
			name:      "pure docs over 80 lines bypass fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("README.md", 60, 21)}}}},
			diffBytes: 2500,
			want:      false,
		},
		{
			name:      "high-risk yaml bypasses fast path",
			opts:      Options{Plan: "survey", Input: &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{makeFile("deploy/security_policy.yaml", 5, 2)}}}},
			diffBytes: 200,
			want:      false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			common := CommonPrompts{FullDiff: true, DiffBytes: tc.diffBytes}
			if got := shouldUseFastPath(tc.opts, common); got != tc.want {
				t.Fatalf("shouldUseFastPath() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSensitiveOnlyDiffProducesNeedsDecisionAssessment(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name     string
		language string
		reason   diff.ExclusionReason
		wantNil  bool
	}{
		{name: "sensitive zh", language: "zh", reason: "sensitive path"},
		{name: "sensitive en", language: "en", reason: "sensitive path"},
		{name: "sensitive ja", language: "ja", reason: "sensitive path"},
		{name: "lockfile only stays nil", language: "en", reason: "lockfile", wantNil: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &source.ReviewInput{
				Mode:    source.ModePR,
				RepoDir: dir,
				MainDir: dir,
				Base:    "base",
				Head:    "head",
				Diff: &diff.Set{Files: []*diff.File{
					{Path: ".env", Status: diff.StatusModified, ExcludedReason: tc.reason},
				}},
			}
			res, err := Run(context.Background(), Options{Input: input, Language: tc.language})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			if tc.wantNil {
				if res.Assessment != nil {
					t.Fatalf("expected nil Assessment, got %+v", res.Assessment)
				}
				return
			}
			if res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentNeedsDecision || res.Assessment.Summary == "" {
				t.Fatalf("expected needs-decision Assessment with summary, got %+v", res.Assessment)
			}
		})
	}
}

func TestPlannerRetriesFormatBeforeFallback(t *testing.T) {
	responses := [][]llm.Event{
		terminalEvents("", "survey facts"),
		terminalEvents("", `{"directions":[]}`),
		terminalEvents("", `{"directions":[{"name":"retry ok","focus":"check retry","questions":["works?"]}]}`),
		terminalEvents("", `{"findings":[]}`),
	}
	streamer := &sequenceStreamer{responses: responses}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Artifacts: artifacts})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(result.Failures) != 0 {
		t.Fatalf("expected planner format retry to succeed without failure, got %+v", result.Failures)
	}
	if len(streamer.requests) != 4 {
		t.Fatalf("expected 4 requests (survey + 2 planner turns + 1 reviewer), got %d", len(streamer.requests))
	}
	if streamer.requests[1].ToolChoice != "" || streamer.requests[2].ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("planner ToolChoice = %q, retry = %q; want auto then none", streamer.requests[1].ToolChoice, streamer.requests[2].ToolChoice)
	}
}

func TestPlannerFallbackDirectionFailureFallsBackToGroups(t *testing.T) {
	responses := [][]llm.Event{
		terminalEvents("", "survey facts"),
		terminalEvents("", "bad"),
		terminalEvents("", "bad"),
		terminalEvents("", "bad"),
		terminalEvents("", "bad findings"),
		terminalEvents("", "bad findings"),
		terminalEvents("", "bad findings"),
		terminalEvents("", `{"findings":[]}`),
	}
	streamer := &sequenceStreamer{responses: responses}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: streamer, Model: "fake", Artifacts: artifacts})
	if err != nil {
		t.Fatalf("expected group fallback to succeed, got %v", err)
	}
	var sawD1Failed, sawG1 bool
	for _, a := range result.Agents {
		if a.Name == "reviewer-d1" && a.Failed {
			sawD1Failed = true
		}
		if a.Name == "reviewer-g1" && !a.Failed {
			sawG1 = true
		}
	}
	if !sawD1Failed || !sawG1 {
		t.Fatalf("expected reviewer-d1 failed then reviewer-g1 succeeded, agents=%+v", result.Agents)
	}
}

func TestRecheckBudgetBeforeRefresh(t *testing.T) {
	input := timeoutTestInput(t)
	input.Prior = []source.PriorFinding{{Finding: finding.Finding{ID: "f2"}}}
	res, err := Run(t.Context(), Options{Input: input, Client: &selectiveBlockStreamer{}, Model: "fake", Plan: "groups", Timeout: 500 * time.Millisecond, Artifacts: &Artifacts{Dir: t.TempDir()}, RefreshPrior: func(context.Context) ([]source.PriorFinding, error) {
		t.Error("unexpected refresh after budget expired")
		return input.Prior, nil
	}})
	if err != nil || !res.TimedOut || len(res.Findings) != 1 || len(res.Rechecks) != 0 {
		t.Fatalf("partial result: timedOut=%v findings=%d rechecks=%v err=%v", res.TimedOut, len(res.Findings), res.Rechecks, err)
	}
}
