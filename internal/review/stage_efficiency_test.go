package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestPlannerExamplesPassProductionValidation(t *testing.T) {
	for _, rf := range []bool{false, true} {
		for _, lines := range []int{20, 1201} {
			input := makeDiffInput(t, 1, lines)
			input.Diff.Files[0].Path = "request.go"
			input.Diff.Files[0].Hunks[0].HeadStart = 24
			task := planTaskWithOptions(input, "", "en", rf)
			_, after, ok := strings.Cut(task, "```json\n")
			example, _, end := strings.Cut(after, "\n```")
			if !ok || !end || !json.Valid([]byte(example)) {
				t.Fatalf("bad JSON example: %q", example)
			}
			if (strings.Index(example, "\"summary\"") < strings.Index(example, "\"verdict\"")) != rf {
				t.Fatal("assessment ordering changed")
			}
			validate := directionsFinishForBudget(rf, reviewScaleBudgetFor(input, ""), input.Diff.Reviewed(), nil)
			if _, err := validate(example); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestPlannerRepresentationRepairAndRejectionMetrics(t *testing.T) {
	const plan = `{"directions":[{"name":"race","focus":"writes","questions":["Who owns the lock?"],"files":null}],"assessment":{"verdict":"needs-decision","summary":["- First","- Second"],"direction":["One","Two"]}}`
	for _, rf := range []bool{false, true} {
		c := NewMetricsCollector(RunMetricsInit{})
		obs := c.AgentObserver(AgentMeta{Name: "planner", Kind: "planner"})
		validate := plannerValidator(rf, reviewScaleBudget{}, nil, nil, obs)
		raw, err := validate(plan)
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Assessment struct{ Summary, Direction, Verdict string }
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		got := parsed.Assessment
		if got.Summary != "- First\n- Second" || got.Direction != "One\nTwo" || got.Verdict != "needs-decision" || strings.Contains(string(raw), "\"files\"") {
			t.Fatalf("bad conversion %s", raw)
		}
		for _, bad := range []string{
			strings.Replace(plan, "needs-decision", "private-invalid-value", 1),
			strings.Replace(plan, `"- First"`, `null`, 1),
			strings.Replace(plan, `"Two"`, `42`, 1),
			strings.Replace(plan, `"files":null`, `"files":[42]`, 1),
		} {
			if _, err := validate(bad); err == nil {
				t.Fatalf("silently accepted %s", bad)
			}
		}
		outputs := c.Finalize(0).Agents[0].PlannerOutputs
		if len(outputs) != 5 || outputs[0] != "normalized:summary,direction,files" || outputs[1] != "schema:$.assessment.verdict" || outputs[4] != "schema:$.directions[0].files[0]" || strings.Contains(strings.Join(outputs, " "), "private-invalid-value") {
			t.Fatalf("outputs %v", outputs)
		}
	}
}

func TestPlannerDecisionRepairKeepsDiff(t *testing.T) {
	const ungrounded = `{"directions":[{"name":"logic","focus":"correctness","questions":[]}],"assessment":{"verdict":"needs-decision","summary":"No diff was supplied.","direction":"How should we review without the diff?"}}`
	const corrected = `{"decision_basis":{"path":"x.go","head_start":1},"directions":[{"name":"logic","focus":"package ownership","questions":[]}],"assessment":{"verdict":"needs-decision","summary":"Adds package x.","direction":"Should x own this API?"}}`
	stream := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", "Survey facts."), terminalEvents("", `{}`), terminalEvents("", ungrounded),
		terminalEvents("", corrected), terminalEvents("", `{"findings":[]}`),
	}}
	res, err := Run(t.Context(), Options{Client: stream, Input: surveyTestInput(t), Model: "gateway/model", Plan: "survey", Artifacts: &Artifacts{Dir: t.TempDir()}})
	if err != nil || res.Assessment == nil || res.Assessment.Direction != "Should x own this API?" || len(stream.requests) != 5 {
		t.Fatalf("assessment=%+v requests=%d err=%v", res.Assessment, len(stream.requests), err)
	}
	for i, req := range stream.requests[1:4] {
		var text strings.Builder
		for _, msg := range req.Messages {
			for _, part := range msg.Parts {
				text.WriteString(part.Text)
			}
		}
		if !strings.Contains(text.String(), "package x") || !strings.Contains(text.String(), "package y") {
			t.Fatalf("planner turn %d lost the diff", i+1)
		}
	}
}

func TestPlannerDecisionCannotFallBackAfterInvalidCitations(t *testing.T) {
	bad := func(basis string) []llm.Event {
		return terminalEvents("", `{"decision_basis":`+basis+`,"directions":[{"name":"logic","focus":"correctness","questions":[]}],"assessment":{"verdict":"needs-decision","summary":"Missing patch."}}`)
	}
	stream := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", "Survey facts."), bad(`{"path":"other.go","head_start":1}`),
		bad(`{"path":"x.go","head_start":42}`), bad(`{"path":"x.go"}`),
	}}
	res, err := Run(t.Context(), Options{Client: stream, Input: surveyTestInput(t), Model: "gateway/model", Plan: "survey", Artifacts: &Artifacts{Dir: t.TempDir()}})
	var failure *IncompleteRetryableError
	if !errors.As(err, &failure) || len(stream.requests) != 4 || res.Assessment != nil {
		t.Fatalf("assessment=%+v requests=%d err=%v", res.Assessment, len(stream.requests), err)
	}
}

