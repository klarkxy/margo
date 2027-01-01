package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type nonFlushingResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *nonFlushingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *nonFlushingResponseWriter) WriteHeader(code int) {
	w.status = code
}

func (w *nonFlushingResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(p)
}

func TestNewSSEWriterUnsupportedFlusher(t *testing.T) {
	w := &nonFlushingResponseWriter{}
	sw, ok := newSSEWriter(w)
	if ok || sw != nil {
		t.Fatalf("newSSEWriter() = (%v, %v), want (nil, false)", sw, ok)
	}
	if w.status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", w.status, http.StatusInternalServerError)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if got := w.Header().Get("X-Accel-Buffering"); got != "" {
		t.Fatalf("unexpected SSE header X-Accel-Buffering = %q", got)
	}
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal error body %q: %v", w.body.String(), err)
	}
	if payload.Error != "streaming unsupported" {
		t.Fatalf("error = %q, want %q", payload.Error, "streaming unsupported")
	}
}

func TestSSEWriterAndServeSSE(t *testing.T) {
	type testEvent struct {
		Op string `json:"op"`
	}

	t.Run("headers_send_keepalive_and_early_stop", func(t *testing.T) {
		rec := httptest.NewRecorder()
		sw, ok := newSSEWriter(rec)
		if !ok || sw == nil {
			t.Fatalf("newSSEWriter() = (%v, %v), want non-nil, true", sw, ok)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		wantHeaders := map[string]string{
			"Content-Type":      "text/event-stream",
			"Cache-Control":     "no-cache",
			"Connection":        "keep-alive",
			"X-Accel-Buffering": "no",
		}
		for k, want := range wantHeaders {
			if got := rec.Header().Get(k); got != want {
				t.Fatalf("header %s = %q, want %q", k, got, want)
			}
		}
		if err := sw.keepalive(); err != nil {
			t.Fatalf("keepalive() error: %v", err)
		}

		ch := make(chan testEvent, 3)
		ch <- testEvent{Op: "delta"}
		ch <- testEvent{Op: "eof"}
		ch <- testEvent{Op: "after-eof"}

		onCloseCalled := false
		serveSSE(context.Background(), sw, ch, func(ev testEvent) (bool, error) {
			if err := sw.send(ev); err != nil {
				return false, err
			}
			return ev.Op == "eof", nil
		}, func() {
			onCloseCalled = true
		})

		if onCloseCalled {
			t.Fatal("onClose should not be called on early stop")
		}
		wantBody := ": keepalive\n\ndata: {\"op\":\"delta\"}\n\ndata: {\"op\":\"eof\"}\n\n"
		if got := rec.Body.String(); got != wantBody {
			t.Fatalf("body = %q, want %q", got, wantBody)
		}
	})

	t.Run("channel_close_invokes_onClose", func(t *testing.T) {
		rec := httptest.NewRecorder()
		sw, ok := newSSEWriter(rec)
		if !ok {
			t.Fatal("newSSEWriter failed")
		}
		ch := make(chan testEvent)
		close(ch)

		onCloseCalled := false
		serveSSE(context.Background(), sw, ch, func(ev testEvent) (bool, error) {
			return false, sw.send(ev)
		}, func() {
			onCloseCalled = true
			_ = sw.send(testEvent{Op: "closed"})
		})

		if !onCloseCalled {
			t.Fatal("expected onClose to be called when channel closes")
		}
		if got := rec.Body.String(); got != "data: {\"op\":\"closed\"}\n\n" {
			t.Fatalf("body = %q", got)
		}
	})

	t.Run("context_cancel_exits", func(t *testing.T) {
		rec := httptest.NewRecorder()
		sw, ok := newSSEWriter(rec)
		if !ok {
			t.Fatal("newSSEWriter failed")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		ch := make(chan testEvent)
		onCloseCalled := false
		serveSSE(ctx, sw, ch, func(ev testEvent) (bool, error) {
			return false, sw.send(ev)
		}, func() {
			onCloseCalled = true
		})
		if onCloseCalled {
			t.Fatal("onClose should not be called on context cancellation")
		}
	})
}

func TestStreamSSESkipsMalformedAndNonDataLines(t *testing.T) {
	type testEvent struct {
		Op string `json:"op"`
	}

	var gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": keepalive\n\n")
		_, _ = io.WriteString(w, "event: ignored\n")
		_, _ = io.WriteString(w, "data:   \n\n")
		_, _ = io.WriteString(w, "data: {not-valid-json}\n\n")
		_, _ = io.WriteString(w, "data: {\"op\":\"first\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"op\":\"stop\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"op\":\"ignored-after-stop\"}\n\n")
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "secret-token")
	var got []string
	err := streamSSE(context.Background(), client, "/stream", 1<<20, func(ev testEvent) bool {
		got = append(got, ev.Op)
		return ev.Op == "stop"
	})
	if err != nil {
		t.Fatalf("streamSSE() error = %v, want nil", err)
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer secret-token")
	}
	if gotAccept != "text/event-stream" {
		t.Fatalf("Accept = %q, want %q", gotAccept, "text/event-stream")
	}
	if len(got) != 2 || got[0] != "first" || got[1] != "stop" {
		t.Fatalf("events = %v, want [first stop]", got)
	}
}

