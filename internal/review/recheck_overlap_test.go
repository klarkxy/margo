package review

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestRecheckOverlapsStage3WhenRefreshPriorIsSet(t *testing.T) {
	for _, warmPlanner := range []bool{true, false} {
		name := "cold_planner_after_first_response"
		if warmPlanner {
			name = "warm_planner_immediate"
		}
		t.Run(name, func(t *testing.T) {
			input := surveyTestInput(t)
			initialPrior := source.PriorFinding{Finding: findingForTest("f1")}
			input.Prior = []source.PriorFinding{initialPrior}

			recheckStarted := make(chan struct{})
			var recheckStartedOnce atomic.Bool
			var sawFreshReply atomic.Bool
			var dirTurn atomic.Int32

			st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
				last := req.Messages[len(req.Messages)-1]
				var task strings.Builder
				for _, p := range last.Parts {
					task.WriteString(p.Text)
				}
				text := task.String()
				switch {
				case strings.Contains(text, "# Your task: survey the change"):
					return terminalEvents("", "1. Purpose: test overlap.\n2. Facts: x.go:1.\n3. Open questions: none.")
				case strings.Contains(text, "# Next task: plan the review"):
					u := &llm.Usage{UncachedInput: 10, Output: 2}
					if warmPlanner {
						// High cache hit rate disables launchGate so Stage 3 and Recheck overlap on turn 1.
						u = &llm.Usage{UncachedInput: 10, CacheRead: 90, Output: 2}
					}
					return []llm.Event{
						{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"- Ok.","direction":""},"directions":[{"name":"flow","focus":"check x.go","questions":["ok?"]}]}`},
						{Kind: llm.EventUsage, Usage: u},
						{Kind: llm.EventDone, StopReason: "stop"},
					}
				case strings.Contains(text, "# Next task: review direction") || dirTurn.Load() > 0 && !strings.Contains(text, "recheck"):
					if !warmPlanner && dirTurn.Add(1) == 1 {
						// Emit one tool call so OnFirstResponse releases launchGate, then block on turn 2.
						return []llm.Event{
							{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "c1", Name: "read_file"}},
							{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"x.go"}`}},
							{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
							{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 2}},
							{Kind: llm.EventDone, StopReason: "tool_use"},
						}
					}
					// Block Stage 3 direction reviewer until Recheck has actually started.
					// If Recheck were serialized after Stage 3, this would time out.
					select {
					case <-recheckStarted:
					case <-time.After(3 * time.Second):
						t.Errorf("recheck did not overlap with Stage 3 direction reviewer")
					}
					return terminalEvents("", `{"findings":[]}`)
				default:
					raw, _ := json.Marshal(req.Messages)
					if strings.Contains(string(raw), "refreshed reply evidence") {
						sawFreshReply.Store(true)
					}
					if recheckStartedOnce.CompareAndSwap(false, true) {
						close(recheckStarted)
					}
					return terminalEvents("", `{"rechecks":[{"id":"f1","status":"open","note":"still open"}]}`)
				}
			}}

			res, err := Run(t.Context(), Options{
				Input:       input,
				Client:      st,
				Model:       "fake",
				Language:    "en",
				Concurrency: 2,
				Artifacts:   &Artifacts{Dir: t.TempDir()},
				RefreshPrior: func(context.Context) ([]source.PriorFinding, error) {
					updated := initialPrior
					updated.Replies = []source.ThreadReply{{Author: "alice", Body: "refreshed reply evidence"}}
					return []source.PriorFinding{updated}, nil
				},
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			if !sawFreshReply.Load() {
				t.Fatal("recheck did not receive refreshed prior finding reply")
			}
			if len(res.Rechecks) != 1 || res.Rechecks[0].ID != "f1" || res.Rechecks[0].Status != finding.RecheckOpen {
				t.Fatalf("unexpected rechecks: %+v", res.Rechecks)
			}
			if res.Coverage == nil || res.Coverage.Status != store.CoverageComplete {
				t.Fatalf("unexpected coverage: %+v", res.Coverage)
			}
		})
	}
}

