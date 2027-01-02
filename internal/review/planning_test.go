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
		files, lines    int
		intensity, tier string
	}{
		{1, 100, "", "small"},
		{1, 101, "", "medium"},
		{1, 401, "", "large"},
		{1, 1200, store.IntensityHeavy, "large"},
		{1, 1201, "", "xlarge"},
		{26, 1, store.IntensityHeavy, "xlarge"},
	} {
		input := testInput()
		input.Diff.Files = nil
		for i := range tc.files {
			input.Diff.Files = append(input.Diff.Files, &diff.File{Path: fmt.Sprintf("f%d.go", i), Deleted: tc.lines})
		}
		input.Diff.Files = append(input.Diff.Files, &diff.File{Path: "ignored", Added: 9999, ExcludedReason: diff.ExclusionSizeLimit})
		b := reviewScaleBudgetFor(input, tc.intensity)
		if b.Tier != tc.tier {
			t.Fatalf("tier for %+v = %q, want %q", tc, b.Tier, tc.tier)
		}
		for _, rf := range []bool{false, true} {
			task := planTaskWithOptions(input, "", "en", rf)
			if !strings.Contains(task, fmt.Sprintf("(%s).", tc.tier)) ||
				strings.Contains(task, "Return at most") || strings.Contains(task, "Aim for") ||
				!strings.Contains(task, "at most 3 focused questions") || !strings.Contains(task, "optional `files` array with exact paths") {
				t.Fatalf("wrong plan guidance for %+v (reasoning first %v): %s", tc, rf, task)
			}
			_, example, ok := strings.Cut(task, "```json")
			if !ok {
				t.Fatal("missing plan example")
			}
			schema := string(directionsSchemaFor(rf))
			if strings.Contains(schema, `"maxItems"`) {
				t.Fatalf("directions schema must not set maxItems: %s", schema)
			}
			for _, s := range []string{example, schema} {
				d, a := strings.Index(s, `"directions":`), strings.Index(s, `"assessment":`)
				if d < 0 || a < d {
					t.Fatalf("directions must precede assessment: %s", s)
				}
			}
		}
	}
}

