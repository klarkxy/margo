package review

import (
	"context"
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
	for _, req := range third {
		if hintCount(req, directionOutputMessage) != 1 || hintCount(req, defaultSoftBudgetWrapUpMessage) != 0 || req.ToolChoice == llm.ToolChoiceNone {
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

func TestSurveyWrapUpResumesWithoutDuplicateTurnHint(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 20), Model: "home", Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir())}
	var steps [][]llm.Event
	for i := range 6 {
		steps = append(steps, wrapUpRead(string(rune('a'+i)), llm.Usage{Output: 5}))
	}
	first, _ := wrapUpAttempt(t, opts, append(steps, nil)...)
	if hintCount(first[6], surveyTurnMessage) != 1 {
		t.Fatal("missing survey reminder after six turns")
	}
	second, res := wrapUpAttempt(t, opts, wrapUpRead("g", llm.Usage{Output: 7}),
		terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(1)), terminalEvents("", `{"findings":[]}`))
	for _, req := range second[:2] {
		if got := hintCount(req, surveyTurnMessage); got != 1 || req.ToolChoice == llm.ToolChoiceNone {
			t.Fatalf("survey hint count=%d tool choice=%q", got, req.ToolChoice)
		}
	}
	if got := res.UsageByAgent["survey"]; got != (llm.Usage{UncachedInput: 10, Output: 9}) {
		t.Fatalf("survey delta=%+v", got)
	}
	checkWrapUpPrefix(t, first[0], second...)
}

func TestDirectionWrapUpResumesPendingCause(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 20), Model: "home", Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir()), RetryIncomplete: true, SoftOutputTokenBudget: 120_000}
	steps := [][]llm.Event{terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(1))}
	// Turn 12 reaches both thresholds. Only one hint fits in the channel.
	for i := range 12 {
		steps = append(steps, wrapUpRead(fmt.Sprintf("read-%d", i), llm.Usage{Output: 4_000}))
	}
	first, _ := wrapUpAttempt(t, opts, append(steps, nil)...)
	failed := first[len(first)-1]
	if hintCount(failed, defaultSoftTurnWrapUpMessage) != 1 || hintCount(failed, directionOutputMessage) != 0 {
		t.Fatal("expected the turn reminder alone on the interrupted request")
	}
	next, result := wrapUpAttempt(t, opts, wrapUpRead("last", llm.Usage{}), terminalEvents("", `{"findings":[]}`))
	if hintCount(next[1], defaultSoftTurnWrapUpMessage) != 1 || hintCount(next[1], directionOutputMessage) != 1 || next[1].ToolChoice == llm.ToolChoiceNone {
		t.Fatal("pending output reminder lost or delivered turn reminder repeated")
	}
	if report := agentReportByName(t, result, "reviewer-d1"); report.Stats.Turns != 14 || report.Stats.LimitReminderFired {
		t.Fatal(report.Stats)
	}
	checkWrapUpPrefix(t, first[0], next...)
}

func TestHeavyDirectionHardCeilingPreservesWrapUpPrefix(t *testing.T) {
	opts := Options{Input: makeDiffInput(t, 1, 1_300), Model: "home", Plan: "survey", Intensity: store.IntensityHeavy, ContextWindow: 256_000}
	s := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "Survey facts."), terminalEvents("", directionsJSON(1))}}
	for i := range 45 {
		s.responses = append(s.responses, wrapUpRead(fmt.Sprintf("read-%d", i), llm.Usage{Output: 2_000}))
	}
	opts.Client = s
	res, err := Run(t.Context(), opts)
	report := agentReportByName(t, res, "reviewer-d1")
	if err == nil || len(s.requests) != 2+45 || report.Stats.Turns != 45 || report.Stats.StopReason != agent.StopReasonTurns || !report.Stats.LimitReminderFired {
		t.Fatalf("hard limit: requests=%d stats=%+v err=%v", len(s.requests), report.Stats, err)
	}
	checkWrapUpPrefix(t, s.requests[0], s.requests...)
	for i, req := range s.requests[2:] {
		turn := i + 1
		wantOutput, wantTurn := 0, 0
		if turn > 24 {
			wantOutput = 1
		}
		if turn > 33 {
			wantTurn = 1
		}
		if hintCount(req, directionOutputMessage) != wantOutput || hintCount(req, defaultSoftTurnWrapUpMessage) != wantTurn || (req.ToolChoice == llm.ToolChoiceNone) != (turn > 43) {
			t.Fatalf("unexpected hint or tool choice at turn %d: output=%d turn=%d tools=%q", turn, hintCount(req, directionOutputMessage), hintCount(req, defaultSoftTurnWrapUpMessage), req.ToolChoice)
		}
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
				Total: 2, SoftTurnBudget: 16, DirectionOutputBudget: 64_000, PollInterval: time.Hour,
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
	for i := range 60 {
		s.responses = append(s.responses, wrapUpRead(fmt.Sprintf("survey-%d", i), llm.Usage{Output: 5}))
	}
	res, err := Run(t.Context(), Options{
		Client: s, Input: makeDiffInput(t, 1, 1_300), Model: "home", Plan: "survey", Intensity: store.IntensityHeavy, ContextWindow: 256_000,
	})
	report := agentReportByName(t, res, "survey")
	if err == nil || len(s.requests) != 60 || report.Stats.Turns != 60 || report.Stats.StopReason != agent.StopReasonTurns || !report.Stats.LimitReminderFired {
		t.Fatalf("hard limit: requests=%d stats=%+v err=%v", len(s.requests), report.Stats, err)
	}
	checkWrapUpPrefix(t, s.requests[0], s.requests...)
	for i, req := range s.requests {
		want := 0
		if i >= 30 {
			want = 1
		}
		if hintCount(req, surveyTurnMessage) != want || (req.ToolChoice == llm.ToolChoiceNone) != (i >= 58) {
			t.Fatalf("unexpected survey hint or tool choice at turn %d", i+1)
		}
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
		{"no hard limit", agent.RunConfig{ToolChoice: llm.ToolChoiceNone}, agent.StopReasonNone, store.FailureFormat},
		{"provider failure during wrap-up", agent.RunConfig{RemainingTime: nearDeadline}, agent.StopReasonDeadline, store.FailureProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var responses [][]llm.Event
			if tc.stop != agent.StopReasonNone {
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
