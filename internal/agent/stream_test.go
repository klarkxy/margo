package agent

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type streamTestLogger struct {
	t                *testing.T
	retries, replies int
}

func (l *streamTestLogger) Log(kind string, value any) {
	l.t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		l.t.Fatalf("cannot encode %s: %v", kind, err)
	}
	switch kind {
	case "stream_retry":
		l.retries++
		if !strings.Contains(string(data), "empty_stream") {
			l.t.Errorf("unexpected retry %s", data)
		}
	case "stream_result":
		l.replies++
	}
}

func TestRetryLogSeparatesSilenceAndPartialOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		streamer := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){
			func(yield func(llm.Event, error) bool) {
				time.Sleep(3 * time.Second)
				yield(llm.Event{}, &llm.StreamIdleError{Idle: 3 * time.Second, BeforeHeaders: true})
			},
			func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100}}, nil)
				time.Sleep(2 * time.Second)
				yield(llm.Event{Kind: llm.EventReasoningDelta, Text: "private"}, nil)
				yield(llm.Event{Kind: llm.EventReasoningDelta, Text: "思", Reasoning: &llm.ReasoningBlock{TextDelta: "思"}}, nil)
				yield(llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Text: "private思", Complete: true}}, nil)
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "private"}, nil)
				time.Sleep(2 * time.Second)
				yield(llm.Event{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Name: "private"}}, nil)
				yield(llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: "private("}}, nil)
				time.Sleep(time.Second)
				yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 3}}, nil)
				yield(llm.Event{Kind: llm.EventTextDelta}, nil)
				time.Sleep(2 * time.Second)
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 503, Body: "private"})
			},
			func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "ok"}, nil)
				yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
			},
		}}
		var records []map[string]any
		_, _, err := callWithRetries(t.Context(), streamer, llm.Request{}, streamOptions{retry: func(err error, info retryInfo) {
			records = append(records, info.fields(7, err))
		}})
		if err != nil || len(records) != 2 {
			t.Fatalf("retries: %+v, %v", records, err)
		}
		a, b := records[0], records[1]
		if a["turn"] != 7 || a["attempt"] != 1 || a["before_headers"] != true || a["elapsed_ms"] != int64(3000) || a["first_output_ms"] != nil ||
			b["attempt"] != 2 || b["http_status"] != 503 || b["elapsed_ms"] != int64(7000) || b["first_output_ms"] != int64(2000) || b["before_headers"] != nil {
			t.Fatalf("unexpected retry metadata: %+v", records)
		}
		if a["last_output_ms"] != nil || b["last_output_ms"] != int64(4000) || b["text_delta_bytes"] != 7 ||
			b["reasoning_delta_bytes"] != len("private思") || b["argument_delta_bytes"] != 8 {
			t.Fatalf("unexpected output timing and byte counts: %+v", records)
		}
		if data, err := json.Marshal(records); err != nil || strings.Contains(string(data), "private") {
			t.Fatal("retry metadata must be JSON safe and omit upstream content")
		}
	})
}

func TestSlowStreamYieldsToAvailableFailover(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failover bool
		latency  time.Duration
		want     int
	}{
		{"slow with backup", true, 750 * time.Millisecond, 2},
		{"slow without backup", false, 750 * time.Millisecond, 2},
		{"backup entered cooldown", true, 750 * time.Millisecond, 2},
		{"fast errors despite backoff", true, 50 * time.Millisecond, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fail := func(yield func(llm.Event, error) bool) {
					time.Sleep(tc.latency)
					if yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{CacheRead: 3}}, nil) {
						yield(llm.Event{}, &llm.StreamError{Code: "gateway_timeout"})
					}
				}
				streamer := &retrySequenceStreamer{attempts: []func(func(llm.Event, error) bool){fail, fail, fail, fail}}
				res, err := Run(t.Context(), streamer, RunConfig{Model: "m", IdleTimeout: time.Second, CanFailover: func() bool { return tc.failover && (tc.name != "backup entered cooldown" || streamer.calls < 2) }}, []llm.Part{{Text: "check"}})
				if !llm.IsFailoverEligibleError(err) || streamer.calls != tc.want || res.Usage.CacheRead != 3*tc.want {
					t.Fatalf("%d attempts, usage %+v, error %v", streamer.calls, res.Usage, err)
				}
			})
		})
	}
}

