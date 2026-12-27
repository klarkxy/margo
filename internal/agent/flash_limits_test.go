package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func acceptFlashJSON(s string) (json.RawMessage, error) {
	if !json.Valid([]byte(s)) {
		return nil, errors.New("expected JSON")
	}
	return json.RawMessage(s), nil
}

func TestFlashFormatRepairFitsWindow(t *testing.T) {
	for _, reported := range []bool{true, false} {
		t.Run(fmt.Sprint(reported), func(t *testing.T) {
			initial := []llm.Part{{Kind: llm.PartText, Text: "prefix", Cache: true}, {Kind: llm.PartText, Text: "task"}}
			tool := toolEvents("read_file", `{"path":"x"}`)
			invalid := []llm.Event{
				{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{TextDelta: strings.Repeat("r", 4000)}},
				{Kind: llm.EventTextDelta, Text: strings.Repeat("x", 4000)},
				{Kind: llm.EventDone, StopReason: "stop"},
			}
			if reported {
				invalid = append(invalid[:2:2], llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{CacheRead: 27000, UncachedInput: 900, Output: 2000, Reasoning: 1000}}, invalid[2])
			} else {
				initial[0].Text = strings.Repeat("x", 111000)
				tool[3].Usage = &llm.Usage{}
			}
			s := flashStreamer{&fakeStreamer{responses: [][]llm.Event{tool, invalid, invalid, textEvents("{}", "stop")}}}
			cfg := runCfg()
			cfg.Model, cfg.Effort, cfg.ContextWindow, cfg.MaxTurns, cfg.Finish = flashModel, "low", 32000, 8, acceptFlashJSON
			res, err := Run(t.Context(), s, cfg, initial)
			if err != nil || len(s.requests) != 4 || res.Text != "{}" || res.Stats.ToolCalls["read_file"] != 1 {
				t.Fatalf("requests=%d stats=%+v err=%v", len(s.requests), res.Stats, err)
			}
			evidence := s.requests[1].Messages
			for _, r := range s.requests[2:] {
				if r.ToolChoice != llm.ToolChoiceNone || !reflect.DeepEqual(r.Messages[:len(evidence)], evidence) || !reflect.DeepEqual(r.Tools, s.requests[1].Tools) {
					t.Fatal("changed prefix, evidence or tool policy")
				}
				input := EstimatePromptTokens(r.System, r.Tools, r.Messages)
				if reported {
					input = max(input, 27900+EstimateMessagesTokens(r.Messages[len(evidence):]))
				}
				if r.MaxTokens <= 0 || input+r.MaxTokens >= cfg.ContextWindow {
					t.Fatalf("input %d + output %d exceeds safe window", input, r.MaxTokens)
				}
			}
		})
	}
}

func TestFlashBilledReplaySharesBalance(t *testing.T) {
	for _, budget := range []int{100, 200, 250, 50000, 0} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var failed llm.Usage
				var retries int
				s := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
					func(n int, r llm.Request, yield func(llm.Event, error) bool) {
						if n < 2 {
							yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, CacheRead: 40, Output: 50, Reasoning: 25}}, nil)
							yield(llm.Event{}, &llm.HTTPError{StatusCode: 503})
							return
						}
						for _, ev := range textEvents("ok", "stop") {
							if !yield(ev, nil) {
								return
							}
						}
					},
				}}}
				cfg := RunConfig{Model: flashModel, MaxTokens: budget, OnLiveEvent: func(e LiveEvent) {
					if e.Kind == LiveEventTurnRetry {
						retries++
					}
					if e.Kind == LiveEventFailedUsage {
						failed.Add(*e.Usage)
					}
				}}
				res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "task"}})
				if retries != len(s.calls)-1 {
					t.Fatalf("%d retry notifications for %d attempts", retries, len(s.calls))
				}
				if budget == 100 || budget == 200 {
					if err == nil || res.Stats.StopReason != StopReasonTokens || len(s.calls) != budget/100 || res.Usage != failed || failed.Total() != budget {
						t.Fatalf("exhausted: calls=%d usage=%+v failed=%+v stop=%q err=%v", len(s.calls), res.Usage, failed, res.Stats.StopReason, err)
					}
				} else if err != nil || res.Text != "ok" || len(s.calls) != 3 || res.Usage.Total() != 212 || failed.Total() != 200 {
					t.Fatalf("calls=%d usage=%+v failed=%+v err=%v", len(s.calls), res.Usage, failed, err)
				}
				for i, c := range s.calls {
					want := maxOutputTokenReserve
					if budget > 0 {
						want = min(want, budget-i*100)
					}
					if c.req.MaxTokens != want {
						t.Fatalf("attempt %d limit %d want %d", i, c.req.MaxTokens, want)
					}
				}
			})
		})
	}
}

