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

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

type sequenceStreamer struct {
	mu        sync.Mutex
	responses [][]llm.Event
	requests  []llm.Request
}

func (f *sequenceStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	f.mu.Lock()
	idx := len(f.requests)
	f.requests = append(f.requests, req)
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
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "call", Name: name}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: args}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 2}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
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
	verdictArgs := `{"verdicts":[{"id":"c1","verdict":"confirmed","reason":"ok"}]}`
	streamer := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("submit_findings", findingArgs),
		terminalEvents("submit_verdicts", verdictArgs),
	}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", VerifyMode: "independent", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].ID != "c1" {
		t.Fatalf("bad candidates: %#v", result.Candidates)
	}
	if len(result.Findings) != 1 || !result.Findings[0].Inline {
		t.Fatalf("bad findings: %#v", result.Findings)
	}
	if result.Usage.UncachedInput != 20 {
		t.Fatalf("usage not accumulated: %#v", result.Usage)
	}
	for _, name := range []string{"candidates.json", "verdicts.json", "findings.json", "usage.json", "reviewer-g1.jsonl", "verifier-g1.jsonl"} {
		if _, err := os.Stat(filepath.Join(result.LogDir, name)); err != nil {
			t.Fatalf("artifact %s missing: %v", name, err)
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
}

func TestForeignVerdictIgnoredAndCandidateUnverified(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}
	findingArgs := `{"findings":[{"kind":"bug","severity":"low","path":"x.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[]}]}`
	verdictArgs := `{"verdicts":[{"id":"c999","verdict":"confirmed","reason":"wrong group"}]}`
	streamer := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("submit_findings", findingArgs), terminalEvents("submit_verdicts", verdictArgs)}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", VerifyMode: "independent", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 0 || len(result.Unverified) != 1 {
		t.Fatalf("findings=%v unverified=%v", result.Findings, result.Unverified)
	}
	var unverified bool
	for _, v := range result.Verdicts {
		if v.ID == "c1" && v.Verdict == "unverified" {
			unverified = true
		}
		if v.ID == "c999" {
			t.Fatalf("foreign verdict accepted: %#v", v)
		}
	}
	if !unverified {
		t.Fatalf("missing unverified verdict: %#v", result.Verdicts)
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
	result, err := Run(context.Background(), Options{Input: input, Client: &selectiveFailStreamer{}, Model: "fake", VerifyMode: "independent", Artifacts: artifacts})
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

type verifierFailStreamer struct{ calls int }

func (s *verifierFailStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.calls++
	first := s.calls == 1
	return func(yield func(llm.Event, error) bool) {
		if !first {
			yield(llm.Event{}, errors.New("verify api down"))
			return
		}
		args := `{"findings":[{"kind":"bug","severity":"low","path":"x.go","start_line":1,"end_line":1,"title":"title","scenario":"scenario","evidence":[]}]}`
		for _, ev := range terminalEvents("submit_findings", args) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestVerifierFailureMakesCandidatesUnverified(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), Options{Input: input, Client: &verifierFailStreamer{}, Model: "fake", VerifyMode: "independent", Artifacts: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Failures) != 1 || len(result.Unverified) != 1 || len(result.Findings) != 0 {
		t.Fatalf("failures=%v unverified=%v findings=%v", result.Failures, result.Unverified, result.Findings)
	}
	if result.Verdicts[0].Verdict != "unverified" {
		t.Fatalf("verdicts %#v", result.Verdicts)
	}
}
