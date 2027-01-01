package review

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestCheckpointChatWirePrefix(t *testing.T) {
	// Capture the SDK's actual bytes. Marshaling llm.Message for comparison
	// would hide the same normalization that occurs on disk.
	bodies := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		bodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	client := &llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat, BaseURL: server.URL, APIKey: "test-key"}}
	wire := func(msgs []llm.Message) []byte {
		t.Helper()
		req := llm.Request{Model: "model", System: "system", Messages: msgs,
			Tools: []llm.ToolDef{{Name: "grep", Schema: json.RawMessage(`{"type":"object"}`)}}}
		for _, err := range client.Stream(t.Context(), req) {
			if err != nil {
				t.Fatal(err)
			}
		}
		return <-bodies
	}

	turn := func(id, args string) []llm.Message {
		return []llm.Message{
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: "reasoning"}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: "grep", Args: json.RawMessage(args)}},
			}},
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{
				ToolUseID: id, Content: strings.Repeat("source line\n", 2048),
			}}}},
		}
	}
	common := CommonPrompts{Repository: "repo", Change: "change"}
	history := []llm.Message{{Role: "user", Parts: surveyInitialParts(common, "survey")}}
	history = append(history, turn("s", " {\n  \"pattern\": \"a < b && b > c\" } ")...)
	history = markLastPartCache(append(history, llm.TextMessage("assistant", "summary")))
	messages := append(agent.CloneMessagesWithCacheMarks(history, nil), llm.TextMessage("user", "review"))
	messages = append(messages, turn("r", `{"pattern":"a  b\\u003e", "n":9007199254740993}`)...)
	before := wire(messages)

	store := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("a", 64)
	cp := newCheckpointCoordinator(store, key, "model", false)
	cp.recordSurveyDone(agent.Result{Text: "summary", Messages: history}, AgentReport{}, "survey")
	cp.saveTurn("reviewer", agent.TurnCheckpoint{Model: "model", CompletedTurns: 1, BaseHistoryLen: len(history),
		Messages: messages, CacheMarks: agent.ExtractCacheMarks(messages)})
	reloaded := newCheckpointCoordinator(store, key, "model", false)
	survey, _, ok := reloaded.surveyState(common, Options{surveyTaskText: "survey"}, nil)
	if !ok {
		t.Fatal("missing survey")
	}
	resume, _ := reloaded.agentHooks("reviewer", agent.RunConfig{Model: "model", History: survey.Messages})
	if resume == nil {
		t.Fatal("missing worker")
	}
	after := wire(resume.Messages)
	n := 0
	for n < len(before) && n < len(after) && before[n] == after[n] {
		n++
	}
	t.Logf("identical Chat request prefix after resume: %d/%d bytes (resumed size %d)", n, len(before), len(after))
	if !bytes.Equal(before, after) {
		t.Fatal("resuming rewrote the Chat request")
	}
}

func TestCheckpointToolArgsStayWithTheirWorker(t *testing.T) {
	cp := checkpointWithWorkers(2, 32)
	// Same call ID, position and JSON value. Only the wire spellings differ.
	want := map[string]string{"reviewer-d1": `{"q": "a&b"}`, "reviewer-d2": `{ "q":"a\u0026b" }`}
	for name, args := range want {
		cp.InProgressAgents[name].Messages[3].Parts = []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "c", Name: "grep", Args: json.RawMessage(args)}},
		}
	}
	s := NewCheckpointStore(t.TempDir())
	if err := s.Save(&cp); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.Load(cp.Key)
	if err != nil || loaded == nil {
		t.Fatalf("load failed: %v", err)
	}
	for name, args := range want {
		if got := string(loaded.InProgressAgents[name].Messages[3].Parts[0].ToolUse.Args); got != args {
			t.Fatalf("%s replayed %q, want %q", name, got, args)
		}
	}
}

func TestCheckpointToolArgsCannotOverrideStoredValue(t *testing.T) {
	const original = `{"n":9007199254740993}`
	call := &llm.ToolUse{Args: json.RawMessage(original)}
	msgs := []llm.Message{{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: call}}}}
	if len(captureToolArgs(msgs)) != 0 {
		t.Fatal("duplicated unchanged arguments")
	}
	restoreToolArgs(msgs, []checkpointToolArgs{
		{Message: -1}, {Part: 1}, {Args: "{"}, {Args: `{"n":9007199254740992}`},
	})
	if string(call.Args) != original {
		t.Fatal("invalid or mismatched spelling replaced the original value")
	}
}

