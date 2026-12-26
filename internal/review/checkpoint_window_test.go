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
		turn.Messages[2] = output("survey", strings.Replace(original, "caller.go", "other.go", 1))
		if workerHistoryForRetry(turn, cfg) != nil {
			t.Fatal("accepted unprovable receipt")
		}
	}
}
