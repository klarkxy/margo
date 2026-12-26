package review

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func checkpointWithWorkers(n, size int) Checkpoint {
	history := []llm.Message{llm.TextMessage("user", "shared-prompt "+strings.Repeat("a", size)), llm.TextMessage("assistant", "survey summary")}
	history[1].Parts[0].Cache = true
	cp := Checkpoint{Version: checkpointFormatVersion, Key: strings.Repeat("a", 64), SurveyDone: true, SurveyEndpoint: "home", SurveyMessages: history, SurveyCache: agent.ExtractCacheMarks(history), InProgressAgents: make(map[string]agent.TurnCheckpoint)}
	for i := range n {
		name := fmt.Sprintf("reviewer-d%d", i+1)
		messages := agent.CloneMessagesWithCacheMarks(history, cp.SurveyCache)
		messages = append(messages, llm.TextMessage("user", "task "+name), llm.TextMessage("assistant", "answer "+name))
		cp.InProgressAgents[name] = agent.TurnCheckpoint{Model: "home", BaseHistoryLen: 2, CompletedTurns: i + 1, Messages: messages, CacheMarks: cp.SurveyCache, PriorUsage: llm.Usage{CacheRead: i + 1}}
	}
	return cp
}

func TestCheckpointSharesExactHistoryOnlyAndRestoresIndependentWorkers(t *testing.T) {
	dir := t.TempDir()
	store := NewCheckpointStore(dir)
	cp := checkpointWithWorkers(6, 32<<10)
	for _, name := range []string{"reviewer-d3", "reviewer-d4"} {
		w := cp.InProgressAgents[name]
		w.Messages[0].Parts[0].Text = "compact-prompt " + strings.Repeat("b", 4096)
	}
	other := cp.InProgressAgents["reviewer-d5"]
	other.Model = "overflow"
	cp.InProgressAgents["reviewer-d5"] = other
	diff := cp.InProgressAgents["reviewer-d6"]
	diff.Messages[0].Parts[0].Text = "different-prompt"
	before, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&cp); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, cp.Key+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(raw, []byte("shared-prompt")) != 2 || bytes.Count(raw, []byte("compact-prompt")) != 1 || bytes.Count(raw, []byte("different-prompt")) != 1 {
		t.Fatalf("expected one survey copy, one identical overflow copy, one compact copy and a distinct history. Stored %d bytes vs %d", len(raw), len(before))
	}
	after, _ := json.Marshal(cp)
	if !bytes.Equal(before, after) {
		t.Fatal("persistence mutated the live checkpoint")
	}
	loaded, err := store.Load(cp.Key)
	if err != nil || loaded == nil {
		t.Fatalf("load %v: %v", loaded, err)
	}
	var plain Checkpoint
	if err := json.Unmarshal(before, &plain); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*loaded, plain) {
		t.Fatal("checkpoint round trip lost worker state")
	}
	for _, pair := range [][2]string{{"reviewer-d1", "reviewer-d2"}, {"reviewer-d3", "reviewer-d4"}} {
		loaded.InProgressAgents[pair[0]].Messages[0].Parts[0].Text = "changed"
		if loaded.InProgressAgents[pair[1]].Messages[0].Parts[0].Text == "changed" || loaded.SurveyMessages[0].Parts[0].Text == "changed" {
			t.Fatal("shared mutable history after load")
		}
	}
	// Older readers must see only full, independently resumable histories.
	var old Checkpoint
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	for name, worker := range old.InProgressAgents {
		if !reflect.DeepEqual(worker, plain.InProgressAgents[name]) {
			t.Fatalf("legacy reader saw an incomplete prefix for %s", name)
		}
	}
}

func TestCheckpointRejectsMismatchedSharedHistory(t *testing.T) {
	store := NewCheckpointStore(t.TempDir())
	cp := checkpointWithWorkers(2, 512)
	data, err := marshalCheckpoint(&cp)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*checkpointRecord)
	}{
		{"missing survey", func(r *checkpointRecord) { r.SurveyMessages = nil }},
		{"mixed model", func(r *checkpointRecord) { r.SurveyEndpoint = "other" }},
		{"wrong length", func(r *checkpointRecord) { r.SurveyMessages = r.SurveyMessages[:1] }},
		{"duplicate", func(r *checkpointRecord) { r.InProgressAgents = cp.InProgressAgents }},
		{"empty tail", func(r *checkpointRecord) {
			g := r.Shared[0]
			worker := g.Tails["reviewer-d1"]
			worker.Messages = nil
			g.Tails["reviewer-d1"] = worker
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var record checkpointRecord
			if err := json.Unmarshal(data, &record); err != nil || len(record.Shared) != 1 {
				t.Fatalf("serialized fixture %v", err)
			}
			tc.mutate(&record)
			bad, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(store.dir, cp.Key+".json"), bad, 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := store.Load(cp.Key); err != nil || got != nil {
				t.Fatalf("unsafe resume: got %v err %v", got, err)
			}
		})
	}
}

func TestCheckpointResumesAfterTruncatedToolArguments(t *testing.T) {
	store := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("a", 64)
	cp := newCheckpointCoordinator(store, key, "home", false)
	initial := []llm.Part{{Kind: llm.PartText, Text: "task"}}
	cfg := agent.RunConfig{Model: "home", MaxTurns: 10, Tools: []agent.Tool{staticReadTool{out: "ok"}}}
	cfg.CheckpointModel = "home"
	cfg.Resume, cfg.OnCheckpoint = cp.agentHooks("survey", cfg)
	client := &sequenceStreamer{responses: [][]llm.Event{
		toolCallEvents("broken", "read_file", `{"path":"unterminated`),
		toolCallEvents("valid", "read_file", `{"path":"a.go"}`),
		terminalEvents("", "done"),
	}}
	if _, err := agent.Run(t.Context(), client, cfg, initial); err != nil {
		t.Fatal(err)
	}

	// Open a fresh coordinator so an in-memory copy cannot hide a failed
	// disk write. Neither the rejected call nor its repair should replay.
	reopened := newCheckpointCoordinator(store, key, "home", false)
	cfg.Resume, cfg.OnCheckpoint = reopened.agentHooks("survey", cfg)
	if cfg.Resume == nil || cfg.Resume.CompletedTurns != 2 {
		t.Fatalf("missing persisted turn after malformed tool arguments: %+v", cfg.Resume)
	}
	resumed := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "done")}}
	res, err := agent.Run(t.Context(), resumed, cfg, initial)
	if err != nil || len(resumed.requests) != 1 || res.Stats.Turns != 3 {
		t.Fatalf("unexpected resume: %+v, %v", res.Stats, err)
	}
	msgs := resumed.requests[0].Messages
	if len(msgs) != 5 || !msgs[2].Parts[0].ToolResult.IsError || msgs[2].Parts[0].ToolResult.ToolUseID != "broken" ||
		msgs[4].Parts[0].ToolResult.IsError || msgs[4].Parts[0].ToolResult.ToolUseID != "valid" {
		t.Fatalf("expected paired rejection and successful retry, got %+v", msgs)
	}
}

func BenchmarkCheckpointFanout(b *testing.B) {
	cp := checkpointWithWorkers(6, 560<<10)
	for _, tc := range []struct {
		name   string
		encode func(*Checkpoint) ([]byte, error)
	}{
		{"inline", func(cp *Checkpoint) ([]byte, error) { return json.Marshal(cp) }},
		{"shared", marshalCheckpoint},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var data []byte
			var err error
			for b.Loop() {
				data, err = tc.encode(&cp)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(data)), "bytes/file")
		})
	}
}
