package review

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func makeDiffInput(t *testing.T, filesCount, linesPerFile int) *source.ReviewInput {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	files := make([]*diff.File, 0, filesCount)
	for i := 0; i < filesCount; i++ {
		name := fmt.Sprintf("f%d.go", i+1)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("package p\nfunc fn() {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, &diff.File{
			Path:   name,
			Status: diff.StatusModified,
			Added:  linesPerFile,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 2,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, Text: "package p", HeadLine: 1},
					{Kind: diff.LineAdded, Text: "func fn() {}", HeadLine: 2},
				},
			}},
		})
	}
	return &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Diff:    &diff.Set{Files: files},
	}
}

func TestStageTieredDefaultEffortAndExplicitOverrides(t *testing.T) {
	if got := defaultStageEffort(stageConservativeFilter, store.IntensityHeavy); got != "low" {
		t.Fatalf("conservative-filter default effort = %q, want low", got)
	}

	runCase := func(t *testing.T, effort, intensity string, wantSurvey, wantPlanner, wantReviewer, wantRecheck, wantFilter string) {
		t.Helper()
		input := makeDiffInput(t, 1, 10)
		input.Prior = []source.PriorFinding{{Finding: findingForTest("prior-1")}}

		var mu sync.Mutex
		seen := map[string]string{}
		streamer := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			last := req.Messages[len(req.Messages)-1]
			task := ""
			for _, p := range last.Parts {
				task += p.Text
			}
			mu.Lock()
			switch {
			case strings.Contains(task, "# Your task: survey the change"):
				seen["survey"] = req.Effort
				mu.Unlock()
				return terminalEvents("", "1. Purpose: test.\n2. Facts: f1.go:1.\n3. Open questions: none.")
			case strings.Contains(task, "# Next task: plan the review"):
				seen["planner"] = req.Effort
				mu.Unlock()
				return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"core","focus":"check f1.go","questions":["ok?"]}]}`)
			case strings.Contains(task, "# Next task: review direction"):
				seen["reviewer"] = req.Effort
				mu.Unlock()
				return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"f1.go","start_line":1,"end_line":1,"title":"bug","scenario":"fails","evidence":[{"path":"f1.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`)
			case strings.Contains(task, "conservative secondary verification filter"):
				seen["filter"] = req.Effort
				mu.Unlock()
				return terminalEvents("", `{"analysis":[{"id":"c1","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"valid"}],"comment_ids":[]}`)
			default:
				seen["recheck"] = req.Effort
				mu.Unlock()
				return terminalEvents("", `{"rechecks":[{"id":"prior-1","status":"open","note":"still open"}]}`)
			}
		}}

		res, err := Run(t.Context(), Options{
			Input:       input,
			Client:      streamer,
			Model:       "fake",
			Effort:      effort,
			Intensity:   intensity,
			Language:    "en",
			Experiments: Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("Run failed: %v (failures=%+v)", err, res.Failures)
		}
		checks := map[string]string{
			"survey":   wantSurvey,
			"planner":  wantPlanner,
			"reviewer": wantReviewer,
			"recheck":  wantRecheck,
			"filter":   wantFilter,
		}
		for stage, want := range checks {
			if got := seen[stage]; got != want {
				t.Errorf("stage %s effort = %q, want %q (all=%v)", stage, got, want, seen)
			}
		}
	}

	t.Run("planner and reviewers default to medium and warm-history filter aligns", func(t *testing.T) {
		runCase(t, "", "", "low", "medium", "medium", "medium", "medium")
	})
	t.Run("heavy raises reviewer, recheck, and warm-history filter effort while planner stays medium", func(t *testing.T) {
		runCase(t, "", store.IntensityHeavy, "low", "medium", "high", "high", "high")
	})
	t.Run("explicit effort override is preserved across review stages including warm-history filter", func(t *testing.T) {
		runCase(t, "high", store.IntensityLight, "high", "high", "high", "high", "high")
	})
	t.Run("explicit low effort override is preserved even under heavy intensity", func(t *testing.T) {
		runCase(t, "low", store.IntensityHeavy, "low", "low", "low", "low", "low")
	})
	if got := effectiveFilterEffort("high"); got != "low" {
		t.Fatalf("effectiveFilterEffort(high) = %q, want low", got)
	}
}

