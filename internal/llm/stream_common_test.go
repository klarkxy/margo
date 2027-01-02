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
	"time"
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

func TestProtocolEndpointURLNormalization(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		protocol string
		want     string
		wantErr  bool
	}{
		{"openai bare", "https://api.openai.com", ProtocolOpenAIChat, "https://api.openai.com/v1/chat/completions", false},
		{"openai trailing slash", "https://api.openai.com/", ProtocolOpenAIChat, "https://api.openai.com/v1/chat/completions", false},
		{"openai with v1", "https://api.openai.com/v1", ProtocolOpenAIChat, "https://api.openai.com/v1/chat/completions", false},
		{"openai with v1 slash", "https://api.openai.com/v1/", ProtocolOpenAIChat, "https://api.openai.com/v1/chat/completions", false},
		{"openai custom prefix", "https://proxy.example/gateway/openai", ProtocolOpenAIChat, "https://proxy.example/gateway/openai/v1/chat/completions", false},
		{"openai custom prefix with v1", "https://proxy.example/gateway/openai/v1/", ProtocolOpenAIChat, "https://proxy.example/gateway/openai/v1/chat/completions", false},
		{"openai encoded slash prefix", "https://proxy.example/tenant/a%2Fb/v1", ProtocolOpenAIChat, "https://proxy.example/tenant/a%2Fb/v1/chat/completions", false},
		{"responses custom prefix", "https://proxy.example/custom/v1", ProtocolOpenAIResponses, "https://proxy.example/custom/v1/responses", false},
		{"responses bare", "https://api.openai.com", ProtocolOpenAIResponses, "https://api.openai.com/v1/responses", false},
		{"anthropic bare", "https://api.anthropic.com", ProtocolAnthropic, "https://api.anthropic.com/v1/messages", false},
		{"anthropic trailing slash", "https://api.anthropic.com/", ProtocolAnthropic, "https://api.anthropic.com/v1/messages", false},
		{"anthropic with v1", "https://api.anthropic.com/v1", ProtocolAnthropic, "https://api.anthropic.com/v1/messages", false},
		{"anthropic with v1 slash", "https://api.anthropic.com/v1/", ProtocolAnthropic, "https://api.anthropic.com/v1/messages", false},
		{"anthropic custom prefix", "https://proxy.example/gateway/claude", ProtocolAnthropic, "https://proxy.example/gateway/claude/v1/messages", false},
		{"anthropic custom prefix with v1", "https://proxy.example/gateway/claude/v1/", ProtocolAnthropic, "https://proxy.example/gateway/claude/v1/messages", false},
		{"anthropic encoded slash prefix", "https://proxy.example/tenant/a%2Fb/v1", ProtocolAnthropic, "https://proxy.example/tenant/a%2Fb/v1/messages", false},
		{"loopback http", "http://127.0.0.1:3425/v1", ProtocolAnthropic, "http://127.0.0.1:3425/v1/messages", false},
		{"non-loopback http rejected", "http://api.example.com/v1", ProtocolOpenAIChat, "", true},
		{"unknown protocol", "https://api.example.com", "unknown", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := protocolEndpointURL(tc.raw, tc.protocol)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("protocolEndpointURL(%q, %q) = %q, want error", tc.raw, tc.protocol, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("protocolEndpointURL(%q, %q) = (%q, %v), want (%q, nil)", tc.raw, tc.protocol, got, err, tc.want)
			}
		})
	}
}

