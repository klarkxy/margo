package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestNativeProtocol(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		endpoints []string
		want      string
	}{
		{"grok responses", "klarkxy/grok-4.6", []string{"/v1/responses"}, ProtocolOpenAIResponses},
		{"claude messages", "klarkxy/claude-sonnet-5-5", []string{"/v1/messages"}, ProtocolAnthropic},
		{"deepseek all prefers guessed chat", "klarkxy/deepseek-v4.1-flash", []string{"/v1/responses", "/v1/messages", "/v1/chat/completions"}, ProtocolOpenAIChat},
		{"remote magpie deepseek group", "remote-magpie/group/deepseek-v4.1-flash", []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"}, ProtocolOpenAIChat},
		{"gpt prefers guessed responses", "openai/gpt-6.2-astra", []string{"/v1/chat/completions", "/v1/responses"}, ProtocolOpenAIResponses},
		{"swe chat", "devin/swe-2-1", []string{"/v1/chat/completions"}, ProtocolOpenAIChat},
		{"claude prefers messages", "klarkxy/claude-sonnet-5-5", []string{"/v1/responses", "/v1/messages"}, ProtocolAnthropic},
		{"claude fallback respects endpoint order", "klarkxy/claude-sonnet-5-5", []string{"/v1/chat/completions", "/v1/responses"}, ProtocolOpenAIChat},
		{"empty", "klarkxy/grok-4.6", nil, ""},
		{"unknown only", "klarkxy/grok-4.6", []string{"/v1/unknown"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nativeProtocol(tt.model, tt.endpoints); got != tt.want {
				t.Fatalf("nativeProtocol(%q, %#v) = %q, want %q", tt.model, tt.endpoints, got, tt.want)
			}
		})
	}
}

func TestGuessProtocol(t *testing.T) {
	tests := []struct {
		model string
		want  string
	}{
		{"anthropic/claude-sonnet-5-5", ProtocolAnthropic},
		{"minimax/minimax-m2", ProtocolAnthropic},
		{"openai/gpt-6.2-astra", ProtocolOpenAIResponses},
		{"openai/o1", ProtocolOpenAIResponses},
		{"openai/o3-mini", ProtocolOpenAIResponses},
		{"openai/gpt-5.3-codex", ProtocolOpenAIResponses},
		{"klarkxy/deepseek-v4.1-flash", ProtocolOpenAIChat},
		{"a6api/glm-5.3-flash", ProtocolOpenAIChat},
		{"a6api/qwen3-coder", ProtocolOpenAIChat},
		{"devin/swe-2-1", ProtocolOpenAIChat},
	}
	for _, tt := range tests {
		if got := GuessProtocol(tt.model); got != tt.want {
			t.Fatalf("GuessProtocol(%q) = %q, want %q", tt.model, got, tt.want)
		}
	}
}

func doctorResultForProtocol(protocol string, systemOK, toolsOK, cacheOK bool) store.DoctorResult {
	return store.DoctorResult{Protocol: protocol, SystemOK: systemOK, ToolsOK: toolsOK, CacheOK: cacheOK}
}

func TestChooseProtocolPrefersResponsesWhenAllPass(t *testing.T) {
	results := []store.DoctorResult{
		doctorResultForProtocol(ProtocolOpenAIChat, true, true, true),
		doctorResultForProtocol(ProtocolOpenAIResponses, true, true, true),
		doctorResultForProtocol(ProtocolAnthropic, true, true, true),
	}
	if got := chooseProtocol("openai/gpt-5.4", results); got != ProtocolOpenAIResponses {
		t.Fatalf("chooseProtocol(gpt) = %q, want %q", got, ProtocolOpenAIResponses)
	}
	if got := chooseProtocol("klarkxy/deepseek-v4.1-flash", results); got != ProtocolOpenAIChat {
		t.Fatalf("chooseProtocol(deepseek) = %q, want %q", got, ProtocolOpenAIChat)
	}
}

func TestChooseProtocolToleratesSystemFailure(t *testing.T) {
	results := []store.DoctorResult{
		doctorResultForProtocol(ProtocolOpenAIResponses, false, true, true),
		doctorResultForProtocol(ProtocolAnthropic, false, false, false),
		doctorResultForProtocol(ProtocolOpenAIChat, false, true, true),
	}
	if got := chooseProtocol("auto/grok-4.7", results); got != ProtocolOpenAIChat {
		t.Fatalf("chooseProtocol = %q, want %q", got, ProtocolOpenAIChat)
	}
}

