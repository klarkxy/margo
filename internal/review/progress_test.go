package review

import (
	"context"
	"reflect"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

func TestRunReportsSurveyPipelineProgressStages(t *testing.T) {
	files := []*diff.File{
		{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}},
		{Path: "y.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package y", HeadLine: 1}}}}},
		{Path: "z.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package z", HeadLine: 1}}}}},
		{Path: "w.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package w", HeadLine: 1}}}}},
	}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: ".", Base: "base", Diff: &diff.Set{Files: files}}
	streamer := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", "repo survey"),
		terminalEvents("submit_directions", `{"directions":[{"name":"correctness","focus":"focus","questions":["question"]},{"name":"security","focus":"focus","questions":["question"]}]}`),
		terminalEvents("submit_findings", `{"findings":[]}`),
		terminalEvents("submit_findings", `{"findings":[]}`),
	}}
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	var stages []string
	result, err := Run(context.Background(), Options{
		Input: input, Client: streamer, Model: "fake", Plan: "survey", Artifacts: artifacts,
		Progress: func(stage string) { stages = append(stages, stage) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Failures) != 0 {
		t.Fatalf("failures %#v", result.Failures)
	}
	want := []string{"survey", "plan", "directions 0/2", "directions 1/2", "directions 2/2"}
	if !reflect.DeepEqual(stages, want) {
		t.Fatalf("stages %#v, want %#v", stages, want)
	}
}
