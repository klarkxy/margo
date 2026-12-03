package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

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
		{"deepseek all", "klarkxy/deepseek-v4.1-flash", []string{"/v1/responses", "/v1/messages", "/v1/chat/completions"}, ProtocolOpenAIResponses},
		{"swe chat", "devin/swe-2-1", []string{"/v1/chat/completions"}, ProtocolOpenAIChat},
		{"claude prefers messages", "klarkxy/claude-sonnet-5-5", []string{"/v1/responses", "/v1/messages"}, ProtocolAnthropic},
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
		{"klarkxy/deepseek-v4.1-flash", ProtocolOpenAIResponses},
		{"devin/swe-2-1", ProtocolOpenAIResponses},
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
	if got := chooseProtocol("klarkxy/deepseek-v4.1-flash", results); got != ProtocolOpenAIResponses {
		t.Fatalf("chooseProtocol = %q, want %q", got, ProtocolOpenAIResponses)
	}
}

func TestChooseProtocolToleratesSystemFailure(t *testing.T) {
	results := []store.DoctorResult{
		doctorResultForProtocol(ProtocolOpenAIResponses, false, true, true),
		doctorResultForProtocol(ProtocolAnthropic, false, false, false),
		doctorResultForProtocol(ProtocolOpenAIChat, false, true, true),
	}
	if got := chooseProtocol("auto/grok-4.7", results); got != ProtocolOpenAIResponses {
		t.Fatalf("chooseProtocol = %q, want %q", got, ProtocolOpenAIResponses)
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

func TestClientForModelMagpieNativeEndpointsSkipsDoctor(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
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
