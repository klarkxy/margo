package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

func TestCheckpointRestoredSurveyFitsPlannerRequest(t *testing.T) {
	opts, _, _, _ := legacyFixture(t)
	opts.ContextWindow = 32_000
	common := BuildCommonWithBudget(opts.Input, "en", opts.ContextWindow)
	opts.surveyTaskText = surveyTaskForOpts(common, opts, opts.checklists)
	key := ComputeInputFingerprint(common, opts)
	c := newCheckpointCoordinator(opts.Checkpoints, key, "m", false)
	survey := largeCitedSurvey(common)
	survey.Messages[0].Parts = surveyInitialParts(common, opts.surveyTaskText)
	c.recordSurveyDone(survey, AgentReport{}, opts.surveyTaskText)
	client := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", `{"directions":[{"name":"one","focus":"focus","questions":["check?"]}]}`),
		terminalEvents("", `{"findings":[]}`),
	}}
	opts.Client = client
	_, err := Run(t.Context(), opts)
	if err != nil || len(client.requests) != 2 {
		t.Fatalf("requests=%d err=%v", len(client.requests), err)
	}
	req := client.requests[0]
	if len(req.Messages) != 3 || !strings.Contains(req.Messages[1].Parts[0].Text, survey.Text) ||
		!strings.Contains(req.Messages[2].Parts[0].Text, "plan the review") || agent.EstimatePromptTokens(req.System, req.Tools, req.Messages) >= opts.ContextWindow {
		t.Fatal("planner did not receive a compact survey")
	}
	opts.ContextWindow = 512_000
	if got, compacted := restoredPlannerHistory(opts, common, nil, survey); compacted || len(got) != len(survey.Messages) {
		t.Fatal("unnecessary compaction")
	}
	common.System = strings.Repeat("system ", 400_000)
	if got, _ := restoredPlannerHistory(opts, common, nil, survey); got != nil {
		t.Fatal("system text alone exceeds window")
	}
}

func TestCheckpointCompactPlannerMeasurementDoesNotWarmRawSurvey(t *testing.T) {
	opts, common, _, key := legacyFixture(t)
	opts.ContextWindow = 32_000
	opts.surveyTaskText = "task"
	original := largeCitedSurvey(common)
	s := opts.Checkpoints
	c := newCheckpointCoordinator(s, key, "m", false)
	c.recordSurveyDone(original, AgentReport{Name: "survey"}, "task")
	short, _, ok := c.surveyState(common, opts, nil)
	if !ok || len(short.Messages) >= len(original.Messages) {
		t.Fatal("expected compact planner handoff")
	}
	c.recordDirectionsDone([]Direction{{Name: "checks"}}, nil, AgentReport{Name: "planner"}, plannerCache{warm: true, verifiedInput: 8_000}, true)
	retry := newCheckpointCoordinator(s, key, "m", false)
	plan := retry.directionsState()
	if plan == nil || plan.cache.warm || retry.cp.PlannerFullHistory != nil || retry.cp.PlannerPrefixInput != 0 ||
		len(retry.cp.SurveyMessages) != len(original.Messages) {
		t.Fatal("applied short-prefix measurement to original history or discarded progress")
	}
}

func TestCheckpointFoldedDiffDoesNotReplayDanglingReferences(t *testing.T) {
	old := CommonPrompts{Repository: "repo", Change: "full", DiffBudget: 160000}
	current := CommonPrompts{Repository: "repo", Change: "folded", DiffBudget: 100000, FoldedFiles: map[string]bool{"a.go": true}}
	for _, marker := range []string{"[Same as diff: head lines 1-10]", "[Matches in diff at head lines 1-10]"} {
		survey := largeCitedSurvey(old)
		survey.Messages[2].Parts[0].ToolResult.Content = marker
		cp := Checkpoint{SurveyDone: true, SurveyText: survey.Text, SurveyMessages: survey.Messages, DiffBudget: old.DiffBudget,
			InProgressAgents: map[string]agent.TurnCheckpoint{
				"survey":  {CompletedTurns: 1, Messages: agent.CloneMessagesWithCacheMarks(survey.Messages[:3], nil)},
				"planner": {BaseHistoryLen: len(survey.Messages), CompletedTurns: 1, Messages: append(agent.CloneMessagesWithCacheMarks(survey.Messages, nil), llm.TextMessage("user", "plan"))},
			}}
		full := true
		cp.PlannerFullHistory, cp.PlannerPrefixInput = &full, 16_000
		cp.refreshMessages(current, Options{})
		if !cp.PlannerCold || cp.PlannerFullHistory != nil || cp.PlannerPrefixInput != 0 {
			t.Fatal("reused a planner measurement after the measured prefix was removed")
		}
		if len(cp.SurveyMessages) != 0 || cp.SurveyText == "" || !cp.SurveyDone || len(cp.InProgressAgents) != 1 || cp.InProgressAgents["planner"].CompletedTurns != 1 {
			t.Fatal("folded evidence survived, or unaffected work was dropped")
		}
	}
}

