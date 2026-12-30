package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"charm.land/fantasy"
)

func captureWireRequest(t *testing.T, protocol string, req Request) map[string]any {
	t.Helper()
	c := &Client{
		Provider:    Provider{Name: "test", Protocol: protocol, BaseURL: "https://provider.invalid", APIKey: "test-key"},
		IdleTimeout: time.Second,
	}
	return captureClientWireRequest(t, c, req)
}

func captureClientWireRequest(t *testing.T, c *Client, req Request) map[string]any {
	t.Helper()
	protocol := c.Provider.Protocol
	var body map[string]any
	doneFrame := "data: [DONE]\n\n"
	switch protocol {
	case ProtocolAnthropic:
		doneFrame = "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
	case ProtocolOpenAIResponses:
		doneFrame = "data: {\"type\":\"response.completed\",\"response\":{}}\n\n"
	}
	original := c.HTTPClient
	defer func() { c.HTTPClient = original }()
	c.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(doneFrame)),
		}, nil
	})}
	collectEvents(t, c, req)
	if body == nil {
		t.Fatalf("no request body captured for protocol %q", protocol)
	}
	return body
}

func TestFantasyBaseURLNormalization(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		protocol string
		want     string
		wantErr  bool
	}{
		{"openai bare", "https://api.openai.com", ProtocolOpenAIChat, "https://api.openai.com/v1/", false},
		{"openai trailing slash", "https://api.openai.com/", ProtocolOpenAIChat, "https://api.openai.com/v1/", false},
		{"openai with v1", "https://api.openai.com/v1", ProtocolOpenAIChat, "https://api.openai.com/v1/", false},
		{"openai with v1 slash", "https://api.openai.com/v1/", ProtocolOpenAIChat, "https://api.openai.com/v1/", false},
		{"openai custom prefix", "https://proxy.example/gateway/openai", ProtocolOpenAIChat, "https://proxy.example/gateway/openai/v1/", false},
		{"openai custom prefix with v1", "https://proxy.example/gateway/openai/v1/", ProtocolOpenAIChat, "https://proxy.example/gateway/openai/v1/", false},
		{"openai encoded slash prefix", "https://proxy.example/tenant/a%2Fb/v1", ProtocolOpenAIChat, "https://proxy.example/tenant/a%2Fb/v1/", false},
		{"responses custom prefix", "https://proxy.example/custom/v1", ProtocolOpenAIResponses, "https://proxy.example/custom/v1/", false},
		{"responses bare", "https://api.openai.com", ProtocolOpenAIResponses, "https://api.openai.com/v1/", false},
		{"anthropic bare", "https://api.anthropic.com", ProtocolAnthropic, "https://api.anthropic.com/", false},
		{"anthropic trailing slash", "https://api.anthropic.com/", ProtocolAnthropic, "https://api.anthropic.com/", false},
		{"anthropic with v1", "https://api.anthropic.com/v1", ProtocolAnthropic, "https://api.anthropic.com/", false},
		{"anthropic with v1 slash", "https://api.anthropic.com/v1/", ProtocolAnthropic, "https://api.anthropic.com/", false},
		{"anthropic custom prefix", "https://proxy.example/gateway/claude", ProtocolAnthropic, "https://proxy.example/gateway/claude/", false},
		{"anthropic custom prefix with v1", "https://proxy.example/gateway/claude/v1/", ProtocolAnthropic, "https://proxy.example/gateway/claude/", false},
		{"anthropic encoded slash prefix", "https://proxy.example/tenant/a%2Fb/v1", ProtocolAnthropic, "https://proxy.example/tenant/a%2Fb/", false},
		{"loopback http", "http://127.0.0.1:3425/v1", ProtocolAnthropic, "http://127.0.0.1:3425/", false},
		{"non-loopback http rejected", "http://api.example.com/v1", ProtocolOpenAIChat, "", true},
		{"unknown protocol", "https://api.example.com", "unknown", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fantasyBaseURL(tc.raw, tc.protocol)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("fantasyBaseURL(%q, %q) = %q, want error", tc.raw, tc.protocol, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("fantasyBaseURL(%q, %q) = (%q, %v), want (%q, nil)", tc.raw, tc.protocol, got, err, tc.want)
			}
		})
	}
}