func TestChooseProtocolClaudePrefersAnthropic(t *testing.T) {
	results := []store.DoctorResult{
		doctorResultForProtocol(ProtocolOpenAIResponses, true, true, true),
		doctorResultForProtocol(ProtocolAnthropic, true, true, true),
		doctorResultForProtocol(ProtocolOpenAIChat, true, true, true),
	}
	if got := chooseProtocol("klarkxy/claude-sonnet-5-5", results); got != ProtocolAnthropic {
		t.Fatalf("chooseProtocol = %q, want %q", got, ProtocolAnthropic)
	}
}

func TestResolveModelProviderSelection(t *testing.T) {
	providers := []Provider{{Name: "first"}, {Name: "second"}}
	for _, tc := range []struct {
		selection string
		provider  string
		model     string
		errorText string
	}{
		{selection: "model", provider: "first", model: "model"},
		{selection: "second", provider: "first", model: "second"},
		{selection: "//vendor/model", provider: "first", model: "vendor/model"},
		{selection: "second/vendor/model", provider: "second", model: "vendor/model"},
		{selection: "typo/model", errorText: `unknown model provider "typo"`},
		{selection: "second/", errorText: "provider/model format"},
		{selection: "/model", errorText: "provider/model format"},
		{selection: "second /model", errorText: "provider/model format"},
		{selection: "", errorText: "model ID must be nonempty"},
		{selection: "//", errorText: "model ID must be nonempty"},
	} {
		t.Run(tc.selection, func(t *testing.T) {
			provider, model, err := ResolveModel(tc.selection, providers)
			if tc.errorText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errorText) {
					t.Fatalf("ResolveModel error = %v, want %q", err, tc.errorText)
				}
			} else if err != nil || provider.Name != tc.provider || model != tc.model {
				t.Fatalf("ResolveModel = %q, %q, %v, want %q, %q", provider.Name, model, err, tc.provider, tc.model)
			}
		})
	}
}

func TestFormatAndParseModelSelectionRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		provider  string
		modelID   string
		selection string
	}{
		{modelID: "plain-model", selection: "plain-model"},
		{modelID: "vendor/model", selection: "//vendor/model"},
		{provider: "magpie", modelID: "klarkxy/deepseek-v4.1-flash", selection: "magpie/klarkxy/deepseek-v4.1-flash"},
		{provider: "gateway", modelID: "plain-model", selection: "gateway/plain-model"},
	} {
		if got := FormatModelSelection(tc.provider, tc.modelID); got != tc.selection {
			t.Errorf("FormatModelSelection(%q, %q) = %q, want %q", tc.provider, tc.modelID, got, tc.selection)
		}
		provider, modelID, err := ParseModelSelection(tc.selection)
		if err != nil || provider != tc.provider || modelID != tc.modelID {
			t.Errorf("ParseModelSelection(%q) = %q, %q, %v, want %q, %q", tc.selection, provider, modelID, err, tc.provider, tc.modelID)
		}
	}
	if _, _, err := ParseModelSelection("gateway/"); err == nil {
		t.Fatal("ParseModelSelection accepted an empty model ID")
	}
}

func TestProvidersForConfigKeyringKeyBeatsEnvironment(t *testing.T) {
	secret.UseMemoryForTest(t)
	t.Setenv("MARGO_TEST_PROVIDER_KEY", "env-key")
	if err := secret.Set("gateway", "keyring-key"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = secret.Delete("gateway") })
	cfg := store.Config{Providers: []store.ProviderConfig{{
		Name: "gateway", Protocol: ProtocolOpenAIChat, BaseURL: "http://127.0.0.1:3425", APIKeyEnv: "MARGO_TEST_PROVIDER_KEY",
	}}}
	providers, err := ProvidersForConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 1 || providers[0].APIKey != "keyring-key" {
		t.Fatalf("providers %#v", providers)
	}
}

