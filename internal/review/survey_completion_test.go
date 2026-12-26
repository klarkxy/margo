package review

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

const (
	cutSurvey      = "1. Purpose: cache lookup.\n2. Facts: lookup now returns `hit"
	completeSurvey = "1. Purpose: cache lookup.\n2. Facts: lookup returns a flag.\n3. Open questions: none."
)

func TestSurveyCompletenessSignals(t *testing.T) {
	for _, tc := range []struct {
		text                  string
		zeroUsage, incomplete bool
	}{
		{"facts", true, false},
		{"Survey summary", true, false},
		{"1. Purpose\nFix prior bug.", false, false},
		{"Facts: a short but complete summary.", false, false},
		{"1. Purpose: foo\n2. Facts: Open questions are stored here.", false, true},
		{"## 1. Purpose\nTest.\n## 2. Facts\nDone.", false, true},
		{"Purpose: foo\nFacts: bar\nOpen questions:", false, true},
		{"1) Purpose\r\nTest.\r\n2) Facts\r\nNone.\r\n3) Open Questions\r\nNone", true, false},
		{"**Purpose:** foo\n**Facts:** bar\n**Open questions:** none.", false, false},
		{completeSurvey, false, false},
		{cutSurvey, false, true},
		{"Lookup now returns `hit", true, true},
		{"Caller passes the", true, true},
		{"No unverified callers", true, false},
	} {
		if got := incompleteSurvey(tc.text, tc.zeroUsage); got != tc.incomplete {
			t.Errorf("incompleteSurvey(%q, %v) = %v, want %v", tc.text, tc.zeroUsage, got, tc.incomplete)
		}
	}
}

func TestSurveyCompletionReplacesPartialReplyBeforeCheckpointAndHandoff(t *testing.T) {
	opts, key := planningCheckpoint(t, 401)
	client := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", cutSurvey), terminalEvents("", completeSurvey), terminalEvents("", "invalid"),
	}}
	opts.Client = client
	res, err := Run(t.Context(), opts)
	var retry *IncompleteRetryableError
	if !errors.As(err, &retry) || !slices.Equal(retry.FailedAgents, []string{"planner"}) || len(client.requests) != 5 {
		t.Fatalf("expected a survey repair and planner failure, calls=%d err=%v", len(client.requests), err)
	}
	repair := client.requests[1]
	if repair.ToolChoice != llm.ToolChoiceNone || repair.System != client.requests[0].System ||
		!strings.Contains(repair.Messages[len(repair.Messages)-1].Parts[0].Text, "Open questions") {
		t.Fatal("repair lost the common prefix, completion instruction or tool restriction")
	}
	report := agentReportByName(t, res, "survey")
	if report.Stats.Turns != 2 || report.Stats.FormatRetries != 1 || res.UsageByAgent["survey"].Output != 4 {
		t.Fatalf("wrong repair accounting: %+v, %+v", report.Stats, res.UsageByAgent)
	}
	saved, err := opts.Checkpoints.Load(key)
	if err != nil || saved == nil || !saved.SurveyDone || saved.SurveyText != completeSurvey {
		t.Fatalf("bad survey checkpoint: %+v err=%v", saved, err)
	}
	for _, messages := range [][]llm.Message{saved.SurveyMessages, client.requests[2].Messages} {
		if len(messages) < 2 || messages[1].Parts[0].Text != completeSurvey {
			t.Fatal("planner or checkpoint did not receive the corrected survey")
		}
		for _, m := range messages {
			for _, part := range m.Parts {
				if part.Text == cutSurvey || part.Text == surveyCompletionTask {
					t.Fatalf("damaged survey leaked into handoff: %q", part.Text)
				}
			}
		}
	}
}