func TestCheckpointWindowShrinkChecksEntirePagedOutput(t *testing.T) {
	opts, common, _, key := legacyFixture(t)
	s := opts.Checkpoints
	first, second, grep := strings.Repeat("A", 26), strings.Repeat("B", 26), strings.Repeat("C", 26)
	cp := Checkpoint{Version: checkpointFormatVersion, Key: key, DiffBudget: 160000, SurveyDone: true, SurveyText: "kept",
		Outputs: map[string]agent.ResultSource{}}
	padding := strings.Repeat("x", 70<<10) + "\n"
	for id, middle := range map[string]string{
		first:  "=== [2/3] ===\na.go (lines 1-20 of 20)\n    1  fake.go (lines 1-5 of 5)\n[Same as diff: head lines 2-20]\n",
		second: "=== [2/3] ===\nb.go (lines 1-20 of 20)\n[Same as diff: head lines 1-20]\n",
		grep:   "File \"a.go\"\n[Matches in diff at head lines 1-20]\n",
	} {
		if err := os.WriteFile(filepath.Join(s.dir, key+"."+id+".tmp"), []byte(padding+middle+padding), 0600); err != nil {
			t.Fatal(err)
		}
		cp.Outputs[id] = agent.ResultSource{Head: opts.Input.Head, Windows: []agent.ReadWindow{{Path: "e.go", First: 1, Bounds: []int{0, 3}}}}
	}
	if err := s.Save(&cp); err != nil {
		t.Fatal(err)
	}
	common.DiffBudget = 100000
	common.FoldedFiles = map[string]bool{"a.go": true}
	c, release := beginCheckpoint(opts, common, key)
	defer release()
	if c == nil || !c.cp.SurveyDone || c.cp.Outputs[second].Unavailable {
		t.Fatal("lost independent work")
	}
	outputs := agent.ResumeOutputs(s.dir, key, opts.Input.Head, c.cp.Outputs)
	defer outputs.CloseKeeping(c.cp.Outputs)
	for _, id := range []string{first, second, grep} {
		args := json.RawMessage(`{"id":"` + id + `"}`)
		_, err := outputs.Call(t.Context(), args)
		if (err == nil) != (id == second) {
			t.Fatalf("unexpected paging for %s: %v", id, err)
		}
		if page, ok := outputs.DeliveredPage(args, `{"body":"xxx"}`); !ok || len(page.Windows) != 1 {
			t.Fatal("lost delivered evidence")
		}
	}
}

func TestCheckpointRejectsOversizedResumeBeforeSeeding(t *testing.T) {
	for _, extra := range []string{"transcript", "system", "tools"} {
		t.Run(extra, func(t *testing.T) {
			key := strings.Repeat("d", 64)
			s := NewCheckpointStore(t.TempDir())
			c := newCheckpointCoordinator(s, key, "m", false)
			cfg := agent.RunConfig{Model: "m", MaxTurns: 10, ContextWindow: 1024}
			body := strings.Repeat("a", 1700)
			switch extra {
			case "transcript":
				body += strings.Repeat("b", 2500)
			case "system":
				cfg.System = strings.Repeat("b", 2200)
			case "tools":
				for range 128 {
					cfg.Tools = append(cfg.Tools, staticReadTool{out: "x"})
				}
			}
			cp := agent.TurnCheckpoint{Model: "m", CompletedTurns: 2, Messages: []llm.Message{llm.TextMessage("user", body)}}
			c.saveTurn("recheck", cp)
			client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "done")}}
			seeded := false
			res, err := c.runAgent(t.Context(), "recheck", client, cfg, []llm.Part{{Text: "fresh"}}, func(cp *agent.TurnCheckpoint) { seeded = cp != nil })
			if err != nil || seeded || res.Stats.Turns != 1 || len(client.requests) != 1 || client.requests[0].Messages[0].Parts[0].Text != "fresh" {
				t.Fatalf("stale resume, seeded=%t stats=%+v err=%v", seeded, res.Stats, err)
			}
			cfg.ContextWindow = 256000
			if turn, _ := c.agentHooks("recheck", cfg); turn == nil {
				t.Fatal("smaller window erased useful progress")
			}
		})
	}
}