func TestListProviderModelsOpenAIStyle(t *testing.T) {
	var authorization, anthropicKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request path %q", r.URL.Path)
		}
		authorization = r.Header.Get("Authorization")
		anthropicKey = r.Header.Get("x-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"z-model"},{"id":"a-model","context_window":32000,"tool_call":true}]}`))
	}))
	defer server.Close()
	models, err := ListProviderModels(context.Background(), Provider{Name: "openai", BaseURL: server.URL + "/v1", APIKey: "test-key"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if authorization != "Bearer test-key" {
		t.Fatalf("Authorization %q", authorization)
	}
	if anthropicKey != "" {
		t.Fatalf("unexpected x-api-key %q", anthropicKey)
	}
	if len(models) != 2 || models[0].ID != "a-model" || models[1].ID != "z-model" {
		t.Fatalf("models not sorted by ID: %#v", models)
	}
	if models[0].ContextWindow != 32000 || models[0].ToolCall == nil || !*models[0].ToolCall {
		t.Fatalf("model metadata not decoded: %#v", models[0])
	}
	if models[1].ToolCall != nil {
		t.Fatalf("missing tool_call should stay nil: %#v", models[1])
	}
}

func TestListProviderModelsAnthropicHeaders(t *testing.T) {
	var authorization, apiKey, version string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request path %q", r.URL.Path)
		}
		authorization = r.Header.Get("Authorization")
		apiKey = r.Header.Get("x-api-key")
		version = r.Header.Get("anthropic-version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-test"}]}`))
	}))
	defer server.Close()
	models, err := ListProviderModels(context.Background(), Provider{Name: "anthropic", Protocol: ProtocolAnthropic, BaseURL: server.URL, APIKey: "anthropic-key"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "claude-test" {
		t.Fatalf("models %#v", models)
	}
	if apiKey != "anthropic-key" || version != "2023-06-01" {
		t.Fatalf("anthropic headers x-api-key=%q version=%q", apiKey, version)
	}
	if authorization != "" {
		t.Fatalf("unexpected Authorization header %q", authorization)
	}
}

func TestListProviderModelsMagpieKeepsMagpieFilteringAndOrder(t *testing.T) {
	ResetMagpieCache()
	defer ResetMagpieCache()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"z-tool","tool_call":true,"context_window":1},{"id":"a-no-tool","tool_call":false},{"id":"m-tool","tool_call":true,"context_window":2}]}`))
	}))
	defer server.Close()
	models, err := ListProviderModels(context.Background(), Provider{Name: "magpie", BaseURL: server.URL}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "z-tool" || models[1].ID != "m-tool" {
		t.Fatalf("magpie models changed filtering or order: %#v", models)
	}
	for _, model := range models {
		if model.ToolCall == nil || !*model.ToolCall {
			t.Fatalf("magpie tool_call was not preserved: %#v", model)
		}
	}
}

func TestProviderOperationsReportMissingKeyEnvironmentVariable(t *testing.T) {
	t.Setenv("MARGO_TEST_MISSING_API_KEY", " ")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %s with missing credentials", r.URL.Path)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	ctx := context.Background()
	provider := Provider{Name: "test", Protocol: ProtocolOpenAIChat, BaseURL: server.URL, APIKeyEnv: "MARGO_TEST_MISSING_API_KEY"}
	cfg := store.Config{Providers: []store.ProviderConfig{
		{Name: provider.Name, Protocol: provider.Protocol, BaseURL: provider.BaseURL, APIKeyEnv: provider.APIKeyEnv},
	}}
	_, _, doctorErr := Doctor(ctx, provider, "model")
	_, listErr := ListMagpieModels(ctx, provider)
	_, clientErr := ClientForModel(ctx, cfg, "model")
	for operation, err := range map[string]error{"doctor": doctorErr, "list": listErr, "client": clientErr} {
		if err == nil || !strings.Contains(err.Error(), `environment variable "MARGO_TEST_MISSING_API_KEY" is not set or is empty`) {
			t.Errorf("%s error = %v", operation, err)
		}
	}
}

