package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

// A nil response ends the attempt after the last committed turn. A long
// Retry-After makes the local 503 return without an in-turn sleep.
type wrapUpScript struct{ sequenceStreamer }

func (s *wrapUpScript) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	events := s.sequenceStreamer.Stream(ctx, req)
	return func(yield func(llm.Event, error) bool) {
		empty := true
		for ev, err := range events {
			empty = false
			if !yield(ev, err) {
				return
			}
		}
		if empty {
			yield(llm.Event{}, &llm.HTTPError{StatusCode: 503, RetryAfter: 2 * time.Minute})
		}
	}
}

func wrapUpAttempt(t *testing.T, opts Options, responses ...[]llm.Event) ([]llm.Request, Result) {
	t.Helper()
	s := &wrapUpScript{sequenceStreamer{responses: responses}}
	opts.Client = s
	result, err := Run(t.Context(), opts)
	wantFailure := responses[len(responses)-1] == nil
	if (err != nil) != wantFailure || len(s.requests) != len(responses) {
		t.Fatalf("got %d requests, want %d, interruption=%v, err=%v", len(s.requests), len(responses), wantFailure, err)
	}
	return s.requests, result
}

func wrapUpRead(id string, usage llm.Usage) []llm.Event {
	events := toolCallEvents(id, "list_dir", `{"path":"."}`)
	return slices.Insert(events, len(events)-1, llm.Event{Kind: llm.EventUsage, Usage: &usage})
}

func hintCount(req llm.Request, text string) int {
	count := 0
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Kind == llm.PartText && p.Text == text {
				count++
			}
		}
	}
	return count
}

func checkWrapUpPrefix(t *testing.T, base llm.Request, requests ...llm.Request) {
	t.Helper()
	for i, req := range requests {
		if len(req.Messages) == 0 || len(req.Messages[0].Parts) < 2 || req.System != base.System || !reflect.DeepEqual(req.Tools, base.Tools) || !reflect.DeepEqual(req.Messages[0].Parts[:2], base.Messages[0].Parts[:2]) {
			t.Fatalf("request %d changed tools, system or the repository/change prefix", i+1)
		}
	}
}

func TestDirectionWrapUpResumesOutputAndHintsWithoutRebilling(t *testing.T) {
	opts := Options{
		Input: makeDiffInput(t, 1, 20), Model: "home", EndpointModel: "p/home", Plan: "survey",
		Checkpoints: NewCheckpointStore(t.TempDir()), RetryIncomplete: true, SoftOutputTokenBudget: 120_000,
	}
	// The sum of per-request maxima is 47k. Taking the max after
	// aggregating usage would recover only 42k.
	first, initial := wrapUpAttempt(t, opts,
		terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(1)),
		wrapUpRead("one", llm.Usage{Output: 30_000, Reasoning: 25_000}),
		wrapUpRead("two", llm.Usage{Reasoning: 17_000}), nil)
	if hintCount(first[4], directionOutputMessage) != 0 || initial.UsageByAgent["reviewer-d1"] != (llm.Usage{Output: 30_000, Reasoning: 42_000}) {
		t.Fatalf("early reminder or wrong initial usage: %+v", initial.UsageByAgent)
	}
	second, delta := wrapUpAttempt(t, opts, wrapUpRead("three", llm.Usage{Output: 1_000}), nil)
	if hintCount(second[0], directionOutputMessage) != 0 || hintCount(second[1], directionOutputMessage) != 1 {
		t.Fatal("resumed direction did not receive its first output reminder at 48k")
	}
	if delta.Usage != (llm.Usage{Output: 1_000}) || delta.UsageByAgent["reviewer-d1"] != delta.Usage {
		t.Fatalf("prior usage charged again: %+v / %+v", delta.Usage, delta.UsageByAgent)
	}
	third, final := wrapUpAttempt(t, opts, wrapUpRead("four", llm.Usage{Output: 48_000}), terminalEvents("", `{"findings":[]}`))
	// A sent hint remains recorded in the budget, but is not replayed
	// in the inherited transcript or injected a second time.
	for _, req := range third {
		if hintCount(req, directionOutputMessage) != 0 || hintCount(req, defaultSoftBudgetWrapUpMessage) != 0 || req.ToolChoice == llm.ToolChoiceNone {
			t.Fatal("direction output hint duplicated, rebilled globally or disabled tools")
		}
	}
	if final.Usage != (llm.Usage{UncachedInput: 10, Output: 48_002}) || final.UsageByAgent["reviewer-d1"] != final.Usage {
		t.Fatalf("second resume usage=%+v agents=%+v", final.Usage, final.UsageByAgent)
	}
	checkWrapUpPrefix(t, first[0], first...)
	checkWrapUpPrefix(t, first[0], second...)
	checkWrapUpPrefix(t, first[0], third...)
}

func TestDirectionCanceledRetryKeepsBilledBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Resume a committed tool round just below the direction's 48k hint.
	initial := []llm.Part{{Kind: llm.PartText, Text: "review", Cache: true}}
	var saved agent.TurnCheckpoint
	cfg := agent.RunConfig{Model: "home", MaxTurns: 16, OnCheckpoint: func(cp agent.TurnCheckpoint) { saved = cp }}
	first := &wrapUpScript{sequenceStreamer{responses: [][]llm.Event{
		wrapUpRead("first", llm.Usage{Output: 47_000}), nil,
	}}}
	if _, err := agent.Run(t.Context(), first, cfg, initial); err == nil || saved.CompletedTurns != 1 || len(saved.CacheMarks) == 0 {
		t.Fatalf("expected one committed turn: %v", err)
	}
	committed := saved
	cfg.Resume = &committed
	cfg.OnLiveEvent = func(ev agent.LiveEvent) {
		if ev.Kind == agent.LiveEventTurnRetry {
			cancel()
		}
	}
	billed := llm.Usage{UncachedInput: 11, Reasoning: 2_000}
	stream := progressStreamFunc(func(context.Context, llm.Request) iter.Seq2[llm.Event, error] {
		return func(yield func(llm.Event, error) bool) {
			if yield(llm.Event{Kind: llm.EventTextDelta, Text: "partial answer"}, nil) &&
				yield(llm.Event{Kind: llm.EventUsage, Usage: &billed}, nil) {
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 503, RetryAfter: time.Second})
			}
		}
	})
	res, err := agent.Run(ctx, stream, cfg, initial)
	if !errors.Is(err, context.Canceled) || res.Usage != billed {
		t.Fatalf("canceled retry: err=%v delta=%+v", err, res.Usage)
	}
	want := committed
	want.PriorUsage.Add(billed)
	want.BudgetOutputTokens = 49_000
	if !reflect.DeepEqual(saved, want) || committed.PriorBudgetOutput() != 47_000 {
		t.Fatalf("only checkpoint usage should advance: turns=%d usage=%+v budget=%d", saved.CompletedTurns, saved.PriorUsage, saved.PriorBudgetOutput())
	}

	c := newPeerWrapUpCoordinator(t.Context(), peerWrapUpConfig{Total: 1, DirectionOutputBudget: 64_000})
	defer c.Close()
	tracker := newSoftBudgetTracker()
	next := &sequenceStreamer{responses: [][]llm.Event{wrapUpRead("second", llm.Usage{Output: 1}), terminalEvents("", "done")}}
	res, err = agent.Run(t.Context(), next, agent.RunConfig{
		Model: "home", MaxTurns: 16, Resume: &saved, WrapUpSignal: c.Signal(0),
		OnStart:     func(cp *agent.TurnCheckpoint) { c.start(0, cp) },
		OnLiveEvent: c.observe(0, wrapLiveEventWithBudget(nil, tracker)),
	}, initial)
	if err != nil || len(next.requests) != 2 || hintCount(next.requests[1], directionOutputMessage) != 1 ||
		res.Stats.Turns != 3 || tracker.OutputTokens() != 3 || res.Usage != (llm.Usage{UncachedInput: 10, Output: 3}) {
		t.Fatalf("resumed turn: err=%v turns=%d delta=%+v tracker=%d", err, res.Stats.Turns, res.Usage, tracker.OutputTokens())
	}
}

func TestSurveyWrapUpResumesWithoutDuplicateTurnHint(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 20), SurveyTurns: store.TurnLimits{Max: 20}, Model: "home", Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir())}
	var steps [][]llm.Event
	for i := range 10 {
		steps = append(steps, wrapUpRead(string(rune('a'+i)), llm.Usage{Output: 5}))
	}
	first, _ := wrapUpAttempt(t, opts, append(steps, nil)...)
	if hintCount(first[10], surveyTurnMessage) != 1 {
		t.Fatal("missing survey reminder after ten turns")
	}
	middle, _ := wrapUpAttempt(t, opts, append(steps[5:], nil)...)
	for i, req := range middle {
		if hintCount(req, surveyTurnMessage) != 0 || (hintCount(req, surveySecondTurnMessage) == 1) != (i == 5) {
			t.Fatalf("incorrect resumed reminders on turn %d", i+11)
		}
	}
	checkWrapUpPrefix(t, first[0], middle...)
	second, res := wrapUpAttempt(t, opts, wrapUpRead("p", llm.Usage{Output: 7}),
		terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(1)), terminalEvents("", `{"findings":[]}`))
	for _, req := range second[:2] {
		if got := hintCount(req, surveyTurnMessage); got != 0 || hintCount(req, surveySecondTurnMessage) != 0 || req.ToolChoice == llm.ToolChoiceNone {
			t.Fatalf("survey hint count=%d tool choice=%q", got, req.ToolChoice)
		}
	}
	if got := res.UsageByAgent["survey"]; got != (llm.Usage{UncachedInput: 10, Output: 9}) {
		t.Fatalf("survey delta=%+v", got)
	}
	checkWrapUpPrefix(t, first[0], second...)
}

