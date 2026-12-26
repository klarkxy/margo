package llm

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func probeStream(t *testing.T, protocol string, frames ...string) (completion, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			writeSSE(w, frame)
		}
	}))
	defer server.Close()
	client := &Client{Provider: Provider{BaseURL: server.URL, Protocol: protocol, APIKey: "test-key"}}
	return completeOnce(t.Context(), client, Request{Model: "m"})
}

func TestStreamRejectsConflictingToolIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, protocol string
		frames         []string
	}{
		{"pending ID", ProtocolOpenAIChat, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a"}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"read_file","arguments":"{}"}}]}}]}`, "[DONE]"}},
		{"changed name", ProtocolOpenAIChat, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"read_file"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"grep","arguments":"{}"}}]}}]}`, "[DONE]"}},
		{"overlap", ProtocolAnthropic, []string{
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a","name":"read_file"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"b","name":"read_base_file"}}`,
			`{"type":"content_block_stop","index":1}`, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := probeStream(t, tc.protocol, tc.frames...); err == nil {
				t.Fatalf("accepted conflicting identity: %v", got.ToolArgs)
			}
		})
	}
}

func TestResponsesProbeHonorsSnapshotsAndReusedIndices(t *testing.T) {
	const a = `{"type":"response.output_item.added","output_index":1,"item":{"id":"a","call_id":"A","type":"function_call","name":"first"}}`
	const b = `{"type":"response.output_item.added","output_index":1,"item":{"id":"b","call_id":"B","type":"function_call","name":"second"}}`
	const end = `{"type":"response.completed"}`
	got, err := probeStream(t, ProtocolOpenAIResponses, a,
		`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"a","delta":"{\"x\":"}`,
		`{"type":"response.function_call_arguments.done","output_index":1,"item_id":"a"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"a","type":"function_call","arguments":"{\"x\":1}"}}`, end)
	if err != nil || got.ToolArgs["first"] != `{"x":1}` {
		t.Errorf("late snapshot: %v %v", got.ToolArgs, err)
	}
	got, err = probeStream(t, ProtocolOpenAIResponses, a,
		`{"type":"response.function_call_arguments.done","output_index":1,"item_id":"a","arguments":"{}"}`, b,
		`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"b","delta":"{\"x\":2}"}`, end)
	if err != nil || got.ToolArgs["first"] != "{}" || got.ToolArgs["second"] != `{"x":2}` {
		t.Errorf("index reuse: %v %v", got.ToolArgs, err)
	}
}
