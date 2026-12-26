package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestPlanTargetsAndDirectionsFirst(t *testing.T) {
	for _, tc := range []struct {
		files, lines      int
		intensity, target string
	}{
		{1, 100, "", "1-2 directions for this small"},
		{1, 101, "", "2-4 directions for this medium"},
		{1, 401, "", "4-6 directions for this large"},
		{1, 1200, store.IntensityHeavy, "4-8 directions for this large"},
		{1, 1201, "", "6-8 directions for this xlarge"},
		{26, 1, store.IntensityHeavy, "6-10 directions for this xlarge"},
	} {
		input := testInput()
		input.Diff.Files = nil
		for i := range tc.files {
			input.Diff.Files = append(input.Diff.Files, &diff.File{Path: fmt.Sprintf("f%d.go", i), Deleted: tc.lines})
		}
		input.Diff.Files = append(input.Diff.Files, &diff.File{Path: "ignored", Added: 9999, ExcludedReason: diff.ExclusionSizeLimit})
		b := reviewScaleBudgetFor(input, tc.intensity)
		for _, rf := range []bool{false, true} {
			task := planTaskWithOptionsAndMax(input, "", "en", rf, b.MaxDirections)
			if !strings.Contains(task, tc.target) || !strings.Contains(task, fmt.Sprintf("Return at most %d directions", b.MaxDirections)) ||
				!strings.Contains(task, "at most 3 focused questions") {
				t.Fatalf("wrong target for %+v (reasoning first %v): %s", tc, rf, task)
			}
			_, example, ok := strings.Cut(task, "```json")
			if !ok {
				t.Fatal("missing plan example")
			}
			for _, s := range []string{example, string(directionsSchemaForMax(rf, b.MaxDirections))} {
				d, a := strings.Index(s, `"directions":`), strings.Index(s, `"assessment":`)
				if d < 0 || a < d {
					t.Fatalf("directions must precede assessment: %s", s)
				}
			}
		}
	}
}

func planningCheckpoint(t *testing.T, lines int) (Options, string) {
	t.Helper()
	opts := Options{
		Input: makeDiffInput(t, 1, lines), Model: "fake", Language: "en", Intensity: store.IntensityHeavy,
		Checkpoints: NewCheckpointStore(t.TempDir()),
	}
	common := BuildCommonWithBudget(opts.Input, opts.Language, effectiveContextWindow(opts.Model, 0))
	return opts, ComputeInputFingerprint(common, opts)
}

func TestXlargeReplansWithoutReusingOldDirectionWork(t *testing.T) {
	opts, key := planningCheckpoint(t, 1201)
	cp := &Checkpoint{
		Key: key, Version: checkpointFormatVersion, SurveyDone: true, SurveyText: "Concise survey.",
		Directions: []Direction{{Name: "stale"}}, Assessment: &finding.Assessment{Summary: "obsolete"},
		CompletedReviewers: map[string]CompletedReviewer{"d:1": {Report: AgentReport{Name: "stale"}}},
		InProgressAgents: map[string]agent.TurnCheckpoint{
			"planner": {Model: "fake", CompletedTurns: 3, BaseHistoryLen: 2, Messages: []llm.Message{
				llm.TextMessage("user", "old"), llm.TextMessage("assistant", "old"), llm.TextMessage("user", "old"),
			}},
			"reviewer-d2": {Model: "fake", CompletedTurns: 4, BaseHistoryLen: 2, Messages: []llm.Message{
				llm.TextMessage("user", "old"), llm.TextMessage("assistant", "old"), llm.TextMessage("user", "old"),
			}},
		},
	}
	if err := opts.Checkpoints.Save(cp); err != nil {
		t.Fatal(err)
	}
	client := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", directionsJSON(1)), terminalEvents("", directionsJSON(2)), terminalEvents("", `{"findings":[]}`),
	}}
	opts.Client = client
	res, err := Run(t.Context(), opts)
	if err != nil || len(client.requests) != 4 || len(res.Failures) != 0 || res.Assessment != nil {
		t.Fatalf("replan: error=%v calls=%d failures=%v assessment=%v", err, len(client.requests), res.Failures, res.Assessment)
	}
	feedback := client.requests[1].Messages
	if client.requests[1].ToolChoice != llm.ToolChoiceNone || !strings.Contains(feedback[len(feedback)-1].Parts[0].Text, "at least two") {
		t.Fatal("missing corrective planner feedback")
	}
	if len(res.Manifest.Coverage.CompletedDirections) != 2 || len(res.Manifest.Coverage.ReusedDirections) != 0 {
		t.Fatalf("stale reviewer reused: %+v", res.Manifest.Coverage)
	}
	for _, name := range []string{"reviewer-d1", "reviewer-d2"} {
		if report := agentReportByName(t, res, name); report.Stats.Turns != 1 {
			t.Errorf("%s resumed an old turn: %+v", name, report)
		}
	}
}