func TestClientForModelMagpieNativeEndpointsSkipsDoctor(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	store.IsolateUserDirsForTest(t)
	var modelListCalls, postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
			http.Error(w, "unexpected doctor probe", http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		modelListCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"devin/swe-2-1","tool_call":true,"context_window":123456,"native_endpoints":["/v1/chat/completions"]}]}`))
	}))
	defer server.Close()
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "magpie", BaseURL: server.URL}}}
	resolved, err := ClientForModel(context.Background(), cfg, "magpie/devin/swe-2-1")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != ProtocolOpenAIChat || resolved.Provider.Protocol != ProtocolOpenAIChat {
		t.Fatalf("protocol %q provider %q", resolved.Protocol, resolved.Provider.Protocol)
	}
	if resolved.Doctor != nil {
		t.Fatalf("doctor results were populated: %#v", resolved.Doctor)
	}
	if resolved.ContextWindow != 123456 {
		t.Fatalf("context window %d", resolved.ContextWindow)
	}
	if got := postCalls.Load(); got != 0 {
		t.Fatalf("doctor probes hit server %d times", got)
	}
	if got := modelListCalls.Load(); got != 1 {
		t.Fatalf("/v1/models was called %d times", got)
	}
}

func TestResolveNativeProtocol(t *testing.T) {
	t.Run("keeps healthy native", func(t *testing.T) {
		results := []store.DoctorResult{
			doctorResultForProtocol(ProtocolOpenAIResponses, true, true, false),
			doctorResultForProtocol(ProtocolOpenAIChat, true, true, true),
		}
		got, _, fellBack := ResolveNativeProtocol(ProtocolOpenAIResponses, ProtocolOpenAIChat, results)
		if fellBack || got != ProtocolOpenAIResponses {
			t.Fatalf("got (%q, %v), want (%q, false)", got, fellBack, ProtocolOpenAIResponses)
		}
	})
	t.Run("falls back when native fails system check", func(t *testing.T) {
		results := []store.DoctorResult{
			doctorResultForProtocol(ProtocolOpenAIResponses, false, true, true),
			doctorResultForProtocol(ProtocolOpenAIChat, true, true, false),
		}
		got, failed, fellBack := ResolveNativeProtocol(ProtocolOpenAIResponses, ProtocolOpenAIChat, results)
		if !fellBack || got != ProtocolOpenAIChat || failed.SystemOK {
			t.Fatalf("got (%q, %+v, %v), want (%q, SystemOK=false, true)", got, failed, fellBack, ProtocolOpenAIChat)
		}
	})
	t.Run("keeps native when no better candidate", func(t *testing.T) {
		results := []store.DoctorResult{
			doctorResultForProtocol(ProtocolOpenAIResponses, false, true, false),
			doctorResultForProtocol(ProtocolOpenAIChat, false, false, false),
		}
		got, _, fellBack := ResolveNativeProtocol(ProtocolOpenAIResponses, ProtocolOpenAIChat, results)
		if fellBack || got != ProtocolOpenAIResponses {
			t.Fatalf("got (%q, %v), want (%q, false)", got, fellBack, ProtocolOpenAIResponses)
		}
	})
}

func TestClientForModelFallsBackWhenCachedDoctorFailedForNative(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	store.IsolateUserDirsForTest(t)
	now := time.Now().UTC()
	if err := store.SaveDoctorState(store.DoctorState{Results: []store.DoctorResult{
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: ProtocolOpenAIResponses, SystemOK: false, ToolsOK: true, CacheOK: true, CheckedAt: now},
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: ProtocolAnthropic, SystemOK: false, ToolsOK: true, CacheOK: false, CheckedAt: now},
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: ProtocolOpenAIChat, SystemOK: true, ToolsOK: true, CacheOK: true, CheckedAt: now},
	}}); err != nil {
		t.Fatal(err)
	}
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
			http.Error(w, "unexpected doctor probe", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"klarkxy/grok-4.6","tool_call":true,"context_window":500000,"native_endpoints":["/v1/responses"]}]}`))
	}))
	defer server.Close()
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "magpie", BaseURL: server.URL}}}
	resolved, err := ClientForModel(context.Background(), cfg, "magpie/klarkxy/grok-4.6")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != ProtocolOpenAIChat || resolved.Provider.Protocol != ProtocolOpenAIChat {
		t.Fatalf("protocol %q provider %q, want %q", resolved.Protocol, resolved.Provider.Protocol, ProtocolOpenAIChat)
	}
	if len(resolved.Warnings) == 0 || !strings.Contains(resolved.Warnings[0], ProtocolOpenAIResponses) || !strings.Contains(resolved.Warnings[0], ProtocolOpenAIChat) {
		t.Fatalf("expected fallback warning, got %#v", resolved.Warnings)
	}
	if got := postCalls.Load(); got != 0 {
		t.Fatalf("expected cached doctor fallback without POST probes, got %d", got)
	}
}

