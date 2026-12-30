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

func TestFlashToolChoiceNoneBreaksCache(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, model string
		want                  bool
	}{
		{"chat nested model", ProtocolOpenAIChat, "gateway/vendor/deepseek-v4.1-flash", true},
		{"empty protocol direct", "", "deepseek-v4.1-flash", true},
		{"case insensitive", ProtocolOpenAIChat, "vendor/DeepSeek-V4.1-Flash", true},
		{"responses protocol", ProtocolOpenAIResponses, "gateway/vendor/deepseek-v4.1-flash", false},
		{"anthropic protocol", ProtocolAnthropic, "claude-sonnet-4", true},
		{"anthropic any model", ProtocolAnthropic, "gateway/vendor/model", true},
		{"different suffix", ProtocolOpenAIChat, "vendor/deepseek-v4.1-flash-preview", false},
		{"trailing segment", ProtocolOpenAIChat, "deepseek-v4.1-flash/other", false},
		{"other model", ProtocolOpenAIChat, "vendor/gpt-6.3-astra", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{Provider: Provider{Protocol: tc.protocol}}
			if got := c.ToolChoiceNoneBreaksCache(tc.model); got != tc.want {
				t.Errorf("ToolChoiceNoneBreaksCache(%q) on protocol %q = %v, want %v", tc.model, tc.protocol, got, tc.want)
			}
		})
	}
}