func TestSurveyCompletionChecksLastTurnUsageAndPreservesToolHistory(t *testing.T) {
	client := &sequenceStreamer{responses: [][]llm.Event{
		toolCallEvents("a", "read_file", `{"path":"x.go"}`),
		{{Kind: llm.EventTextDelta, Text: "Lookup now returns `hit"}, {Kind: llm.EventDone, StopReason: "stop"}},
		terminalEvents("", completeSurvey),
	}}
	var turns, live []int
	cfg := agent.RunConfig{
		Model: "fake", Tools: []agent.Tool{staticReadTool{out: "contents"}},
		Observer: agent.ObserverFunc(func(ev agent.TurnEvent) { turns = append(turns, ev.Turn) }),
		OnLiveEvent: func(ev agent.LiveEvent) {
			if ev.Kind == agent.LiveEventTurnDone {
				live = append(live, ev.Turn)
			}
		},
	}
	res, err := runSurveyWithCompletion(t.Context(), client, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
	if err != nil || res.Text != completeSurvey || res.Stats.ToolCalls["read_file"] != 1 || res.Stats.Turns != 3 {
		t.Fatalf("survey err=%v, text=%q stats=%+v", err, res.Text, res.Stats)
	}
	if !slices.Equal(turns, []int{1, 2, 3}) || !slices.Equal(live, turns) {
		t.Fatalf("turn numbering: observer=%v live=%v", turns, live)
	}
	if len(res.Messages) != 4 || res.Messages[2].Parts[0].ToolResult == nil || res.Messages[3].Parts[0].Text != completeSurvey {
		t.Fatalf("tool history lost during repair: %+v", res.Messages)
	}
}

func TestSurveyCompletionStopsAfterOneRetryWithoutCheckpoint(t *testing.T) {
	opts, key := planningCheckpoint(t, 30)
	client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", cutSurvey)}}
	opts.Client = client
	res, err := Run(t.Context(), opts)
	var retry *IncompleteRetryableError
	if !errors.As(err, &retry) || !slices.Equal(retry.FailedAgents, []string{"survey"}) || len(client.requests) != 2 {
		t.Fatalf("survey err=%v after %d requests", err, len(client.requests))
	}
	if len(res.Agents) != 1 || !res.Agents[0].Failed || len(res.Manifest.Coverage.Directions) != 0 {
		t.Fatalf("unexpected fanout: %+v", res.Agents)
	}
	if saved, err := opts.Checkpoints.Load(key); err != nil || saved != nil && (saved.SurveyDone || len(saved.Directions) > 0) {
		t.Fatalf("damaged survey persisted: %+v, %v", saved, err)
	}
}

func TestDamagedSurveyInvalidatesDependentPlan(t *testing.T) {
	opts, key := planningCheckpoint(t, 30)
	cp := &Checkpoint{
		Key: key, Version: checkpointFormatVersion, SurveyDone: true, SurveyText: cutSurvey,
		Directions:         []Direction{{Name: "old"}},
		CompletedReviewers: map[string]CompletedReviewer{"d:1": {Report: AgentReport{Name: "stale"}}},
	}
	if err := opts.Checkpoints.Save(cp); err != nil {
		t.Fatal(err)
	}
	client := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", "Fresh concise facts."), terminalEvents("", directionsJSON(1)), terminalEvents("", `{"findings":[]}`),
	}}
	opts.Client = client
	res, err := Run(t.Context(), opts)
	if err != nil || len(client.requests) != 3 || len(res.Manifest.Coverage.CompletedDirections) != 1 {
		t.Fatalf("did not restart survey and plan: err=%v requests=%d", err, len(client.requests))
	}
}

func TestSurveyCorrectionDistinguishesTruncationFromProviderFailure(t *testing.T) {
	rejection := &llm.HTTPError{StatusCode: 400}
	for _, tc := range []struct {
		name          string
		reply         []llm.Event
		failure, want error
	}{
		{"length", []llm.Event{{Kind: llm.EventTextDelta, Text: "cut"}, {Kind: llm.EventDone, StopReason: "length"}}, nil, errIncompleteSurvey},
		{"empty", terminalEvents("", ""), nil, errIncompleteSurvey},
		{"provider", nil, rejection, rejection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &routedTestStreamer{handler: func(call int, req llm.Request) ([]llm.Event, error) {
				if call == 1 {
					return terminalEvents("", cutSurvey), nil
				}
				return tc.reply, tc.failure
			}}
			res, err := runSurveyWithCompletion(t.Context(), client, agent.RunConfig{Model: "fake"}, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
			var retry *IncompleteRetryableError
			if tc.failure == nil && res.Stats.StopReason != agent.StopReasonTurns {
				t.Errorf("missing correction stop reason: %+v", res.Stats)
			}
			if !errors.Is(err, tc.want) || client.calls != 2 || errors.As(err, &retry) != (tc.failure == nil) {
				t.Fatalf("calls=%d err=%v", client.calls, err)
			}
		})
	}
}

func TestSurveyCompletionRespectsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &routedTestStreamer{handler: func(call int, req llm.Request) ([]llm.Event, error) {
		cancel()
		return terminalEvents("", cutSurvey), nil
	}}
	_, err := runSurveyWithCompletion(ctx, client, agent.RunConfig{Model: "fake"}, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
	if !errors.Is(err, context.Canceled) || client.calls != 1 {
		t.Fatalf("continued canceled survey: calls=%d err=%v", client.calls, err)
	}
}