func TestStreamReasoningOnlyRecovery(t *testing.T) {
	orig := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = orig })
	reason := llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolOpenAIChat, TextDelta: "working"}}
	stop := llm.Event{Kind: llm.EventDone, StopReason: "stop"}
	logger := &streamTestLogger{t: t}
	stream := &fakeStreamer{responses: [][]llm.Event{
		{reason, {Kind: llm.EventTextDelta, Text: " \n"}, stop}, textEvents("recovered", "stop"),
	}}
	res, err := Run(t.Context(), stream, RunConfig{Model: "m", Logger: logger, Tools: []Tool{dummyTool{}}}, []llm.Part{{Text: "task"}})
	if err != nil || res.Text != "recovered" || res.Stats.FormatRetries != 0 || logger.retries != 1 || logger.replies != 1 ||
		len(stream.requests) != 2 || !reflect.DeepEqual(stream.requests[0], stream.requests[1]) {
		t.Fatalf("failed to replay intact request: %+v, logger=%+v, err=%v", res, logger, err)
	}
	for _, tc := range []struct {
		name      string
		events    []llm.Event
		wantEmpty bool
	}{
		{"reasoning alone", []llm.Event{reason, stop}, true},
		{"reported usage", []llm.Event{reason, {Kind: llm.EventUsage, Usage: &llm.Usage{Output: 1}}, stop}, false},
		{"length", []llm.Event{reason, {Kind: llm.EventDone, StopReason: "length"}}, false},
		{"tool without usage", []llm.Event{reason, {Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Name: "read_file", ID: "tool"}}, stop}, false},
		{"text without usage", []llm.Event{reason, {Kind: llm.EventTextDelta, Text: "ok"}, stop}, false},
	} {
		s := &fakeStreamer{responses: [][]llm.Event{tc.events}}
		_, err := consumeStream(t.Context(), s, llm.Request{}, nil, nil)
		if errors.Is(err, emptyStream) != tc.wantEmpty || err != nil && !tc.wantEmpty {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestBareDoneReplaysRequestWithoutPoisoningHistory(t *testing.T) {
	orig := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = orig })
	bare := []llm.Event{{Kind: llm.EventDone, StopReason: "stop"}}
	for _, recover := range []bool{true, false} {
		stream := &fakeStreamer{responses: [][]llm.Event{bare}}
		if recover {
			stream.responses = append(stream.responses, textEvents("ok", "stop"))
		}
		res, err := Run(t.Context(), stream, RunConfig{Model: "test", Tools: []Tool{dummyTool{}}, CanFailover: func() bool { return true }}, []llm.Part{{Text: "task"}})
		if len(stream.requests) != 2 || !reflect.DeepEqual(stream.requests[0], stream.requests[1]) ||
			res.Stats.Turns != 1 || res.Stats.FormatRetries != 0 {
			t.Fatalf("replay changed request or turn accounting: %+v, %+v", stream.requests, res.Stats)
		}
		if recover {
			if err != nil || res.Text != "ok" || len(res.Messages) != 2 {
				t.Fatalf("recovery: %+v, %v", res, err)
			}
		} else if !llm.IsFailoverEligibleError(err) || len(res.Messages) != 1 {
			t.Fatalf("exhaustion: %+v, %v", res, err)
		}
	}
}

func TestStreamToolIndicesCanBeReusedAfterEnd(t *testing.T) {
	start := func(i int, id string) llm.Event {
		return llm.Event{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: i, ID: id, Name: "noop"}}
	}
	delta := func(i int, args string) llm.Event {
		return llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: i, Args: args}}
	}
	stream := &fakeStreamer{responses: [][]llm.Event{{
		start(0, "one"), delta(1, `{"k":`), start(1, "two"),
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		start(0, "three"), delta(1, "1}"), delta(0, `{"k":2}`),
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}}}
	got, err := consumeStream(t.Context(), stream, llm.Request{}, nil, nil)
	calls := toolUses(got.message)
	if err != nil || len(calls) != 3 || calls[0].ID != "one" || string(calls[0].Args) != "{}" ||
		calls[1].ID != "two" || string(calls[1].Args) != `{"k":1}` || calls[2].ID != "three" || string(calls[2].Args) != `{"k":2}` {
		t.Fatalf("tool delta routing: %+v, %v", calls, err)
	}
}

func TestStreamFinalToolArgumentsReplaceFragments(t *testing.T) {
	for _, fragment := range []string{"", `{"k":`, `{"k":1}`, `{"k":1}{"k":1}`} {
		events := []llm.Event{{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "call", Name: "noop"}}}
		if fragment != "" {
			events = append(events, llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{ID: "item", Args: fragment}})
		}
		events = append(events,
			llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{ID: "item", Args: `{"k":1}`}},
			llm.Event{Kind: llm.EventDone, StopReason: "completed"})
		got, err := consumeStream(t.Context(), &fakeStreamer{responses: [][]llm.Event{events}}, llm.Request{}, nil, nil)
		calls := toolUses(got.message)
		if err != nil || len(calls) != 1 || calls[0].ID != "call" || calls[0].Name != "noop" || string(calls[0].Args) != `{"k":1}` {
			t.Fatalf("fragment %q: got %+v, %v", fragment, calls, err)
		}
	}
}