func TestDiffScaleAdaptiveCapsAndIntensityScaling(t *testing.T) {
	small := makeDiffInput(t, 2, 30)   // 2 files, 60 lines
	medium := makeDiffInput(t, 5, 50)  // 5 files, 250 lines
	large := makeDiffInput(t, 12, 60)  // 12 files, 720 lines
	xlarge := makeDiffInput(t, 30, 60) // 30 files, 1800 lines

	bSmall := reviewScaleBudgetFor(small, "")
	bMed := reviewScaleBudgetFor(medium, "")
	bLarge := reviewScaleBudgetFor(large, "")
	bXLarge := reviewScaleBudgetFor(xlarge, "")

	if bSmall.Tier != "small" {
		t.Fatalf("small budget not tight enough: %+v", bSmall)
	}
	if bMed.Tier != "medium" || bMed.SoftOutputTokenLimit <= bSmall.SoftOutputTokenLimit {
		t.Fatalf("medium budget should exceed small: small=%+v med=%+v", bSmall, bMed)
	}
	if bLarge.Tier != "large" || bLarge.SoftOutputTokenLimit <= bMed.SoftOutputTokenLimit {
		t.Fatalf("large budget should exceed medium: med=%+v large=%+v", bMed, bLarge)
	}
	if bXLarge.Tier != "xlarge" || bXLarge.SoftOutputTokenLimit <= bLarge.SoftOutputTokenLimit {
		t.Fatalf("xlarge budget should exceed large: large=%+v xlarge=%+v", bLarge, bXLarge)
	}

	bSmallHeavy := reviewScaleBudgetFor(small, store.IntensityHeavy)
	if bSmallHeavy.SoftOutputTokenLimit <= bSmall.SoftOutputTokenLimit {
		t.Fatalf("heavy intensity should relax small caps: default=%+v heavy=%+v", bSmall, bSmallHeavy)
	}
	bXLargeHeavy := reviewScaleBudgetFor(xlarge, store.IntensityHeavy)
	if bXLargeHeavy.SoftOutputTokenLimit != 220_000 {
		t.Fatalf("heavy xlarge budget = %+v, want 220000", bXLargeHeavy)
	}

	// Verify L3 prompts carry turn caps and change tier without direction caps while L0-L2 stay byte-identical.
	common := BuildCommon(small, "en")
	survPrompt := SurveyTask(small, "en")
	planPrompt := PlanTask(small, "en")
	dirPrompt := DirectionTaskForInput(small, []Direction{{Name: "d1", Focus: "f1.go", Questions: []string{"ok?"}}}, 1, "en")
	if !strings.Contains(survPrompt, "The ceiling is 8 model turns.") {
		t.Fatalf("survey prompt missing tier-scaled turn cap:\n%s", survPrompt)
	}
	if !strings.Contains(planPrompt, "(small).") {
		t.Fatalf("plan prompt missing change tier:\n%s", planPrompt)
	}
	if strings.Contains(planPrompt, "Return at most") || strings.Contains(planPrompt, "Aim for") {
		t.Fatalf("plan prompt must not contain a direction cap or numeric range:\n%s", planPrompt)
	}
	if !strings.Contains(dirPrompt, "after turn 10 and every 5 turns") || strings.Contains(dirPrompt, "You have up to") {
		t.Fatalf("unexpected direction reminder schedule:\n%s", dirPrompt)
	}
	for name, prefix := range map[string]string{"L0": common.System, "L1": common.Repository, "L2": common.Change} {
		if strings.Contains(prefix, "Return at most") || strings.Contains(prefix, "model turns") {
			t.Fatalf("%s must not contain L3 adaptive cap text", name)
		}
	}
}