func TestSurveyQuestionSectionRequiresContent(t *testing.T) {
	const prefix = "1. Purpose: trace writes.\n2. Facts: cache is shared.\n"
	for _, heading := range []string{
		"Open questions (none)", "Open questions — none", "3) Open questions – none.",
		"### 3. **Open questions** (none)", "Open questions - Is the cache invalidated?",
		"Open questions:\n- 1. Check handling of A.", "Open questions:\n> **None.**",
	} {
		if incompleteSurvey(prefix+heading, true) {
			t.Errorf("valid ending rejected: %q", heading)
		}
	}
	for _, heading := range []string{
		"Open questions:\n-", "Open questions:\n1.", "Open questions:\n  - ** \n  2) ",
		"Open questions: > _ _", "Open questions —", "Open questions ()", "Open questions (",
		"Open questions:\n- [ ]", "Open questions:\n---", "Open questionsExtra: text.", "Open questions are pending.",
	} {
		for _, zero := range []bool{false, true} {
			if !incompleteSurvey(prefix+heading, zero) {
				t.Errorf("missing or empty final section accepted: %q (zero usage %t)", heading, zero)
			}
		}
	}
}

func TestSurveyCompletionUsesCorrectedTurnUsage(t *testing.T) {
	const same = "Check the behavior of variant A"
	withoutUsage := []llm.Event{{Kind: llm.EventTextDelta, Text: same}, {Kind: llm.EventDone, StopReason: "stop"}}
	for _, tc := range []struct {
		name    string
		reply   []llm.Event
		wantErr bool
	}{
		{"confirmed", terminalEvents("", same), false},
		{"still uncertain", withoutUsage, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &sequenceStreamer{responses: [][]llm.Event{withoutUsage, tc.reply}}
			res, err := runSurveyWithCompletion(t.Context(), client, agent.RunConfig{Model: "fake"}, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
			if (err != nil) != tc.wantErr || len(client.requests) != 2 || (!tc.wantErr && res.Text != same) {
				t.Fatalf("calls=%d result=%q err=%v", len(client.requests), res.Text, err)
			}
		})
	}
}