func TestCheckpointProviderWindowRejectionOverridesAttemptReminder(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		s := NewCheckpointStore(t.TempDir())
		key := strings.Repeat("a", 64)
		c := newCheckpointCoordinator(s, key, "m", false)
		cfg := agent.RunConfig{Model: "m", MaxTurns: 3, Tools: []agent.Tool{staticReadTool{out: "evidence"}}}
		if deadline {
			cfg.RemainingTime = func() (time.Duration, time.Duration, bool) { return time.Second, time.Minute, true }
		}
		rejected := &llm.HTTPError{StatusCode: 400, Body: "context_length_exceeded"}
		client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			if len(req.Messages) == 1 {
				return toolCallEvents("id", "read_file", `{"path":"a.go"}`), nil
			}
			if req.ToolChoice != llm.ToolChoiceNone {
				t.Error("expected hard reminder")
			}
			return nil, rejected
		}}
		res, err := c.runAgent(t.Context(), "planner", client, cfg, []llm.Part{{Text: "plan"}}, nil)
		if !errors.Is(err, rejected) || res.Stats.StopReason != agent.StopReasonContextWindow {
			t.Fatalf("deadline=%t stats=%+v err=%v", deadline, res.Stats, err)
		}
		if cp, err := s.Load(key); err != nil || cp == nil || len(cp.InProgressAgents) != 0 {
			t.Fatalf("rejected planner survived: %+v %v", cp, err)
		}
	}
}

func TestCheckpointProviderRejectsResume(t *testing.T) {
	for _, failure := range []error{
		&llm.StreamError{Type: "invalid_request_error", Code: "context_length_exceeded", Summary: "too long"},
		&llm.HTTPError{StatusCode: 400, Body: "invalid_request_error/context_length_exceeded: too long"},
		&llm.HTTPError{StatusCode: 400, Body: "prompt is too long: request tokens exceed the limit"},
		&llm.HTTPError{StatusCode: 400, Body: "invalid model parameter"},
		context.DeadlineExceeded,
	} {
		s := NewCheckpointStore(t.TempDir())
		key := strings.Repeat("c", 64)
		c := newCheckpointCoordinator(s, key, "m", false)
		c.saveTurn("survey", agent.TurnCheckpoint{Model: "m", CompletedTurns: 1, Messages: []llm.Message{llm.TextMessage("user", "old")}})
		client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) { return nil, failure }}
		cfg := agent.RunConfig{Model: "m", MaxTurns: 10}
		_, err := c.runAgent(t.Context(), "survey", client, cfg, []llm.Part{{Text: "fresh"}}, nil)
		if !errors.Is(err, failure) {
			t.Fatalf("unexpected error: %v", err)
		}
		restart := !errors.Is(failure, context.DeadlineExceeded) && !strings.Contains(failure.Error(), "invalid model parameter")
		c = newCheckpointCoordinator(s, key, "m", false)
		retry := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "done")}}
		res, err := c.runAgent(t.Context(), "survey", retry, cfg, []llm.Part{{Text: "fresh"}}, nil)
		if err != nil || len(retry.requests) != 1 || (res.Stats.Turns == 1) != restart {
			t.Fatalf("failure=%v stats=%+v err=%v", failure, res.Stats, err)
		}
	}
}

func TestCheckpointInvalidPlannerDoesNotRetireOtherProgress(t *testing.T) {
	s := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("a", 64)
	common := CommonPrompts{Repository: "repo", Change: "diff"}
	current := syntheticSurveyHistory(common, "current survey", "facts")
	old := syntheticSurveyHistory(common, "obsolete survey", "facts")
	c := newCheckpointCoordinator(s, key, "home", false)
	c.recordSurveyDone(agent.Result{Text: "facts", Messages: current}, AgentReport{Name: "survey"}, "current survey")
	c.saveTurn("planner", agent.TurnCheckpoint{Model: "home", BaseHistoryLen: len(old), CompletedTurns: 1,
		Messages: append(old, llm.TextMessage("user", "plan"), llm.TextMessage("assistant", "old work"))})
	c.saveTurn("recheck", agent.TurnCheckpoint{Model: "home", CompletedTurns: 1, Messages: []llm.Message{llm.TextMessage("user", "kept")}})
	cfg := agent.RunConfig{CheckpointModel: "backup", History: current, MaxTurns: 3}
	if got, _ := c.agentHooks("planner", cfg); got != nil {
		t.Fatal("backup adopted a foreign planner")
	}
	if cp, err := s.Load(key); err != nil || cp == nil || cp.InProgressAgents["planner"].CompletedTurns != 1 {
		t.Fatal("backup cleared a foreign planner")
	}
	cfg.CheckpointModel = "home"
	if got, _ := c.agentHooks("planner", cfg); got != nil {
		t.Fatal("reused a planner with a different survey task")
	}
	cp, err := s.Load(key)
	if err != nil || cp == nil || !cp.SurveyDone || len(cp.InProgressAgents) != 1 || cp.InProgressAgents["recheck"].CompletedTurns != 1 {
		t.Fatalf("cleanup crossed the planner boundary: %+v %v", cp, err)
	}
}