func TestReviewerTurnAndOutputRemindersCanCoincide(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 20), Model: "home", Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir()), RetryIncomplete: true, SoftOutputTokenBudget: 120_000}
	opts.ReviewerTurns = store.ReviewerTurns{FirstReminder: 12, Interval: 3}
	steps := [][]llm.Event{terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(1))}
	for i := range 12 {
		steps = append(steps, wrapUpRead(fmt.Sprintf("read-%d", i), llm.Usage{Output: 4_000}))
	}
	first, _ := wrapUpAttempt(t, opts, append(steps, nil)...)
	failed := first[len(first)-1]
	if hintCount(failed, reviewerTurnMessage) != 1 || hintCount(failed, directionOutputMessage) != 1 {
		t.Fatal("expected both reminders on the interrupted request")
	}
	next, result := wrapUpAttempt(t, opts, wrapUpRead("last", llm.Usage{}), terminalEvents("", `{"findings":[]}`))
	if hintCount(next[1], reviewerTurnMessage) != 0 || hintCount(next[1], directionOutputMessage) != 0 || next[1].ToolChoice == llm.ToolChoiceNone {
		t.Fatal("duplicate reminder on resumed direction")
	}
	if report := agentReportByName(t, result, "reviewer-d1"); report.Stats.Turns != 14 || report.Stats.LimitReminderFired {
		t.Fatal(report.Stats)
	}
	checkWrapUpPrefix(t, first[0], next...)
}

func TestReviewerPeriodicRemindersNeverForceAnAnswer(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 1300), Model: "home", Plan: "survey", Intensity: store.IntensityHeavy, ContextWindow: 256_000, Pool: NewWorkerPool(1)}
	// Serial execution makes the two independent transcripts easy to compare.
	steps := [][]llm.Event{terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(2))}
	const turns = 52
	for k := range 2 {
		for i := range turns - 1 {
			steps = append(steps, wrapUpRead(fmt.Sprintf("read-%d-%d", k, i), llm.Usage{Output: 1_000}))
		}
		steps = append(steps, terminalEvents("", `{"findings":[]}`))
	}
	reqs, res := wrapUpAttempt(t, opts, steps...)
	checkWrapUpPrefix(t, reqs[0], reqs...)
	for _, name := range []string{"reviewer-d1", "reviewer-d2"} {
		report := agentReportByName(t, res, name)
		if report.Stats.Turns != turns || report.Stats.LimitReminderFired || report.Stats.StopReason == agent.StopReasonTurns {
			t.Fatalf("unexpected stop for %s: %+v", name, report.Stats)
		}
	}
	for i, req := range reqs[2:] {
		done := i % turns
		want := 0
		if done >= 10 {
			want = 1 + (done-10)/5
		}
		output := 0
		if done >= 48 {
			output = 1
		}
		if hintCount(req, reviewerTurnMessage) != want || hintCount(req, directionOutputMessage) != output || req.ToolChoice == llm.ToolChoiceNone {
			t.Fatalf("after %d turns: reminders=%d output=%d tools=%q", done, hintCount(req, reviewerTurnMessage), hintCount(req, directionOutputMessage), req.ToolChoice)
		}
	}
}