func TestXlargePlanEnforcesTierCapAndPreservesCheckpoint(t *testing.T) {
	opts, key := planningCheckpoint(t, 1201)
	b := reviewScaleBudgetFor(opts.Input, opts.Intensity)
	count := b.MaxDirections
	for _, rf := range []bool{false, true} {
		validate := directionsFinishForBudget(rf, b, opts.Input.Diff.Reviewed(), nil)
		if _, err := validate(directionsJSON(count)); err != nil {
			t.Fatalf("reasoning-first=%t rejected %d directions (cap=%d): %v", rf, count, b.MaxDirections, err)
		}
		if _, err := validate(directionsJSON(count + 1)); err == nil {
			t.Fatalf("reasoning-first=%t accepted %d directions above cap=%d", rf, count+1, b.MaxDirections)
		}
	}
	// Explicit override allows larger fanout while preserving xlarge >= 2 floor.
	override := b
	override.MaxDirections = 18
	if _, err := directionsFinishForBudget(false, override, opts.Input.Diff.Reviewed(), nil)(directionsJSON(18)); err != nil {
		t.Fatalf("explicit MaxDirections override rejected 18 directions: %v", err)
	}
	dirs := make([]Direction, count)
	for i := range count {
		dirs[i] = Direction{Name: fmt.Sprintf("d%d", i+1), Focus: fmt.Sprintf("risk %d", i+1), Questions: []string{fmt.Sprintf("q%d?", i+1)}}
	}
	cp := newCheckpointCoordinator(opts.Checkpoints, key, opts.Model, false)
	cp.recordSurveyDone(agent.Result{Text: "Survey ready."}, AgentReport{Name: "survey"}, "task")
	cp.recordDirectionsDone(dirs, nil, AgentReport{Name: "planner"}, plannerCache{warm: true}, true)

	cp.validatePlanningState(b, opts.Input.Diff.Reviewed())
	saved, err := opts.Checkpoints.Load(key)
	if err != nil || saved == nil || len(saved.Directions) != count {
		t.Fatalf("validatePlanningState dropped valid %d-direction plan: saved=%+v err=%v", count, saved, err)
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

func TestDecisionBasisMatchesVisibleHunks(t *testing.T) {
	deleted := &diff.File{Path: "old.go", Status: diff.StatusDeleted, Hunks: []*diff.Hunk{{HeadStart: 0}}}
	trimmed := &diff.File{Path: "keep.go", Status: diff.StatusModified, Hunks: []*diff.Hunk{{HeadStart: 0}}}
	if !validDecisionBasis([]byte(`{}`), []*diff.File{deleted}) {
		t.Fatal("whole-file deletion has no visible hunk header")
	}
	mixed := []*diff.File{deleted, trimmed}
	if validDecisionBasis([]byte(`{"decision_basis":{"path":"old.go","head_start":0}}`), mixed) ||
		validDecisionBasis([]byte(`{"decision_basis":{"path":"keep.go"}}`), mixed) ||
		!validDecisionBasis([]byte(`{"decision_basis":{"path":"keep.go","head_start":0}}`), mixed) {
		t.Fatal("only the visible deletion hunk at zero is valid")
	}
}

func TestLegacyDecisionRequiresNewPlan(t *testing.T) {
	opts, key := planningCheckpoint(t, 20)
	cp := newCheckpointCoordinator(opts.Checkpoints, key, opts.Model, false)
	cp.recordSurveyDone(agent.Result{Text: "Survey ready."}, AgentReport{Name: "survey"}, "task")
	cp.recordDirectionsDone([]Direction{{Name: "State", Focus: "Writes"}}, &finding.Assessment{Verdict: finding.AssessmentNeedsDecision}, AgentReport{Name: "planner"}, plannerCache{}, true)
	budget := reviewScaleBudgetFor(opts.Input, opts.Intensity)
	cp.validatePlanningState(budget, opts.Input.Diff.Reviewed())
	if len(cp.cp.Directions) != 1 {
		t.Fatal("discarded checked decision")
	}
	cp.cp.DecisionChecked = false
	cp.validatePlanningState(budget, opts.Input.Diff.Reviewed())
	if !cp.cp.SurveyDone || cp.cp.Assessment != nil || len(cp.cp.Directions) != 0 {
		t.Fatal("expected survey alone to survive an unchecked decision")
	}
}

func TestReplanningClearsSavedHandoff(t *testing.T) {
	opts, key := planningCheckpoint(t, 1201)
	cp := newCheckpointCoordinator(opts.Checkpoints, key, opts.Model, false)
	cp.recordSurveyDone(agent.Result{Text: "Survey ready."}, AgentReport{Name: "survey"}, "task")
	cp.recordDirectionsDone([]Direction{{Name: "State", Focus: "Writes"}}, nil, AgentReport{Name: "planner"},
		plannerCache{warm: true, verifiedInput: 55_000}, true)

	cp.validatePlanningState(reviewScaleBudgetFor(opts.Input, opts.Intensity), opts.Input.Diff.Reviewed())
	saved, err := opts.Checkpoints.Load(key)
	if err != nil || saved == nil || !saved.SurveyDone || len(saved.Directions) != 0 {
		t.Fatalf("expected only the survey to survive replanning: checkpoint=%+v err=%v", saved, err)
	}
	if saved.PlannerCold || saved.PlannerPrefixInput != 0 || saved.PlannerFullHistory != nil {
		t.Fatal("discarded plan retained its cache measurement or handoff choice")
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

func TestXlargeDuplicateDirectionsCannotResumeOrStartReviewers(t *testing.T) {
	opts, key := planningCheckpoint(t, 1201)
	d := Direction{Name: "State", Focus: "Cache writes", Questions: []string{"Is the key stable?", "Can a write race?"}}
	dup := Direction{Name: "Other name", Focus: " Cache  writes ", Questions: []string{"Can a write race?", "Is the key stable?"}}
	if err := opts.Checkpoints.Save(&Checkpoint{
		Key: key, Version: checkpointFormatVersion, SurveyDone: true, SurveyText: "Survey ready.",
		Directions:         []Direction{d, dup},
		CompletedReviewers: map[string]CompletedReviewer{"d:1": {Report: AgentReport{Name: "obsolete"}}},
	}); err != nil {
		t.Fatal(err)
	}
	duplicate := `{"directions":[{"name":"State","focus":"writes","questions":["race?"]},{"name":"State","focus":"writes","questions":["race?"]}]}`
	distinct := `{"directions":[{"name":"State","focus":"writes","questions":["race?"]},{"name":"State","focus":"writes","questions":["wrong key?"]}]}`
	client := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", duplicate), terminalEvents("", distinct), terminalEvents("", `{"findings":[]}`),
	}}
	opts.Client = client
	res, err := Run(t.Context(), opts)
	if err != nil || len(client.requests) != 4 || len(res.Manifest.Coverage.CompletedDirections) != 2 || len(res.Manifest.Coverage.ReusedDirections) != 0 {
		t.Fatalf("duplicate plan or stale results accepted: calls=%d err=%v coverage=%+v", len(client.requests), err, res.Coverage)
	}
	feedback := client.requests[1].Messages
	if !strings.Contains(feedback[len(feedback)-1].Parts[0].Text, "distinct") || client.requests[1].ToolChoice != llm.ToolChoiceNone {
		t.Fatal("planner did not receive duplicate-direction feedback")
	}
	for _, rf := range []bool{false, true} {
		validate := directionsFinishForBudget(rf, reviewScaleBudgetFor(opts.Input, opts.Intensity), opts.Input.Diff.Reviewed(), nil)
		for _, invalid := range []string{duplicate, strings.Replace(duplicate, "State", "Race", 1)} {
			if _, err := validate(invalid); err == nil {
				t.Errorf("accepted duplicate directions with reasoning-first=%t", rf)
			}
		}
		if _, err := validate(distinct); err != nil {
			t.Errorf("distinct questions rejected: %v", err)
		}
	}
}

func TestPlannerStreamRejectionPreservesProgress(t *testing.T) {
	opts, key := planningCheckpoint(t, 401)
	reject := &llm.StreamError{Type: "invalid_request_error", Summary: "max_tokens must be greater than thinking.budget_tokens"}
	client := &routedTestStreamer{handler: func(call int, req llm.Request) ([]llm.Event, error) {
		switch call {
		case 1:
			return terminalEvents("", "A complete survey."), nil
		case 2:
			return toolCallEvents("check", "read_file", `{"path":"x.go"}`), nil
		default:
			return nil, fmt.Errorf("upstream rejected request: %w", reject)
		}
	}}
	opts.Client = client
	res, err := Run(t.Context(), opts)
	var retry *IncompleteRetryableError
	if !errors.Is(err, reject) || errors.As(err, &retry) || classifyFailure(err) != store.FailureProvider ||
		client.calls != 3 || len(res.Manifest.Coverage.Directions) != 0 {
		t.Fatalf("wrong provider rejection handling: err=%v class=%v calls=%d", err, classifyFailure(err), client.calls)
	}
	saved, err := opts.Checkpoints.Load(key)
	if err != nil || saved == nil || !saved.SurveyDone || saved.InProgressAgents["planner"].CompletedTurns != 1 {
		t.Fatalf("planner progress lost: err=%v saved=%v", err, saved != nil)
	}
	next := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", directionsJSON(2)), terminalEvents("", `{"findings":[]}`)}}
	opts.Client = next
	res, err = Run(t.Context(), opts)
	if err != nil || len(next.requests) != 3 || agentReportByName(t, res, "planner").Stats.Turns != 2 {
		t.Fatalf("did not resume the saved planner: err=%v requests=%d", err, len(next.requests))
	}
	last := next.requests[0].Messages
	if len(last) == 0 || last[len(last)-1].Parts[0].ToolResult == nil {
		t.Fatal("planner lost the completed tool call")
	}
}

func TestXlargeDispatchDropsBlankAndRepeatedDirections(t *testing.T) {
	opts, _ := planningCheckpoint(t, 1201)
	const mixed = `{"directions":[
		{"name":"A","focus":"Cache","questions":["Flush?"]},
		{"name":" ","focus":"  ","questions":["  "]},
		{"name":"Renamed","focus":" Cache ","questions":["Flush?","Flush?"]},
		{"name":"B","focus":"Cache","questions":["Eviction?"]}
	]}`
	client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "Survey facts."), terminalEvents("", mixed), terminalEvents("", `{"findings":[]}`)}}
	opts.Client = client
	res, err := Run(t.Context(), opts)
	if err != nil || len(client.requests) != 4 || len(res.Manifest.Coverage.CompletedDirections) != 2 ||
		!strings.Contains(agentReportByName(t, res, "reviewer-d2").Direction, "B") {
		t.Fatalf("unexpected dispatch: calls=%d err=%v coverage=%+v", len(client.requests), err, res.Coverage)
	}
}