func TestSurveyCompletionSharesTurnCeiling(t *testing.T) {
	for _, resume := range []*agent.TurnCheckpoint{nil, {
		Model: "fake", CompletedTurns: 2,
		Messages: []llm.Message{llm.TextMessage("user", "Survey.")},
	}} {
		limit := 1
		if resume != nil {
			limit += resume.CompletedTurns
		}
		client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", cutSurvey), terminalEvents("", completeSurvey)}}
		res, err := runSurveyWithCompletion(t.Context(), client, agent.RunConfig{Model: "fake", MaxTurns: limit, Resume: resume}, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		var retry *IncompleteRetryableError
		if !errors.As(err, &retry) || !errors.Is(err, errIncompleteSurvey) || len(client.requests) != 1 ||
			res.Stats.Turns != limit || res.Stats.StopReason != agent.StopReasonTurns || res.Stats.FormatRetries != 0 {
			t.Errorf("ceiling=%d calls=%d stats=%+v err=%v", limit, len(client.requests), res.Stats, err)
		}
	}
}

func TestSurveyCompletionPreservesContextFuseBehindDeadline(t *testing.T) {
	tool := toolCallEvents("one", "read_file", `{"path":"x.go"}`)
	tool = append([]llm.Event{{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 3500}}}, tool...)
	for _, failure := range []bool{false, true} {
		reply := terminalEvents("", completeSurvey)
		if failure {
			reply = terminalEvents("", "")
		}
		client := &sequenceStreamer{responses: [][]llm.Event{tool, terminalEvents("", cutSurvey), reply}}
		cfg := agent.RunConfig{
			Model: "fake", MaxTurns: 8, Effort: "high", ContextWindow: 4000,
			Tools:         []agent.Tool{staticReadTool{out: "contents"}},
			RemainingTime: func() (time.Duration, time.Duration, bool) { return time.Second, time.Minute, true },
		}
		res, err := runSurveyWithCompletion(t.Context(), client, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		if errors.Is(err, errIncompleteSurvey) != failure || (!failure && err != nil) || len(client.requests) != 3 ||
			!res.Stats.LimitReminderFired || res.Stats.StopReason != agent.StopReasonDeadline {
			t.Fatalf("calls=%d err=%v stats=%+v", len(client.requests), err, res.Stats)
		}
		first, repair := client.requests[1], client.requests[2]
		if first.MaxTokens <= 0 || repair.MaxTokens <= 0 || repair.MaxTokens > first.MaxTokens ||
			repair.Effort != first.Effort || repair.ToolChoice != llm.ToolChoiceNone ||
			agent.EstimatePromptTokens(repair.System, repair.Tools, repair.Messages)+repair.MaxTokens >= cfg.ContextWindow {
			t.Fatalf("correction lost limits: first=%d repair=%d effort=%q", first.MaxTokens, repair.MaxTokens, repair.Effort)
		}
	}
}

func TestSurveyCompletionRejectsOversizedHistory(t *testing.T) {
	for _, reported := range []bool{true, false} {
		cut := terminalEvents("", cutSurvey)
		if reported {
			cut[1].Usage.UncachedInput = 1020
		} else {
			cut[0].Text += strings.Repeat("x", 5000)
			cut = []llm.Event{cut[0], cut[2]}
		}
		client := &sequenceStreamer{responses: [][]llm.Event{cut, terminalEvents("", completeSurvey)}}
		cfg := agent.RunConfig{Model: "fake", MaxTurns: 6, ContextWindow: 1024}
		res, err := runSurveyWithCompletion(t.Context(), client, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		if !errors.Is(err, errIncompleteSurvey) || len(client.requests) != 1 || res.Stats.StopReason != agent.StopReasonContextWindow {
			t.Fatalf("reported=%t calls=%d stats=%+v err=%v", reported, len(client.requests), res.Stats, err)
		}
	}
}

func TestSurveyFinalSectionAllowsLabeledListItems(t *testing.T) {
	for _, text := range []string{
		"1. Purpose: index.\n2. Facts: shared.\n3. Open questions:\n- Facts: are concurrent reads safe?",
		"## Facts\nUses a map.\n## Open questions\n* **Facts:** Does the map have a lock?",
		"- **Purpose:** index.\n- **Facts:** shared.\n- **Open questions:**\n  - Facts: does it persist?",
		"**2. Facts**: shared.\n**3. Open questions** — none.",
		"2) **Facts**: index.\r\n3) **Open questions (none)**",
	} {
		if incompleteSurvey(text, false) {
			t.Errorf("list item mistaken for a new section: %q", text)
		}
	}
}

func TestSurveyCompletionPreservesResumedEffortAndTokenBudget(t *testing.T) {
	for _, maxTokens := range []int{0, 100} {
		client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", cutSurvey), terminalEvents("", completeSurvey)}}
		cfg := agent.RunConfig{
			Model: "fake", Effort: "high", MaxTurns: 6, MaxTokens: maxTokens,
			Resume: &agent.TurnCheckpoint{Model: "fake", CompletedTurns: 2, DegradedEffortCap: "low",
				PriorUsage: llm.Usage{Output: 90}, Messages: []llm.Message{llm.TextMessage("user", "Survey.")}},
		}
		res, err := runSurveyWithCompletion(t.Context(), client, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
		if maxTokens > 0 {
			if !errors.Is(err, errIncompleteSurvey) || len(client.requests) != 1 || res.Stats.StopReason != agent.StopReasonTokens {
				t.Fatalf("exceeded token budget: err=%v requests=%d stats=%+v", err, len(client.requests), res.Stats)
			}
		} else if err != nil || len(client.requests) != 2 || client.requests[1].Effort != "low" || client.requests[1].ToolChoice != llm.ToolChoiceNone ||
			res.Stats.Turns != 4 || res.Usage.Output != 4 {
			t.Fatalf("lost resumed state: err=%v calls=%d stats=%+v usage=%+v", err, len(client.requests), res.Stats, res.Usage)
		}
	}
}

type forbiddenSurveyTool struct {
	staticReadTool
	called bool
}

func (s *forbiddenSurveyTool) Call(context.Context, json.RawMessage) (string, error) {
	s.called = true
	return "unexpected read", nil
}

func TestSurveyCompletionRejectsToolCallsWithoutCheckpointing(t *testing.T) {
	tool := &forbiddenSurveyTool{}
	client := &sequenceStreamer{responses: [][]llm.Event{
		terminalEvents("", cutSurvey),
		toolCallEvents("unexpected", "read_file", `{"path":"x.go"}`),
	}}
	cfg := agent.RunConfig{
		Model: "fake", Tools: []agent.Tool{tool},
		OnCheckpoint: func(agent.TurnCheckpoint) { t.Fatal("incomplete exchange was checkpointed") },
	}
	res, err := runSurveyWithCompletion(t.Context(), client, cfg, []llm.Part{{Kind: llm.PartText, Text: "Survey."}})
	if !errors.Is(err, errIncompleteSurvey) || len(client.requests) != 2 || tool.called || res.Stats.ToolCalls["read_file"] != 1 ||
		res.Stats.StopReason != agent.StopReasonTurns || res.Stats.FormatRetries != 1 {
		t.Fatalf("unexpected correction: calls=%d executed=%t stats=%+v err=%v", len(client.requests), tool.called, res.Stats, err)
	}
	last := res.Messages[len(res.Messages)-1]
	if len(last.Parts) == 0 || last.Parts[0].ToolResult == nil || !last.Parts[0].ToolResult.IsError || last.Parts[0].ToolResult.ToolUseID != "unexpected" {
		t.Fatalf("missing paired rejection: %+v", last)
	}
}