func TestReviewerCustomIntervalAcrossResume(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 20), Model: "home", Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir()), ReviewerTurns: store.ReviewerTurns{FirstReminder: 3, Interval: 4}}
	common := BuildCommon(opts.Input, "en")
	other := opts
	other.ReviewerTurns.Interval++
	if ComputeInputFingerprint(common, opts) == ComputeInputFingerprint(common, other) {
		t.Fatal("changed interval reused the old checkpoint")
	}
	steps := [][]llm.Event{terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(1))}
	for i := range 46 {
		steps = append(steps, wrapUpRead(fmt.Sprintf("read-%d", i), llm.Usage{Output: 1}))
	}
	first, _ := wrapUpAttempt(t, opts, append(steps, nil)...)
	if got := hintCount(first[len(first)-1], reviewerTurnMessage); got != 11 {
		t.Fatalf("expected 11 reminders up to turn 46, got %d", got)
	}
	next, res := wrapUpAttempt(t, opts, wrapUpRead("read-47", llm.Usage{}), terminalEvents("", `{"findings":[]}`))
	gotJSON, err := json.Marshal(next[0].Messages)
	if err != nil {
		t.Fatalf("marshal resumed messages: %v", err)
	}
	wantJSON, err := json.Marshal(first[len(first)-1].Messages)
	if err != nil {
		t.Fatalf("marshal interrupted messages: %v", err)
	}
	if string(gotJSON) != string(wantJSON) || !reflect.DeepEqual(agent.ExtractCacheMarks(next[0].Messages), agent.ExtractCacheMarks(first[len(first)-1].Messages)) {
		t.Fatal("resumed direction mutated historical reminder prefix")
	}
	if hintCount(next[0], reviewerTurnMessage) != 11 || hintCount(next[1], reviewerTurnMessage) != 12 || next[1].ToolChoice == llm.ToolChoiceNone {
		t.Fatalf("expected 11 preserved historical reminders and turn 47 reminder after resume, got %d and %d",
			hintCount(next[0], reviewerTurnMessage), hintCount(next[1], reviewerTurnMessage))
	}
	if got := agentReportByName(t, res, "reviewer-d1").Stats.Turns; got != 48 {
		t.Fatalf("resumed at wrong turn: %d", got)
	}
	checkWrapUpPrefix(t, first[0], next...)
}

func TestStripLegacyWrapUpPreservesHistoricalTurns(t *testing.T) {
	msgs := []llm.Message{
		llm.TextMessage("user", "task"),
		llm.TextMessage("assistant", "turn 1"),
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "a", Content: "hist"}},
			{Kind: llm.PartText, Text: surveyTurnMessage},
		}},
		llm.TextMessage("assistant", "turn 2"),
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "b", Content: "tail"}},
			{Kind: llm.PartText, Text: directionOutputMessage},
		}},
	}
	stripLegacyWrapUp(msgs)
	if len(msgs[2].Parts) != 2 || msgs[2].Parts[1].Text != surveyTurnMessage {
		t.Fatalf("historical reminder was stripped: %+v", msgs[2].Parts)
	}
	if len(msgs[4].Parts) != 1 || msgs[4].Parts[0].ToolResult.Content != "tail" {
		t.Fatalf("uncommitted trailing reminder was not stripped: %+v", msgs[4].Parts)
	}
}

func TestLegacySurveyCheckpointInfersWrapUpCausesWithoutDuplicateHint(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 20), Model: "home", Language: "en", Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir())}
	common := BuildCommon(opts.Input, opts.Language)
	key := ComputeInputFingerprint(common, opts)

	// Legacy Survey checkpoint (empty WrapUpCauses) with 11 completed turns and
	// a historical surveyTurnMessage preserved on turn 10.
	msgs := []llm.Message{{Role: "user", Parts: surveyInitialParts(common, surveyTaskForOpts(common, opts, nil))}}
	for i := 1; i <= 11; i++ {
		id := fmt.Sprintf("call-%d", i)
		msgs = append(msgs,
			llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: "list_dir", Args: json.RawMessage(`{"path":"."}`)}}}},
		)
		parts := []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: id, Content: "a.go"}}}
		if i == 10 {
			parts = append(parts, llm.Part{Kind: llm.PartText, Text: surveyTurnMessage})
		}
		msgs = append(msgs, llm.Message{Role: "user", Parts: parts})
	}
	if err := opts.Checkpoints.Save(&Checkpoint{
		Key:     key,
		Version: checkpointFormatVersion,
		InProgressAgents: map[string]agent.TurnCheckpoint{
			"survey": {
				Model:          opts.checkpointEndpoint(),
				CompletedTurns: 11,
				BaseHistoryLen: 0,
				Messages:       msgs,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Resume: historical surveyTurnMessage stays intact in turn 10, and inferred
	// WrapUpCauses=["soft_turn"] prevents emitting a duplicate surveyTurnMessage.
	reqs, _ := wrapUpAttempt(t, opts,
		wrapUpRead("call-12", llm.Usage{Output: 5}),
		terminalEvents("", "Survey facts."),
		terminalEvents("", directionsJSON(1)),
		terminalEvents("", `{"findings":[]}`),
	)
	if got := hintCount(reqs[0], surveyTurnMessage); got != 1 {
		t.Fatalf("expected 1 preserved historical surveyTurnMessage on turn 12, got %d", got)
	}
	if got := hintCount(reqs[1], surveyTurnMessage); got != 1 {
		t.Fatalf("legacy checkpoint emitted duplicate surveyTurnMessage on turn 13: got %d", got)
	}

	// Inherited history reminders before baseHistoryLen and plain user messages
	// must never pollute inferred causes.
	withInherited := []llm.Message{
		llm.TextMessage("user", surveyTurnMessage),
		llm.TextMessage("assistant", "survey"),
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "s1", Content: "survey-read"}},
			{Kind: llm.PartText, Text: surveyTurnMessage},
		}},
		llm.TextMessage("assistant", "survey summary"),
		llm.TextMessage("user", "direction task"),
		llm.TextMessage("assistant", "dir-1"),
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "d1", Content: "dir-read"}},
			{Kind: llm.PartText, Text: directionOutputMessage},
		}},
		llm.TextMessage("assistant", "dir-2"),
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "d2", Content: "tail"}},
			{Kind: llm.PartText, Text: surveyTimeMessage},
		}},
	}
	causes := inferLegacyWrapUpCauses(withInherited, 4)
	if !slices.Equal(causes, []string{"soft_output"}) {
		t.Fatalf("inferred causes = %v, want [soft_output]", causes)
	}
}

