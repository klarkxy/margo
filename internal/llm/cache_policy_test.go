package llm

import "testing"

func TestProtocolHasEffortScopedCache(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		model    string
		want     bool
	}{
		{"openai responses", ProtocolOpenAIResponses, "gpt-5", true},
		{"anthropic messages", ProtocolAnthropic, "claude-sonnet-4-5", true},
		{"openai chat", ProtocolOpenAIChat, "gateway/model", false},
		{"default empty protocol", "", "gateway/model", false},
		{"unknown protocol", "other", "gateway/model", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ProtocolHasEffortScopedCache(tc.protocol); got != tc.want {
				t.Fatalf("ProtocolHasEffortScopedCache(%q) = %v, want %v", tc.protocol, got, tc.want)
			}
			c := &Client{Provider: Provider{Name: "provider", Protocol: tc.protocol}}
			if got := c.EffortScopedCache(tc.model); got != tc.want {
				t.Fatalf("Client(%q).EffortScopedCache(%q) = %v, want %v", tc.protocol, tc.model, got, tc.want)
			}
		})
	}

	var nilClient *Client
	if nilClient.EffortScopedCache("gpt-5") {
		t.Fatal("nil Client.EffortScopedCache should return false")
	}
}
