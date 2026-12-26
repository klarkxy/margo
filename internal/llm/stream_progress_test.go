package llm

import (
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestOutputIdleDeadlineTracksOnlyGeneration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		event    Event
		progress bool
	}{
		{"usage", Event{Kind: EventUsage, Usage: &Usage{Output: 1}}, false},
		{"empty", Event{Kind: EventTextDelta}, false},
		{"empty tool", Event{Kind: EventToolCallArgsDelta, ToolCall: &ToolCallDelta{}}, false},
		{"text", Event{Kind: EventTextDelta, Text: "answer"}, true},
		{"reasoning", Event{Kind: EventReasoningDelta, Reasoning: &ReasoningBlock{TextDelta: "thought"}}, true},
		{"signature", Event{Kind: EventReasoningDelta, Reasoning: &ReasoningBlock{SignatureDelta: "part"}}, true},
		{"tool", Event{Kind: EventToolCallStart, ToolCall: &ToolCallDelta{Name: "read_file"}}, true},
		{"args", Event{Kind: EventToolCallArgsDelta, ToolCall: &ToolCallDelta{Args: "{"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, w := io.Pipe()
				defer w.Close()
				stop := make(chan struct{})
				defer close(stop)
				go func() {
					for range 5 {
						select {
						case <-stop:
							return
						case <-time.After(30 * time.Second):
						}
						if _, err := io.WriteString(w, ": ping\n\ndata: chunk\n\n"); err != nil {
							return
						}
					}
				}()
				start := time.Now()
				var got error
				for _, err := range iterateSSE(t.Context(), &http.Response{Body: r}, time.Minute, func() bool { return false },
					func(_ sseMessage, yield func(Event, error) bool) bool { return yield(tc.event, nil) }) {
					if err != nil {
						got = err
					}
				}
				want := time.Minute
				if tc.progress {
					want += 150 * time.Second
				}
				var idle *StreamIdleError
				if !errors.As(got, &idle) || time.Since(start) != want {
					t.Fatalf("timeout after %s with %v, want idle after %s", time.Since(start), got, want)
				}
			})
		})
	}
}
