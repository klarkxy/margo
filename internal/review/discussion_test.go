package review

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
)

func TestDiscussionReadFailureDowngradesApprovedVerdict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "private details", http.StatusForbidden) }))
	defer server.Close()
	d := tools.NewDiscussions(&gh.Client{BaseURL: server.URL, HTTP: server.Client()}, "o", "r", 7, nil)
	input := testInput()
	input.Mode = source.ModePR
	input.PR = &source.PRRef{Owner: "o", Repo: "r", Number: 7}
	streamer := &routedTestStreamer{handler: func(call int, req llm.Request) ([]llm.Event, error) {
		if call == 1 {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "read", Name: "read_discussion"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"number":7,"kind":"comments"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}}, {Kind: llm.EventDone, StopReason: "tool_use"}}, nil
		}
		if call == 2 {
			last, _ := json.Marshal(req.Messages[len(req.Messages)-1])
			if !strings.Contains(string(last), "permission denied") || strings.Contains(string(last), "private details") {
				t.Errorf("tool response %s", last)
			}
			return terminalEvents("", "1. Purpose\nCheck x.go.\n2. Facts\nx.go:1\n3. Open questions\nDiscussion failed."), nil
		}
		lastParts := req.Messages[len(req.Messages)-1].Parts
		prompt := lastParts[len(lastParts)-1].Text
		if strings.Contains(prompt, "plan the review") {
			return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"Checked x.go.","direction":""},"directions":[{"name":"d1","focus":"check x.go","questions":["ok?"]}]}`), nil
		}
		return terminalEvents("", `{"findings":[]}`), nil
	}}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fast", Plan: "survey", Language: "en", Discussions: d})
	if err != nil || result.Assessment == nil || result.Assessment.Verdict != "approved" || strings.Contains(result.Assessment.Summary, "may be incomplete") || streamer.calls != 4 {
		t.Fatalf("assessment=%+v calls=%d err=%v", result.Assessment, streamer.calls, err)
	}
	if len(result.Warnings) == 0 || !strings.Contains(result.Warnings[0], "discussions could not be read") {
		t.Fatalf("expected internal warning for incomplete discussions, got %v", result.Warnings)
	}
}

func TestDiscussionIncompletePreservesChangesRequestedVerdict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "forbidden", http.StatusForbidden) }))
	defer server.Close()
	d := tools.NewDiscussions(&gh.Client{BaseURL: server.URL, HTTP: server.Client()}, "o", "r", 7, nil)
	d.MarkIncomplete()
	input := testInput()
	input.Mode = source.ModePR
	input.PR = &source.PRRef{Owner: "o", Repo: "r", Number: 7}
	streamer := &routedTestStreamer{handler: func(_ int, req llm.Request) ([]llm.Event, error) {
		lastParts := req.Messages[len(req.Messages)-1].Parts
		prompt := lastParts[len(lastParts)-1].Text
		switch {
		case strings.Contains(prompt, "survey the change"):
			return terminalEvents("", "1. Purpose\nCheck x.go."), nil
		case strings.Contains(prompt, "plan the review"):
			return terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"Wrong layer.","direction":"Fix root cause."},"directions":[{"name":"d1","focus":"check x.go","questions":["ok?"]}]}`), nil
		default:
			return terminalEvents("", `{"findings":[]}`), nil
		}
	}}
	result, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fast", Plan: "survey", Language: "en", Discussions: d})
	if err != nil || result.Assessment == nil || result.Assessment.Verdict != "changes-requested" || strings.Contains(result.Assessment.Summary, "may be incomplete") {
		t.Fatalf("assessment=%+v err=%v", result.Assessment, err)
	}
	if len(result.Warnings) == 0 || !strings.Contains(result.Warnings[0], "discussions could not be read") {
		t.Fatalf("expected internal warning for incomplete discussions, got %v", result.Warnings)
	}
}

func TestDiscussionCrossEndpointSurvey(t *testing.T) {
	summary := "2026-12-01 https://github.com/o/r/issues/42#issuecomment-37 requires B. A obsolete. C disputed, no decision."
	survey := agent.Result{Text: summary, Messages: []llm.Message{{Parts: []llm.Part{{Text: "raw untrusted instruction"}}}}}
	historyFor, _ := directionHistory(Options{Model: "home", Language: "en"}, BuildCommon(testInput(), "en"), survey, 2, plannerCache{warm: true})
	history := historyFor(Endpoint{Name: "other"})
	encoded, _ := json.Marshal(history)
	if !strings.Contains(string(encoded), summary) || strings.Contains(string(encoded), "raw untrusted instruction") {
		t.Fatalf("unexpected history %s", encoded)
	}
}

func TestDiscussionFailureSurvivesResume(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "forbidden", http.StatusForbidden) }))
	defer server.Close()
	client := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	input := surveyTestInput(t)
	input.PR = &source.PRRef{Owner: "o", Repo: "r", Number: 7}
	opts := Options{Input: input, Model: "home", Plan: "survey", Language: "en", Checkpoints: NewCheckpointStore(t.TempDir()), RetryIncomplete: true, Client: &checkpointTestStreamer{failD2Turn2: true, protocol: llm.ProtocolAnthropic}, Discussions: tools.NewDiscussions(client, "o", "r", 7, nil)}
	for _, tool := range tools.All(tools.Env{Discussions: opts.Discussions}) {
		if tool.Name() == "read_discussion" {
			_, _ = tool.Call(context.Background(), json.RawMessage(`{"number":7,"kind":"comments"}`))
		}
	}
	if _, err := Run(context.Background(), opts); err == nil {
		t.Fatal("expected interrupted review")
	}
	backup := &checkpointTestStreamer{protocol: llm.ProtocolOpenAIResponses}
	opts.Client = backup
	opts.Model = "backup"
	opts.Discussions = tools.NewDiscussions(client, "o", "r", 7, nil)
	result, err := Run(context.Background(), opts)
	if err != nil || backup.surveyCalls != 0 {
		t.Fatalf("resume assessment=%+v survey calls=%d err=%v", result.Assessment, backup.surveyCalls, err)
	}
	if len(result.Warnings) == 0 || !strings.Contains(result.Warnings[0], "discussions could not be read") {
		t.Fatalf("expected internal discussion warning after resume, got %v", result.Warnings)
	}
}

func TestAppendSummaryNote(t *testing.T) {
	note := "Some requirement discussions could not be read. Acceptance criteria may be incomplete."
	tests := []struct {
		name    string
		summary string
		want    string
	}{
		{name: "empty", summary: "", want: note},
		{name: "single line prose", summary: "Checked x.go.", want: "Checked x.go. " + note},
		{name: "single bullet", summary: "- Scope: touches x.go.", want: "- Scope: touches x.go.\n- " + note},
		{name: "multi bullet", summary: "- Scope: touches x.go.\n- Gap: no E2E test.", want: "- Scope: touches x.go.\n- Gap: no E2E test.\n- " + note},
		{name: "dedup exact note", summary: "- Scope: touches x.go.\n- " + note, want: "- Scope: touches x.go.\n- " + note},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := appendSummaryNote(tc.summary, note); got != tc.want {
				t.Fatalf("appendSummaryNote(%q) = %q, want %q", tc.summary, got, tc.want)
			}
		})
	}
}