func TestClientForModelKeepsNativeWhenCachedDoctorHealthy(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	store.IsolateUserDirsForTest(t)
	now := time.Now().UTC()
	if err := store.SaveDoctorState(store.DoctorState{Results: []store.DoctorResult{
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: ProtocolOpenAIResponses, SystemOK: true, ToolsOK: true, CacheOK: false, CheckedAt: now},
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: ProtocolOpenAIChat, SystemOK: true, ToolsOK: true, CacheOK: true, CheckedAt: now},
	}}); err != nil {
		t.Fatal(err)
	}
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
			http.Error(w, "unexpected doctor probe", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"klarkxy/grok-4.6","tool_call":true,"context_window":500000,"native_endpoints":["/v1/responses"]}]}`))
	}))
	defer server.Close()
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "magpie", BaseURL: server.URL}}}
	resolved, err := ClientForModel(context.Background(), cfg, "magpie/klarkxy/grok-4.6")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != ProtocolOpenAIResponses {
		t.Fatalf("protocol %q, want %q", resolved.Protocol, ProtocolOpenAIResponses)
	}
	if got := postCalls.Load(); got != 0 {
		t.Fatalf("unexpected POST probes: %d", got)
	}
}

func TestClientForModelKeepsExplicitProtocolEvenWhenDoctorFailed(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	store.IsolateUserDirsForTest(t)
	now := time.Now().UTC()
	if err := store.SaveDoctorState(store.DoctorState{Results: []store.DoctorResult{
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: ProtocolOpenAIResponses, SystemOK: false, ToolsOK: false, CheckedAt: now},
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: ProtocolOpenAIChat, SystemOK: true, ToolsOK: true, CacheOK: true, CheckedAt: now},
	}}); err != nil {
		t.Fatal(err)
	}
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
			http.Error(w, "unexpected doctor probe", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"klarkxy/grok-4.6","tool_call":true,"context_window":500000,"native_endpoints":["/v1/responses"]}]}`))
	}))
	defer server.Close()
	cfg := store.Config{
		Providers: []store.ProviderConfig{{Name: "magpie", BaseURL: server.URL}},
		Models:    map[string]store.ModelSettings{"magpie/klarkxy/grok-4.6": {Protocol: ProtocolOpenAIResponses}},
	}
	resolved, err := ClientForModel(context.Background(), cfg, "magpie/klarkxy/grok-4.6")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != ProtocolOpenAIResponses {
		t.Fatalf("protocol %q, want explicit %q", resolved.Protocol, ProtocolOpenAIResponses)
	}
	if len(resolved.Warnings) != 0 {
		t.Fatalf("expected no fallback warning, got %#v", resolved.Warnings)
	}
	if got := postCalls.Load(); got != 0 {
		t.Fatalf("unexpected POST probes: %d", got)
	}
}

func TestChooseProtocolChatOnlyVendorWithoutCache(t *testing.T) {
	results := []store.DoctorResult{
		doctorResultForProtocol(ProtocolOpenAIResponses, false, false, false),
		doctorResultForProtocol(ProtocolAnthropic, false, false, false),
		doctorResultForProtocol(ProtocolOpenAIChat, true, true, false),
	}
	if got := chooseProtocol("vendor/code-model", results); got != ProtocolOpenAIChat {
		t.Fatalf("chooseProtocol = %q, want %q", got, ProtocolOpenAIChat)
	}
}

func TestChooseProtocolFullPassBeatsCacheless(t *testing.T) {
	results := []store.DoctorResult{
		doctorResultForProtocol(ProtocolOpenAIResponses, true, true, true),
		doctorResultForProtocol(ProtocolAnthropic, false, false, false),
		doctorResultForProtocol(ProtocolOpenAIChat, true, true, false),
	}
	if got := chooseProtocol("vendor/code-model", results); got != ProtocolOpenAIResponses {
		t.Fatalf("chooseProtocol = %q, want %q", got, ProtocolOpenAIResponses)
	}
}

func TestListMagpieModelsSendsEnvAPIKey(t *testing.T) {
	t.Setenv("MARGO_TEST_MAGPIE_KEY", "test-key-123")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key-123" {
			http.Error(w, "missing bearer "+got, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m","tool_call":true}]}`))
	}))
	defer server.Close()
	models, err := ListMagpieModels(context.Background(), Provider{Name: "magpie", BaseURL: server.URL, APIKeyEnv: "MARGO_TEST_MAGPIE_KEY"})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 {
		t.Fatalf("models %#v", models)
	}
}