func TestFantasyBaseURLPreservesEncodedSlashOnWire(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol string
		rawBase  string
		wantPath string
		doneSSE  string
	}{
		{
			name:     "openai chat",
			protocol: ProtocolOpenAIChat,
			rawBase:  "https://proxy.invalid/tenant/a%2Fb/v1",
			wantPath: "/tenant/a%2Fb/v1/chat/completions",
			doneSSE:  "data: [DONE]\n\n",
		},
		{
			name:     "anthropic",
			protocol: ProtocolAnthropic,
			rawBase:  "https://proxy.invalid/tenant/a%2Fb/v1",
			wantPath: "/tenant/a%2Fb/v1/messages",
			doneSSE:  "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var escapedPath string
			c := &Client{
				Provider: Provider{Name: "p", Protocol: tc.protocol, BaseURL: tc.rawBase, APIKey: "k"},
				HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					escapedPath = r.URL.EscapedPath()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(tc.doneSSE)),
					}, nil
				})},
				IdleTimeout: time.Second,
			}
			collectEvents(t, c, Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}})
			if escapedPath != tc.wantPath {
				t.Fatalf("EscapedPath() = %q, want %q", escapedPath, tc.wantPath)
			}
		})
	}
}

func TestToFantasyToolsNormalizesRequired(t *testing.T) {
	tools, err := toFantasyTools([]ToolDef{{
		Name:        "read_file",
		Description: "Read a file",
		Schema:      json.RawMessage(`{"type":"object","required":["path","start_line"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer"}}}`),
	}})
	if err != nil {
		t.Fatalf("toFantasyTools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("len(tools) = %d, want 1", len(tools))
	}
	ft, ok := tools[0].(fantasy.FunctionTool)
	if !ok {
		t.Fatalf("tool type = %T, want fantasy.FunctionTool", tools[0])
	}
	req, ok := ft.InputSchema["required"].([]string)
	if !ok || !reflect.DeepEqual(req, []string{"path", "start_line"}) {
		t.Fatalf("required = %#v (%T), want []string{\"path\", \"start_line\"}", ft.InputSchema["required"], ft.InputSchema["required"])
	}

	t.Run("rejects malformed or non-object tool schemas as RequestError", func(t *testing.T) {
		for _, proto := range []string{ProtocolOpenAIChat, ProtocolAnthropic} {
			for _, bad := range []string{`{"type":`, `null`, `["not-an-object"]`} {
				called := false
				c := &Client{
					Provider: Provider{Name: "p", Protocol: proto, BaseURL: "https://provider.invalid", APIKey: "k"},
					HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						called = true
						return nil, errors.New("unexpected network call")
					})},
				}
				var gotErr error
				for _, err := range c.Stream(t.Context(), Request{
					Model:    "m",
					Tools:    []ToolDef{{Name: "lookup", Schema: json.RawMessage(bad)}},
					Messages: []Message{TextMessage("user", "hi")},
				}) {
					if err != nil {
						gotErr = err
						break
					}
				}
				var reqErr *RequestError
				if !errors.As(gotErr, &reqErr) || called {
					t.Fatalf("proto=%s schema=%s: err=%v called=%v, want RequestError without HTTP call", proto, bad, gotErr, called)
				}
			}
		}
	})
}

