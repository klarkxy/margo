package llm

import "testing"

func TestClientCachePolicy(t *testing.T) {
	cases := []struct {
		name               string
		protocol           string
		model              string
		wantEffortScoped   bool
		wantStableChoice   bool
		wantAdaptiveChoice bool
	}{
		{"openai responses", ProtocolOpenAIResponses, "gpt-5", true, false, true},
		{"anthropic messages", ProtocolAnthropic, "claude-sonnet-4-5", true, true, false},
		{"openai chat", ProtocolOpenAIChat, "gateway/model", false, false, true},
		{"default empty protocol", "", "gateway/model", false, false, true},
		{"unknown protocol", "other", "gateway/model", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{Provider: Provider{Name: "provider", Protocol: tc.protocol}}
			if got := c.EffortScopedCache(tc.model); got != tc.wantEffortScoped {
				t.Fatalf("Client(%q).EffortScopedCache(%q) = %v, want %v", tc.protocol, tc.model, got, tc.wantEffortScoped)
			}
			if got := c.ToolChoiceNoneBreaksCache(tc.model); got != tc.wantStableChoice {
				t.Fatalf("Client(%q).ToolChoiceNoneBreaksCache(%q) = %v, want %v", tc.protocol, tc.model, got, tc.wantStableChoice)
			}
			if got := c.AdaptiveToolChoiceCache(tc.model); got != tc.wantAdaptiveChoice {
				t.Fatalf("Client(%q).AdaptiveToolChoiceCache(%q) = %v, want %v", tc.protocol, tc.model, got, tc.wantAdaptiveChoice)
			}
		})
	}

	var nilClient *Client
	if nilClient.EffortScopedCache("gpt-5") || nilClient.ToolChoiceNoneBreaksCache("gpt-5") || nilClient.AdaptiveToolChoiceCache("gpt-5") {
		t.Fatal("nil Client cache policy methods should return false")
	}
}
