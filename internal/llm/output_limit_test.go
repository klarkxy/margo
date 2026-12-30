package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestExplicitMaxOutputOnWire(t *testing.T) {
	for _, tc := range []struct {
		protocol, model, field string
		defaultLimit           int
	}{
		{ProtocolOpenAIChat, "model", "max_completion_tokens", 0},
		{ProtocolOpenAIChat, "vendor/deepseek-v4.1-flash", "max_tokens", 0},
		{ProtocolOpenAIResponses, "model", "max_output_tokens", 0},
		{ProtocolAnthropic, "model", "max_tokens", 16384},
	} {
		t.Run(tc.protocol+"/"+tc.model, func(t *testing.T) {
			selection := FormatModelSelection("test", tc.model)
			for _, tt := range []struct {
				name                       string
				config, window, turn, want int
			}{
				{"unset", 0, 0, 0, tc.defaultLimit},
				{"window alone", 0, 1024, 0, tc.defaultLimit},
				{"configured", 4096, 0, 0, 4096},
				{"smaller config", 4096, 0, 8192, 4096},
				{"smaller turn", 4096, 0, 512, 512},
				{"smaller context", 4096, 2048, 0, 2048},
			} {
				t.Run(tt.name, func(t *testing.T) {
					cfg := store.Config{
						Providers: []store.ProviderConfig{{Name: "test", Protocol: tc.protocol, BaseURL: "https://output.invalid"}},
						Models: map[string]store.ModelSettings{
							selection: {MaxOutput: tt.config, ContextWindow: tt.window},
						},
					}
					resolved, err := ClientForModel(t.Context(), cfg, selection)
					if err != nil {
						t.Fatal(err)
					}
					req := Request{Model: resolved.Model, MaxTokens: tt.turn, Messages: []Message{TextMessage("user", "hi")}}
					body := captureClientWireRequest(t, resolved.Client, req)
					for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
						var want any
						if field == tc.field && tt.want > 0 {
							want = float64(tt.want)
						}
						if got, present := body[field]; got != want || present != (want != nil) {
							t.Errorf("%s = %v (present %t), want %v", field, got, present, want)
						}
					}
					if got := resolved.Client.EffectiveMaxTokens(req.Model, req.Effort, req.MaxTokens); got != tt.want {
						t.Errorf("reserved %d, want %d", got, tt.want)
					}
				})
			}
		})
	}
}

func TestExplicitMaxOutputAnthropicThinking(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		config, turn, want, budget int
	}{
		{"preserve default", 32768, 0, 25600, 24576},
		{"shrink thinking", 4096, 0, 4096, 3072},
		{"smaller turn", 32768, 2048, 2048, 1024},
		{"no room for thinking", 1024, 0, 1024, 0},
		{"tiny turn", 4096, 64, 64, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := store.Config{
				Providers: []store.ProviderConfig{{Name: "test", Protocol: ProtocolAnthropic, BaseURL: "https://thinking.invalid"}},
				Models: map[string]store.ModelSettings{
					"test/model": {Effort: "high"},
					"model":      {MaxOutput: tc.config},
				},
			}
			resolved, err := ClientForModel(t.Context(), cfg, "test/model")
			if err != nil {
				t.Fatal(err)
			}
			req := Request{Model: resolved.Model, Effort: "high", MaxTokens: tc.turn, Messages: []Message{TextMessage("user", "hi")}}
			c := resolved.Client
			body := captureClientWireRequest(t, c, req)
			if got := c.EffectiveMaxTokens(req.Model, req.Effort, req.MaxTokens); got != tc.want || body["max_tokens"] != float64(tc.want) {
				t.Errorf("reserved %d, sent %v, want %d", got, body["max_tokens"], tc.want)
			}
			thinking, ok := body["thinking"].(map[string]any)
			if ok != (tc.budget > 0) || ok && thinking["budget_tokens"] != float64(tc.budget) {
				t.Errorf("thinking = %v, want budget %d", body["thinking"], tc.budget)
			}
		})
	}
}

func TestExplicitMaxOutputAnthropicRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if got := body["max_tokens"]; got != float64(4096) {
			t.Errorf("attempt %d max_tokens = %v, want 4096", n, got)
		}
		if _, ok := body["thinking"]; ok != (n == 1) {
			t.Errorf("attempt %d thinking = %v", n, body["thinking"])
		}
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"param":"thinking","message":"unsupported field"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
		writeSSE(w, `{"type":"message_stop"}`)
	}))
	defer server.Close()
	cfg := store.Config{
		Providers: []store.ProviderConfig{{Name: "test", Protocol: ProtocolAnthropic, BaseURL: server.URL}},
		Models:    map[string]store.ModelSettings{"test/model": {MaxOutput: 4096}},
	}
	resolved, err := ClientForModel(t.Context(), cfg, "test/model")
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Model: resolved.Model, Effort: "high", Messages: []Message{TextMessage("user", "hi")}}
	collectEvents(t, resolved.Client, req)
	collectEvents(t, resolved.Client, req)
	if got := calls.Load(); got != 3 {
		t.Fatalf("got %d requests, want first attempt, fallback and cached follow-up", got)
	}
}

