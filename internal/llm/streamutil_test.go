package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/fantasy"
)

type testFantasyConsumer struct {
	handle   func(fantasy.StreamPart, func(Event, error) bool) bool
	finish   func(func(Event, error) bool)
	mapError func(error, func(Event, error) bool) error
}

func (c testFantasyConsumer) HandlePart(part fantasy.StreamPart, emit func(Event, error) bool) bool {
	if c.handle != nil {
		return c.handle(part, emit)
	}
	return true
}

func (c testFantasyConsumer) Finish(emit func(Event, error) bool) {
	if c.finish != nil {
		c.finish(emit)
		return
	}
	emit(Event{}, &StreamClosedError{Truncated: true})
}

func (c testFantasyConsumer) MapError(err error, emit func(Event, error) bool) error {
	if c.mapError != nil {
		return c.mapError(err, emit)
	}
	return mapFantasyStreamError(context.Background(), "test", err)
}

func TestSSEEarlyExitUnblocksQueuedWriter(t *testing.T) {
	for _, input := range []string{": ping\n\n", `data: {"type":"response.output_text.delta","delta":"more"}` + "\n\n"} {
		synctest.Test(t, func(t *testing.T) {
			payload := `data: {"type":"response.output_text.delta","delta":"first"}` + "\n\n" + strings.Repeat(input, 50)
			client := timeoutTestClient(ProtocolOpenAIResponses, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(payload)),
				}, nil
			})
			client.IdleTimeout = time.Second
			for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
				synctest.Wait()
				if err != nil || ev.Text != "first" {
					t.Fatalf("first event = %+v, %v", ev, err)
				}
				break
			}
			// The bubble cannot exit with a goroutine stuck on a pipe or channel send.
		})
	}
}

