package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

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

func TestIterateSSEKeepaliveResetsIdleTimer(t *testing.T) {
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
	if streamErr != nil {
		t.Fatalf("stream error: %T %v", streamErr, streamErr)
	}
	if len(events) != 1 || events[0].Text != "hello" {
		t.Fatalf("events %#v", events)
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
