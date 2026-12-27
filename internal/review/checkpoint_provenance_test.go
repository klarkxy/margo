package review

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestCheckpointLegacyReadProvenance(t *testing.T) {
	const header = "x.go (lines 1-2 of 2)\n"
	const body = "    1  actual line\n    2  more\n"
	const cache = "[system cache: installed module]\n"
	const replace = "[dependency replace: ../lib]\n"
	const batch = "=== [1/2] ===\n" + header + cache + body + "=== [2/2] ===\n"
	for _, test := range []struct {
		name, prefix                                  string
		missing, skipHeader, noCall, mismatched, want bool
	}{
		{name: "head", want: true},
		{name: "head-later-page", skipHeader: true, want: true},
		{name: "cache", prefix: header + cache},
		{name: "replace", prefix: header + replace},
		{name: "mixed-batch", prefix: batch + "y.go (lines 1-2 of 2)\n", want: true},
		{name: "no-call", noCall: true},
		{name: "wrong-page", mismatched: true},
		{name: "missing-delivered", missing: true, want: true},
		{name: "missing-cache", missing: true, prefix: header + cache},
		{name: "missing-replace", missing: true, prefix: header + replace},
		{name: "missing-source-header", missing: true, skipHeader: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts, common, old, key := legacyFixture(t)
			s := opts.Checkpoints
			id := strings.Repeat("A", 26)
			prefix := test.prefix
			if prefix == "" {
				prefix = header
			}
			path, tool, args := "x.go", "read_file", `{"path":"x.go"}`
			if strings.HasPrefix(prefix, batch) {
				path, tool, args = "y.go", "read_files", `{"files":[{"path":"x.go"},{"path":"y.go"}]}`
			}
			payload := prefix + body
			if !test.missing {
				if err := os.WriteFile(filepath.Join(s.dir, old+"."+id+".tmp"), []byte(payload), 0600); err != nil {
					t.Fatal(err)
				}
			}
			msgs := []llm.Message{llm.TextMessage("user", "task")}
			add := func(callID, tool, args, result string) {
				msgs = append(msgs, llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: callID, Name: tool, Args: json.RawMessage(args)}}}},
					llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: callID, Content: result}}}})
			}
			if !test.noCall {
				add("read", tool, args, "preview…\n[read_result id="+id+" offset=0]\n[compacted]\n[output truncated]\n")
			}
			page := func(offset int, text string) {
				frame, _ := json.Marshal(map[string]any{"body": text, "next_offset": offset + len(text)})
				add(fmt.Sprint(offset), "read_result", fmt.Sprintf(`{"id":%q,"offset":%d}`, id, offset), string(frame))
			}
			if !test.skipHeader {
				page(0, prefix)
			}
			delivered := body
			if test.mismatched {
				delivered = strings.Replace(body, "actual", "forged", 1)
			}
			page(len(prefix), delivered)
			source := agent.ResultSource{Head: opts.Input.Head, Windows: []agent.ReadWindow{{Path: "x.go", First: 1, Bounds: []int{len(prefix), len(payload)}}}}
			cp := Checkpoint{Version: checkpointFormatVersion, Key: old, Outputs: map[string]agent.ResultSource{id: source},
				InProgressAgents: map[string]agent.TurnCheckpoint{"recheck": {Messages: msgs, Model: "m", CompletedTurns: len(msgs) / 2}}}
			if err := s.Save(&cp); err != nil {
				t.Fatal(err)
			}
			c, release := beginCheckpoint(opts, common, key)
			defer release()
			if c == nil {
				t.Fatal("migration failed")
			}
			upgraded, err := s.Load(key)
			if err != nil || upgraded == nil {
				t.Fatal("missing upgraded record", err)
			}
			outputs := agent.ResumeOutputs(s.dir, key, opts.Input.Head, upgraded.Outputs)
			defer outputs.CloseKeeping(upgraded.Outputs)
			r := &recheckFileReader{head: opts.Input.Head, outputs: outputs}
			turn := upgraded.InProgressAgents["recheck"]
			r.seedFromResumedTurnCheckpoint(&turn)
			evidence := func(file string) bool { return (rebuttalEvidence{Path: file, Line: 1}).readPath(r.reads) != "" }
			if evidence(path) != test.want || path != "x.go" && evidence("x.go") {
				t.Fatalf("read evidence=%+v, want %s=%t", r.reads, path, test.want)
			}
			if _, err := outputs.Call(t.Context(), json.RawMessage(`{"id":"`+id+`"}`)); (err != nil) != test.missing {
				t.Fatalf("payload availability changed: %v", err)
			}
		})
	}
}

func TestCheckpointLegacyPreviouslyImportedSources(t *testing.T) {
	opts, common, old, key := legacyFixture(t)
	s := opts.Checkpoints
	id := strings.Repeat("A", 26)
	src := agent.ResultSource{Head: opts.Input.Head, Unavailable: true, Windows: []agent.ReadWindow{{Path: "x.go", First: 1, Bounds: []int{0, 3}}}}
	cp := Checkpoint{Key: key, Version: checkpointFormatVersion, ImportedFrom: old, Outputs: map[string]agent.ResultSource{id: src}}
	if err := s.Save(&cp); err != nil {
		t.Fatal(err)
	}
	c, release := beginCheckpoint(opts, common, key)
	if c == nil || !c.cp.LegacySourcesChecked || len(c.cp.Outputs[id].Windows) != 0 {
		release()
		t.Fatal("previous v8 import retained unverified legacy provenance")
	}
	c.recordSurveyDone(agent.Result{Text: "new"}, AgentReport{}, "task")
	release()
	saved, err := s.Load(key)
	if err != nil || saved == nil || !saved.LegacySourcesChecked || len(saved.Outputs[id].Windows) != 0 {
		t.Fatal("verification lost on next save", err)
	}
	// A native read saved later can outlive both its payload and the
	// originating worker. Do not reclassify it as an old-format result.
	saved.Outputs[id] = src
	if err := s.Save(saved); err != nil {
		t.Fatal(err)
	}
	c, release = beginCheckpoint(opts, common, key)
	defer release()
	if c == nil || len(c.cp.Outputs[id].Windows) != 1 {
		t.Fatal("native evidence removed on repeated resume")
	}
}