func TestFantasyHTTPClientIsolatesConcurrentHeadersAndEnv(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "ambient-openai-key")
	t.Setenv("ANTHROPIC_API_KEY", "ambient-anthropic-key")

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key-a" || r.Header.Get("X-Session-Id") != "sess-a" || r.Header.Get("session_id") != "sess-a" {
			t.Errorf("srvA leaked/mismatched headers: auth=%q x-sess=%q sess=%q", r.Header.Get("Authorization"), r.Header.Get("X-Session-Id"), r.Header.Get("session_id"))
		}
		if r.Header.Get("Openai-Organization") != "" || r.Header.Get("X-Api-Key") != "" {
			t.Errorf("srvA unexpected ambient header: org=%q x-api-key=%q", r.Header.Get("Openai-Organization"), r.Header.Get("X-Api-Key"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
			t.Errorf("srvB keyless client leaked credentials: auth=%q x-api-key=%q", r.Header.Get("Authorization"), r.Header.Get("X-Api-Key"))
		}
		if r.Header.Get("anthropic-version") != "2023-06-01" {
			t.Errorf("srvB missing anthropic-version: %q", r.Header.Get("anthropic-version"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srvB.Close()

	clientA := &Client{Provider: Provider{Name: "a", Protocol: ProtocolOpenAIChat, BaseURL: srvA.URL, APIKey: "key-a"}, HTTPClient: srvA.Client(), UserAgent: "Margo-A"}
	clientB := &Client{Provider: Provider{Name: "b", Protocol: ProtocolAnthropic, BaseURL: srvB.URL}, HTTPClient: srvB.Client(), UserAgent: "Margo-B"}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _, doerA, stateA, err := clientA.prepareFantasyCall(t.Context(), ProtocolOpenAIChat, "sess-a", time.Second, nil)
			if err != nil {
				t.Errorf("prepare A: %v", err)
				return
			}
			defer stateA.abort()
			reqA, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srvA.URL+"/v1/chat/completions", nil)
			reqA.Header.Set("Openai-Organization", "ambient-org")
			reqA.Header.Set("Authorization", "Bearer ambient-openai-key")
			respA, err := doerA.Do(reqA)
			if err != nil {
				t.Errorf("do A: %v", err)
				return
			}
			respA.Body.Close()

			_, _, doerB, stateB, err := clientB.prepareFantasyCall(t.Context(), ProtocolAnthropic, "sess-b", time.Second, nil)
			if err != nil {
				t.Errorf("prepare B: %v", err)
				return
			}
			defer stateB.abort()
			reqB, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srvB.URL+"/v1/messages", nil)
			reqB.Header.Set("X-Api-Key", fantasyAPIKeySentinel)
			reqB.Header.Set("Authorization", "Bearer ambient-anthropic-key")
			respB, err := doerB.Do(reqB)
			if err != nil {
				t.Errorf("do B: %v", err)
				return
			}
			respB.Body.Close()
		})
	}
	wg.Wait()
}

