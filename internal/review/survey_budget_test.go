package review

import (
	"context"
	"iter"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

type timedSurveyStreamer struct {
	sequenceStreamer
	delay time.Duration
}

func TestSurveyGetsPlainTextTurnHintWithoutDeadline(t *testing.T) {
	client := &sequenceStreamer{}
	for i := range 7 {
		client.responses = append(client.responses, toolCallEvents(string(rune('a'+i)), "read_file", `{"path":"a.go"}`))
	}
	client.responses = append(client.responses, terminalEvents("", "1. Purpose\nSurvey.\n2. Facts\nA fact.\n3. Open questions\nNone."))
	opts := Options{Client: client, Model: "flash", Pool: NewWorkerPool(1), surveyTaskText: "survey", scaleBudget: reviewScaleBudget{SurveyMaxTurns: 12, MaxDirections: 3, DirectionMaxTurns: 16}}
	res, _, err := runSurvey(t.Context(), opts, CommonPrompts{Repository: "repo", Change: "diff"}, []agent.Tool{staticReadTool{out: "contents"}}, nil, nil, func(string, llm.Usage) {})
	if err != nil || len(client.requests) != 8 || res.Stats.LimitReminderFired {
		t.Fatalf("stats=%+v requests=%d err=%v", res.Stats, len(client.requests), err)
	}
	for i, req := range client.requests {
		n := 0
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				if p.Text == surveyTurnMessage {
					n++
				}
			}
		}
		if (i < 6 && n != 0) || (i >= 6 && n != 1) || req.ToolChoice == llm.ToolChoiceNone {
			t.Fatalf("turn %d hint count %d, choice=%s", i+1, n, req.ToolChoice)
		}
	}
}

func (s *timedSurveyStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	time.Sleep(s.delay)
	return s.sequenceStreamer.Stream(ctx, req)
}

func TestSurveyWrapUpReservesActiveTime(t *testing.T) {
	for _, tc := range []struct {
		name           string
		timeout, delay time.Duration
		hard           bool
	}{
		{"soft", 100 * time.Second, 15 * time.Second, false},
		{"unlimited", 0, 15 * time.Second, false},
		{"hard limit takes precedence", 100 * time.Second, 40 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				pool := NewWorkerPool(1)
				_, release, err := acquireWorkerSlot(ctx, pool, slotRequest{home: "flash"})
				if err != nil {
					t.Fatal(err)
				}
				// Waiting for the first slot must not count toward any time limit.
				time.AfterFunc(45*time.Second, release)
				if tc.timeout > 0 {
					budget := newTimeBudget(ctx, tc.timeout, cancel)
					defer budget.close()
					ctx = context.WithValue(ctx, budgetKey{}, budget)
				}
				client := &timedSurveyStreamer{delay: tc.delay}
				client.responses = [][]llm.Event{toolCallEvents("a", "read_file", `{"path":"a.go"}`)}
				if !tc.hard {
					client.responses = append(client.responses,
						toolCallEvents("b", "read_file", `{"path":"b.go"}`),
						toolCallEvents("c", "read_file", `{"path":"c.go"}`))
				}
				client.responses = append(client.responses, terminalEvents("", "facts"))
				opts := Options{Client: client, Model: "flash", Pool: pool, Timeout: tc.timeout, surveyTaskText: "survey"}
				common := CommonPrompts{Repository: "repo", Change: "diff"}
				res, _, err := runSurvey(ctx, opts, common, []agent.Tool{staticReadTool{out: "contents"}}, nil, nil, func(string, llm.Usage) {})
				if err != nil || len(client.requests) != len(client.responses) || res.Stats.LimitReminderFired != tc.hard {
					t.Fatalf("requests=%d stats=%+v err=%v", len(client.requests), res.Stats, err)
				}
				for i, req := range client.requests {
					want := 0
					if !tc.hard && tc.timeout > 0 && i >= 2 {
						want = 1
					}
					hints := 0
					for _, msg := range req.Messages {
						for _, p := range msg.Parts {
							if p.Text == surveyTimeMessage {
								hints++
							}
						}
					}
					if hints != want || (req.ToolChoice == llm.ToolChoiceNone) != (tc.hard && i > 0) {
						t.Fatalf("turn %d has %d hints, want %d, choice=%q", i+1, hints, want, req.ToolChoice)
					}
				}
			})
		})
	}
}

type boundedSurveyStreamer struct {
	sequenceStreamer
}

func (*boundedSurveyStreamer) NeedsBoundedOutput(string) bool { return true }

func TestSurveyKeepsFullOutputLimitWhileCappingInputAt45Percent(t *testing.T) {
	client := &boundedSurveyStreamer{}
	client.responses = [][]llm.Event{
		terminalEvents("", "1. Purpose\nSurvey.\n2. Facts\na.go:1.\n3. Open questions\nNone."),
	}
	opts := Options{
		Client:         client,
		Model:          "deepseek-v4.1-flash",
		Pool:           NewWorkerPool(1),
		ContextWindow:  128_000,
		surveyTaskText: "survey",
		scaleBudget:    reviewScaleBudget{SurveyMaxTurns: 12, MaxDirections: 3, DirectionMaxTurns: 16},
	}
	_, _, err := runSurvey(t.Context(), opts, CommonPrompts{Repository: "repo", Change: "diff"}, nil, nil, nil, func(string, llm.Usage) {})
	if err != nil || len(client.requests) != 1 {
		t.Fatalf("requests=%d err=%v", len(client.requests), err)
	}
	// On a 128k window, halving ContextWindow to 64k used to shrink Flash's
	// MaxTokens down to ~6-7k. Keeping full ContextWindow + MaxInputTokens=45%
	// preserves the full 25,600 output budget.
	if got := client.requests[0].MaxTokens; got != 25_600 {
		t.Fatalf("survey MaxTokens = %d, want 25600", got)
	}
}