func TestCheckpointIgnoresCorruptToolArgs(t *testing.T) {
	store := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("a", 64)
	msg, err := json.Marshal(llm.Message{Role: "assistant", Parts: []llm.Part{
		{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "c", Name: "grep", Args: json.RawMessage(`{}`)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const valid = `{"message":0,"part":0,"args":"{ }"}`
	for _, tc := range []struct {
		name, survey, shared, workers string
		wantPrefix, wantTail          string
	}{
		{"wrong containers", `{}`, `true`, `[]`, "{}", "{}"},
		{"bad entries", `[{"message":0,"part":0,"args":{}}]`,
			`[{"message":9223372036854775808,"part":0,"args":"{  }"},` + valid + `]`,
			`{"a":false,"b":[{"message":0,"part":"0","args":"{  }"},` + valid + `]}`, "{ }", "{ }"},
		{"missing or null indices", `[{"part":0,"args":"{ }"}]`,
			`[{"message":0,"args":"{ }"}]`, `{"b":[{"message":null,"part":0,"args":"{ }"}]}`, "{}", "{}"},
		{"invalid or different values", `[{"message":0,"part":0,"args":"{"}]`,
			`[{"message":0,"part":0,"args":"[]"}]`, `{"b":[{"message":0,"part":0,"args":"null"}]}`, "{}", "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(`{
				"version":%d,"key":%q,"survey_done":true,"completed_reviewers":{"done":{}},
				"survey_messages":[%s],"survey_tool_args":%s,"worker_tool_args":%s,
				"shared_histories":[{"model":"model","messages":[%s],"tool_args":%s,"tails":{
					"a":{"model":"model","base_history_len":1,"completed_turns":1,"messages":[%s]},
					"b":{"model":"model","base_history_len":1,"completed_turns":2,"messages":[%s]}
				}}]
			}`, checkpointFormatVersion, key, msg, tc.survey, tc.workers, msg, tc.shared, msg, msg)
			if err := os.WriteFile(filepath.Join(store.dir, key+".json"), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			cp, err := store.Load(key)
			if err != nil || cp == nil || !cp.SurveyDone || len(cp.CompletedReviewers) != 1 {
				t.Fatalf("lost checkpoint: %v, %v", cp, err)
			}
			a, b := cp.InProgressAgents["a"], cp.InProgressAgents["b"]
			if a.CompletedTurns != 1 || b.CompletedTurns != 2 || len(a.Messages) != 2 || len(b.Messages) != 2 {
				t.Fatal("lost worker progress")
			}
			args := func(m llm.Message) string { return string(m.Parts[0].ToolUse.Args) }
			if args(cp.SurveyMessages[0]) != "{}" || args(a.Messages[0]) != tc.wantPrefix ||
				args(b.Messages[0]) != tc.wantPrefix || args(a.Messages[1]) != "{}" || args(b.Messages[1]) != tc.wantTail {
				t.Fatal("corrupt metadata replaced stored arguments or discarded a valid spelling")
			}
		})
	}
}

func TestCheckpointToolArgsSharePrefixOnce(t *testing.T) {
	cp := checkpointWithWorkers(8, 32)
	const args = "{ \"pattern\": \"shared-expression < input\" }"
	makePart := func() llm.Part {
		return llm.Part{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "s", Name: "grep", Args: json.RawMessage(args)}}
	}
	cp.SurveyMessages[1].Parts = append(cp.SurveyMessages[1].Parts, makePart())
	for _, turn := range cp.InProgressAgents {
		turn.Messages[1].Parts = append(turn.Messages[1].Parts, makePart())
	}
	raw, err := marshalCheckpoint(&cp)
	if err != nil {
		t.Fatal(err)
	}
	// One normal JSON copy and one wire spelling regardless of fan-out.
	if n := bytes.Count(raw, []byte("shared-expression")); n != 2 {
		t.Fatalf("shared arguments stored %d times", n)
	}
	var record checkpointRecord
	if err := json.Unmarshal(raw, &record); err != nil || !record.restoreHistories() {
		t.Fatalf("restore: %v", err)
	}
	for name, turn := range record.InProgressAgents {
		if got := string(turn.Messages[1].Parts[1].ToolUse.Args); got != args {
			t.Fatalf("%s lost spelling %q", name, got)
		}
	}
}