func TestSSETerminalDoesNotWaitForEOF(t *testing.T) {
	for _, tc := range []struct {
		protocol string
		frame    string
	}{
		{ProtocolOpenAIResponses, `data: {"type":"response.completed","response":{}}` + "\n\n"},
		{ProtocolAnthropic, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}` + "\n\n" + `data: {"type":"message_stop"}` + "\n\n"},
		{ProtocolOpenAIChat, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n" + `data: [DONE]` + "\n\n"},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, w := io.Pipe()
				defer w.Close()
				go func() { _, _ = io.WriteString(w, tc.frame) }()
				client := timeoutTestClient(tc.protocol, func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       r,
					}, nil
				})
				done := false
				start := time.Now()
				for ev, err := range client.Stream(t.Context(), Request{Model: "m"}) {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if ev.Kind == EventDone {
						done = true
					}
				}
				if !done || time.Since(start) != 0 {
					t.Fatalf("terminal event waited %s (done=%v)", time.Since(start), done)
				}
			})
		})
	}
}

func TestMalformedSSEIsTerminal(t *testing.T) {
	for _, protocol := range allProtocols {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, "{")
				writeSSE(w, "[DONE]")
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Protocol: protocol, BaseURL: server.URL, APIKey: "test-key"}}
			var count int
			for ev, err := range client.Stream(t.Context(), Request{Model: "model"}) {
				count++
				if err == nil || !strings.Contains(err.Error(), "decode") {
					t.Fatalf("unexpected event: %+v, %v", ev, err)
				}
			}
			if count != 1 {
				t.Fatalf("got %d events", count)
			}
		})
	}
}

func TestSSEMultilineAndFinalUnterminatedEvent(t *testing.T) {
	type frame struct {
		event string
		data  string
	}
	input := "event: chunk\r\ndata: a\r\ndata: b\r\n\r\ndata: final"
	var got []frame
	pipe := newSSEFramePipe(io.NopCloser(strings.NewReader(input)), func(event string, data []byte, emit func(string, []byte) error) error {
		got = append(got, frame{event: event, data: string(data)})
		return emit(event, data)
	})
	defer pipe.Close()
	if _, err := io.ReadAll(pipe); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	want := []frame{{event: "chunk", data: "a\nb"}, {data: "final"}}
	if len(got) != len(want) {
		t.Fatalf("frames = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frame[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestIterateSSEIdleTimeoutErrorType(t *testing.T) {
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-unblock
	}))
	defer func() {
		close(unblock)
		server.Close()
	}()

	client := &Client{
		Provider:    Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL},
		HTTPClient:  server.Client(),
		IdleTimeout: 50 * time.Millisecond,
	}
	var streamErr error
	for _, err := range client.Stream(context.Background(), Request{Model: "m"}) {
		if err != nil {
			streamErr = err
		}
	}
	var idleErr *StreamIdleError
	if !errors.As(streamErr, &idleErr) {
		t.Fatalf("idle error has type %T: %v", streamErr, streamErr)
	}
	if idleErr.Idle != 50*time.Millisecond {
		t.Fatalf("idle duration %s", idleErr.Idle)
	}
	if streamErr.Error() != "model stream idle for 50ms" {
		t.Fatalf("idle error text %q", streamErr.Error())
	}
}

func TestIterateSSEKeepaliveDoesNotResetIdleTimer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 10; i++ {
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(30 * time.Millisecond)
		}
		if _, err := w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")); err == nil && flusher != nil {
			flusher.Flush()
		}
	}))
	defer server.Close()

	client := &Client{
		Provider:    Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL},
		HTTPClient:  server.Client(),
		IdleTimeout: 100 * time.Millisecond,
	}
	var events []Event
	var streamErr error
	for ev, err := range client.Stream(context.Background(), Request{Model: "m"}) {
		if err != nil {
			streamErr = err
			continue
		}
		events = append(events, ev)
	}
	var idle *StreamIdleError
	if !errors.As(streamErr, &idle) || len(events) != 0 {
		t.Fatalf("heartbeat extended idle deadline: events %v, error %v", events, streamErr)
	}
}

func TestIterateSSEPrematureEOFSetsTruncated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"))
	}))
	defer server.Close()

	client := &Client{
		Provider:    Provider{Name: "test", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL},
		HTTPClient:  server.Client(),
		IdleTimeout: time.Second,
	}
	var streamErr error
	for _, err := range client.Stream(context.Background(), Request{Model: "m"}) {
		if err != nil {
			streamErr = err
		}
	}
	var closedErr *StreamClosedError
	if !errors.As(streamErr, &closedErr) || !closedErr.Truncated {
		t.Fatalf("err = %v, want Truncated *StreamClosedError", streamErr)
	}
}

type cancelReadCloser struct {
	cancel context.CancelFunc
	err    error
}

func (r *cancelReadCloser) Read(p []byte) (int, error) {
	r.cancel()
	return 0, r.err
}

func (r *cancelReadCloser) Close() error { return nil }

func TestIterateSSEContextCancelDoesNotWrapAsTruncatedStreamClosed(t *testing.T) {
	t.Run("scanner read error on canceled context yields context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := timeoutTestClient(ProtocolOpenAIResponses, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       &cancelReadCloser{cancel: cancel, err: errors.New("read on closed body")},
			}, nil
		})
		client.IdleTimeout = time.Second
		var streamErr error
		for _, err := range client.Stream(ctx, Request{Model: "m"}) {
			if err != nil {
				streamErr = err
			}
		}
		if !errors.Is(streamErr, context.Canceled) {
			t.Fatalf("err = %T(%v), want context.Canceled", streamErr, streamErr)
		}
		var closedErr *StreamClosedError
		if errors.As(streamErr, &closedErr) {
			t.Fatalf("canceled read must not wrap *StreamClosedError: %v", streamErr)
		}
	})

	t.Run("premature EOF on canceled context yields context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := timeoutTestClient(ProtocolOpenAIResponses, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       &cancelReadCloser{cancel: cancel, err: io.EOF},
			}, nil
		})
		client.IdleTimeout = time.Second
		var streamErr error
		for _, err := range client.Stream(ctx, Request{Model: "m"}) {
			if err != nil {
				streamErr = err
			}
		}
		if !errors.Is(streamErr, context.Canceled) {
			t.Fatalf("err = %T(%v), want context.Canceled", streamErr, streamErr)
		}
		var closedErr *StreamClosedError
		if errors.As(streamErr, &closedErr) {
			t.Fatalf("canceled EOF must not wrap *StreamClosedError: %v", streamErr)
		}
	})
}