func TestWrapUpResumeSeedsOnlyAcceptedCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, want string
	}{
		{"same endpoint", "home", directionOutputMessage},
		{"changed endpoint", "other", defaultSoftTimeWrapUpMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPeerWrapUpCoordinator(t.Context(), peerWrapUpConfig{
				Total: 2, DirectionOutputBudget: 64_000, PollInterval: time.Hour,
				RemainingTime: func() (time.Duration, time.Duration, bool) { return time.Minute, 10 * time.Minute, true },
			})
			defer c.Close()
			// Legacy aggregate usage is the best available lower bound. The
			// coordinator must restore previously injected causes before its
			// first evaluation, leaving room for the newly earned output hint.
			cp := &agent.TurnCheckpoint{
				Model: "home", CompletedTurns: 12, PriorUsage: llm.Usage{Reasoning: 47_999},
				Messages:     []llm.Message{llm.TextMessage("user", "task")},
				WrapUpCauses: []string{"soft_time", "soft_turn"},
			}
			tracker := newSoftBudgetTracker()
			s := &sequenceStreamer{responses: [][]llm.Event{
				wrapUpRead("a", llm.Usage{Output: 1}), terminalEvents("", "done"),
			}}
			result, err := agent.Run(t.Context(), s, agent.RunConfig{
				Model: tc.endpoint, Resume: cp, MaxTurns: 16,
				WrapUpSignal: c.Signal(0), OnStart: func(valid *agent.TurnCheckpoint) { c.start(0, valid) },
				OnLiveEvent: c.observe(0, wrapLiveEventWithBudget(nil, tracker)),
			}, []llm.Part{{Kind: llm.PartText, Text: "task"}})
			if err != nil || len(s.requests) != 2 || hintCount(s.requests[1], tc.want) != 1 {
				t.Fatalf("expected %q after the tool turn, requests=%d err=%v", tc.want, len(s.requests), err)
			}
			if tracker.OutputTokens() != 3 || result.Usage.Output != 3 || result.Usage.Reasoning != 0 || len(c.Signal(1)) != 0 {
				t.Fatalf("prior usage escaped worker or affected another worker: tracker=%d delta=%+v", tracker.OutputTokens(), result.Usage)
			}
		})
	}
}

func TestHeavySurveyHardCeilingPreservesWrapUpPrefix(t *testing.T) {
	s := &sequenceStreamer{}
	for i := range 20 {
		s.responses = append(s.responses, wrapUpRead(fmt.Sprintf("survey-%d", i), llm.Usage{Output: 5}))
	}
	res, err := Run(t.Context(), Options{
		Client: s, Input: makeDiffInput(t, 1, 1_300), Model: "home", Plan: "survey", Intensity: store.IntensityHeavy, ContextWindow: 256_000,
	})
	report := agentReportByName(t, res, "survey")
	if err == nil || len(s.requests) != 20 || report.Stats.Turns != 20 || report.Stats.StopReason != agent.StopReasonTurns || !report.Stats.LimitReminderFired {
		t.Fatalf("hard limit: requests=%d stats=%+v err=%v", len(s.requests), report.Stats, err)
	}
	checkWrapUpPrefix(t, s.requests[0], s.requests...)
	for i, req := range s.requests {
		want := 0
		if i >= 10 {
			want = 1
		}
		wantSecond := 0
		if i >= 15 {
			wantSecond = 1
		}
		if hintCount(req, surveyTurnMessage) != want || hintCount(req, surveySecondTurnMessage) != wantSecond || (req.ToolChoice == llm.ToolChoiceNone) != (i >= 18) {
			t.Fatalf("unexpected survey hint or tool choice at turn %d", i+1)
		}
	}
}