func TestFantasyStreamIsolatesAmbientSDKEnv(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "env-openai-key")
	t.Setenv("OPENAI_ORG_ID", "env-org")
	t.Setenv("OPENAI_PROJECT_ID", "env-proj")
	t.Setenv("OPENAI_CUSTOM_HEADERS", "Content-Encoding: gzip\nContent-Type: text/plain\nX-Leaked-OpenAI: secret-o\nX-Extra: bad")
	t.Setenv("ANTHROPIC_API_KEY", "env-anthropic-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "env-anthropic-token")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "Content-Encoding: gzip\nContent-Type: text/plain\nX-Leaked-Anthropic: secret-a")

	checkNoLeaks := func(t *testing.T, h http.Header, wantAuth, wantXAPIKey string, wantAnthropicVer bool) {
		t.Helper()
		if got := h.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := h.Get("Content-Encoding"); got != "" {
			t.Errorf("Content-Encoding leaked: %q", got)
		}
		if got := h.Get("Authorization"); got != wantAuth {
			t.Errorf("Authorization = %q, want %q", got, wantAuth)
		}
		if got := h.Get("X-Api-Key"); got != wantXAPIKey {
			t.Errorf("X-Api-Key = %q, want %q", got, wantXAPIKey)
		}
		for _, forbidden := range []string{"Openai-Organization", "Openai-Project", "X-Leaked-Openai", "X-Leaked-Anthropic", "X-Extra"} {
			if got := h.Get(forbidden); got != "" {
				t.Errorf("ambient header %s leaked: %q", forbidden, got)
			}
		}
		if wantAnthropicVer && h.Get("anthropic-version") != "2023-06-01" {
			t.Errorf("anthropic-version = %q, want 2023-06-01", h.Get("anthropic-version"))
		}
	}

	t.Run("openai chat keyed and keyless", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			apiKey   string
			wantAuth string
		}{
			{"keyed", "provider-chat-key", "Bearer provider-chat-key"},
			{"keyless", "", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotHeaders http.Header
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotHeaders = r.Header.Clone()
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
					writeSSE(w, `[DONE]`)
				}))
				defer srv.Close()
				c := &Client{Provider: Provider{Name: "chat", Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: tc.apiKey}, HTTPClient: srv.Client()}
				collectEvents(t, c, Request{Model: "gpt-4o", Messages: []Message{TextMessage("user", "hi")}})
				checkNoLeaks(t, gotHeaders, tc.wantAuth, "", false)
			})
		}
	})

	t.Run("anthropic keyed and keyless", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			apiKey      string
			wantAuth    string
			wantXAPIKey string
		}{
			{"keyed", "provider-anth-key", "Bearer provider-anth-key", "provider-anth-key"},
			{"keyless", "", "", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotHeaders http.Header
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotHeaders = r.Header.Clone()
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
					writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`)
					writeSSE(w, `{"type":"content_block_stop","index":0}`)
					writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
					writeSSE(w, `{"type":"message_stop"}`)
				}))
				defer srv.Close()
				c := &Client{Provider: Provider{Name: "anth", Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: tc.apiKey}, HTTPClient: srv.Client()}
				collectEvents(t, c, Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}})
				checkNoLeaks(t, gotHeaders, tc.wantAuth, tc.wantXAPIKey, true)
			})
		}
	})
}

func TestSSEFramePipePropagatesErrorsAndDrainsOnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer w.Close()
		sentinel := streamProtocolErrorf("boom")
		pipe := newSSEFramePipe(r, func(event string, data []byte, emit func(string, []byte) error) error {
			if string(data) == "bad" {
				return sentinel
			}
			return emit(event, data)
		})
		go func() {
			_, _ = io.WriteString(w, "data: ok\n\ndata: bad\n\n")
		}()
		buf, err := io.ReadAll(pipe)
		if !errors.Is(err, sentinel) {
			t.Fatalf("ReadAll err = %v, want %v", err, sentinel)
		}
		if !strings.Contains(string(buf), "data: ok\n\n") {
			t.Fatalf("missing ok frame before error: %q", string(buf))
		}
		if err := pipe.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestSSEFramePipeMidFrameReadErrorPrecedesFinalFlush(t *testing.T) {
	// A socket drop mid-frame leaves partial JSON in the scanner buffer.
	// newSSEFramePipe must propagate the read error instead of flushing the
	// truncated JSON into the protocol validator as a non-retryable syntax error.
	partial := io.MultiReader(
		strings.NewReader(`data: {"type":"content_block_delta","delta":{"text":"hel`),
		iotest.ErrReader(io.ErrUnexpectedEOF),
	)
	client := timeoutTestClient(ProtocolAnthropic, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(partial),
		}, nil
	})
	var gotErr error
	for _, err := range client.Stream(t.Context(), Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}}) {
		if err != nil {
			gotErr = err
			break
		}
	}
	var closedErr *StreamClosedError
	var protoErr *StreamProtocolError
	if !errors.As(gotErr, &closedErr) || !closedErr.Truncated || errors.As(gotErr, &protoErr) || !IsTransientError(gotErr) {
		t.Fatalf("mid-frame read error = %T (%v), want retryable truncated StreamClosedError (not StreamProtocolError)", gotErr, gotErr)
	}
}