func TestStreamPreservesBlocksAcrossInterleavedDeltas(t *testing.T) {
	reason := func(index int, text, signature string) llm.Event {
		return llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{
			Protocol: llm.ProtocolAnthropic, Index: index, TextDelta: text, SignatureDelta: signature,
		}}
	}
	raw := []byte(`{"type":"redacted_thinking","data":"opaque"}`)
	stream := &fakeStreamer{responses: [][]llm.Event{{
		reason(2, "partial", "a"),
		{Kind: llm.EventTextDelta, Text: "first"},
		reason(3, "second", "b"),
		reason(2, " text", "c"),
		{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 2, Complete: true, Text: "final", Signature: "signed"}},
		{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 3, Complete: true, Raw: raw}},
		{Kind: llm.EventTextDelta, Text: "last"},
		{Kind: llm.EventTextDelta, Text: " part"},
		{Kind: llm.EventUsage, Usage: &llm.Usage{CacheRead: 120}},
		{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 21}},
		{Kind: llm.EventDone, StopReason: "stop"},
	}}}
	res, err := Run(t.Context(), stream, RunConfig{Model: "fake"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] = 'x'
	parts := res.Messages[0].Parts
	if len(parts) != 4 || parts[1].Text != "first" || parts[3].Text != "last part" || res.Text != "firstlast part" {
		t.Fatalf("unexpected text blocks: %+v", parts)
	}
	first, second := parts[0].Reasoning, parts[2].Reasoning
	if first.Text != "final" || first.Signature != "signed" || first.Index != 2 ||
		second.Text != "second" || second.Signature != "b" || second.Raw[0] != '{' || second.Index != 3 {
		t.Fatalf("reasoning blocks: %+v, %+v", first, second)
	}
	if res.Usage != (llm.Usage{CacheRead: 120, Output: 21}) {
		t.Fatalf("usage: %+v", res.Usage)
	}
}

func TestStreamBindsLateMessageIDToUnnamedIndexedTextPart(t *testing.T) {
	stream := &fakeStreamer{responses: [][]llm.Event{{
		{Kind: llm.EventTextDelta, Index: 0, HasIndex: true, Text: "hello "},
		{Kind: llm.EventTextDelta, Index: 0, HasIndex: true, MessageID: "msg_1", Text: "world"},
		{Kind: llm.EventTextDelta, Index: 0, HasIndex: true, MessageID: "msg_1", Phase: "commentary"},
		{Kind: llm.EventTextDelta, Index: 0, HasIndex: true, MessageID: "msg_2", Text: "second"},
		{Kind: llm.EventDone, StopReason: "completed"},
	}}}
	got, err := consumeStream(t.Context(), stream, llm.Request{}, nil, nil)
	if err != nil {
		t.Fatalf("consumeStream failed: %v", err)
	}
	if len(got.message.Parts) != 2 {
		t.Fatalf("parts len = %d, want 2: %+v", len(got.message.Parts), got.message.Parts)
	}
	if got.message.Parts[0].Text != "hello world" || got.message.Parts[0].Phase != "commentary" {
		t.Fatalf("part[0] = %+v, want hello world / commentary", got.message.Parts[0])
	}
	if got.message.Parts[1].Text != "second" {
		t.Fatalf("part[1] = %+v, want second", got.message.Parts[1])
	}
}

func BenchmarkAgentStream(b *testing.B) {
	for _, tc := range []struct {
		name                     string
		reasoning, text, history int
	}{
		{"short", 0, 64, 0},
		{"long", 3072, 1024, 0},
		{"long_history", 32, 32, 600_000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var events []llm.Event
			for range tc.reasoning {
				events = append(events, llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{
					Protocol: llm.ProtocolOpenAIChat, TextDelta: "reasoning ",
				}})
			}
			for range tc.text {
				events = append(events, llm.Event{Kind: llm.EventTextDelta, Text: "answer "})
			}
			events = append(events, llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{CacheRead: tc.history / 4, UncachedInput: 200, Output: tc.text}},
				llm.Event{Kind: llm.EventDone, StopReason: "stop"})
			cfg := RunConfig{Model: "fake", Observer: ObserverFunc(func(TurnEvent) {})}
			initial := []llm.Part{{Kind: llm.PartText, Text: strings.Repeat("x", tc.history)}}
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				stream := &fakeStreamer{responses: [][]llm.Event{events}}
				res, err := Run(ctx, stream, cfg, initial)
				if err != nil || res.Usage.Output != tc.text || len(res.Text) != tc.text*7-1 {
					b.Fatalf("unexpected reply: %v, usage %+v", err, res.Usage)
				}
			}
		})
	}
}