func TestXlargeBlankDirectionDoesNotCount(t *testing.T) {
	b := reviewScaleBudgetForSize(1, 1201, "")
	valid := Direction{Name: "Review", Focus: "File lifetimes", Questions: []string{"Leak?"}}
	for _, blank := range []Direction{{}, {Name: "Placeholder", Focus: " ", Questions: []string{"\t"}}} {
		if _, err := checkedDirections(b, []Direction{valid, blank}, nil); err == nil {
			t.Fatalf("blank work counted: %+v", blank)
		}
	}
}

func TestXlargeDirectionFileScopeIsSignificant(t *testing.T) {
	a := Direction{Name: "A", Focus: "Cache", Questions: []string{"Leak?"}, Files: []string{"a b.go", "x.go"}}
	b, c := a, a
	b.Files = []string{"x.go", "a b.go"}
	c.Files = []string{"x.go", "a  b.go"}
	reviewed := []*diff.File{{Path: "a  b.go"}, {Path: "a b.go"}, {Path: "x.go"}}
	got, err := checkedDirections(reviewScaleBudgetForSize(26, 10, ""), []Direction{a, b, c}, reviewed)
	if err != nil || len(got) != 2 || !slices.Equal(got[0].Files, a.Files) || !slices.Equal(got[1].Files, []string{"a  b.go", "x.go"}) || !slices.Equal(c.Files, []string{"x.go", "a  b.go"}) {
		t.Fatalf("lost distinct paths or reordered the plan: %+v err=%v", got, err)
	}
}