func TestClientForModelKeepsExplicitProtocol(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "vendor", Protocol: ProtocolOpenAIChat, BaseURL: server.URL}}}
	resolved, err := ClientForModel(context.Background(), cfg, "vendor/code-model")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != ProtocolOpenAIChat || resolved.Provider.Protocol != ProtocolOpenAIChat {
		t.Fatalf("protocol %q provider %q", resolved.Protocol, resolved.Provider.Protocol)
	}
	if resolved.Doctor != nil {
		t.Fatalf("doctor results were populated: %#v", resolved.Doctor)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("probes hit server %d times", got)
	}
}

func TestClientForModelExplicitProtocolKeepsMagpieContextWindow(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
			http.Error(w, "unexpected doctor probe", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"klarkxy/grok-4.6","tool_call":true,"context_window":500000,"native_endpoints":["/v1/responses"]}]}`))
	}))
	defer server.Close()
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "magpie", Protocol: ProtocolOpenAIChat, BaseURL: server.URL}}}
	resolved, err := ClientForModel(context.Background(), cfg, "magpie/klarkxy/grok-4.6")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != ProtocolOpenAIChat {
		t.Fatalf("protocol %q, want explicit %q", resolved.Protocol, ProtocolOpenAIChat)
	}
	if resolved.ContextWindow != 500000 {
		t.Fatalf("context window %d", resolved.ContextWindow)
	}
	if got := postCalls.Load(); got != 0 {
		t.Fatalf("doctor probes hit server %d times", got)
	}
}

func TestClientForModelFailsWhenMagpieListUnavailable(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	defer func() { listModelsRetryBackoff = time.Second }()
	listModelsRetryBackoff = time.Millisecond
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
		}
		http.Error(w, "gateway broken", http.StatusInternalServerError)
	}))
	defer server.Close()
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "magpie", BaseURL: server.URL}}}
	_, err := ClientForModel(context.Background(), cfg, "magpie/devin/swe-2-1")
	if err == nil {
		t.Fatal("expected error when the magpie model list is unavailable")
	}
	if got := postCalls.Load(); got != 0 {
		t.Fatalf("doctor probes hit server %d times despite the list failure", got)
	}
}

func TestClientForModelWarnsWhenMagpieListUnavailableWithProtocol(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	defer func() { listModelsRetryBackoff = time.Second }()
	listModelsRetryBackoff = time.Millisecond
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
		}
		http.Error(w, "gateway broken", http.StatusInternalServerError)
	}))
	defer server.Close()
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "magpie", Protocol: ProtocolOpenAIChat, BaseURL: server.URL}}}
	resolved, err := ClientForModel(context.Background(), cfg, "magpie/devin/swe-2-1")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != ProtocolOpenAIChat {
		t.Fatalf("protocol %q, want explicit %q", resolved.Protocol, ProtocolOpenAIChat)
	}
	if len(resolved.Warnings) == 0 {
		t.Fatal("expected a warning about the unavailable model list")
	}
	if resolved.ContextWindow != 0 {
		t.Fatalf("context window %d, want 0", resolved.ContextWindow)
	}
	if got := postCalls.Load(); got != 0 {
		t.Fatalf("doctor probes hit server %d times", got)
	}
}

func TestListMagpieModelsRetriesOnce(t *testing.T) {
	defer func() { listModelsRetryBackoff = time.Second }()
	listModelsRetryBackoff = time.Millisecond
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "transient", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m","tool_call":true}]}`))
	}))
	defer server.Close()
	models, err := ListMagpieModels(context.Background(), Provider{Name: "magpie", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 {
		t.Fatalf("models %#v", models)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("/v1/models was called %d times, want 2", got)
	}
}

func TestListMagpieModelsGivesUpAfterRetry(t *testing.T) {
	defer func() {
		listModelsAttemptCap = 2 * time.Minute
		listModelsRetryBackoff = time.Second
	}()
	listModelsAttemptCap = 50 * time.Millisecond
	listModelsRetryBackoff = time.Millisecond
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer server.Close()
	if _, err := ListMagpieModels(context.Background(), Provider{Name: "magpie", BaseURL: server.URL}); err == nil {
		t.Fatal("expected timeout error")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("/v1/models was called %d times, want 2", got)
	}
}

func TestListMagpieModelsHTTPErrorIsRetryable(t *testing.T) {
	defer func() { listModelsRetryBackoff = time.Second }()
	listModelsRetryBackoff = time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "broken", http.StatusInternalServerError)
	}))
	defer server.Close()
	_, err := ListMagpieModels(context.Background(), Provider{Name: "magpie", BaseURL: server.URL})
	if err == nil {
		t.Fatal("expected error")
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error %T (%v) is not an HTTPError", err, err)
	}
	if !httpErr.Retryable() {
		t.Fatalf("HTTP %d not retryable", httpErr.StatusCode)
	}
}