func TestCheckpointRebaseRestoresOnlyDeliveredReceiptRange(t *testing.T) {
	common := CommonPrompts{Repository: "repo", Change: "change"}
	prefix := syntheticSurveyHistory(common, "task", "summary")
	call := func(id, name, args string) llm.Message {
		return llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: name, Args: json.RawMessage(args)}}}}
	}
	output := func(id, text string) llm.Message {
		return llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: id, Content: text}}}}
	}
	line := strings.Repeat("guard ", 80)
	original := "caller.go (lines 1-3 of 3)\n    1  hidden first\n    2  " + line + "\n    3  hidden last\n"
	receipt := "[Unchanged in context: caller.go lines 2-2 (of 3 lines) are identical to the earlier read of lines 1-3 above.]\n"
	for _, batch := range []bool{false, true} {
		name, args, text := "read_file", `{"path":"caller.go","start_line":2}`, receipt
		if batch {
			name, args = "read_files", `{"files":[{"path":"caller.go","start_line":2},{"path":"b.go"}]}`
			text = "=== [1/2] ===\n" + receipt + "=== [2/2] ===\nb.go (lines 1-1 of 1)\n    1  another\n"
		}
		turn := &agent.TurnCheckpoint{Model: "m", CompletedTurns: 1, BaseHistoryLen: 4, Messages: []llm.Message{
			prefix[0], call("survey", "read_file", `{"path":"caller.go"}`), output("survey", original), prefix[1],
			llm.TextMessage("user", "task"), call("worker", name, args), output("worker", text),
		}}
		cfg := agent.RunConfig{Model: "m", History: prefix}
		rebased := workerHistoryForRetry(turn, cfg)
		if rebased == nil {
			t.Fatal("restorable receipt rejected")
		}
		got := rebased.Messages[4].Parts[0].ToolResult.Content
		if !strings.Contains(got, line) || strings.Contains(got, "hidden") || strings.Contains(got, "Unchanged in context") || turn.Messages[6].Parts[0].ToolResult.Content != text {
			t.Fatalf("incorrect replay: %q", got)
		}
		var tracker recheckFileReader
		tracker.seedFromResumedTurnCheckpoint(rebased)
		for _, line := range []float64{1, 2, 3} {
			if ((rebuttalEvidence{Path: "caller.go", Line: line}).readPath(tracker.reads) != "") != (line == 2) {
				t.Fatalf("wrong evidence line %v", line)
			}
		}
		if batch && (rebuttalEvidence{Path: "b.go", Line: 1}).readPath(tracker.reads) == "" {
			t.Fatal("lost non-receipt batch section")
		}
		// A different four-message handoff still has to replace the old
		// source. The receipt proves only the original requested lines.
		current := []llm.Message{
			prefix[0], call("new", "read_file", `{"path":"other.go"}`),
			output("new", strings.Replace(original, "caller.go", "other.go", 1)), prefix[1],
		}
		cfg.History = current
		equal := workerHistoryForRetry(turn, cfg)
		if equal == nil || equal.BaseHistoryLen != turn.BaseHistoryLen || equal.Messages[1].Parts[0].ToolUse.ID != "new" ||
			equal.Messages[6].Parts[0].ToolResult.Content != got || turn.Messages[6].Parts[0].ToolResult.Content != text {
			t.Fatal("same-length replacement bypassed receipt reconstruction or modified stored evidence")
		}
		turn.Messages[2] = output("survey", strings.Replace(original, "caller.go", "other.go", 1))
		for _, history := range [][]llm.Message{prefix, current} {
			cfg.History = history
			if workerHistoryForRetry(turn, cfg) != nil {
				t.Fatal("accepted unprovable receipt")
			}
		}
	}
}