func TestLargePlannerFailureRetriesFreshWithSurvey(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines int
		reply []llm.Event
	}{
		{"large invalid JSON", 401, terminalEvents("", "bad")},
		{"xlarge one direction", 1201, terminalEvents("", directionsJSON(1))},
		{"xlarge output cut off", 1201, []llm.Event{{Kind: llm.EventTextDelta, Text: "partial"}, {Kind: llm.EventDone, StopReason: "length"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, key := planningCheckpoint(t, tc.lines)
			client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "Survey facts."), tc.reply}}
			opts.Client = client
			res, err := Run(t.Context(), opts)
			var retry *IncompleteRetryableError
			if !errors.As(err, &retry) || !slices.Equal(retry.FailedAgents, []string{"planner"}) || len(client.requests) != 4 {
				t.Fatalf("planner error %v after %d calls", err, len(client.requests))
			}
			if res.Manifest == nil || len(res.Manifest.Coverage.Directions) != 0 || len(res.Agents) != 2 || !res.Agents[1].Failed {
				t.Fatalf("unexpected fanout or unreported failure: %+v", res.Agents)
			}
			saved, err := opts.Checkpoints.Load(key)
			if err != nil || saved == nil || !saved.SurveyDone || len(saved.Directions) != 0 || saved.PlannerReport != nil || len(saved.InProgressAgents) != 0 {
				t.Fatalf("bad planning checkpoint: %+v, %v", saved, err)
			}
			next := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", directionsJSON(2)), terminalEvents("", `{"findings":[]}`)}}
			opts.Client = next
			if _, err := Run(t.Context(), opts); err != nil || len(next.requests) != 3 || next.requests[0].ToolChoice != "" {
				t.Fatalf("retry should start with a fresh planner: err=%v calls=%d", err, len(next.requests))
			}
		})
	}
}

func TestPlannerFailureNeverMasksNonFormatErrors(t *testing.T) {
	input := makeDiffInput(t, 1, 10)
	for _, cause := range []error{
		context.Canceled, context.DeadlineExceeded, &llm.StreamBreakerError{Drops: 3},
		&llm.HTTPError{StatusCode: 400}, errors.New("unexpected upstream failure"),
	} {
		t.Run(cause.Error(), func(t *testing.T) {
			client := &routedTestStreamer{handler: func(call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					return terminalEvents("", "Survey facts."), nil
				case 2:
					return terminalEvents("", "invalid JSON"), nil
				default:
					return nil, fmt.Errorf("provider: %w", cause)
				}
			}}
			res, err := Run(t.Context(), Options{Input: input, Client: client, Model: "fake"})
			if !errors.Is(err, cause) || client.calls != 3 || len(res.Manifest.Coverage.Directions) != 0 {
				t.Fatalf("unexpected fallback: err=%v calls=%d", err, client.calls)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if fallback, err := plannerFailure(ctx, "medium", errInvalidPlan); fallback || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context: fallback=%v error=%v", fallback, err)
	}
}

func TestSmallPlannerTruncationCannotTriggerGeneralReview(t *testing.T) {
	for _, reply := range [][]llm.Event{
		terminalEvents("", ""),
		{{Kind: llm.EventTextDelta, Text: "partial"}, {Kind: llm.EventDone, StopReason: "length"}},
	} {
		client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "Concise survey."), reply}}
		res, err := Run(t.Context(), Options{Input: makeDiffInput(t, 1, 10), Client: client, Model: "fake"})
		if err == nil || len(client.requests) != 4 || len(res.Manifest.Coverage.Directions) != 0 {
			t.Fatalf("unexpected fallback after empty or cut-off reply: err=%v requests=%d", err, len(client.requests))
		}
	}
}

func TestGeneralReviewOnlyOnSmallOrMediumFormatFailure(t *testing.T) {
	for _, lines := range []int{100, 400} {
		bad := terminalEvents("", "invalid")
		client := &sequenceStreamer{responses: [][]llm.Event{
			terminalEvents("", "Survey facts."), bad, bad, bad, terminalEvents("", `{"findings":[]}`),
		}}
		res, err := Run(t.Context(), Options{Input: makeDiffInput(t, 1, lines), Client: client, Model: "fake"})
		if err != nil || len(client.requests) != 5 || len(res.Warnings) == 0 || !strings.Contains(res.Agents[2].Direction, "Full Change Review") {
			t.Fatalf("%d lines: err=%v calls=%d warnings=%v", lines, err, len(client.requests), res.Warnings)
		}
	}
}