func TestFlashReplayAfterTool(t *testing.T) {
	for _, spent := range []int{800, 1000} {
		t.Run(fmt.Sprint(spent), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tool := toolEvents("noop", "{}")
				tool[3].Usage = &llm.Usage{CacheRead: spent - 2, Output: 2}
				s := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
					func(n int, _ llm.Request, yield func(llm.Event, error) bool) {
						events := tool
						if n == 1 {
							yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{CacheWrite: 20, Output: 80, Reasoning: 50}}, nil)
							yield(llm.Event{}, &llm.HTTPError{StatusCode: 503})
							return
						}
						if n > 1 {
							events = textEvents("ok", "stop")
						}
						for _, ev := range events {
							if !yield(ev, nil) {
								return
							}
						}
					},
				}}}
				cfg := RunConfig{Model: flashModel, MaxTokens: 1000, Tools: []Tool{dummyTool{}}}
				res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "task"}})
				balance, choice := 200, ""
				if spent == cfg.MaxTokens {
					balance, choice = cfg.MaxTokens, llm.ToolChoiceNone
				}
				if err != nil || len(s.calls) != 3 || res.Usage.Total() != spent+112 || res.Stats.ToolCalls["noop"] != 1 {
					t.Fatalf("calls=%d usage=%+v stats=%+v err=%v", len(s.calls), res.Usage, res.Stats, err)
				}
				for i, c := range s.calls[1:] {
					if c.req.MaxTokens != balance-i*100 || c.req.ToolChoice != choice {
						t.Fatalf("attempt %d limit=%d choice=%q", i, c.req.MaxTokens, c.req.ToolChoice)
					}
				}
			})
		})
	}
}

func TestFlashReplayFitsReportedWindow(t *testing.T) {
	for _, prompt := range []int{30000, 31940, 32000} {
		t.Run(fmt.Sprint(prompt), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
					func(n int, _ llm.Request, yield func(llm.Event, error) bool) {
						if n == 0 {
							yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{CacheRead: prompt, Output: 1, Reasoning: 1}}, nil)
							yield(llm.Event{}, &llm.StreamError{Type: "api_error", Summary: reasoningCut})
							return
						}
						for _, ev := range textEvents("ok", "stop") {
							if !yield(ev, nil) {
								return
							}
						}
					},
				}}}
				cfg := RunConfig{Model: flashModel, ContextWindow: 32000, Effort: "low"}
				res, err := Run(t.Context(), s, cfg, []llm.Part{{Text: "task"}})
				if prompt == cfg.ContextWindow {
					if err == nil || res.Stats.StopReason != StopReasonContextWindow || len(s.calls) != 1 || res.Usage.Total() != prompt+1 {
						t.Fatalf("no room: calls=%d result=%+v err=%v", len(s.calls), res, err)
					}
					return
				}
				if err != nil || len(s.calls) != 2 {
					t.Fatalf("calls=%d err=%v", len(s.calls), err)
				}
				r := s.calls[1].req
				added := EstimateMessagesTokens(r.Messages) - EstimateMessagesTokens(s.calls[0].req.Messages)
				if (added > 0) != (prompt == 30000) || r.MaxTokens <= 0 || prompt+added+r.MaxTokens >= cfg.ContextWindow {
					t.Fatalf("prompt=%d hint=%d limit=%d", prompt, added, r.MaxTokens)
				}
			})
		})
	}
}

