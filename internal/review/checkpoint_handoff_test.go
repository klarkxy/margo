package review

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestSurveyModelHandoff(t *testing.T) {
	for _, tc := range []struct {
		want                    string
		window, turns, messages int
	}{
		{"resumed", 256000, 3, 5},
		{"compacted", 16000, 3, 3},
		{"restarted", 256000, 1, 1},
	} {
		t.Run(tc.want, func(t *testing.T) {
			c := newCheckpointCoordinator(NewCheckpointStore(t.TempDir()), strings.Repeat("a", 64), "backup", false)
			old := agent.TurnCheckpoint{Model: "home", CompletedTurns: 2, PriorUsage: llm.Usage{Output: 22}, Messages: []llm.Message{llm.TextMessage("user", "old")}}
			for _, id := range []string{"first", "last"} {
				body := "recent evidence"
				if id == "first" {
					body = strings.Repeat("old evidence ", 16000)
				}
				old.Messages = append(old.Messages, llm.Message{Role: "assistant", Parts: []llm.Part{
					{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Signature: "secret"}},
					{Text: "investigate", Phase: "commentary", PhaseModel: "home"},
					{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: "read_file", Args: json.RawMessage(`{"path":"x.go"}`)}},
				}}, llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: id, Content: body}}}})
			}
			if tc.want == "restarted" {
				old.Messages[4].Parts[0].ToolResult.ToolUseID = "missing"
			}
			c.saveTurn("survey", old)
			live := NewLiveTracker()
			w := live.StartWorker("a", "acme/app#1", "survey", "survey", "survey", "home")
			w.SlotAcquired("backup", true)
			cfg := agent.RunConfig{Model: "backup", ContextWindow: tc.window, Tools: []agent.Tool{staticReadTool{}}, OnLiveEvent: w.OnAgentEvent}
			failed := errors.New("backup unavailable")
			client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
				m := req.Messages
				if len(m) != tc.messages || m[0].Parts[0].Text != "current" {
					t.Fatalf("unexpected prompt with %d messages", len(m))
				}
				if len(m) > 1 {
					parts := m[len(m)-2].Parts
					result := m[len(m)-1].Parts[0].ToolResult
					if len(parts) != 2 || parts[0].Phase != "" || parts[0].PhaseModel != "" || parts[1].ToolUse.ID == "last" || parts[1].ToolUse.ID != result.ToolUseID || result.Content != "recent evidence" {
						t.Fatal("invalid portable round")
					}
				}
				return nil, failed
			}}
			_, err := c.runAgent(t.Context(), "survey", client, cfg, []llm.Part{{Text: "current"}}, func(cp *agent.TurnCheckpoint) {
				if tc.turns > 1 && (cp == nil || cp.PriorUsage.Output != 22) {
					t.Fatal("lost budget")
				}
			})
			if snap := live.Snapshot()[0]; !errors.Is(err, failed) || snap.Handoff != tc.want || snap.Turn != tc.turns {
				t.Fatalf("worker=%+v err=%v", snap, err)
			}
			if turn := c.cp.InProgressAgents["survey"]; turn.Model != "home" || turn.Messages[1].Parts[2].ToolUse.ID != "first" {
				t.Fatal("failed fallback displaced original")
			}
			w.SlotAcquired("home", false)
			if live.Snapshot()[0].Handoff != "" {
				t.Fatal("stale handoff on new slot")
			}
		})
	}
}
