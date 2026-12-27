package llm

import "testing"

func TestFlashChatOutputFields(t *testing.T) {
	const model = "group/deepseek-v4.1-flash"
	for _, tc := range []struct {
		name, model, effort                 string
		limit                               int
		wantMax, wantCompletion, wantEffort any
	}{
		{"unset probe", model, "", 0, nil, nil, nil},
		{"explicit small limit", model, "none", 64, 64, nil, "none"},
		{"explicit large limit", model, "high", 48_000, 48_000, nil, "high"},
		{"bounded replay", model, "", 8192, 8192, nil, "low"},
		{"other model", "group/another-model", "", 2048, nil, 2048, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := openAIChatPayload(Request{Model: tc.model, Effort: tc.effort, MaxTokens: tc.limit})
			if body["max_tokens"] != tc.wantMax || body["max_completion_tokens"] != tc.wantCompletion || body["reasoning_effort"] != tc.wantEffort {
				t.Errorf("max_tokens=%v max_completion_tokens=%v effort=%v", body["max_tokens"], body["max_completion_tokens"], body["reasoning_effort"])
			}
		})
	}
}