func TestPlannerCannotDropDecisionOnRepair(t *testing.T) {
	const dirs = `{"directions":[{"name":"logic","focus":"correctness","questions":[]}]`
	stream := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", "Survey facts."),
		terminalEvents("", dirs+`,"assessment":{"verdict":"needs-decision","summary":"Missing patch."}}`),
		terminalEvents("", dirs+`}`), terminalEvents("", `{}`),
	}}
	_, err := Run(t.Context(), Options{Client: stream, Input: surveyTestInput(t), Model: "gateway/model", Plan: "survey", Artifacts: &Artifacts{Dir: t.TempDir()}})
	var failure *IncompleteRetryableError
	if !errors.As(err, &failure) || len(stream.requests) != 4 {
		t.Fatalf("unresolved decision lost after unrelated format error: %v", err)
	}
}

func TestPlannerCorrectionsThroughRun(t *testing.T) {
	const plan = `{"decision_basis":{"path":"x.go","head_start":1},"directions":[{"name":"race","focus":"lock","questions":["Who writes?"]}],"assessment":{"verdict":"needs-decision","summary":["- First","- Second"]}}`
	for _, tc := range []struct {
		name  string
		first []llm.Event
		want  []string
	}{
		{"normalize", terminalEvents("", plan), []string{"normalized:summary"}},
		{"verdict", terminalEvents("", strings.Replace(plan, "needs-decision", "ambiguous", 1)), []string{"schema:$.assessment.verdict", "normalized:summary"}},
		{"length", []llm.Event{{Kind: llm.EventTextDelta, Text: "{"}, {Kind: llm.EventDone, StopReason: "max_tokens"}}, []string{"truncated", "normalized:summary"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := [][]llm.Event{terminalEvents("", "Survey facts."), tc.first}
			if len(tc.want) > 1 {
				steps = append(steps, terminalEvents("", plan))
			}
			steps = append(steps, terminalEvents("", `{"findings":[]}`))
			stream := &sequenceStreamer{responses: steps}
			art := &Artifacts{Dir: t.TempDir()}
			res, err := Run(t.Context(), Options{Client: stream, Input: surveyTestInput(t), Model: "gateway/model", Plan: "survey", Artifacts: art})
			if err != nil || len(stream.requests) != len(steps) || agentReportByName(t, res, "planner").Stats.FormatRetries != len(tc.want)-1 {
				t.Fatalf("requests=%d err=%v", len(stream.requests), err)
			}
			data, err := os.ReadFile(filepath.Join(art.Dir, "metrics.json"))
			if err != nil {
				t.Fatal(err)
			}
			var m RunMetrics
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatal(err)
			}
			for _, a := range m.Agents {
				if a.Kind == "planner" {
					if !slices.Equal(a.PlannerOutputs, tc.want) {
						t.Fatalf("outcomes %v", a.PlannerOutputs)
					}
					return
				}
			}
			t.Fatal("no planner metrics")
		})
	}
}

