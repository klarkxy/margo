package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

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
		{"deepseek/deepseek-v4.1-flash", ProtocolOpenAIChat},
		{"zhipu/glm-5.3-flash", ProtocolOpenAIChat},
		{"qwen/qwen3-coder", ProtocolOpenAIChat},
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
	if got := chooseProtocol("deepseek/deepseek-v4.1-flash", results); got != ProtocolOpenAIChat {
		t.Fatalf("chooseProtocol(deepseek) = %q, want %q", got, ProtocolOpenAIChat)
	}
}

func TestChooseProtocolToleratesSystemFailure(t *testing.T) {
	results := []store.DoctorResult{
		doctorResultForProtocol(ProtocolOpenAIResponses, false, true, true),
		doctorResultForProtocol(ProtocolAnthropic, false, false, false),
		doctorResultForProtocol(ProtocolOpenAIChat, false, true, true),
	}
	if got := chooseProtocol("vendor/grok-4.7", results); got != ProtocolOpenAIChat {
		t.Fatalf("chooseProtocol = %q, want %q", got, ProtocolOpenAIChat)
	}
}

func TestChooseProtocolClaudePrefersAnthropic(t *testing.T) {
	results := []store.DoctorResult{
		doctorResultForProtocol(ProtocolOpenAIResponses, true, true, true),
		doctorResultForProtocol(ProtocolAnthropic, true, true, true),
		doctorResultForProtocol(ProtocolOpenAIChat, true, true, true),
	}
	if got := chooseProtocol("vendor/claude-sonnet-5-5", results); got != ProtocolAnthropic {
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
		{provider: "relay", modelID: "vendor/deepseek-v4.1-flash", selection: "relay/vendor/deepseek-v4.1-flash"},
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
		Name: "gateway", Protocol: ProtocolOpenAIChat, BaseURL: "http://127.0.0.1:8080", APIKeyEnv: "MARGO_TEST_PROVIDER_KEY",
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
	_, listErr := ListProviderModels(ctx, provider, true)
	_, clientErr := ClientForModel(ctx, cfg, "model")
	for operation, err := range map[string]error{"doctor": doctorErr, "list": listErr, "client": clientErr} {
		if err == nil || !strings.Contains(err.Error(), `environment variable "MARGO_TEST_MISSING_API_KEY" is not set or is empty`) {
			t.Errorf("%s error = %v", operation, err)
		}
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
