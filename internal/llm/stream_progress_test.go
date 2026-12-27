package llm

import (
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/fantasy"
)

func TestProgressBeforeToolIdentityAndRedactedReasoning(t *testing.T) {
	for _, tc := range []struct {
		protocol, first, rest string
	}{
		{ProtocolOpenAIChat,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"read"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]"},
		{ProtocolOpenAIResponses,
			`{"type":"response.function_call_arguments.delta","item_id":"a","delta":"{}"}`,
			`{"type":"response.output_item.added","item":{"type":"function_call","id":"a","call_id":"c","name":"read"}}` +
				"\n\ndata: " + `{"type":"response.completed","response":{}}`},
		{ProtocolAnthropic,
			`{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"opaque"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, w := io.Pipe()
				go func() {
					defer w.Close()
					for _, frame := range []string{tc.first, tc.rest} {
						time.Sleep(40 * time.Second)
						if _, err := io.WriteString(w, "data: "+frame+"\n\n"); err != nil {
							return
						}
					}
				}()
				client := timeoutTestClient(tc.protocol, func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: r}, nil
				})
				start := time.Now()
				var done, started, data bool
				for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
					if err != nil {
						t.Fatal(err)
					}
					switch ev.Kind {
					case EventToolCallStart:
						started = true
					case EventToolCallArgsDelta:
						if !started || data || ev.ToolCall.Args != "{}" {
							t.Fatal("misordered or duplicated buffered arguments")
						}
						data = true
					case EventReasoningDelta:
						data = len(ev.Reasoning.Raw) > 0
					case EventDone:
						done = true
					case EventToolCallEnd:
					default:
						t.Fatalf("unexpected event kind %d", ev.Kind)
					}
				}
				if !done || !data || time.Since(start) != 80*time.Second {
					t.Fatalf("done=%v data=%v elapsed=%s", done, data, time.Since(start))
				}
			})
		})
	}
}

func TestEndFramesOnlyCountNewContent(t *testing.T) {
	const summaryDelta = `{"type":"response.reasoning_summary_text.delta","output_index":3,"delta":"first"}`
	const textDelta = `{"type":"response.reasoning_text.delta","output_index":3,"delta":"first"}`
	const summaryDone = `{"type":"response.output_item.done","output_index":3,"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"first"}]}}`
	const textDone = `{"type":"response.output_item.done","output_index":3,"item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"first"}]}}`
	const bothDone = `{"type":"response.output_item.done","output_index":3,"item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"first"}],"summary":[{"type":"summary_text","text":"first"}]}}`
	const thought = `{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`
	const tool = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","name":"read","call_id":"call"}}`
	const args = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc","delta":"{}"}`
	for _, tc := range []struct {
		name, protocol, start, delta, end string
		fresh                             bool
	}{
		{"split summary", ProtocolOpenAIResponses, strings.Replace(summaryDelta, "first", "fi", 1), strings.Replace(summaryDelta, "first", "rst", 1), summaryDone, false},
		{"split reasoning", ProtocolOpenAIResponses, strings.Replace(textDelta, "first", "fi", 1), strings.Replace(textDelta, "first", "rst", 1), textDone, false},
		{"both channels", ProtocolOpenAIResponses, textDelta, summaryDelta, bothDone, false},
		{"new encrypted field", ProtocolOpenAIResponses, textDelta, summaryDelta, strings.Replace(bothDone, `"content":`, `"encrypted_content":"new","content":`, 1), true},
		{"same summary", ProtocolOpenAIResponses, "", summaryDelta, summaryDone, false},
		{"same reasoning", ProtocolOpenAIResponses, "", textDelta, textDone, false},
		{"summary distinct from text", ProtocolOpenAIResponses, "", textDelta, summaryDone, true},
		{"text distinct from summary", ProtocolOpenAIResponses, "", summaryDelta, textDone, true},
		{"thinking", ProtocolAnthropic, thought, `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"analysis"}}`, `{"type":"content_block_stop","index":0}`, false},
		{"signature", ProtocolAnthropic, thought, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"part"}}`, `{"type":"content_block_stop","index":0}`, false},
		{"id only", ProtocolOpenAIResponses, tool, args, `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc","type":"function_call"}}`, false},
		{"same arguments", ProtocolOpenAIResponses, tool, args, `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc","arguments":"{}"}`, false},
		{"new arguments", ProtocolOpenAIResponses, tool, args, `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc","type":"function_call","arguments":"[]"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, w := io.Pipe()
				defer w.Close()
				go func() {
					_, _ = io.WriteString(w, "data: "+tc.start+"\n\n")
					time.Sleep(10 * time.Second)
					_, _ = io.WriteString(w, "data: "+tc.delta+"\n\n")
					time.Sleep(55 * time.Second)
					_, _ = io.WriteString(w, "data: "+tc.end+"\n\n")
				}()
				client := timeoutTestClient(tc.protocol, func(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: 200, Body: r}, nil })
				start := time.Now()
				var got error
				closed := false
				for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
					if err != nil {
						got = err
						break
					}
					if ev.Reasoning != nil && !ev.Reasoning.Complete && (ev.Kind != EventReasoningDelta || ev.Text != ev.Reasoning.TextDelta) {
						t.Fatal("internal progress tracking changed the public reasoning delta")
					}
					if ev.Kind == EventToolCallEnd || ev.Reasoning != nil && ev.Reasoning.Complete {
						closed = true
					}
				}
				want := 70 * time.Second
				if tc.fresh {
					want = 125 * time.Second
				}
				var idle *StreamIdleError
				if !closed || !errors.As(got, &idle) || time.Since(start) != want {
					t.Fatalf("closed=%v elapsed=%v want=%v err=%v", closed, time.Since(start), want, got)
				}
			})
		})
	}
}

func TestResponsesCompleteReasoningProgress(t *testing.T) {
	const first = `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"a","summary":[{"type":"summary_text","text":"first"}]}}`
	for _, tc := range []struct {
		name, second string
		progress     bool
	}{
		{"new index", `{"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"first"}]}}`, true},
		{"extended summary", `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"first"},{"type":"summary_text","text":"next"}]}}`, true},
		{"reasoning text", `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"detail"}]}}`, true},
		{"metadata change", `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"b","status":"completed","summary":[{"type":"summary_text","text":"first"}]}}`, false},
		{"empty", `{"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","id":"c","summary":[{"type":"summary_text","text":" "}]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, w := io.Pipe()
				stop := make(chan struct{})
				defer close(stop)
				go func() {
					defer w.Close()
					for _, frame := range []string{first, tc.second, `{"type":"response.completed","response":{}}`} {
						select {
						case <-stop:
							return
						case <-time.After(40 * time.Second):
						}
						if _, err := io.WriteString(w, "data: "+frame+"\n\n"); err != nil {
							return
						}
					}
				}()
				client := timeoutTestClient(ProtocolOpenAIResponses, func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: r}, nil
				})
				start := time.Now()
				var got error
				var done bool
				blocks := 0
				for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
					if err != nil {
						got = err
						break
					}
					if ev.Kind == EventDone {
						done = true
					}
					if ev.Kind == EventReasoningDelta && ev.Reasoning.Complete && len(ev.Reasoning.Raw) > 0 {
						blocks++
					}
				}
				var idle *StreamIdleError
				if blocks != 2 || (tc.progress && (!done || got != nil)) || (!tc.progress && (!errors.As(got, &idle) || time.Since(start) != 100*time.Second || done)) {
					t.Fatalf("blocks=%d done=%v elapsed=%v err=%v", blocks, done, time.Since(start), got)
				}
			})
		})
	}
}

func TestResponsesReplayOfOlderSnapshots(t *testing.T) {
	seen := make(map[int]reasoningSnapshot)
	progress := func(index int, value string) bool {
		return streamProgress(Event{Kind: EventReasoningDelta, Reasoning: &ReasoningBlock{
			Index: index, Protocol: ProtocolOpenAIResponses, Complete: true,
			Raw: []byte(`{"type":"reasoning","summary":[{"type":"summary_text","text":"` + value + `"}]}`),
		}}, seen)
	}
	for _, text := range []string{"first", "first next", "other text", "first next step"} {
		if !progress(0, text) {
			t.Fatalf("missed new output %q", text)
		}
	}
	for _, text := range []string{"first next", "first", "other text", "first next step", "first", "first next"} {
		if progress(0, text) {
			t.Fatalf("old snapshot counted again: %q", text)
		}
	}
	// Replays need not be adjacent, ordered, or limited to two versions.
	rng := rand.New(rand.NewPCG(13, 37))
	for _, i := range rng.Perm(64) {
		if !progress(2, "value "+strconv.Itoa(i)) {
			t.Fatalf("missed new version %d", i)
		}
	}
	for range 256 {
		if progress(2, "value "+strconv.Itoa(rng.IntN(64))) {
			t.Fatal("a random old snapshot renewed the idle window")
		}
	}
	if !progress(1, "first") || !progress(0, "first next step more") {
		t.Fatal("unrelated reasoning or appended text no longer advanced the deadline")
	}
}

func TestRepeatedReasoningSnapshotsDoNotExtendOutputDeadline(t *testing.T) {
	for _, block := range []ReasoningBlock{
		{Complete: true, Text: "thought", Signature: "sig"},
		{Complete: true, EncryptedContent: "opaque"},
		{Complete: true, Protocol: ProtocolAnthropic, Raw: []byte(`{"type":"redacted_thinking","data":"opaque"}`)},
	} {
		seen := make(map[int]reasoningSnapshot)
		frame := Event{Kind: EventReasoningDelta, Reasoning: &block}
		if !streamProgress(frame, seen) || streamProgress(frame, seen) {
			t.Fatal("only the first snapshot should count as progress")
		}
		block.Index++
		if !streamProgress(frame, seen) {
			t.Fatal("a different block is new progress")
		}
		block.Index--
		if streamProgress(frame, seen) {
			t.Fatal("interleaving allowed a repeated snapshot")
		}
		block.Text += "extra"
		if !streamProgress(frame, seen) {
			t.Fatal("snapshot changed")
		}
	}
}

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
				stop := make(chan struct{})
				state := &fantasyHTTPState{}
				state.register(func() { close(stop) }, nil)
				stream := fantasy.StreamResponse(func(yield func(fantasy.StreamPart) bool) {
					for range 5 {
						select {
						case <-stop:
							return
						case <-time.After(30 * time.Second):
						}
						if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, Delta: "chunk"}) {
							return
						}
					}
					<-stop
				})
				consumer := testFantasyConsumer{
					handle: func(_ fantasy.StreamPart, emit func(Event, error) bool) bool {
						return emit(tc.event, nil)
					},
				}
				start := time.Now()
				var got error
				for _, err := range runFantasyStream(t.Context(), stream, time.Minute, state, consumer) {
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