func TestProtocolEndpointURLPreservesEncodedSlashOnWire(t *testing.T) {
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
			name:     "openai responses",
			protocol: ProtocolOpenAIResponses,
			rawBase:  "https://proxy.invalid/tenant/a%2Fb/v1",
			wantPath: "/tenant/a%2Fb/v1/responses",
			doneSSE:  "data: {\"type\":\"response.completed\",\"response\":{}}\n\n",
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

func TestValidateToolSchemasRejectsInvalidSchemas(t *testing.T) {
	if err := validateToolSchemas([]ToolDef{{
		Name:        "read_file",
		Description: "Read a file",
		Schema:      json.RawMessage(`{"type":"object","required":["path","start_line"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer"}}}`),
	}}); err != nil {
		t.Fatalf("validateToolSchemas: %v", err)
	}

	t.Run("rejects malformed or non-object tool schemas as RequestError", func(t *testing.T) {
		for _, proto := range allProtocols {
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

func TestSendStreamRequestIsolatesConcurrentHeadersAndEnv(t *testing.T) {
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
			respA, cancelA, _, err := clientA.sendStreamRequest(t.Context(), ProtocolOpenAIChat, srvA.URL+"/v1/chat/completions", "sess-a", []byte(`{}`), time.Second, nil)
			if err != nil {
				t.Errorf("do A: %v", err)
				return
			}
			cancelA()
			respA.Body.Close()

			respB, cancelB, _, err := clientB.sendStreamRequest(t.Context(), ProtocolAnthropic, srvB.URL+"/v1/messages", "sess-b", []byte(`{}`), time.Second, nil)
			if err != nil {
				t.Errorf("do B: %v", err)
				return
			}
			cancelB()
			respB.Body.Close()
		})
	}
	wg.Wait()
}

func TestStreamIsolatesAmbientEnvHeaders(t *testing.T) {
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

func TestMidFrameReadErrorPrecedesFinalFlush(t *testing.T) {
	// A socket drop mid-frame leaves partial JSON in the scanner buffer.
	// readSSEFrames must propagate the read error instead of flushing the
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

func TestMapStreamReadErrorPreservesTypedErrors(t *testing.T) {
	httpErr := &HTTPError{StatusCode: 429, RetryAfter: 5 * time.Second}
	if got := mapStreamReadError(t.Context(), httpErr); got != httpErr {
		t.Fatalf("got %v, want %v", got, httpErr)
	}
	idleErr := &StreamIdleError{Idle: time.Second, BeforeHeaders: true}
	if got := mapStreamReadError(t.Context(), idleErr); got != idleErr {
		t.Fatalf("got %v, want %v", got, idleErr)
	}
	var closedErr *StreamClosedError
	if got := mapStreamReadError(t.Context(), io.ErrUnexpectedEOF); !errors.As(got, &closedErr) || !closedErr.Truncated {
		t.Fatalf("unexpected EOF mapped to %T (%v), want truncated StreamClosedError", got, got)
	}
}

func TestStreamSSENeverEmitsDoneAfterContextCancel(t *testing.T) {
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

func TestSendStreamRequestAnthropicBetaHeaderPassthrough(t *testing.T) {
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
		srvAnth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			anthBeta = r.Header.Values("anthropic-beta")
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
		betas := []string{"interleaved-thinking-2025-05-14", "extended-cache-ttl-2025-04-11"}
		respAnth, cancelAnth, _, err := cAnth.sendStreamRequest(t.Context(), ProtocolAnthropic, srvAnth.URL+"/v1/messages", "sess", []byte(`{}`), time.Second, betas)
		if err != nil {
			t.Fatal(err)
		}
		cancelAnth()
		respAnth.Body.Close()

		if !reflect.DeepEqual(anthBeta, betas) {
			t.Fatalf("anthropic-beta = %#v, want %#v", anthBeta, betas)
		}

		cChat := &Client{Provider: Provider{Name: "chat", Protocol: ProtocolOpenAIChat, BaseURL: srvChat.URL, APIKey: "k"}, HTTPClient: srvChat.Client()}
		respChat, cancelChat, _, err := cChat.sendStreamRequest(t.Context(), ProtocolOpenAIChat, srvChat.URL+"/v1/chat/completions", "sess", []byte(`{}`), time.Second, []string{"should-not-forward"})
		if err != nil {
			t.Fatal(err)
		}
		cancelChat()
		respChat.Body.Close()

		if len(chatBeta) != 0 {
			t.Fatalf("non-Anthropic protocol forwarded anthropic-beta: %#v", chatBeta)
		}
	})
}

func TestDirectStreamEdgeCasesFromReview(t *testing.T) {
	t.Run("anthropic start block carries tool input and thinking deltas", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"plan","signature":"sig1"}}`)
			writeSSE(w, `{"type":"content_block_stop","index":0}`)
			writeSSE(w, `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"lookup","input":{"key":"x"}}}`)
			writeSSE(w, `{"type":"content_block_stop","index":1}`)
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolAnthropic, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		events := collectEvents(t, c, Request{Model: "claude-sonnet-4", Messages: []Message{TextMessage("user", "hi")}})
		var args string
		var sawThinkingDelta bool
		for _, ev := range events {
			if ev.Kind == EventReasoningDelta && ev.Reasoning != nil && !ev.Reasoning.Complete && ev.Reasoning.TextDelta == "plan" {
				sawThinkingDelta = true
			}
			if ev.Kind == EventToolCallArgsDelta && ev.ToolCall != nil {
				args += ev.ToolCall.Args
			}
		}
		if !sawThinkingDelta || args != `{"key":"x"}` {
			t.Fatalf("sawThinkingDelta=%v args=%q", sawThinkingDelta, args)
		}
	})

	t.Run("chat error frame with malformed choices still reports usage and StreamError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"error":{"type":"overloaded_error","code":503},"choices":[{"delta":{"content":42}}],"usage":{"completion_tokens":17}}`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var gotUsage Usage
		var gotErr error
		for ev, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev.Kind == EventUsage && ev.Usage != nil {
				gotUsage.Add(*ev.Usage)
			}
		}
		var se *StreamError
		if !errors.As(gotErr, &se) || !se.Retryable() || gotUsage.Output != 17 {
			t.Fatalf("err=%T(%v) usage=%+v, want retryable StreamError with output=17", gotErr, gotErr, gotUsage)
		}
	})

	t.Run("responses empty nested error still redacts top-level secret and preserves top message", func(t *testing.T) {
		const secret = "gateway-key-123456"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\""+secret+"\",\"response\":{\"error\":{}}}\n\n")
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIResponses, BaseURL: srv.URL, APIKey: secret}, HTTPClient: srv.Client()}
		var gotErr error
		for _, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
				break
			}
		}
		if gotErr == nil || strings.Contains(gotErr.Error(), secret) {
			t.Fatalf("responses error leaked secret or nil: %v", gotErr)
		}
		if got := SanitizeErrorBody(`{"response":{"error":{}},"message":"unsupported parameter reasoning_effort"}`); !strings.Contains(got, "reasoning_effort") {
			t.Fatalf("empty response.error dropped top-level message: %q", got)
		}
	})

	t.Run("quota detection handles trailing text after JSON prefix", func(t *testing.T) {
		e := &HTTPError{StatusCode: http.StatusTooManyRequests, Body: "{\"trace\":\"abc\"}\nInsufficient user balance"}
		if !e.IsQuotaExhausted() || e.Retryable() {
			t.Fatalf("expected non-retryable quota exhausted, got quota=%v retryable=%v", e.IsQuotaExhausted(), e.Retryable())
		}
	})

	t.Run("provider top_provider prefers max_completion_tokens over output", func(t *testing.T) {
		var raw rawProviderModel
		if err := json.Unmarshal([]byte(`{"id":"m","context_window":32000,"top_provider":{"max_completion_tokens":2048,"output":8192}}`), &raw); err != nil {
			t.Fatal(err)
		}
		if pm := raw.toProviderModel(); pm.MaxOutput != 2048 {
			t.Fatalf("MaxOutput = %d, want 2048", pm.MaxOutput)
		}
	})

	t.Run("responses buffered usage ignores in_progress and stops at terminal", func(t *testing.T) {
		h := newResponsesSSEHandler("m", "k")
		if !h.ObserveBufferedUsage("", []byte(`{"type":"response.in_progress","response":{"usage":{"input_tokens":1,"output_tokens":0}}}`)) {
			t.Fatal("in_progress should not terminate buffered observation")
		}
		if h.ObserveBufferedUsage("", []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":40,"output_tokens":10}}}`)) {
			t.Fatal("response.completed should terminate buffered observation")
		}
		var got Usage
		h.FlushUsage(func(ev Event, _ error) bool {
			if ev.Kind == EventUsage && ev.Usage != nil {
				got = *ev.Usage
			}
			return true
		})
		if got.UncachedInput != 40 || got.Output != 10 {
			t.Fatalf("flushed usage = %+v, want input=40 output=10", got)
		}
	})

	t.Run("cancel inside multi-event frame stops subsequent content events", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{}"}}]}}]}`)
			writeSSE(w, `[DONE]`)
		}))
		defer srv.Close()
		c := &Client{Provider: Provider{Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "k"}, HTTPClient: srv.Client()}
		var sawArgs bool
		var gotErr error
		for ev, err := range c.Stream(ctx, Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev.Kind == EventToolCallStart {
				cancel()
			}
			if ev.Kind == EventToolCallArgsDelta {
				sawArgs = true
			}
		}
		if sawArgs || !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("sawArgs=%v err=%v, want context.Canceled without post-cancel args", sawArgs, gotErr)
		}
	})
}