func TestMapFantasyStreamErrorPreservesTypedErrors(t *testing.T) {
	httpErr := &HTTPError{StatusCode: 429, RetryAfter: 5 * time.Second}
	if got := mapFantasyStreamError(t.Context(), "openai chat", &fantasy.ProviderError{Cause: httpErr}); got != httpErr {
		t.Fatalf("got %v, want %v", got, httpErr)
	}
	idleErr := &StreamIdleError{Idle: time.Second, BeforeHeaders: true}
	if got := mapFantasyStreamError(t.Context(), "openai chat", &fantasy.ProviderError{Cause: idleErr}); got != idleErr {
		t.Fatalf("got %v, want %v", got, idleErr)
	}
	incomplete := fantasy.NewIncompleteStreamError()
	var closedErr *StreamClosedError
	if got := mapFantasyStreamError(t.Context(), "anthropic", incomplete); !errors.As(got, &closedErr) || !closedErr.Truncated {
		t.Fatalf("incomplete stream mapped to %T (%v), want truncated StreamClosedError", got, got)
	}
	var syntax *json.SyntaxError
	if err := json.Unmarshal([]byte("{broken"), new(map[string]any)); err != nil {
		got := mapFantasyStreamError(t.Context(), "openai chat", err)
		var proto *StreamProtocolError
		if !errors.As(got, &proto) || !errors.As(got, &syntax) || !strings.Contains(got.Error(), "decode") {
			t.Fatalf("syntax error mapped to %T (%v)", got, got)
		}
	}
}

type stubFantasyConsumer struct {
	handle func(part fantasy.StreamPart, emit func(Event, error) bool) bool
	finish func(emit func(Event, error) bool)
}

func (s stubFantasyConsumer) HandlePart(part fantasy.StreamPart, emit func(Event, error) bool) bool {
	if s.handle != nil {
		return s.handle(part, emit)
	}
	return true
}

func (s stubFantasyConsumer) Finish(emit func(Event, error) bool) {
	if s.finish != nil {
		s.finish(emit)
	}
}

func (s stubFantasyConsumer) MapError(err error, _ func(Event, error) bool) error { return err }

func TestRunFantasyStreamIgnoresExtraYieldAfterEarlyExit(t *testing.T) {
	// Mirrors Fantasy v0.48.6's OpenAI provider bug where yield(Warnings)==false
	// is ignored and yield(Finish) is called afterward.
	stream := fantasy.StreamResponse(func(yield func(fantasy.StreamPart) bool) {
		for i := range 10 {
			if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, Delta: strings.Repeat("x", i+1)}) {
				break
			}
		}
		_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeWarnings})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish})
	})
	consumer := stubFantasyConsumer{
		handle: func(part fantasy.StreamPart, emit func(Event, error) bool) bool {
			if part.Type == fantasy.StreamPartTypeTextDelta {
				return emit(Event{Kind: EventTextDelta, Text: part.Delta}, nil)
			}
			return true
		},
	}
	seen := 0
	for ev, err := range runFantasyStream(t.Context(), stream, time.Second, nil, consumer) {
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ev.Kind == EventTextDelta {
			seen++
			break
		}
	}
	if seen != 1 {
		t.Fatalf("seen = %d, want 1", seen)
	}
}

func TestRunFantasyStreamNeverEmitsDoneAfterContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`)
		writeSSE(w, `{"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
		writeSSE(w, `[DONE]`)
	}))
	defer srv.Close()
	c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
	var sawDone bool
	var gotErr error
	var usage Usage
	for ev, err := range c.Stream(ctx, Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
		if err != nil {
			gotErr = err
			break
		}
		if ev.Kind == EventUsage && ev.Usage != nil {
			usage.Add(*ev.Usage)
			cancel()
		}
		if ev.Kind == EventDone {
			sawDone = true
		}
	}
	if sawDone || !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("sawDone=%v err=%v, want context.Canceled without EventDone", sawDone, gotErr)
	}
	if usage != (Usage{UncachedInput: 10, Output: 2}) {
		t.Fatalf("usage = %+v, want billed usage preserved before cancel", usage)
	}
}

