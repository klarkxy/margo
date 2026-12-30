package llm

import "testing"

func TestFlashChatOutputFields(t *testing.T) {
	const model = "vendor/deepseek-v4.1-flash"
	for _, tc := range []struct {
		name, model, effort                 string
		limit                               int
		wantMax, wantCompletion, wantEffort any
	}{
		{"unset probe", model, "", 0, nil, nil, nil},
		{"explicit small limit", model, "none", 64, float64(64), nil, "none"},
		{"explicit large limit", model, "high", 48_000, float64(48_000), nil, "high"},
		{"bounded replay", model, "", 8192, float64(8192), nil, "low"},
		{"other model", "vendor/another-model", "", 2048, nil, float64(2048), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := captureWireRequest(t, ProtocolOpenAIChat, Request{Model: tc.model, Effort: tc.effort, MaxTokens: tc.limit})
			if body["max_tokens"] != tc.wantMax || body["max_completion_tokens"] != tc.wantCompletion || body["reasoning_effort"] != tc.wantEffort {
				t.Errorf("max_tokens=%v max_completion_tokens=%v effort=%v", body["max_tokens"], body["max_completion_tokens"], body["reasoning_effort"])
			}
		})
	}
}

func TestProtocolToolChoiceCachePolicy(t *testing.T) {
	var nilClient *Client
	if nilClient.ToolChoiceNoneBreaksCache("model") || nilClient.AdaptiveToolChoiceCache("model") {
		t.Fatal("nil client should return false for tool_choice cache policies")
	}
	for _, tc := range []struct {
		name, protocol, model    string
		wantStrict, wantAdaptive bool
	}{
		{"chat flash uses generic adaptive policy", ProtocolOpenAIChat, "gateway/vendor/deepseek-v4.1-flash", false, true},
		{"empty protocol direct", "", "deepseek-v4.1-flash", false, true},
		{"chat generic model", ProtocolOpenAIChat, "vendor/model-a", false, true},
		{"responses protocol", ProtocolOpenAIResponses, "vendor/model-b", false, true},
		{"anthropic protocol", ProtocolAnthropic, "claude-sonnet-4", true, false},
		{"anthropic any model", ProtocolAnthropic, "gateway/vendor/model", true, false},
		{"unknown protocol", "custom", "vendor/model", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{Provider: Provider{Protocol: tc.protocol}}
			if got := c.ToolChoiceNoneBreaksCache(tc.model); got != tc.wantStrict {
				t.Errorf("ToolChoiceNoneBreaksCache(%q) on protocol %q = %v, want %v", tc.model, tc.protocol, got, tc.wantStrict)
			}
			if got := c.AdaptiveToolChoiceCache(tc.model); got != tc.wantAdaptive {
				t.Errorf("AdaptiveToolChoiceCache(%q) on protocol %q = %v, want %v", tc.model, tc.protocol, got, tc.wantAdaptive)
			}
		})
	}
}