func TestHeavySurveyCorrectionAtTurnCeiling(t *testing.T) {
	for _, cutAt := range []int{19, 20} {
		t.Run(fmt.Sprintf("cut at turn %d", cutAt), func(t *testing.T) {
			opts, key := planningCheckpoint(t, 1300)
			opts.ContextWindow = 256_000
			opts.surveyTaskText = "survey"
			opts.Pool = NewWorkerPool(1)
			cp := newCheckpointCoordinator(opts.Checkpoints, key, opts.Model, false)
			s := &sequenceStreamer{}
			for i := 1; i < cutAt; i++ {
				s.responses = append(s.responses, toolCallEvents(fmt.Sprintf("read-%d", i), "read_file", `{"path":"x.go"}`))
			}
			s.responses = append(s.responses, terminalEvents("", cutSurvey), terminalEvents("", completeSurvey))
			opts.Client = s
			common := CommonPrompts{Repository: "repository", Change: "change"}
			res, _, err := runSurvey(t.Context(), opts, common, []agent.Tool{staticReadTool{out: "contents"}}, nil, cp, func(string, llm.Usage) {})
			if len(s.requests) != 20 || res.Stats.Turns != 20 || res.Stats.StopReason != agent.StopReasonTurns || !res.Stats.LimitReminderFired {
				t.Fatalf("survey ceiling: calls=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
			}
			for _, req := range s.requests[18:] {
				if req.ToolChoice != llm.ToolChoiceNone || hintCount(req, surveyTurnMessage) != 1 {
					t.Fatal("hard wrap-up re-enabled tools or lost the soft reminder")
				}
			}
			if cutAt == 19 {
				last := s.requests[19]
				if err != nil || res.Text != completeSurvey || res.Stats.FormatRetries != 1 ||
					hintCount(last, surveyCompletionTask) != 1 || last.MaxTokens <= 0 {
					t.Fatalf("missing bounded correction: stats=%+v err=%v", res.Stats, err)
				}
				return
			}
			var retry *IncompleteRetryableError
			if !errors.As(err, &retry) || !errors.Is(err, errIncompleteSurvey) || res.Stats.FormatRetries != 0 {
				t.Fatalf("expected retryable survey failure: stats=%+v err=%v", res.Stats, err)
			}
			restored := newCheckpointCoordinator(opts.Checkpoints, key, opts.Model, false)
			if _, exists := restored.cp.InProgressAgents["survey"]; exists {
				t.Fatal("exhausted survey was not retired")
			}
			if prior, _ := restored.agentHooks("survey", agent.RunConfig{Model: opts.Model, MaxTurns: 20}); prior != nil {
				t.Fatal("resumed the exhausted survey")
			}
		})
	}
}

func truncatedWrapUpReply() []llm.Event {
	events := terminalEvents("", "partial")
	events[len(events)-1].StopReason = "length"
	return events
}

func TestSurveyRestartAfterDisabledToolsExhausted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    []llm.Event
		refusals int
	}{
		{"context", wrapUpRead("large", llm.Usage{UncachedInput: 127_000}), 3},
		{"completion", wrapUpRead("before-cut", llm.Usage{Output: 3}), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{Input: makeDiffInput(t, 1, 20), Model: "home", Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir()), ContextWindow: 256_000}
			s := &sequenceStreamer{responses: [][]llm.Event{tc.first}}
			if tc.name == "completion" {
				s.responses = append(s.responses, truncatedWrapUpReply())
			}
			for i := range tc.refusals {
				s.responses = append(s.responses, wrapUpRead(fmt.Sprintf("refused-%d", i), llm.Usage{}))
			}
			opts.Client = s
			_, err := Run(t.Context(), opts)
			if len(s.requests) != len(s.responses) || s.requests[len(s.requests)-1].ToolChoice != llm.ToolChoiceNone {
				t.Fatalf("unexpected survey requests: got %d, want %d, err=%v", len(s.requests), len(s.responses), err)
			}
			var disabled *agent.DisabledToolsError
			var retry *IncompleteRetryableError
			if tc.name == "completion" {
				if !errors.As(err, &retry) || !errors.Is(err, errIncompleteSurvey) {
					t.Fatalf("expected a retryable incomplete survey, got %v", err)
				}
			} else if !errors.As(err, &disabled) || disabled.Reason != agent.StopReasonContextWindow {
				t.Fatalf("expected exhausted context wrap-up, got %v", err)
			}
			// The next attempt gets a fresh hard wrap-up allowance. After
			// one refusal it can still repair a cut-off answer exactly once.
			next, result := wrapUpAttempt(t, opts, wrapUpRead("fresh", llm.Usage{UncachedInput: 127_000}),
				wrapUpRead("refused-once", llm.Usage{}), truncatedWrapUpReply(),
				terminalEvents("", completeSurvey), terminalEvents("", directionsJSON(1)), terminalEvents("", `{"findings":[]}`))
			stats := agentReportByName(t, result, "survey").Stats
			if next[0].ToolChoice == llm.ToolChoiceNone || !reflect.DeepEqual(next[0].Messages, s.requests[0].Messages) ||
				next[1].ToolChoice != llm.ToolChoiceNone || next[2].ToolChoice != llm.ToolChoiceNone || next[3].ToolChoice != llm.ToolChoiceNone ||
				stats.Turns != 4 || stats.FormatRetries != 1 || stats.StopReason != agent.StopReasonContextWindow {
				t.Fatal("replayed exhausted survey progress")
			}
		})
	}
}

