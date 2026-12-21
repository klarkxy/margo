package review

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/tools"
)

func TestRecheckPTCDelivery(t *testing.T) {
	repo := t.TempDir()
	line := strings.Repeat("界", 900)
	if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte("first\n"+line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := json.RawMessage(`{"path":"x.go","start_line":2,"end_line":2}`)
	for _, mode := range []string{"count", "renumbered", "exact"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			store := agent.ResumeOutputs(dir, "review", "head", nil)
			t.Cleanup(store.Close)
			set, r := trackRecheckReads(tools.All(tools.Env{RepoDir: repo, Worktree: true, OutputCap: agent.ProgramOutputCap, Outputs: store}))
			r.head = "head"
			check := func(stage, want string) {
				t.Helper()
				for _, n := range []float64{1, 2} {
					expected := want
					if n == 1 {
						expected = ""
					}
					if got := (rebuttalEvidence{Path: "x.go", Line: n}).readPath(r.reads); got != expected {
						t.Fatalf("%s: line %.0f evidence %q, want %q", stage, n, got, expected)
					}
				}
			}
			cfg := agent.RunConfig{Model: "fake", Tools: set, OnReadPage: r.recordPage, ToolOutputCap: 512}
			run := cfg.NewPTCDelivery()
			data, err := run.Host().Call(ctx, "read_file", args)
			if err != nil || !strings.Contains(string(data), line) {
				t.Fatalf("missing complete host read: %v", err)
			}
			check("internal read", "")
			emit := data
			switch mode {
			case "count":
				emit = json.RawMessage(`1`)
			case "renumbered":
				emit = json.RawMessage(strings.NewReplacer(`"start_line":2`, `"start_line":1`, `"end_line":2`, `"end_line":1`).Replace(string(data)))
				if string(emit) == string(data) {
					t.Fatal("line numbers unchanged")
				}
			}
			part := run.Finish(ctx, "id", ptc.Result{Emits: []json.RawMessage{emit}}, nil)
			if part.ToolResult == nil || part.ToolResult.IsError {
				t.Fatalf("delivery failed: %+v", part.ToolResult)
			}
			check("initial delivery", "")
			if mode == "count" {
				if _, err := r.Call(ctx, args); err != nil {
					t.Fatal(err)
				}
				check("native read", "x.go")
				return
			}
			_, hint, ok := strings.Cut(part.ToolResult.Content, "[read_result id=")
			if !ok {
				t.Fatal("missing preview cursor")
			}
			id, _, _ := strings.Cut(hint, " ")
			var cp agent.TurnCheckpoint
			cfg.OnCheckpoint = func(turn agent.TurnCheckpoint) { cp = turn }
			stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
				if len(req.Messages) > 1 {
					return terminalEvents("", "done")
				}
				return []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "page", Name: "read_result"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: fmt.Sprintf(`{"id":%q}`, id)}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}
			}}
			res, err := agent.Run(ctx, stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "read page"}})
			if err != nil {
				t.Fatal(err)
			}
			var frame struct {
				Body string `json:"body"`
				Next *int   `json:"next_offset"`
			}
			first := res.Messages[2].Parts[0].ToolResult
			if first == nil || first.IsError || json.Unmarshal([]byte(first.Content), &frame) != nil || frame.Next == nil || !strings.Contains(frame.Body, "界") {
				t.Fatalf("expected partial source line: %+v", first)
			}
			check("partial page", "")
			sources := store.Sources()
			store.CloseKeeping(sources)
			saved := agent.ResumeOutputs(dir, "review", "head", sources)
			t.Cleanup(saved.Close)
			r = &recheckFileReader{head: "head", outputs: saved}
			r.seedFromResumedTurnCheckpoint(ctx, &cp)
			check("resumed partial page", "")
			tail := json.RawMessage(fmt.Sprintf(`{"id":%q,"offset":%d}`, id, *frame.Next))
			body, err := saved.Call(ctx, tail)
			if err != nil {
				t.Fatal(err)
			}
			page, ok := saved.DeliveredPage(tail, body)
			if !ok || json.Unmarshal([]byte(body), &frame) != nil || frame.Next != nil {
				t.Fatal("missing final page")
			}
			r.recordPage(page)
			want := ""
			if mode == "exact" {
				want = "x.go"
			}
			check("complete readback", want)
			saved.Close()
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("result cleanup: %v %v", entries, err)
			}
		})
	}
}

type inlineWorker struct{ agent.Tool }

func (inlineWorker) Name() string            { return "run_code" }
func (inlineWorker) Description() string     { return "inline test" }
func (inlineWorker) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (inlineWorker) ExecutePTC(ctx context.Context, _ json.RawMessage, h ptcworker.Host) (ptc.Result, error) {
	data, err := h.Call(ctx, "read_file", json.RawMessage(`{"path":"x.go"}`))
	return ptc.Result{Emits: []json.RawMessage{data}}, err
}
func TestRecheckInlinePTC(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte("guard\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store := agent.ResumeOutputs(t.TempDir(), "review", "head", nil)
	defer store.Close()
	set, r := trackRecheckReads(tools.All(tools.Env{RepoDir: repo, Worktree: true, Outputs: store}))
	r.head = "head"
	var cp agent.TurnCheckpoint
	cfg := agent.RunConfig{Model: "fake", Tools: append(set, inlineWorker{}), OnReadPage: r.recordPage, OnCheckpoint: func(c agent.TurnCheckpoint) { cp = c }}
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		if len(req.Messages) > 1 {
			return terminalEvents("", "done")
		}
		return []llm.Event{{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "inline", Name: "run_code"}}, {Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"code":"secret"}`}}, {Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}}, {Kind: llm.EventDone, StopReason: "tool_use"}}
	}}
	if _, err := agent.Run(t.Context(), stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}}); err != nil {
		t.Fatal(err)
	}
	ref := rebuttalEvidence{Path: "x.go", Line: 1}
	if ref.readPath(r.reads) != "x.go" || len(store.Sources()) != 0 || len(cp.Messages) != 3 {
		t.Fatal("expected inline evidence only")
	}
	raw, err := json.Marshal(cp)
	if err != nil || strings.Contains(string(raw), "secret") {
		t.Fatal("invalid checkpoint", err)
	}
	for _, mode := range []string{"complete", "changed", "partial", "missing", "failed", "other head", "other call", "other tool", "no host record"} {
		t.Run(mode, func(t *testing.T) {
			var c agent.TurnCheckpoint
			if err := json.Unmarshal(raw, &c); err != nil {
				t.Fatal(err)
			}
			reader := &recheckFileReader{head: "head", outputs: store}
			result := c.Messages[2].Parts[0].ToolResult
			want := ""
			switch mode {
			case "complete":
				want = "x.go"
			case "changed":
				result.Content = strings.Replace(result.Content, "guard", "other", 1)
			case "partial":
				result.Content = result.Content[:len(result.Content)-1]
			case "missing":
				c.Messages = c.Messages[:2]
			case "failed":
				result.IsError = true
			case "other head":
				reader.head = "other"
			case "other call":
				result.ToolUseID = "different"
				c.Messages[1].Parts[0].ToolUse.ID = "different"
			case "other tool":
				c.Messages[1].Parts[0].ToolUse.Name = "grep"
			case "no host record":
				c = agent.TurnCheckpoint{CompletedTurns: 1, Messages: c.Messages}
			}
			reader.seedFromResumedTurnCheckpoint(t.Context(), &c)
			if got := ref.readPath(reader.reads); got != want {
				t.Fatalf("got %q want %q", got, want)
			}
		})
	}
}
