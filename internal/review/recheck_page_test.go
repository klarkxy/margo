package review

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
)

func TestRecheckLongLineRequiresCompleteReadback(t *testing.T) {
	for _, name := range []string{"read_file", "read_files"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			text := "first\n" + strings.Repeat("x", 70<<10) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			store := &agent.OutputStore{Dir: t.TempDir(), Head: "head-a"}
			defer store.Close()
			set, reader := trackRecheckReads(tools.All(tools.Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap, Outputs: store}))
			reader.head = "head-a"
			ev := rebuttalEvidence{Path: "x.go", Line: 2}
			var id string
			step := 0
			stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
				step++
				call := func(tool, args string) []llm.Event {
					return []llm.Event{
						{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: fmt.Sprint(step), Name: tool}},
						{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: args}},
						{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
						{Kind: llm.EventDone, StopReason: "tool_use"},
					}
				}
				if step == 1 {
					args := `{"path":"x.go","start_line":2}`
					if name == "read_files" {
						args = `{"files":[{"path":"x.go","end_line":1},` + args + `]}`
					}
					return call(name, args)
				}
				result := req.Messages[len(req.Messages)-1].Parts[0].ToolResult
				if result == nil || result.IsError {
					t.Fatal("missing successful tool result")
				}
				var offset int
				if step == 2 {
					_, hint, ok := strings.Cut(result.Content, "[read_result id=")
					if !ok {
						t.Fatal("missing saved result")
					}
					id, _, _ = strings.Cut(hint, " ")
				} else {
					var frame struct {
						Next *int `json:"next_offset"`
					}
					if err := json.Unmarshal([]byte(result.Content), &frame); err != nil {
						t.Fatal(err)
					}
					if frame.Next == nil {
						if step < 4 || ev.readPath(reader.reads) != "x.go" {
							t.Fatal("complete line not recorded")
						}
						return terminalEvents("", "done")
					}
					offset = *frame.Next
				}
				if ev.readPath(reader.reads) != "" {
					t.Fatal("preview or partial page counted as evidence")
				}
				return call("read_result", fmt.Sprintf(`{"id":%q,"offset":%d}`, id, offset))
			}}
			_, err := agent.Run(t.Context(), stream, agent.RunConfig{Model: "fake", Tools: set, OnReadPage: reader.recordPage}, []llm.Part{{Kind: llm.PartText, Text: "read"}})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRecheckPageCoverageIsScoped(t *testing.T) {
	r := &recheckFileReader{head: "a"}
	page := agent.ReadPage{ID: "one", Head: "a", Windows: []agent.ReadWindow{{Path: "x", First: 7, Bounds: []int{8, 80, 120}}}, Start: 40, End: 80}
	r.recordPage(page)
	r.recordPage(page)
	page.Start, page.End = 8, 39
	r.recordPage(page)
	page.Start, page.End = 39, 40
	page.Head = "b"
	r.recordPage(page)
	page.Head = "a"
	page.ID = "two"
	r.recordPage(page)
	if len(r.reads) != 0 {
		t.Fatal("gap, duplicate, wrong head or unrelated result supplied evidence")
	}
	page.ID = "one"
	r.recordPage(page)
	if (rebuttalEvidence{Path: "x", Line: 7}).readPath(r.reads) != "x" || (rebuttalEvidence{Path: "x", Line: 8}).readPath(r.reads) != "" {
		t.Fatal("incorrect line coverage")
	}
}

func TestRecheckPageCheckpointResume(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	input.Head = "head-a"
	input.Prior = []source.PriorFinding{{Finding: findingForTest("f1"), Replies: []source.ThreadReply{{Body: "guard present"}}}}
	path := filepath.Join(input.RepoDir, "x.go")
	if err := os.WriteFile(path, []byte("first\n"+strings.Repeat("x", 70<<10)+"\nlast\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store := NewCheckpointStore(dir)
	phase, reads := 0, 0
	var id string
	stream := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		if !strings.Contains(req.Messages[0].Parts[2].Text, "rechecker") {
			return terminalEvents("", `{"findings":[]}`), nil
		}
		call := func(name, args string) ([]llm.Event, error) {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: fmt.Sprint(len(req.Messages)), Name: name}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: args}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}}, {Kind: llm.EventDone, StopReason: "tool_use"}}, nil
		}
		result := req.Messages[len(req.Messages)-1].Parts[0].ToolResult
		if result == nil {
			reads++
			if reads > 1 {
				return nil, fmt.Errorf("repeated original read")
			}
			return call("read_file", `{"path":"x.go","start_line":2}`)
		}
		if result.IsError {
			return nil, fmt.Errorf("readback failed: %s", result.Content)
		}
		if _, hint, ok := strings.Cut(result.Content, "[read_result id="); ok {
			id, _, _ = strings.Cut(hint, " ")
			return call("read_result", fmt.Sprintf(`{"id":%q}`, id))
		}
		var frame struct {
			Next *int   `json:"next_offset"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal([]byte(result.Content), &frame); err != nil {
			return nil, err
		}
		if phase == 0 || phase == 1 && frame.Next == nil {
			return nil, &llm.HTTPError{StatusCode: 400, Body: "interrupt after page"}
		}
		if frame.Next != nil {
			return call("read_result", fmt.Sprintf(`{"id":%q,"offset":%d}`, id, *frame.Next))
		}
		if !strings.Contains(frame.Body, "    3  last") {
			return nil, fmt.Errorf("lost saved tail")
		}
		return terminalEvents("", `{"rechecks":[{"id":"f1","status":"rebutted","note":"Guard at x.go:2.","evidence":{"path":"x.go","line":2}}]}`), nil
	}}
	opts := Options{Input: input, Client: stream, Model: "fake", Plan: "groups", Checkpoints: store, RetryIncomplete: true}
	for ; phase < 2; phase++ {
		if _, err := Run(t.Context(), opts); err == nil {
			t.Fatal("expected interruption")
		}
		if phase == 0 {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		if len(paths) != 1 {
			t.Fatalf("checkpoint count %d", len(paths))
		}
		key := strings.TrimSuffix(filepath.Base(paths[0]), ".json")
		cp, err := store.Load(key)
		if err != nil || cp == nil {
			t.Fatal("missing checkpoint")
		}
		saved := agent.ResumeOutputs(dir, key, input.Head, cp.Outputs)
		r := &recheckFileReader{head: input.Head, outputs: saved}
		turn := cp.InProgressAgents["recheck"]
		r.seedFromResumedTurnCheckpoint(t.Context(), &turn)
		for _, line := range []float64{2, 3} {
			got := (rebuttalEvidence{Path: "x.go", Line: line}).readPath(r.reads)
			if (got == "x.go") != (phase == 1) {
				t.Fatalf("phase %d line %.0f evidence %q", phase, line, got)
			}
		}
		saved.CloseKeeping(cp.Outputs)
	}
	res, err := Run(t.Context(), opts)
	if err != nil || len(res.Rechecks) != 1 || res.Rechecks[0].Status != finding.RecheckRebutted || reads != 1 {
		t.Fatalf("resume: %v %+v", err, res.Rechecks)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("left checkpoint files: %v %v", entries, err)
	}
}