func TestStreamSSENon2xxErrorDecoding(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantMessage string
	}{
		{
			name:        "json_error_message",
			status:      http.StatusNotFound,
			body:        `{"error":"worker missing"}`,
			wantMessage: "worker missing",
		},
		{
			name:        "empty_json_error_falls_back_to_status_text",
			status:      http.StatusBadGateway,
			body:        `{"error":""}`,
			wantMessage: http.StatusText(http.StatusBadGateway),
		},
		{
			name:        "non_json_body_falls_back_to_status_text",
			status:      http.StatusServiceUnavailable,
			body:        "service temporarily unavailable",
			wantMessage: http.StatusText(http.StatusServiceUnavailable),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			client := NewClient(srv.URL, "tok")
			err := streamSSE(context.Background(), client, "/stream", 1<<20, func(struct{}) bool {
				return false
			})
			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %T (%v), want *Error", err, err)
			}
			if apiErr.Status != tc.status || apiErr.Message != tc.wantMessage {
				t.Fatalf("apiErr = %+v, want status=%d message=%q", apiErr, tc.status, tc.wantMessage)
			}
		})
	}
}

func TestStreamSSEUnexpectedEOFAndContextCancel(t *testing.T) {
	type testEvent struct {
		Op string `json:"op"`
	}

	t.Run("unexpected_eof", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"op\":\"delta\"}\n\n")
		}))
		defer srv.Close()

		client := NewClient(srv.URL, "tok")
		var count int
		err := streamSSE(context.Background(), client, "/stream", 1<<20, func(ev testEvent) bool {
			count++
			return false
		})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
		}
		if count != 1 {
			t.Fatalf("count = %d, want 1", count)
		}
	})

	t.Run("context_canceled", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			if !ok {
				return
			}
			_, _ = io.WriteString(w, "data: {\"op\":\"ready\"}\n\n")
			flusher.Flush()
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := NewClient(srv.URL, "tok")
		err := streamSSE(ctx, client, "/stream", 1<<20, func(ev testEvent) bool {
			if ev.Op == "ready" {
				cancel()
			}
			return false
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("respects_max_token_size", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"op\":\""+strings.Repeat("a", 2048)+"\"}\n\n")
		}))
		defer srv.Close()

		client := NewClient(srv.URL, "tok")
		err := streamSSE(context.Background(), client, "/stream", 512, func(ev testEvent) bool {
			return false
		})
		if !errors.Is(err, bufio.ErrTooLong) {
			t.Fatalf("err = %v, want bufio.ErrTooLong", err)
		}
	})
}