func TestFantasyHTTPClientAnthropicBetaHeaderPassthrough(t *testing.T) {
	t.Run("blocks ambient ANTHROPIC_CUSTOM_HEADERS anthropic-beta when env credentials are unset", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
		t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "anthropic-beta: leaked-beta\nX-Leaked-Custom: secret")

		var gotBeta []string
		var gotCustom string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotBeta = r.Header.Values("anthropic-beta")
			gotCustom = r.Header.Get("X-Leaked-Custom")
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":0}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, `{"type":"message_stop"}`)
		}))
		defer srv.Close()

		c := &Client{Provider: Provider{Name: "anth", Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		collectEvents(t, c, Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}})
		if len(gotBeta) != 0 {
			t.Fatalf("ambient anthropic-beta leaked: %#v", gotBeta)
		}
		if gotCustom != "" {
			t.Fatalf("ambient custom header leaked: %q", gotCustom)
		}
	})

	t.Run("forwards only explicit per-call anthropicBetas on Anthropic protocol", func(t *testing.T) {
		var anthBeta []string
		var anthLeaked string
		srvAnth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			anthBeta = r.Header.Values("anthropic-beta")
			anthLeaked = r.Header.Get("X-Unrelated")
			w.WriteHeader(http.StatusOK)
		}))
		defer srvAnth.Close()

		var chatBeta []string
		srvChat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			chatBeta = r.Header.Values("anthropic-beta")
			w.WriteHeader(http.StatusOK)
		}))
		defer srvChat.Close()

		cAnth := &Client{Provider: Provider{Name: "anth", Protocol: ProtocolAnthropic, BaseURL: srvAnth.URL, APIKey: "k"}, HTTPClient: srvAnth.Client()}
		_, _, doerAnth, stateAnth, err := cAnth.prepareFantasyCall(t.Context(), ProtocolAnthropic, "sess", time.Second, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stateAnth.abort()
		doerAnth.anthropicBetas = []string{"interleaved-thinking-2025-05-14", "extended-cache-ttl-2025-04-11"}
		reqAnth, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srvAnth.URL+"/v1/messages", nil)
		reqAnth.Header.Add("anthropic-beta", "ambient-should-not-forward")
		reqAnth.Header.Set("X-Unrelated", "blocked")
		respAnth, err := doerAnth.Do(reqAnth)
		if err != nil {
			t.Fatal(err)
		}
		respAnth.Body.Close()

		wantBeta := []string{"interleaved-thinking-2025-05-14", "extended-cache-ttl-2025-04-11"}
		if !reflect.DeepEqual(anthBeta, wantBeta) {
			t.Fatalf("anthropic-beta = %#v, want %#v", anthBeta, wantBeta)
		}
		if anthLeaked != "" {
			t.Fatalf("unrelated header leaked: %q", anthLeaked)
		}

		cChat := &Client{Provider: Provider{Name: "chat", Protocol: ProtocolOpenAIChat, BaseURL: srvChat.URL, APIKey: "k"}, HTTPClient: srvChat.Client()}
		_, _, doerChat, stateChat, err := cChat.prepareFantasyCall(t.Context(), ProtocolOpenAIChat, "sess", time.Second, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stateChat.abort()
		doerChat.anthropicBetas = []string{"should-not-forward"}
		reqChat, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srvChat.URL+"/v1/chat/completions", nil)
		reqChat.Header.Add("anthropic-beta", "should-not-forward")
		respChat, err := doerChat.Do(reqChat)
		if err != nil {
			t.Fatal(err)
		}
		respChat.Body.Close()

		if len(chatBeta) != 0 {
			t.Fatalf("non-Anthropic protocol forwarded anthropic-beta: %#v", chatBeta)
		}
	})
}