func TestExplicitMaxOutputTracksCatalogChanges(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	t.Cleanup(setModelsSnapshotForTest(&ModelsSnapshot{Providers: map[string]map[string]ModelMetadata{
		"test": {"model": {ContextWindow: 6144, MaxOutput: 2048}},
	}}))
	const base = "https://output.invalid"
	SetOfficialProviderHostForTest(t, base, "test")
	cfg := store.Config{
		Providers: []store.ProviderConfig{{Name: "test", Protocol: ProtocolOpenAIChat, BaseURL: base}},
		Models:    map[string]store.ModelSettings{"test/model": {MaxOutput: 8192}},
	}
	resolve := func() *Client {
		t.Helper()
		r, err := ClientForModel(t.Context(), cfg, "test/model")
		if err != nil {
			t.Fatal(err)
		}
		return r.Client
	}
	cold := resolve()
	key := remoteModelsCacheKey(cold.Provider)
	cache := func(window, output int, age time.Duration) {
		remoteModelsCacheMu.Lock()
		defer remoteModelsCacheMu.Unlock()
		remoteModelsCache[key] = remoteModelsCacheEntry{
			models:    []ProviderModel{{ID: "model", ContextWindow: window, MaxOutput: output}},
			fetchedAt: time.Now().Add(-age),
		}
	}
	cache(32000, 4096, 0)
	warm := resolve()
	check := func(want int) {
		t.Helper()
		for i, c := range []*Client{cold, warm, resolve()} {
			sent := captureClientWireRequest(t, c, Request{Model: "model"})["max_completion_tokens"]
			if got := c.EffectiveMaxTokens("model", "", 0); got != want || sent != float64(want) {
				t.Errorf("client %d reserved %d, sent %v, want %d", i, got, sent, want)
			}
		}
	}
	check(4096)
	cache(32000, 10000, 0)
	check(8192)
	cache(0, 8000, 0)
	check(6144)
	cache(32000, 0, 0)
	check(2048)
	cache(32000, 4096, 2*remoteModelsCacheTTL)
	check(2048)
}

func TestExplicitMaxOutputProviderLimits(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"data":[{"id":"model","context_window":32000,"max_output":2048}]}`)
	}))
	defer server.Close()
	t.Cleanup(setModelsSnapshotForTest(&ModelsSnapshot{Providers: map[string]map[string]ModelMetadata{
		"test": {"model": {MaxOutput: 4096}},
	}}))
	SetOfficialProviderHostForTest(t, server.URL, "test")
	cfg := store.Config{
		Providers: []store.ProviderConfig{{Name: "test", Protocol: ProtocolOpenAIChat, BaseURL: server.URL}},
		Models:    map[string]store.ModelSettings{"test/model": {MaxOutput: 8192}},
	}
	resolve := func() *ResolvedModel {
		t.Helper()
		resolved, err := ClientForModel(t.Context(), cfg, "model")
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	// The runner can warm the provider cache after resolving the client.
	cold := resolve()
	if got := captureClientWireRequest(t, cold.Client, Request{Model: cold.Model})["max_completion_tokens"]; got != float64(4096) {
		t.Errorf("snapshot cap = %v, want 4096", got)
	}
	if got := LookupRemoteContextWindow(t.Context(), cold.Provider, cold.Model); got != 32000 {
		t.Fatalf("provider window = %d", got)
	}
	for _, resolved := range []*ResolvedModel{cold, resolve()} {
		if resolved.MaxOutput != 8192 {
			t.Errorf("explicit metadata = %d, want 8192", resolved.MaxOutput)
		}
		req := Request{Model: resolved.Model, Messages: []Message{TextMessage("user", "hi")}}
		if got := captureClientWireRequest(t, resolved.Client, req)["max_completion_tokens"]; got != float64(2048) {
			t.Errorf("provider cap = %v, want 2048", got)
		}
		req.Model = "other"
		if got := captureClientWireRequest(t, resolved.Client, req)["max_completion_tokens"]; got != nil {
			t.Errorf("model limit leaked to another model: %v", got)
		}
	}
	cfg.Models = nil
	unconfigured := resolve()
	if got := captureClientWireRequest(t, unconfigured.Client, Request{Model: unconfigured.Model})["max_completion_tokens"]; got != nil {
		t.Errorf("provider metadata alone set a request limit: %v", got)
	}
}