func TestPlannerEnforcesTierDirectionCapAndPreservesOverride(t *testing.T) {
	input := makeDiffInput(t, 1, 20)
	const overrideDirections = 16
	t.Run("default tier cap rejects excessive fanout", func(t *testing.T) {
		var plannerCalls atomic.Int32
		streamer := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			last := req.Messages[len(req.Messages)-1]
			task := ""
			for _, p := range last.Parts {
				task += p.Text
			}
			switch {
			case strings.Contains(task, "# Your task: survey the change"):
				return terminalEvents("", "1. Purpose: test.\n2. Facts: f1.go:1.\n3. Open questions: none.")
			case strings.Contains(task, "# Next task: plan the review"), strings.Contains(task, "could not be used"):
				if plannerCalls.Add(1) == 1 {
					return terminalEvents("", directionsJSON(5))
				}
				return terminalEvents("", directionsJSON(2))
			default:
				return terminalEvents("", `{"findings":[]}`)
			}
		}}

		res, err := Run(t.Context(), Options{
			Input:    input,
			Client:   streamer,
			Model:    "fake",
			Language: "en",
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if plannerCalls.Load() != 2 {
			t.Fatalf("plannerCalls = %d, want 2 (1 rejection + 1 capped retry)", plannerCalls.Load())
		}
		if res.Manifest == nil || len(res.Manifest.Coverage.CompletedDirections) != 2 {
			t.Fatalf("completed directions = %d, want 2", len(res.Manifest.Coverage.CompletedDirections))
		}
	})

	t.Run("explicit MaxDirections override is respected", func(t *testing.T) {
		var plannerCalls atomic.Int32
		streamer := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			last := req.Messages[len(req.Messages)-1]
			task := ""
			for _, p := range last.Parts {
				task += p.Text
			}
			switch {
			case strings.Contains(task, "# Your task: survey the change"):
				return terminalEvents("", "1. Purpose: test.\n2. Facts: f1.go:1.\n3. Open questions: none.")
			case strings.Contains(task, "# Next task: plan the review"), strings.Contains(task, "could not be used"):
				plannerCalls.Add(1)
				return terminalEvents("", directionsJSON(overrideDirections))
			default:
				return terminalEvents("", `{"findings":[]}`)
			}
		}}

		res, err := Run(t.Context(), Options{
			Input:         input,
			Client:        streamer,
			Model:         "fake",
			Language:      "en",
			MaxDirections: overrideDirections,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if plannerCalls.Load() != 1 {
			t.Fatalf("plannerCalls = %d, want 1", plannerCalls.Load())
		}
		planner := agentReportByName(t, res, "planner")
		if planner.Stats.FormatRetries != 0 {
			t.Fatalf("planner FormatRetries = %d, want 0", planner.Stats.FormatRetries)
		}
		if res.Manifest == nil || len(res.Manifest.Coverage.CompletedDirections) != overrideDirections {
			t.Fatalf("completed directions = %d, want %d", len(res.Manifest.Coverage.CompletedDirections), overrideDirections)
		}
	})
}

func TestSoftOutputBudgetTriggersGracefulDirectionWrapUp(t *testing.T) {
	input := makeDiffInput(t, 1, 10)
	var sawWrapUp atomic.Bool
	var dirTurns atomic.Int32
	streamer := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		isPlanner := false
		isDirection := false
		hasWrapUp := false
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if strings.Contains(p.Text, "# Next task: plan the review") {
					isPlanner = true
				}
				if strings.Contains(p.Text, "# Next task: review direction") {
					isDirection = true
				}
				if strings.Contains(p.Text, "approaching its output-token budget") {
					hasWrapUp = true
				}
				if p.ToolResult != nil && strings.Contains(p.ToolResult.Content, "approaching its output-token budget") {
					hasWrapUp = true
				}
			}
		}
		switch {
		case isPlanner:
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"core","focus":"check f1.go","questions":["ok?"]}]}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 300}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}
		case isDirection:
			turn := dirTurns.Add(1)
			if hasWrapUp {
				sawWrapUp.Store(true)
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"findings":[{"kind":"bug","severity":"error","path":"f1.go","start_line":1,"end_line":1,"title":"wrapped finding","scenario":"real bug","evidence":[{"path":"f1.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 50}},
					{Kind: llm.EventDone, StopReason: "end_turn"},
				}
			}
			if turn == 1 {
				// Push cumulative output tokens past 75% of SoftOutputTokenBudget (1000): 400+300+100 = 800 >= 750.
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"f1.go"}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 100}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}
			}
			return terminalEvents("", `{"findings":[]}`)
		default:
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "1. Purpose: test.\n2. Facts: f1.go:1.\n3. Open questions: check f1.go."},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 400}},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:                 input,
		Client:                streamer,
		Model:                 "fake",
		Language:              "en",
		SoftOutputTokenBudget: 1000,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !sawWrapUp.Load() {
		t.Fatal("direction reviewer did not receive soft output-token wrap-up signal")
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "wrapped finding" {
		t.Fatalf("expected wrapped finding to be preserved cleanly, got %+v", res.Findings)
	}
	d1 := agentReportByName(t, res, "reviewer-d1")
	if d1.Stats.LimitReminderFired {
		t.Fatalf("soft wrap-up should not trip hard LimitReminderFired: %+v", d1.Stats)
	}
}

type partialCancelStreamer struct {
	d1Done chan struct{}
	once   sync.Once
}