func TestPlannerRestartsAfterLastTurnRefusal(t *testing.T) {
	const key = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	store := NewCheckpointStore(t.TempDir())
	opts := Options{Input: makeDiffInput(t, 1, 20), Model: "home", ContextWindow: 256_000}
	survey := agent.Result{Messages: []llm.Message{
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "repo"}, {Kind: llm.PartText, Text: "change"}, {Kind: llm.PartText, Text: "task"}}},
		llm.TextMessage("assistant", "survey"),
	}}
	run := func(s agent.Streamer) (AgentReport, error) {
		opts.Client = s
		cp := newCheckpointCoordinator(store, key, opts.Model, false)
		_, _, report, _, _, err := runPlanner(t.Context(), opts, CommonPrompts{}, survey, opts.Input.Diff.Reviewed(), nil, nil, cp, func(string, llm.Usage) {})
		return report, err
	}
	// The first tool turn already sets StopReasonTurns. A provider
	// interruption still leaves two turns in the planner's allowance.
	first := &wrapUpScript{sequenceStreamer{responses: [][]llm.Event{wrapUpRead("tool", llm.Usage{Output: 1}), nil}}}
	if report, err := run(first); err == nil || report.Stats.StopReason != agent.StopReasonTurns || len(first.requests) != 2 {
		t.Fatalf("expected an interrupted planner: %+v, %v", report.Stats, err)
	}
	// Two refusals now exhaust the planner before a third refusal.
	last := &sequenceStreamer{responses: [][]llm.Event{wrapUpRead("a", llm.Usage{}), wrapUpRead("b", llm.Usage{})}}
	if report, err := run(last); !errors.Is(err, agent.ErrTurnLimit) || report.Stats.Turns != 3 || len(last.requests) != 2 {
		t.Fatalf("expected two remaining turns: requests=%d stats=%+v err=%v", len(last.requests), report.Stats, err)
	}
	cp := newCheckpointCoordinator(store, key, opts.Model, false)
	if saved, _ := cp.agentHooks("planner", agent.RunConfig{History: survey.Messages, Model: opts.Model, MaxTurns: 3}); saved != nil {
		t.Error("terminal planner progress was not retired")
	}

	// Older checkpoints can already contain the final allowed turn.
	_, save := cp.agentHooks("planner", agent.RunConfig{History: survey.Messages, Model: opts.Model, MaxTurns: 3})
	save(agent.TurnCheckpoint{Model: opts.Model, BaseHistoryLen: len(survey.Messages), CompletedTurns: 3,
		Messages: last.requests[1].Messages, LimitReminderActive: true, StopReason: agent.StopReasonTurns})
	next := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", directionsJSON(1))}}
	report, err := run(next)
	if err != nil || report.Stats.Turns != 1 || len(next.requests) != 1 || next.requests[0].ToolChoice == llm.ToolChoiceNone ||
		!reflect.DeepEqual(next.requests[0].Messages, first.requests[0].Messages) {
		t.Fatalf("failed to restart planner with survey history: stats=%+v err=%v", report.Stats, err)
	}
}