func TestListMagpieModelsTimeoutErrorIsTransientNotDeadline(t *testing.T) {
	defer func() {
		listModelsAttemptCap = 2 * time.Minute
		listModelsRetryBackoff = time.Second
	}()
	listModelsAttemptCap = 50 * time.Millisecond
	listModelsRetryBackoff = time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer server.Close()
	_, err := ListMagpieModels(context.Background(), Provider{Name: "magpie", BaseURL: server.URL})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("per-attempt timeout must not unwrap to context.DeadlineExceeded: %v", err)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("timeout error %T (%v) is not a net.Error timeout", err, err)
	}
}

func TestListMagpieModelsParentDeadlineStaysDeadline(t *testing.T) {
	defer func() {
		listModelsAttemptCap = 2 * time.Minute
		listModelsRetryBackoff = time.Second
	}()
	listModelsAttemptCap = time.Second
	listModelsRetryBackoff = time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := ListMagpieModels(ctx, Provider{Name: "magpie", BaseURL: server.URL})
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("parent deadline must surface as context.DeadlineExceeded, got %v", err)
	}
}

func TestListModelsAttemptTimeoutRespectsCallerBudget(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer server.Close()
	provider := Provider{BaseURL: server.URL, APIKey: "k"}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := listMagpieModelsOnce(ctx, provider)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("response within caller budget must be accepted: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("request did not finish")
	}

	server2mu := make(chan struct{})
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-server2mu
	}))
	defer server2.Close()
	defer close(server2mu)
	short := listModelsAttemptCap
	listModelsAttemptCap = 100 * time.Millisecond
	defer func() { listModelsAttemptCap = short }()
	if _, err := listMagpieModelsOnce(context.Background(), Provider{BaseURL: server2.URL, APIKey: "k"}); err == nil {
		t.Fatal("expected the fixed cap to fire without a caller deadline")
	} else {
		var timeoutErr listModelsTimeoutError
		var transportErr *TransportError
		if !errors.As(err, &timeoutErr) || !errors.As(err, &transportErr) {
			t.Fatalf("want TransportError wrapping listModelsTimeoutError, got %T %v", err, err)
		}
	}
}

func TestListModelsAttemptCapAppliesDespiteGenerousCallerDeadline(t *testing.T) {
	defer func() { listModelsAttemptCap = 2 * time.Minute }()
	listModelsAttemptCap = 100 * time.Millisecond
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := listMagpieModelsOnce(ctx, Provider{BaseURL: server.URL, APIKey: "k"})
	var timeoutErr listModelsTimeoutError
	var transportErr *TransportError
	if !errors.As(err, &timeoutErr) || !errors.As(err, &transportErr) {
		t.Fatalf("want TransportError wrapping listModelsTimeoutError despite generous caller deadline, got %T %v", err, err)
	}
}

func TestLookupRemoteContextWindowCachesAndInvalidatesOnKeyChange(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	defer ResetRemoteModelsCacheForTest()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") == "Bearer key-2" {
			_, _ = w.Write([]byte(`{"data":[{"id":"m-custom","max_input_tokens":200000}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m-custom","context_length":64000}]}`))
	}))
	defer server.Close()

	p1 := Provider{Name: "gw", Protocol: ProtocolOpenAIChat, BaseURL: server.URL + "/v1", APIKey: "key-1"}
	if got := LookupRemoteContextWindow(context.Background(), p1, "m-custom"); got != 64000 {
		t.Fatalf("first lookup = %d, want 64000", got)
	}
	if got := LookupRemoteContextWindow(context.Background(), p1, "m-custom"); got != 64000 {
		t.Fatalf("cached lookup = %d, want 64000", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 cached request for key-1, got %d", calls.Load())
	}

	p2 := Provider{Name: "gw", Protocol: ProtocolOpenAIChat, BaseURL: server.URL + "/v1", APIKey: "key-2"}
	if got := LookupRemoteContextWindow(context.Background(), p2, "m-custom"); got != 200000 {
		t.Fatalf("rotated-key lookup = %d, want 200000", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected key rotation to miss cache and issue 2nd request, got %d", calls.Load())
	}
}