func TestFlashNoRoomForCorrection(t *testing.T) {
	var cp TurnCheckpoint
	invalid := textEvents("bad", "stop")
	invalid[1].Usage = &llm.Usage{CacheRead: 31950, Output: 2}
	s := flashStreamer{&fakeStreamer{responses: [][]llm.Event{toolEvents("noop", "{}"), invalid}}}
	cfg := RunConfig{Model: flashModel, ContextWindow: 32000, Tools: []Tool{dummyTool{}}, Finish: acceptFlashJSON,
		OnCheckpoint: func(c TurnCheckpoint) { cp = c }}
	res, err := Run(t.Context(), s, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err == nil || res.Stats.StopReason != StopReasonContextWindow || len(s.requests) != 2 || res.Stats.FormatRetries != 0 ||
		cp.CompletedTurns != 1 || cp.PriorUsage != res.Usage || !reflect.DeepEqual(cp.Messages, s.requests[1].Messages) {
		t.Fatalf("unusable correction saved or attempted: calls=%d turn=%d stats=%+v err=%v", len(s.requests), cp.CompletedTurns, res.Stats, err)
	}
}

func TestFlashTerminalValidationChargesRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var saved, before TurnCheckpoint
		s := scriptedFlash{&scriptedDropStreamer{handlers: []func(int, llm.Request, func(llm.Event, error) bool){
			func(n int, r llm.Request, yield func(llm.Event, error) bool) {
				evs := textEvents("bad", "stop")
				if n == 0 {
					evs = toolEvents("read_file", `{"path":"x"}`)
				}
				if n == 3 {
					before = saved
					yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 7, Reasoning: 7}}, nil)
					yield(llm.Event{}, &llm.StreamError{Type: "api_error", Summary: reasoningCut})
					return
				}
				for _, ev := range evs {
					if !yield(ev, nil) {
						return
					}
				}
			},
		}}}
		cfg := runCfg()
		cfg.Model, cfg.Effort, cfg.MaxTurns, cfg.Finish = flashModel, "low", 9, acceptFlashJSON
		cfg.OnCheckpoint = func(cp TurnCheckpoint) { saved = cp }
		initial := []llm.Part{{Text: "prefix", Cache: true}, {Text: "task"}}
		res, err := Run(t.Context(), s, cfg, initial)
		if err == nil || !strings.Contains(err.Error(), "expected JSON") || len(s.calls) != 5 || !strings.Contains(lastUserText(t, s.calls[4].req), "Output limit reached") {
			t.Fatalf("calls=%d err=%v", len(s.calls), err)
		}
		if before.FlashRecoveryUsed || !saved.FlashRecoveryUsed || saved.PriorUsage != res.Usage || saved.PriorBudgetOutput() != 15 || saved.CompletedTurns != before.CompletedTurns || !reflect.DeepEqual(saved.Messages, before.Messages) || !reflect.DeepEqual(saved.CacheMarks, before.CacheMarks) {
			t.Fatalf("terminal repair lost accounting or committed a bad reply: saved=%+v actual=%+v used=%t", saved.PriorUsage, res.Usage, saved.FlashRecoveryUsed)
		}
		cfg.Resume = &saved
		next := flashStreamer{&fakeStreamer{responses: [][]llm.Event{nil, textEvents("{}", "stop")}, errs: []error{&llm.StreamError{Type: "api_error", Summary: reasoningCut}}}}
		got, err := Run(t.Context(), next, cfg, initial)
		if err != nil || got.Usage.Total() != 12 || len(next.requests) != 2 || !reflect.DeepEqual(next.requests[0].Messages, next.requests[1].Messages) {
			t.Fatalf("resume granted another recovery: calls=%d usage=%+v err=%v", len(next.requests), got.Usage, err)
		}
	})
}

func TestFlashBufferedToolIsNotReasoningOnly(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = old })
	for _, call := range []string{
		`{"index":0,"id":"c","function":{"arguments":"{"}}`,
		`{"index":0,"function":{"name":"noop"}}`,
		`{"index":0,"function":{"arguments":"{"}},{"index":1,"id":"other","function":{"name":"noop","arguments":"{}"}}`,
	} {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if attempts.Add(1) == 1 {
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[%s]}}]}\n\n", call)
				fmt.Fprintf(w, "data: {\"error\":{\"type\":\"api_error\",\"message\":%q},\"usage\":{\"completion_tokens\":17}}\n\n", reasoningCut)
				return
			}
			var req struct {
				Messages json.RawMessage
				Effort   string `json:"reasoning_effort"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.Contains(string(req.Messages), "Output limit reached") || req.Effort != "low" {
				t.Errorf("unexpected repair %s, %v", req.Messages, err)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		client := &llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat, BaseURL: server.URL}, HTTPClient: server.Client()}
		res, err := Run(t.Context(), client, RunConfig{Model: flashModel, Effort: "low", MaxConsecutiveStreamDrops: 1, Tools: []Tool{dummyTool{}}}, []llm.Part{{Text: "task"}})
		server.Close()
		if err != nil || res.Text != "ok" || attempts.Load() != 2 || res.Stats.StreamDrops != 0 || len(res.Stats.ToolCalls) != 0 || res.Usage.Output != 17 {
			t.Errorf("partial call %s: requests=%d stats=%+v usage=%+v err=%v", call, attempts.Load(), res.Stats, res.Usage, err)
		}
	}
}