func TestRecheckRestartsAfterExhaustingDisabledToolRequests(t *testing.T) {
	const key = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	store := NewCheckpointStore(t.TempDir())
	opts := Options{Input: recheckOnlyInput(t), Model: "home", ContextWindow: 256_000}
	run := func(s *sequenceStreamer) recheckOutcome {
		opts.Client = s
		cp := newCheckpointCoordinator(store, key, opts.Model, false)
		return runRecheckWithCheckpoint(t.Context(), opts, CommonPrompts{}, nil, nil, cp, nil, func(string, llm.Usage) {}, nil)
	}
	first := &sequenceStreamer{responses: [][]llm.Event{truncatedWrapUpReply()}}
	for i := range 3 {
		first.responses = append(first.responses, wrapUpRead(fmt.Sprintf("refused-%d", i), llm.Usage{}))
	}
	var exhausted *agent.DisabledToolsError
	if out := run(first); !errors.As(out.err, &exhausted) || len(first.requests) != 4 {
		t.Fatalf("expected a terminal refusal, got %v after %d calls", out.err, len(first.requests))
	}
	next := &sequenceStreamer{responses: [][]llm.Event{
		truncatedWrapUpReply(), wrapUpRead("refused-once", llm.Usage{}),
		terminalEvents("", `{"rechecks":[{"id":"f1","status":"open"}]}`),
	}}
	out := run(next)
	if out.err != nil || len(next.requests) != 3 || next.requests[0].ToolChoice == llm.ToolChoiceNone ||
		!reflect.DeepEqual(next.requests[0].Messages, first.requests[0].Messages) || next.requests[1].ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("recheck replayed the exhausted checkpoint: err=%v requests=%d", out.err, len(next.requests))
	}
}

func TestDisabledToolDirectionFailureClass(t *testing.T) {
	nearDeadline := func() (time.Duration, time.Duration, bool) { return time.Second, time.Minute, true }
	for _, tc := range []struct {
		name string
		cfg  agent.RunConfig
		stop agent.StopReason
		want store.FailureClass
	}{
		{"deadline", agent.RunConfig{RemainingTime: nearDeadline}, agent.StopReasonDeadline, store.FailureTimeout},
		{"tokens", agent.RunConfig{MaxTokens: 1000}, agent.StopReasonTokens, store.FailureBudget},
		{"context", agent.RunConfig{ContextWindow: 1000}, agent.StopReasonContextWindow, store.FailureBudget},
		{"third refusal reaches turn limit", agent.RunConfig{MaxTurns: 6}, agent.StopReasonTurns, store.FailureTurnLimit},
		{"no hard limit", agent.RunConfig{ToolChoice: llm.ToolChoiceNone}, agent.StopReasonNone, store.FailureFormat},
		{"provider failure during wrap-up", agent.RunConfig{RemainingTime: nearDeadline}, agent.StopReasonDeadline, store.FailureProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var responses [][]llm.Event
			if tc.stop == agent.StopReasonTurns {
				// The third refusal in format repair leaves two turns.
				responses = append(responses, truncatedWrapUpReply())
			} else if tc.stop != agent.StopReasonNone {
				responses = append(responses, wrapUpRead("first", llm.Usage{UncachedInput: 950}))
			}
			if tc.want == store.FailureProvider {
				responses = append(responses, nil)
			} else {
				for i := range 3 {
					responses = append(responses, wrapUpRead(fmt.Sprintf("refused-%d", i), llm.Usage{}))
				}
			}
			s := &wrapUpScript{sequenceStreamer{responses: responses}}
			res, err := runAgent(t.Context(), s, tc.cfg, []llm.Part{{Kind: llm.PartText, Text: "review"}})
			if err == nil || len(s.requests) != len(responses) || res.Stats.StopReason != tc.stop || s.requests[len(s.requests)-1].ToolChoice != llm.ToolChoiceNone {
				t.Fatalf("requests=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
			}
			if tc.want != store.FailureProvider {
				var disabled *agent.DisabledToolsError
				if !errors.As(err, &disabled) || disabled.Reason != res.Stats.StopReason {
					t.Fatalf("disabled-tool failure disagrees with stop reason %q: %v", res.Stats.StopReason, err)
				}
			}
			mb := NewManifestBuilder("survey")
			_ = mb.RegisterSelected("a.go", "")
			_ = mb.SealSelected()
			_ = mb.RegisterDirection("d:1", "1. flow")
			_ = mb.SealDirections()
			applyDirectionOutcomes(mb, []reviewerOutcome{
				{group: 1, direction: "1. flow", stats: res.Stats, err: fmt.Errorf("direction 1: %w", err)},
			}, false, 0)
			m, err := mb.Finalize(time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if failures := m.Coverage.FailedDirections; len(failures) != 1 || failures[0].Classification != tc.want {
				t.Fatalf("failed directions=%+v, want %s", failures, tc.want)
			}
			if failures := m.Coverage.Failed; len(failures) != 1 || failures[0].Classification != tc.want {
				t.Fatalf("failed files=%+v, want %s", failures, tc.want)
			}
		})
	}
}
