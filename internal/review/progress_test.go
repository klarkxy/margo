package review

import (
	"context"
	"github.com/klarkxy/margo/internal/store"
	"iter"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

func TestRunReportsSurveyPipelineProgressStages(t *testing.T) {
	store.IsolateUserDirsForTest(t)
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

type progressStreamFunc func(context.Context, llm.Request) iter.Seq2[llm.Event, error]

func (f progressStreamFunc) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return f(ctx, req)
}

func TestDirectionProgressExcludesFailedWorkers(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	directions := []Direction{{Name: "first"}, {Name: "second"}}
	client := &scriptedStreamer{fn: func(context.Context, llm.Request) ([]llm.Event, error) {
		return nil, context.Canceled
	}}
	var stages []string
	_, failures, _, err := runDirectionReviewersWithCheckpoint(t.Context(),
		Options{Client: client, Model: "fake"}, CommonPrompts{}, directions,
		nil, nil, artifacts, nil, false, nil, func(string, llm.Usage) {},
		func(stage string) { stages = append(stages, stage) }, nil)
	if err == nil || len(failures) != 2 || !reflect.DeepEqual(stages, []string{"directions 0/2"}) {
		t.Fatalf("failed directions advanced progress: %v, failures=%d err=%v", stages, len(failures), err)
	}
}

func TestRunReportsRecheckOnlyAfterPrimaryReview(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	input := surveyTestInput(t)
	input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
	recheckStarted := make(chan struct{})
	finishRecheck := make(chan struct{})
	streamer := progressStreamFunc(func(sctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		return func(yield func(llm.Event, error) bool) {
			switch {
			case strings.Contains(task, "plan the review"):
				for _, ev := range terminalEvents("", `{"directions":[{"name":"correctness","focus":"focus","questions":["question"]}]}`) {
					if !yield(ev, nil) {
						return
					}
				}
			case strings.Contains(task, "review direction 1"):
				// Emit first chunk so launchGate releases on OnFirstResponse, then wait for recheck to start.
				if !yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"findings":`}, nil) {
					return
				}
				select {
				case <-recheckStarted:
				case <-sctx.Done():
					yield(llm.Event{}, sctx.Err())
					return
				}
				if !yield(llm.Event{Kind: llm.EventTextDelta, Text: `[]}`}, nil) {
					return
				}
				yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
			case strings.Contains(task, "rechecker"):
				close(recheckStarted)
				select {
				case <-finishRecheck:
				case <-sctx.Done():
					yield(llm.Event{}, sctx.Err())
					return
				}
				for _, ev := range terminalEvents("", `{"rechecks":[{"id":"f1","status":"resolved","note":"fixed"}]}`) {
					if !yield(ev, nil) {
						return
					}
				}
			default:
				for _, ev := range terminalEvents("", "repo survey") {
					if !yield(ev, nil) {
						return
					}
				}
			}
		}
	})
	var stages []string
	result, err := Run(ctx, Options{
		Input: input, Client: streamer, Model: "fake", Plan: "survey",
		Progress: func(stage string) {
			stages = append(stages, stage)
			if stage == "recheck" {
				close(finishRecheck)
			}
		},
	})
	if err != nil || len(result.Failures) != 0 || len(result.Rechecks) != 1 {
		t.Fatalf("error %v, failures %#v, rechecks %#v", err, result.Failures, result.Rechecks)
	}
	want := []string{"survey", "plan", "directions 0/1", "directions 1/1", "recheck"}
	if !reflect.DeepEqual(stages, want) {
		t.Fatalf("stages %#v, want %#v", stages, want)
	}
}
