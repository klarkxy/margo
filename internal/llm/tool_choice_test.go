package llm

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestToolChoiceNonePreservesToolsAcrossProtocols(t *testing.T) {
	baseReq := Request{
		Model:  "test-model",
		System: "sys",
		Tools: []ToolDef{{
			Name:        "read_file",
			Description: "read a file",
			Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		Messages: []Message{TextMessage("user", "hi")},
	}
	noneReq := baseReq
	noneReq.ToolChoice = ToolChoiceNone

	c1, c2 := captureWireRequest(t, ProtocolOpenAIChat, baseReq), captureWireRequest(t, ProtocolOpenAIChat, noneReq)
	if !reflect.DeepEqual(c1["tools"], c2["tools"]) {
		t.Fatalf("openai chat tools changed when ToolChoice=none")
	}
	if c2["tool_choice"] != "none" {
		t.Fatalf("expected openai chat tool_choice=none, got %v", c2["tool_choice"])
	}

	r1, r2 := captureWireRequest(t, ProtocolOpenAIResponses, baseReq), captureWireRequest(t, ProtocolOpenAIResponses, noneReq)
	if !reflect.DeepEqual(r1["tools"], r2["tools"]) {
		t.Fatalf("openai responses tools changed when ToolChoice=none")
	}
	if r2["tool_choice"] != "none" {
		t.Fatalf("expected openai responses tool_choice=none, got %v", r2["tool_choice"])
	}

	a1, a2 := captureWireRequest(t, ProtocolAnthropic, baseReq), captureWireRequest(t, ProtocolAnthropic, noneReq)
	if !reflect.DeepEqual(a1["tools"], a2["tools"]) {
		t.Fatalf("anthropic tools changed when ToolChoice=none")
	}
	tc, ok := a2["tool_choice"].(map[string]any)
	if !ok || tc["type"] != "none" {
		t.Fatalf("expected anthropic tool_choice={type:none}, got %#v", a2["tool_choice"])
	}
}