func TestCheckpointRestoredPlanBoundsWorkerRequest(t *testing.T) {
	for _, endpoint := range []string{"m", "backup"} {
		t.Run(endpoint, func(t *testing.T) {
			opts, common, _, key := legacyFixture(t)
			task := surveyTaskForOpts(common, opts, opts.checklists)
			summary := "Verify locking. " + strings.Repeat("并发路径需核对。", 6000)
			history := syntheticSurveyHistory(common, task, summary)
			c, release := beginCheckpoint(opts, common, key)
			c.recordSurveyDone(agent.Result{Text: summary, Messages: history}, AgentReport{Name: "survey"}, task)
			c.recordDirectionsDone([]Direction{{Name: "done", Focus: "a.go"}, {Name: "pending", Focus: "x.go"}}, nil, AgentReport{Name: "planner"}, plannerCache{warm: true}, true)
			c.recordReviewerDone("d:1", "reviewer-d1", nil, nil, AgentReport{Name: "reviewer-d1"})
			if endpoint == "m" {
				tail := append(history, llm.TextMessage("user", "review direction 2"), llm.TextMessage("assistant", strings.Repeat("oversized tail", 16000)), llm.TextMessage("user", "old turn"))
				c.saveTurn("reviewer-d2", agent.TurnCheckpoint{Model: "m", CompletedTurns: 1, BaseHistoryLen: 2, Messages: tail})
			}
			release()
			opts.ContextWindow, opts.Model = 32_000, endpoint
			current := BuildCommonWithBudget(opts.Input, opts.Language, opts.ContextWindow)
			client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
			opts.Client = client
			_, err := Run(t.Context(), opts)
			if err != nil || len(client.requests) != 1 {
				t.Fatalf("want only pending worker, requests=%d err=%v", len(client.requests), err)
			}
			req := client.requests[0]
			if got := agent.EstimatePromptTokens(req.System, req.Tools, req.Messages); got >= opts.ContextWindow*7/8 {
				t.Fatalf("worker sent %d tokens into a %d window", got, opts.ContextWindow)
			}
			if len(req.Messages) != 3 || req.Messages[0].Parts[0].Text != current.Repository || req.Messages[0].Parts[1].Text != current.Change || !strings.Contains(req.Messages[2].Parts[0].Text, "review direction 2") {
				t.Fatal("lost prefix, replayed rejected worker or repeated a completed stage")
			}
			got := req.Messages[1].Parts[0].Text
			if !utf8.ValidString(got) || !strings.HasPrefix(got, "Verify locking.") || !strings.Contains(got, "shortened") {
				t.Fatal("worker did not receive an explicitly bounded summary")
			}
		})
	}
}

func TestCheckpointRestoredWorkerFitsSlotAndLeavesSharedHistoryIntact(t *testing.T) {
	common := CommonPrompts{Repository: "repo", Change: "change"}
	summary := strings.Repeat("原文", 1000)
	history := syntheticSurveyHistory(common, "survey task", summary)
	opts := Options{ContextWindow: 128000, FailoverIncomplete: true, restoredSurvey: &agent.Result{Text: summary, Messages: history}}
	initial := []llm.Part{{Kind: llm.PartText, Text: strings.Repeat("task", 200)}}
	cfg := agent.RunConfig{ContextWindow: 2500, History: history, System: strings.Repeat("sys ", 300), Tools: []agent.Tool{staticReadTool{out: "example"}}}
	if err := opts.fitRestoredWorker(&cfg, initial); err != nil {
		t.Fatal(err)
	}
	if !cfg.PromptFits(append(cfg.History, llm.Message{Role: "user", Parts: initial})) || cfg.History[1].Parts[0].Text == summary || history[1].Parts[0].Text != summary {
		t.Fatal("used the home window, omitted the live task, or mutated shared history")
	}
	cfg.History = history
	cfg.System = strings.Repeat("system", 5000)
	if err := opts.fitRestoredWorker(&cfg, initial); !errors.Is(err, errWorkerWindow) || !opts.shouldRetryIncomplete(err) {
		t.Fatalf("unshrinkable worker should permit failover: %v", err)
	}
}

func TestCheckpointRestoredRecheckRejectsImpossibleSlotBeforeSending(t *testing.T) {
	opts, common, _, _ := legacyFixture(t)
	opts.Input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
	history := syntheticSurveyHistory(common, "survey", "summary")
	client := &sequenceStreamer{}
	opts.Client = client
	opts.restoredSurvey = &agent.Result{Text: "summary", Messages: history}
	opts.ContextWindow = 128
	result := runRecheckWithCheckpoint(t.Context(), opts, common, nil, &Artifacts{}, nil, nil, func(string, llm.Usage) {}, func(Endpoint) []llm.Message { return history })
	if !errors.Is(result.err, errWorkerWindow) || len(client.requests) != 0 {
		t.Fatalf("requests=%d err=%v", len(client.requests), result.err)
	}
}