func TestRefreshPriorEmptySkipsRecheckCleanly(t *testing.T) {
	input := surveyTestInput(t)
	input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}

	var recheckCalls atomic.Int32
	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		last := req.Messages[len(req.Messages)-1]
		var task strings.Builder
		for _, p := range last.Parts {
			task.WriteString(p.Text)
		}
		text := task.String()
		switch {
		case strings.Contains(text, "# Your task: survey the change"):
			return terminalEvents("", "1. Purpose: test.\n2. Facts: x.go:1.\n3. Open questions: none.")
		case strings.Contains(text, "# Next task: plan the review"):
			return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"- Ok.","direction":""},"directions":[{"name":"flow","focus":"check x.go","questions":["ok?"]}]}`)
		case strings.Contains(text, "# Next task: review direction"):
			return terminalEvents("", `{"findings":[]}`)
		default:
			recheckCalls.Add(1)
			return terminalEvents("", `{"rechecks":[]}`)
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:     input,
		Client:    st,
		Model:     "fake",
		Language:  "en",
		Artifacts: &Artifacts{Dir: t.TempDir()},
		RefreshPrior: func(context.Context) ([]source.PriorFinding, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if recheckCalls.Load() != 0 {
		t.Fatalf("expected 0 recheck calls when RefreshPrior returns empty, got %d", recheckCalls.Load())
	}
	if len(res.Rechecks) != 0 {
		t.Fatalf("expected empty rechecks, got %+v", res.Rechecks)
	}
	for _, a := range res.Agents {
		if a.Kind == "recheck" {
			t.Fatalf("unexpected recheck agent report when skipped: %+v", a)
		}
	}
}

func TestRefreshPriorErrorPreservesCompletedFindings(t *testing.T) {
	input := makeDiffInput(t, 1, 5)
	refreshBoom := errors.New("refresh backend unavailable")
	dirDone := make(chan struct{})
	var dirDoneOnce atomic.Bool

	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		last := req.Messages[len(req.Messages)-1]
		var task strings.Builder
		for _, p := range last.Parts {
			task.WriteString(p.Text)
		}
		text := task.String()
		switch {
		case strings.Contains(text, "# Your task: survey the change"):
			return terminalEvents("", "1. Purpose: test.\n2. Facts: f1.go:1.\n3. Open questions: none.")
		case strings.Contains(text, "# Next task: plan the review"):
			return terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"- Bug.","direction":""},"directions":[{"name":"flow","focus":"check f1.go","questions":["ok?"]}]}`)
		default:
			return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"f1.go","start_line":1,"end_line":1,"title":"found bug","scenario":"bad","evidence":[{"path":"f1.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`)
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:     input,
		Client:    st,
		Model:     "fake",
		Language:  "en",
		Artifacts: &Artifacts{Dir: t.TempDir()},
		Progress: func(stage string) {
			if stage == "directions 1/1" && dirDoneOnce.CompareAndSwap(false, true) {
				close(dirDone)
			}
		},
		RefreshPrior: func(context.Context) ([]source.PriorFinding, error) {
			<-dirDone
			return nil, refreshBoom
		},
	})
	if !errors.Is(err, refreshBoom) {
		t.Fatalf("err = %v, want %v", err, refreshBoom)
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "found bug" {
		t.Fatalf("expected completed finding preserved on RefreshPrior error, got %+v", res.Findings)
	}
}

func TestRefreshPriorInvalidatesStaleRecheckCheckpoint(t *testing.T) {
	input := surveyTestInput(t)
	initialPrior := source.PriorFinding{Finding: findingForTest("f1")}
	input.Prior = []source.PriorFinding{initialPrior}

	cpStore := NewCheckpointStore(t.TempDir())
	common := BuildCommonWithBudget(input, "en", effectiveContextWindow("fake", 0))
	baseOpts := Options{
		Input:       input,
		Model:       "fake",
		Language:    "en",
		Checkpoints: cpStore,
	}
	key := ComputeInputFingerprint(common, baseOpts)
	savedCP := &Checkpoint{
		Version:                  checkpointFormatVersion,
		Key:                      key,
		RecheckValidationVersion: recheckValidationVersion,
		RecheckDone:              true,
		Rechecks:                 []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved, Note: "stale checkpoint"}},
		RecheckReport:            &AgentReport{Name: "recheck", Kind: "recheck"},
	}
	if err := cpStore.Save(savedCP); err != nil {
		t.Fatal(err)
	}

	var recheckCalls atomic.Int32
	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		last := req.Messages[len(req.Messages)-1]
		var task strings.Builder
		for _, p := range last.Parts {
			task.WriteString(p.Text)
		}
		text := task.String()
		switch {
		case strings.Contains(text, "# Your task: survey the change"):
			return terminalEvents("", "1. Purpose: test.\n2. Facts: x.go:1.\n3. Open questions: none.")
		case strings.Contains(text, "# Next task: plan the review"):
			return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"- Ok.","direction":""},"directions":[{"name":"flow","focus":"check x.go","questions":["ok?"]}]}`)
		case strings.Contains(text, "# Next task: review direction"):
			return terminalEvents("", `{"findings":[]}`)
		default:
			recheckCalls.Add(1)
			return terminalEvents("", `{"rechecks":[{"id":"f1","status":"open","note":"freshly rechecked"}]}`)
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:       input,
		Client:      st,
		Model:       "fake",
		Language:    "en",
		Checkpoints: cpStore,
		Artifacts:   &Artifacts{Dir: t.TempDir()},
		RefreshPrior: func(context.Context) ([]source.PriorFinding, error) {
			updated := initialPrior
			updated.Replies = []source.ThreadReply{{Author: "bob", Body: "new objection"}}
			return []source.PriorFinding{updated}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if recheckCalls.Load() != 1 {
		t.Fatalf("expected stale recheck checkpoint to be invalidated and recheck called once, got %d", recheckCalls.Load())
	}
	if len(res.Rechecks) != 1 || res.Rechecks[0].Status != finding.RecheckOpen || res.Rechecks[0].Note != "freshly rechecked" {
		t.Fatalf("expected fresh recheck result, got %+v", res.Rechecks)
	}
}

func TestRefreshPriorErrorNotSwallowedByLaterDirectionTimeout(t *testing.T) {
	input := surveyTestInput(t)
	input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
	refreshBoom := errors.New("refresh backend unavailable")

	res, err := Run(t.Context(), Options{
		Input:     input,
		Client:    &blockDirectionStreamer{},
		Model:     "fake",
		Plan:      "survey",
		Timeout:   500 * time.Millisecond,
		Artifacts: &Artifacts{Dir: t.TempDir()},
		RefreshPrior: func(context.Context) ([]source.PriorFinding, error) {
			return nil, refreshBoom
		},
	})
	if !errors.Is(err, refreshBoom) {
		t.Fatalf("err = %v, want %v (must not be swallowed by later timeout)", err, refreshBoom)
	}
	if !res.TimedOut {
		t.Fatal("expected TimedOut=true when sibling direction timed out")
	}
}
