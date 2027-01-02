package review

import (
	"encoding/json"
	"fmt"
	cacheStore "github.com/klarkxy/margo/internal/store"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
			set := tools.All(tools.Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap, Outputs: store})
			reader := newRecheckFileReader("head-a", set)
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
			_, err := agent.Run(t.Context(), stream, agent.RunConfig{Model: "fake", Tools: set, OnReadPage: reader.recordPage, OnToolResults: reader.recordToolResults}, []llm.Part{{Kind: llm.PartText, Text: "read"}})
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
	cache := t.TempDir()
	defer cacheStore.SetCacheDirForTest(cache)()
	dir := filepath.Join(cache, "checkpoints")
	store := NewCheckpointStore(dir)
	phase, reads := 0, 0
	var id string
	stream := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		isRecheck := false
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				if strings.Contains(p.Text, "rechecker") {
					isRecheck = true
				}
			}
		}
		if !isRecheck {
			last := req.Messages[len(req.Messages)-1]
			lastText := ""
			for _, p := range last.Parts {
				lastText += p.Text
			}
			switch {
			case strings.Contains(lastText, "plan the review"):
				return terminalEvents("", `{"directions":[{"name":"check","focus":"x.go","questions":["q?"]}]}`), nil
			case strings.Contains(lastText, "review direction"):
				return terminalEvents("", `{"findings":[]}`), nil
			default:
				return terminalEvents("", "survey summary"), nil
			}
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
			return nil, &llm.HTTPError{StatusCode: 429, RetryAfter: 5 * time.Minute, Body: "interrupt after page"}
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
		if phase == 0 {
			now := time.Now()
			old := now.Add(-20 * 24 * time.Hour)
			payload := filepath.Join(dir, key+"."+id+".tmp")
			orphan := filepath.Join(dir, key+"."+strings.Repeat("Z", 26)+".tmp")
			if err := os.WriteFile(orphan, []byte("unused"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{payload, orphan} {
				if err := os.Chtimes(file, old, old); err != nil {
					t.Fatal(err)
				}
			}
			cacheStore.CleanupLogs(now, cacheStore.LogSettings{KeepDays: 14})
			if _, err := os.Stat(payload); err != nil {
				t.Fatal("deleted referenced result")
			}
			if _, err := os.Stat(orphan); !os.IsNotExist(err) {
				t.Fatal("orphan retained")
			}
		}
		saved := agent.ResumeOutputs(dir, key, input.Head, cp.Outputs)
		r := &recheckFileReader{head: input.Head, outputs: saved}
		turn := cp.InProgressAgents["recheck"]
		r.seedFromResumedTurnCheckpoint(&turn)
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

func TestRecheckFoldedPage(t *testing.T) {
	dir := t.TempDir()
	line := strings.Repeat("a", 300)
	visible := map[int]string{}
	for i := 1; i <= 20; i++ {
		visible[i] = line
	}
	text := strings.Repeat(line+"\n", 20) + strings.Repeat("z", 70<<10) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	store := &agent.OutputStore{Dir: t.TempDir(), Head: "head"}
	defer store.Close()
	env := tools.Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap, Outputs: store, VisibleHead: map[string]map[int]string{"x.go": visible}}
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		if len(req.Messages) == 1 {
			return []llm.Event{{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "one", Name: "read_file"}}, {Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"x.go"}`}}, {Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}}, {Kind: llm.EventDone, StopReason: "tool_use"}}
		}
		return terminalEvents("", "done")
	}}
	res, err := agent.Run(t.Context(), stream, agent.RunConfig{Model: "fake", Tools: tools.All(env)}, []llm.Part{{Kind: llm.PartText, Text: "survey"}})
	if err != nil {
		t.Fatal(err)
	}
	preview := res.Messages[2].Parts[0].ToolResult.Content
	if !strings.Contains(preview, "[Same as diff: head lines 1-20]") {
		t.Fatal("missing fold")
	}
	_, hint, _ := strings.Cut(preview, "[read_result id=")
	id, _, _ := strings.Cut(hint, " ")
	r := &recheckFileReader{head: "head"}
	ev := rebuttalEvidence{Path: "x.go", Line: 21}
	for offset := 0; ; {
		args := json.RawMessage(fmt.Sprintf(`{"id":%q,"offset":%d}`, id, offset))
		body, err := store.Call(t.Context(), args)
		if err != nil {
			t.Fatal(err)
		}
		page, ok := store.DeliveredPage(args, body)
		if !ok {
			t.Fatal("missing source")
		}
		r.recordPage(page)
		var frame struct {
			Next *int `json:"next_offset"`
		}
		if err := json.Unmarshal([]byte(body), &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Next == nil {
			break
		}
		if ev.readPath(r.reads) != "" {
			t.Fatal("partial line recorded")
		}
		offset = *frame.Next
	}
	if ev.readPath(r.reads) != "x.go" || (rebuttalEvidence{Path: "x.go", Line: 20}).readPath(r.reads) != "" {
		t.Fatal("wrong evidence after fold")
	}
}

func TestRecheckCompactedReadUnderToolAndTurnOutputCapsRequiresReadResult(t *testing.T) {
	toolCalls := func(calls ...struct{ id, name, args string }) []llm.Event {
		var ev []llm.Event
		for _, c := range calls {
			ev = append(ev,
				llm.Event{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: c.id, Name: c.name}},
				llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: c.args}},
				llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
			)
		}
		return append(ev, llm.Event{Kind: llm.EventDone, StopReason: "tool_use"})
	}
	isRecheckReq := func(req llm.Request) bool {
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				if strings.Contains(p.Text, "rechecker") {
					return true
				}
			}
		}
		return false
	}

	t.Run("25-64 KiB single-line read_file exceeds ToolOutputCap and requires read_result", func(t *testing.T) {
		runCase := func(pageToEOF bool) finding.Recheck {
			input := testInput()
			input.RepoDir = t.TempDir()
			input.MainDir = input.RepoDir
			input.Head = "head-30k"
			input.Prior = []source.PriorFinding{{Finding: findingForTest("f1"), Replies: []source.ThreadReply{{Body: "guard present"}}}}
			// 30 KiB: > reviewToolOutputCap (24 KiB) but < agent.ModelOutputCap (64 KiB).
			if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("first\n"+strings.Repeat("x", 30<<10)+"\nlast\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var savedID string
			stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
				if !isRecheckReq(req) {
					last := req.Messages[len(req.Messages)-1]
					text := last.Parts[len(last.Parts)-1].Text
					switch {
					case strings.Contains(text, "plan the review"):
						return terminalEvents("", `{"directions":[{"name":"check","focus":"x.go","questions":["q?"]}]}`)
					case strings.Contains(text, "review direction"):
						return terminalEvents("", `{"findings":[]}`)
					default:
						return terminalEvents("", "survey summary")
					}
				}
				last := req.Messages[len(req.Messages)-1]
				res := last.Parts[0].ToolResult
				if res == nil {
					return toolCalls(struct{ id, name, args string }{"r1", "read_file", `{"path":"x.go","start_line":2}`})
				}
				if _, hint, ok := strings.Cut(res.Content, "[read_result id="); ok {
					savedID, _, _ = strings.Cut(hint, " ")
					if !pageToEOF {
						return terminalEvents("", `{"rechecks":[{"id":"f1","status":"rebutted","note":"Guard at x.go:2.","evidence":{"path":"x.go","line":2}}]}`)
					}
					return toolCalls(struct{ id, name, args string }{"p0", "read_result", fmt.Sprintf(`{"id":%q,"offset":0}`, savedID)})
				}
				var frame struct {
					Next *int `json:"next_offset"`
				}
				if err := json.Unmarshal([]byte(res.Content), &frame); err == nil && frame.Next != nil {
					return toolCalls(struct{ id, name, args string }{fmt.Sprintf("p%d", *frame.Next), "read_result", fmt.Sprintf(`{"id":%q,"offset":%d}`, savedID, *frame.Next)})
				}
				return terminalEvents("", `{"rechecks":[{"id":"f1","status":"rebutted","note":"Guard at x.go:2.","evidence":{"path":"x.go","line":2}}]}`)
			}}
			res, err := Run(t.Context(), Options{Input: input, Client: stream, Model: "fake", Plan: "survey"})
			if err != nil || len(res.Rechecks) != 1 {
				t.Fatalf("pageToEOF=%v: err=%v rechecks=%+v", pageToEOF, err, res.Rechecks)
			}
			return res.Rechecks[0]
		}
		if got := runCase(false); got.Status != finding.RecheckUnclear {
			t.Fatalf("unpaged 30 KiB read_file was falsely credited as evidence: %+v", got)
		}
		if got := runCase(true); got.Status != finding.RecheckRebutted {
			t.Fatalf("paged 30 KiB read_file should be accepted as rebutted: %+v", got)
		}
	})

	t.Run("parallel read_file calls exceeding TurnOutputCap are not credited until read_result completes", func(t *testing.T) {
		makeLines := func(tag string, n int) string {
			var b strings.Builder
			for i := 1; i <= n; i++ {
				fmt.Fprintf(&b, "// %s line %03d %s\n", tag, i, strings.Repeat("a", 85))
			}
			return b.String()
		}
		runCase := func(citePath string, citeLine int, pageCompacted bool) finding.Recheck {
			input := testInput()
			input.RepoDir = t.TempDir()
			input.MainDir = input.RepoDir
			input.Head = "head-turncap"
			input.Prior = []source.PriorFinding{{Finding: findingForTest("f1"), Replies: []source.ThreadReply{{Body: "guard present"}}}}
			// Three ~20 KiB files (each <= 24 KiB ToolOutputCap, total ~60 KiB > 48 KiB TurnOutputCap) + tiny uncompacted small.go.
			for _, name := range []string{"a.go", "b.go", "c.go"} {
				if err := os.WriteFile(filepath.Join(input.RepoDir, name), []byte(makeLines(name, 190)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(input.RepoDir, "small.go"), []byte("package s\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var aID string
			stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
				if !isRecheckReq(req) {
					last := req.Messages[len(req.Messages)-1]
					text := last.Parts[len(last.Parts)-1].Text
					switch {
					case strings.Contains(text, "plan the review"):
						return terminalEvents("", `{"directions":[{"name":"check","focus":"x.go","questions":["q?"]}]}`)
					case strings.Contains(text, "review direction"):
						return terminalEvents("", `{"findings":[]}`)
					default:
						return terminalEvents("", "survey summary")
					}
				}
				last := req.Messages[len(req.Messages)-1]
				if last.Parts[0].ToolResult == nil {
					return toolCalls(
						struct{ id, name, args string }{"r1", "read_file", `{"path":"a.go"}`},
						struct{ id, name, args string }{"r2", "read_file", `{"path":"b.go"}`},
						struct{ id, name, args string }{"r3", "read_file", `{"path":"c.go"}`},
						struct{ id, name, args string }{"r4", "read_file", `{"path":"small.go"}`},
					)
				}
				if len(last.Parts) == 4 {
					// First result (a.go) must have been compacted by TurnOutputCap water-filling.
					_, hint, ok := strings.Cut(last.Parts[0].ToolResult.Content, "[read_result id=")
					if !ok {
						t.Fatalf("expected a.go compacted by TurnOutputCap, got len=%d", len(last.Parts[0].ToolResult.Content))
					}
					aID, _, _ = strings.Cut(hint, " ")
					if pageCompacted {
						return toolCalls(struct{ id, name, args string }{"p0", "read_result", fmt.Sprintf(`{"id":%q,"offset":0}`, aID)})
					}
					return terminalEvents("", fmt.Sprintf(`{"rechecks":[{"id":"f1","status":"rebutted","note":"Guard at %s:%d.","evidence":{"path":%q,"line":%d}}]}`, citePath, citeLine, citePath, citeLine))
				}
				var frame struct {
					Next *int `json:"next_offset"`
				}
				if err := json.Unmarshal([]byte(last.Parts[0].ToolResult.Content), &frame); err == nil && frame.Next != nil {
					return toolCalls(struct{ id, name, args string }{fmt.Sprintf("p%d", *frame.Next), "read_result", fmt.Sprintf(`{"id":%q,"offset":%d}`, aID, *frame.Next)})
				}
				return terminalEvents("", fmt.Sprintf(`{"rechecks":[{"id":"f1","status":"rebutted","note":"Guard at %s:%d.","evidence":{"path":%q,"line":%d}}]}`, citePath, citeLine, citePath, citeLine))
			}}
			res, err := Run(t.Context(), Options{Input: input, Client: stream, Model: "fake", Plan: "survey"})
			if err != nil || len(res.Rechecks) != 1 {
				t.Fatalf("cite=%s:%d page=%v: err=%v rechecks=%+v", citePath, citeLine, pageCompacted, err, res.Rechecks)
			}
			return res.Rechecks[0]
		}
		if got := runCase("a.go", 2, false); got.Status != finding.RecheckUnclear {
			t.Fatalf("TurnOutputCap-compacted parallel read_file was falsely credited: %+v", got)
		}
		if got := runCase("small.go", 1, false); got.Status != finding.RecheckRebutted {
			t.Fatalf("uncompacted parallel sibling small.go should be credited: %+v", got)
		}
		if got := runCase("a.go", 2, true); got.Status != finding.RecheckRebutted {
			t.Fatalf("paged a.go via read_result should be accepted as rebutted: %+v", got)
		}
	})
}