func TestXlargeFileScopeAliasesAreOneTask(t *testing.T) {
	opts, _ := planningCheckpoint(t, 1201)
	files := []*diff.File{{Path: "pkg/cache.go", OldPath: "old/store.go", Status: diff.StatusRenamed, Added: 1201}, {Path: "pkg/other.go", Added: 1}}
	opts.Input.Diff = &diff.Set{Files: files}
	common := BuildCommonWithBudget(opts.Input, opts.Language, effectiveContextWindow(opts.Model, 0))
	key := ComputeInputFingerprint(common, opts)
	first := Direction{Name: "cache", Focus: "writes", Questions: []string{"Is it safe?"}, Files: []string{"pkg/cache.go"}}
	alias := first
	alias.Files = []string{"store.go"}
	if err := opts.Checkpoints.Save(&Checkpoint{Key: key, Version: checkpointFormatVersion, SurveyDone: true, SurveyText: "Survey ready.",
		Directions: []Direction{first, alias}, CompletedReviewers: map[string]CompletedReviewer{"d:1": {Report: AgentReport{Name: "stale"}}}}); err != nil {
		t.Fatal(err)
	}
	const duplicate = `{"directions":[{"name":"one","focus":"write","questions":["race?"],"files":["./pkg/cache.go"]},{"name":"two","focus":"write","questions":["race?"],"files":["cache.go"]}]}`
	valid := strings.Replace(duplicate, `["cache.go"]`, `["other.go"]`, 1)
	client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", duplicate), terminalEvents("", valid), terminalEvents("", `{"findings":[]}`)}}
	opts.Client = client
	res, err := Run(t.Context(), opts)
	if err != nil || len(client.requests) != 4 || len(res.Manifest.Coverage.ReusedDirections) != 0 {
		t.Fatalf("aliases reused or dispatched: calls=%d err=%v", len(client.requests), err)
	}
	seen := map[string]int{}
	for _, req := range client.requests[2:] {
		msg := req.Messages[len(req.Messages)-1]
		task := msg.Parts[0].Text
		for _, f := range files {
			if strings.Contains(task, f.Path) {
				seen[f.Path]++
			}
		}
	}
	if seen["pkg/cache.go"] != 1 || seen["pkg/other.go"] != 1 {
		t.Fatalf("wrong file scopes in reviewer tasks: %v", seen)
	}
}

