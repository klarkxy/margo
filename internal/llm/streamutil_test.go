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
)

func TestSSEEarlyExitUnblocksQueuedWriter(t *testing.T) {
	for _, input := range []string{": ping\n\n", "data: text\n\n"} {
		synctest.Test(t, func(t *testing.T) {
			resp := &http.Response{Body: io.NopCloser(strings.NewReader("data: first\n\n" + strings.Repeat(input, 50)))}
			for ev, err := range iterateSSE(t.Context(), resp, time.Second, func() bool { return false },
				func(msg sseMessage, yield func(Event, error) bool) bool {
					synctest.Wait() // Scanner is blocked on the full queue.
					return yield(Event{Kind: EventTextDelta, Text: msg.Data}, nil)
				}) {
				if err != nil || ev.Text != "first" {
					t.Fatalf("first event = %+v, %v", ev, err)
				}
				break
			}
			// The bubble cannot exit with a goroutine stuck on a send.
		})
	}
}

func TestSSETerminalDoesNotWaitForEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer w.Close()
		go func() { _, _ = io.WriteString(w, "data: done\n\n") }()
		done := false
		start := time.Now()
		for ev, err := range iterateSSE(t.Context(), &http.Response{Body: r}, time.Minute, func() bool { return done },
			func(msg sseMessage, yield func(Event, error) bool) bool {
				done = true
				return yield(Event{Kind: EventDone}, nil)
			}) {
			if err != nil || ev.Kind != EventDone {
				t.Fatalf("unexpected event: %+v, %v", ev, err)
			}
		}
		if !done || time.Since(start) != 0 {
			t.Fatalf("terminal event waited %s", time.Since(start))
		}
	})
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
	stop := make(chan struct{})
	defer close(stop)
	input := "event: chunk\r\ndata: a\r\ndata: b\r\n\r\ndata: final"
	ch := sseMessages(strings.NewReader(input), stop)
	for _, want := range []sseMessage{{Event: "chunk", Data: "a\nb"}, {Data: "final"}} {
		if got, ok := <-ch; !ok || got.Err != nil || got.Message != want {
			t.Fatalf("event = %+v, want %+v", got, want)
		}
	}
	if _, ok := <-ch; ok {
		t.Fatal("extra event after EOF")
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

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	var streamErr error
	for _, err := range iterateSSE(context.Background(), resp, 50*time.Millisecond, func() bool { return false }, func(sseMessage, func(Event, error) bool) bool { return true }) {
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
		if _, err := w.Write([]byte("data: hello\n\n")); err == nil && flusher != nil {
			flusher.Flush()
		}
	}))
	defer server.Close()

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	handled := false
	var events []Event
	var streamErr error
	for ev, err := range iterateSSE(context.Background(), resp, 100*time.Millisecond, func() bool { return handled }, func(msg sseMessage, yield func(Event, error) bool) bool {
		if msg.Data != "hello" {
			return true
		}
		handled = true
		return yield(Event{Kind: EventTextDelta, Text: msg.Data}, nil)
	}) {
		if err != nil {
			streamErr = err
			continue
		}
		events = append(events, ev)
	}
	var idle *StreamIdleError
	if !errors.As(streamErr, &idle) || len(events) != 0 || handled {
		t.Fatalf("heartbeat extended idle deadline: events %v, error %v", events, streamErr)
	}
}

func TestIterateSSEPrematureEOFSetsTruncated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: partial\n\n"))
	}))
	defer server.Close()

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	var streamErr error
	for _, err := range iterateSSE(context.Background(), resp, time.Second, func() bool { return false }, func(sseMessage, func(Event, error) bool) bool { return true }) {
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
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Body:       &cancelReadCloser{cancel: cancel, err: errors.New("read on closed body")},
		}
		var streamErr error
		for _, err := range iterateSSE(ctx, resp, time.Second, func() bool { return false }, func(sseMessage, func(Event, error) bool) bool { return true }) {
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
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Body:       &cancelReadCloser{cancel: cancel, err: io.EOF},
		}
		var streamErr error
		for _, err := range iterateSSE(ctx, resp, time.Second, func() bool { return false }, func(sseMessage, func(Event, error) bool) bool { return true }) {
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