func TestSurveyScaleAndExplicitSchedule(t *testing.T) {
	for _, tc := range []struct{ lines, first, second, maxTurns, bullets int }{
		{20, 2, 5, 8, 4},
		{101, 4, 8, 12, 7},
		{401, 6, 11, 16, 10},
		{1201, 10, 15, 20, 14},
	} {
		in := makeDiffInput(t, 1, tc.lines)
		opt := Options{Input: in}
		common := BuildCommon(in, "en")
		got := surveyTaskForOpts(common, opt, nil)
		lim, _ := surveyGuidance(in, opt.SurveyTurns)
		if lim.FirstReminder != tc.first || lim.SecondReminder != tc.second || lim.Max != tc.maxTurns || SurveyTask(in, "en") != got {
			t.Fatalf("bad schedule for %d: %+v (want max=%d)", tc.lines, lim, tc.maxTurns)
		}
		for _, msg := range []string{
			fmt.Sprintf("After turn %d,", tc.first),
			fmt.Sprintf("After turn %d,", tc.second),
			fmt.Sprintf("The ceiling is %d model turns.", tc.maxTurns),
			fmt.Sprintf("about %d short bullets", tc.bullets),
		} {
			if !strings.Contains(got, msg) {
				t.Fatal(msg)
			}
		}
		custom := store.TurnLimits{Max: 12}
		if v, _ := surveyGuidance(in, custom); v != custom.Resolved() {
			t.Fatalf("overrode custom ceiling: %+v", v)
		}
	}
}

func TestSmallSurveyReminderResumesOnce(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 20), Model: "home", Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir())}
	first, _ := wrapUpAttempt(t, opts, wrapUpRead("a", llm.Usage{}), wrapUpRead("b", llm.Usage{}), nil)
	if hintCount(first[2], surveyTurnMessage) != 1 {
		t.Fatal("missing early reminder")
	}
	next, _ := wrapUpAttempt(t, opts, wrapUpRead("c", llm.Usage{}), terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(1)), terminalEvents("", `{"findings":[]}`))
	// Resume strips the old hint while remembering that it was sent.
	checkWrapUpPrefix(t, first[0], next[:2]...)
	if hintCount(next[0], surveyTurnMessage) != 0 || hintCount(next[1], surveyTurnMessage) != 0 {
		t.Fatalf("repeated reminder after resume: %d, %d", hintCount(next[0], surveyTurnMessage), hintCount(next[1], surveyTurnMessage))
	}
}

func TestSmallPlanDistinctScopes(t *testing.T) {
	in := makeDiffInput(t, 2, 30)
	files := in.Diff.Reviewed()
	a := Direction{Name: "state", Focus: "ownership", Questions: []string{"Race?"}, Files: []string{files[0].Path}}
	b := a
	b.Name = " state "
	c := a
	c.Name = "other"
	c.Files = []string{files[1].Path}
	ds, err := checkedDirections(reviewScaleBudgetFor(in, ""), []Direction{a, b, c}, files)
	if err != nil || len(ds) != 2 {
		t.Fatalf("scope lost: %+v %v", ds, err)
	}
	b.Name = "different scope"
	separate, err := checkedDirections(reviewScaleBudgetFor(in, ""), []Direction{a, b}, files)
	if err != nil || len(separate) != 2 {
		t.Fatal("different names may indicate different review responsibilities")
	}
	if strings.Contains(otherDirections(ds, 1), files[1].Path) || strings.Contains(otherDirections(ds, 1), "Race?") || !strings.Contains(otherDirections(separate, 1), "overlapping file scope") {
		t.Fatal("sibling boundaries")
	}
}
