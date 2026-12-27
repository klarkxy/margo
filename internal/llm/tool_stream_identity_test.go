package llm

import (
	"encoding/json"
	"errors"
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
		{"mismatched item", ProtocolOpenAIResponses, []string{
			`{"type":"response.output_item.added","output_index":1,"item":{"id":"a","call_id":"A","type":"function_call","name":"read_file"}}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"b","delta":"{}"}`}},
		{"overlap", ProtocolAnthropic, []string{
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a","name":"read_file"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"b","name":"read_base_file"}}`,
			`{"type":"content_block_stop","index":1}`, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := probeStream(t, tc.protocol, tc.frames...)
			var protocol *StreamProtocolError
			if !errors.As(err, &protocol) || !IsFailoverEligibleError(err) {
				t.Fatalf("conflicting identity: %T %v", err, err)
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

func TestMalformedProviderFramesAreTyped(t *testing.T) {
	for _, protocol := range allProtocols {
		t.Run(protocol, func(t *testing.T) {
			_, err := probeStream(t, protocol, "{broken")
			var malformed *StreamProtocolError
			var syntax *json.SyntaxError
			if !errors.As(err, &malformed) || !errors.As(err, &syntax) || !IsFailoverEligibleError(err) || IsTransientError(err) {
				t.Fatalf("response must preserve the decoder error and allow failover without replay: %T %v", err, err)
			}
		})
	}
	for _, tc := range []struct{ protocol, frame string }{
		{ProtocolAnthropic, `{"type":"content_block_delta","delta":{"type":"text_delta","text":42}}`},
		{ProtocolAnthropic, `{"type":"content_block_start","content_block":{"type":"tool_use","id":42}}`},
		{ProtocolAnthropic, `{"type":"message_delta","delta":{"stop_reason":42}}`},
		{ProtocolOpenAIResponses, `{"type":"response.output_item.added","item":{"type":"function_call","name":42}}`},
	} {
		_, err := probeStream(t, tc.protocol, tc.frame)
		var malformed *StreamProtocolError
		var field *json.UnmarshalTypeError
		if !errors.As(err, &malformed) || !errors.As(err, &field) {
			t.Errorf("%s: %T %v", tc.frame, err, err)
		}
	}
}