func TestDirectionScopeResolutionMatchesChecklistAndTask(t *testing.T) {
	reviewed := []*diff.File{
		{Path: "one/cache.go", OldPath: "old/store.go"},
		{Path: "two/cache.go"},
		{Path: "three/main.go"},
	}
	b := reviewScaleBudgetForSize(3, 1201, "")
	dir := func(files ...string) Direction {
		return Direction{Name: "state", Focus: "writes", Questions: []string{"race?"}, Files: files}
	}
	for _, pair := range [][]Direction{
		{dir("one/cache.go"), dir("store.go")},
		{dir("one/cache.go"), dir("./old/store.go")},
		{dir("cache.go"), dir("missing.go")},
		{dir(), dir("one/cache.go", "two/cache.go", "main.go")},
	} {
		if _, err := checkedDirections(b, pair, reviewed); err == nil {
			t.Errorf("same scope counted twice: %+v", pair)
		}
	}
	dirs, err := checkedDirections(b, []Direction{dir("store.go"), dir("two/cache.go")}, reviewed)
	if err != nil || len(dirs) != 2 {
		t.Fatalf("different scopes: %+v err=%v", dirs, err)
	}
	for _, rf := range []bool{false, true} {
		task := directionTaskWithBudget(dirs, 1, "en", "", rf, store.ReviewerTurns{})
		if !strings.Contains(task, "one/cache.go") || strings.Contains(task, "two/cache.go") || strings.Contains(task, "store.go") || strings.Contains(task, "{{DIRECTION_FILES}}") {
			t.Errorf("wrong task scope, reasoning-first=%v", rf)
		}
	}
}

func TestDirectionExplicitExtensionlessAliases(t *testing.T) {
	files := []*diff.File{{Path: "deploy/Dockerfile", OldPath: "ci/Containerfile"}, {Path: "pkg/cache.go"}}
	d := Direction{Name: "image", Focus: "build", Questions: []string{"Safe?"}, Files: []string{"deploy/Dockerfile"}}
	for _, alias := range []string{"Dockerfile", "Containerfile"} {
		other := d
		other.Files = []string{alias}
		if paths := directionChecklistPaths(other, files); !slices.Equal(paths, d.Files) {
			t.Errorf("alias=%q selected %v", alias, paths)
		}
		if _, err := checkedDirections(reviewScaleBudgetForSize(2, 1201, ""), []Direction{d, other}, files); err == nil {
			t.Errorf("accepted alias %q as independent work", alias)
		}
	}
	if paths := directionChecklistPaths(Direction{Focus: "Check Dockerfile builds"}, files); len(paths) != 2 {
		t.Fatalf("inferred scope from an ordinary word: %v", paths)
	}
	files = append(files, &diff.File{Path: "test/Dockerfile"})
	if paths := directionChecklistPaths(Direction{Files: []string{"Dockerfile"}}, files); len(paths) != 3 {
		t.Fatalf("ambiguous basename narrowed the review: %v", paths)
	}
}

func TestDirectionPrefersExplicitFilesToCrossReferences(t *testing.T) {
	files := []*diff.File{{Path: "client.go", OldPath: "old/request.go"}, {Path: "server.go"}}
	d := Direction{Name: "Protocol", Focus: "Compatibility", Questions: []string{"Do client.go and server.go agree on missing fields?"}}
	client, server := d, d
	client.Files, server.Files = []string{"request.go"}, []string{"server.go"}
	dirs, err := checkedDirections(reviewScaleBudgetForSize(2, 1201, ""), []Direction{client, server}, files)
	if err != nil || len(dirs) != 2 {
		t.Fatalf("cross-references merged independent file scopes: %+v, %v", dirs, err)
	}
	for i, f := range files {
		want := []string{f.Path}
		if !slices.Equal(dirs[i].Files, want) || !slices.Equal(directionChecklistPaths(dirs[i], files), want) {
			t.Errorf("wrong scope for %q: %+v", f.Path, dirs[i])
		}
		task := directionTaskWithBudget(dirs, i+1, "en", "", false, store.ReviewerTurns{})
		if !strings.Contains(task, fmt.Sprintf("Files in focus: %q", want)) {
			t.Errorf("wrong task scope for %q", f.Path)
		}
	}
}