func (s *partialCancelStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	switch {
	case strings.Contains(text, "# Next task: plan the review"):
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"fast","focus":"check f1.go","questions":["q1?"]},{"name":"slow","focus":"check f2.go","questions":["q2?"]}]}`) {
				if !yield(ev, nil) {
					return
				}
			}
		}
	case strings.Contains(text, "review direction 1"):
		return func(yield func(llm.Event, error) bool) {
			defer s.once.Do(func() { close(s.d1Done) })
			out := `{"findings":[{"kind":"bug","severity":"error","path":"f1.go","start_line":1,"end_line":1,"title":"preserved bug","scenario":"real issue","evidence":[{"path":"f1.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`
			for _, ev := range terminalEvents("", out) {
				if !yield(ev, nil) {
					return
				}
			}
		}
	case strings.Contains(text, "review direction 2"):
		return func(yield func(llm.Event, error) bool) {
			<-ctx.Done()
			yield(llm.Event{}, ctx.Err())
		}
	default:
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range terminalEvents("", "1. Purpose: test.\n2. Facts: f1.go:1.\n3. Open questions: check.") {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}

func TestPartialFindingsPreservedOnParentCancelAndDeadline(t *testing.T) {
	t.Run("parent cancel preserves completed direction findings alongside error", func(t *testing.T) {
		input := makeDiffInput(t, 2, 10)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st := &partialCancelStreamer{d1Done: make(chan struct{})}
		go func() {
			select {
			case <-st.d1Done:
				time.Sleep(25 * time.Millisecond)
				cancel()
			case <-time.After(5 * time.Second):
				cancel()
			}
		}()
		res, err := Run(ctx, Options{
			Input:    input,
			Client:   st,
			Model:    "fake",
			Language: "en",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(res.Findings) != 1 || res.Findings[0].Title != "preserved bug" {
			t.Fatalf("completed direction findings lost on parent cancel: %+v", res.Findings)
		}
		if len(res.IncompleteDirections) != 1 || res.IncompleteDirections[0] != "2. slow" {
			t.Fatalf("IncompleteDirections = %v, want [2. slow]", res.IncompleteDirections)
		}
		if !strings.Contains(strings.Join(res.Warnings, "\n"), "preserved findings from 1 completed direction") {
			t.Fatalf("missing partial-preservation warning: %v", res.Warnings)
		}
	})

	t.Run("parent deadline exceeded preserves completed direction findings alongside error", func(t *testing.T) {
		input := makeDiffInput(t, 2, 10)
		ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
		defer cancel()
		st := &partialCancelStreamer{d1Done: make(chan struct{})}
		res, err := Run(ctx, Options{
			Input:    input,
			Client:   st,
			Model:    "fake",
			Language: "en",
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if !res.TimedOut {
			t.Fatal("expected TimedOut=true on parent DeadlineExceeded")
		}
		if len(res.Findings) != 1 || res.Findings[0].Title != "preserved bug" {
			t.Fatalf("completed direction findings lost on deadline: %+v", res.Findings)
		}
		if len(res.IncompleteDirections) != 1 || res.IncompleteDirections[0] != "2. slow" {
			t.Fatalf("IncompleteDirections = %v, want [2. slow]", res.IncompleteDirections)
		}
		if !strings.Contains(strings.Join(res.Warnings, "\n"), "preserved findings from 1 completed direction") {
			t.Fatalf("missing partial-preservation warning: %v", res.Warnings)
		}
	})

	t.Run("budget timeout with RetryIncomplete preserves completed direction findings alongside IncompleteRetryableError", func(t *testing.T) {
		input := makeDiffInput(t, 2, 10)
		st := &partialCancelStreamer{d1Done: make(chan struct{})}
		res, err := Run(context.Background(), Options{
			Input:           input,
			Client:          st,
			Model:           "fake",
			Language:        "en",
			Timeout:         200 * time.Millisecond,
			RetryIncomplete: true,
		})
		var inc *IncompleteRetryableError
		if !errors.As(err, &inc) {
			t.Fatalf("err = %v, want *IncompleteRetryableError", err)
		}
		if !res.TimedOut {
			t.Fatal("expected TimedOut=true")
		}
		if len(res.Findings) != 1 || res.Findings[0].Title != "preserved bug" {
			t.Fatalf("completed direction findings lost on retryable timeout: %+v", res.Findings)
		}
		if len(res.IncompleteDirections) != 1 || res.IncompleteDirections[0] != "2. slow" {
			t.Fatalf("IncompleteDirections = %v, want [2. slow]", res.IncompleteDirections)
		}
	})

	t.Run("cancel after all directions finish omits zero-incomplete phrasing", func(t *testing.T) {
		input := makeDiffInput(t, 1, 10)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dirDone := make(chan struct{})
		var dirOnce sync.Once
		st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			last := req.Messages[len(req.Messages)-1]
			task := ""
			for _, p := range last.Parts {
				task += p.Text
			}
			switch {
			case strings.Contains(task, "# Your task: survey the change"):
				return terminalEvents("", "1. Purpose: test.\n2. Facts: f1.go:1.\n3. Open questions: none.")
			case strings.Contains(task, "# Next task: plan the review"):
				return terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"issue","direction":""},"directions":[{"name":"only","focus":"check f1.go","questions":["q1?"]}]}`)
			default:
				return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"f1.go","start_line":1,"end_line":1,"title":"completed bug","scenario":"real issue","evidence":[{"path":"f1.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`)
			}
		}}
		res, err := Run(ctx, Options{
			Input:    input,
			Client:   st,
			Model:    "fake",
			Language: "en",
			Progress: func(stage string) {
				if stage == "directions 1/1" {
					dirOnce.Do(func() { close(dirDone) })
				}
			},
			RefreshPrior: func(context.Context) ([]source.PriorFinding, error) {
				<-dirDone
				cancel()
				return nil, nil
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(res.Findings) != 1 || res.Findings[0].Title != "completed bug" {
			t.Fatalf("expected completed finding preserved, got %+v", res.Findings)
		}
		if len(res.IncompleteDirections) != 0 {
			t.Fatalf("IncompleteDirections = %v, want empty", res.IncompleteDirections)
		}
		joined := strings.Join(res.Warnings, "\n")
		if strings.Contains(joined, "0 incomplete") {
			t.Fatalf("warning must not say (0 incomplete): %v", res.Warnings)
		}
		if !strings.Contains(joined, "after all 1 direction finished") {
			t.Fatalf("unexpected follow-up interruption warning: %v", res.Warnings)
		}
	})
}

func TestSoftTurnBudgetTriggersGracefulWrapUpBeforeHardTruncation(t *testing.T) {
	input := makeDiffInput(t, 1, 10)
	var sawTurnWrapUp atomic.Bool
	var dirTurns atomic.Int32
	streamer := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		isPlanner := false
		isDirection := false
		hasTurnWrapUp := false
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if strings.Contains(p.Text, "# Next task: plan the review") {
					isPlanner = true
				}
				if strings.Contains(p.Text, "# Next task: review direction") {
					isDirection = true
				}
				if strings.Contains(p.Text, reviewerTurnMessage) {
					hasTurnWrapUp = true
				}
				if p.ToolResult != nil && strings.Contains(p.ToolResult.Content, reviewerTurnMessage) {
					hasTurnWrapUp = true
				}
			}
		}
		switch {
		case isPlanner:
			return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"core","focus":"check f1.go","questions":["ok?"]}]}`)
		case isDirection:
			turn := dirTurns.Add(1)
			if hasTurnWrapUp {
				sawTurnWrapUp.Store(true)
				return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"f1.go","start_line":1,"end_line":1,"title":"turn-wrapped finding","scenario":"real issue","evidence":[{"path":"f1.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`)
			}
			// Keep calling read_file on each turn until soft turn wrap-up fires at turn 10.
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: fmt.Sprintf("c%d", turn), Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"path":"f1.go"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		default:
			return terminalEvents("", "1. Purpose: test.\n2. Facts: f1.go:1.\n3. Open questions: check f1.go.")
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:                 input,
		Client:                streamer,
		Model:                 "fake",
		Language:              "en",
		SoftOutputTokenBudget: 1_000_000, // ensure turn wrap-up, not token wrap-up, fires
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !sawTurnWrapUp.Load() {
		t.Fatalf("direction reviewer did not receive soft turn-budget wrap-up (dirTurns=%d)", dirTurns.Load())
	}
	if dirTurns.Load() != 11 {
		t.Fatalf("dirTurns = %d, want 11 (10 tool turns plus the final answer)", dirTurns.Load())
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "turn-wrapped finding" {
		t.Fatalf("expected clean wrap-up finding to be preserved, got %+v", res.Findings)
	}
	if len(res.IncompleteDirections) != 0 {
		t.Fatalf("IncompleteDirections = %v, want empty", res.IncompleteDirections)
	}
	d1 := agentReportByName(t, res, "reviewer-d1")
	if d1.Stats.LimitReminderFired {
		t.Fatalf("soft turn wrap-up must not trip hard LimitReminderFired: %+v", d1.Stats)
	}
}