func TestDirectionTextRequiresUnambiguousFileReferences(t *testing.T) {
	files := []*diff.File{{Path: "build", OldPath: "compile"}, {Path: "pkg/cache.go"}, {Path: "bin/run"}}
	for _, tc := range []struct {
		dir  Direction
		want string
	}{
		{Direction{Focus: "Check build failures across modules"}, ""},
		{Direction{Questions: []string{"Can it compile now?"}}, ""},
		{Direction{Focus: "Check bin/run:4"}, "bin/run"},
		{Direction{Files: []string{"build"}, Focus: "Check cache.go"}, "build"},
		{Direction{Files: []string{"compile"}}, "build"},
		{Direction{Files: []string{"missing.go"}, Focus: "Check cache.go"}, "pkg/cache.go"},
	} {
		got := scopedDirection(tc.dir, files)
		if strings.Join(got.Files, ",") != tc.want {
			t.Errorf("%+v selected %q, want %q", tc.dir, got.Files, tc.want)
		}
	}
}

func TestDirectionPrefersExactReviewedPath(t *testing.T) {
	files := []*diff.File{
		{Path: "cache.go"}, {Path: "pkg/cache.go"}, {Path: "renamed.go", OldPath: "cache.go"},
		{Path: "pkg\\cache.go"}, {Path: "cache.go "},
	}
	for _, f := range files {
		d := Direction{Files: []string{f.Path}, Focus: "Compare cache.go with renamed.go"}
		if got := directionChecklistPaths(d, files); !slices.Equal(got, d.Files) {
			t.Errorf("explicit %q selected %q", f.Path, got)
		}
	}
	if got := scopedDirection(Direction{Focus: "Check cache.go"}, files); len(got.Files) != 0 {
		t.Fatalf("ambiguous mention narrowed review to %q", got.Files)
	}
}

func TestPlanningBoundariesUseOnlySelectedFilesAndBothLineKinds(t *testing.T) {
	for _, tc := range []struct {
		files, added, deleted int
		tier                  string
	}{
		{3, 50, 50, "small"},
		{4, 1, 0, "medium"},
		{10, 200, 200, "medium"},
		{11, 1, 0, "large"},
		{10, 200, 201, "large"},
		{25, 600, 600, "large"},
		{26, 1, 0, "xlarge"},
		{25, 600, 601, "xlarge"},
	} {
		input := testInput()
		input.Diff.Files = []*diff.File{{Path: "code.go", Added: tc.added, Deleted: tc.deleted},
			{Path: "excluded.go", Deleted: 3001, ExcludedReason: diff.ExclusionSizeLimit}}
		for i := 1; i < tc.files; i++ {
			input.Diff.Files = append(input.Diff.Files, &diff.File{Path: fmt.Sprintf("move%d.go", i), Status: diff.StatusRenamed})
		}
		budget := reviewScaleBudgetFor(input, store.IntensityHeavy)
		_, tier := changeScale(input)
		if tier != tc.tier || budget.Tier != tc.tier {
			t.Errorf("%+v: prompt=%q budget=%q", tc, tier, budget.Tier)
		}
		_, err := checkedDirections(budget, []Direction{{Name: "review", Focus: "writes"}}, input.Diff.Reviewed())
		if (err != nil) != (tc.tier == "xlarge") {
			t.Errorf("%+v: single direction error=%v", tc, err)
		}
		fallback, _ := plannerFailure(t.Context(), budget.Tier, errInvalidPlan)
		if fallback != (tc.tier == "small" || tc.tier == "medium") {
			t.Errorf("%+v: format fallback=%t", tc, fallback)
		}
	}
}
