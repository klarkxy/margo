package llm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestDoctorProbeOutputTokenLimits(t *testing.T) {
	for _, tc := range []struct {
		protocol string
		path     string
		done     string
	}{
		{ProtocolOpenAIChat, "/v1/chat/completions", "[DONE]"},
		{ProtocolOpenAIResponses, "/v1/responses", `{"type":"response.completed"}`},
		{ProtocolAnthropic, "/v1/messages", `{"type":"message_stop"}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != tc.path {
					t.Errorf("probe path = %q, want %q", r.URL.Path, tc.path)
				}
				var payload map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				for _, key := range []string{"max_completion_tokens", "max_output_tokens"} {
					if value, ok := payload[key]; ok {
						t.Errorf("doctor probe sent %s=%s, want omitted", key, value)
					}
				}
				if tc.protocol == ProtocolAnthropic {
					if got := string(payload["max_tokens"]); got != "256" {
						t.Errorf("Anthropic doctor probe max_tokens = %q, want 256", got)
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, tc.done)
			}))
			defer server.Close()

			doctorChecksWithOptions(t.Context(), Provider{Name: "test", BaseURL: server.URL}, "model", tc.protocol, true)
			if got := requests.Load(); got != 4 {
				t.Errorf("received %d requests, want 4 (system, tool, and two cache probes)", got)
			}
		})
	}
}

func TestReprobeSkipsDoctorCache(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	var seeded store.DoctorState
	for _, protocol := range allProtocols {
		seeded.Results = append(seeded.Results, store.DoctorResult{
			Provider: "cached-provider", Model: "cached-model", Protocol: protocol,
			SystemOK: true, ToolsOK: true, CacheOK: true, CheckedAt: time.Now(),
		})
	}
	if err := store.SaveDoctorState(seeded); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "probe upstream unavailable", http.StatusBadGateway)
	}))
	defer server.Close()
	provider := Provider{Name: "cached-provider", BaseURL: server.URL}

	cached, cachedSelected, err := Doctor(t.Context(), provider, "cached-model")
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Fatalf("Doctor ignored fresh cache entries: %d requests", requests.Load())
	}
	if cachedSelected == "" || len(cached) != len(allProtocols) || !cached[0].SystemOK {
		t.Fatalf("cached doctor results %#v selected %q", cached, cachedSelected)
	}

	fresh, selected, err := Reprobe(t.Context(), provider, "cached-model")
	if err != nil {
		t.Fatal(err)
	}
	wantRequests := int32(len(allProtocols) * 4)
	if got := requests.Load(); got != wantRequests {
		t.Fatalf("Reprobe made %d requests, want %d fresh probe requests", got, wantRequests)
	}
	if len(fresh) != len(allProtocols) || selected == "" {
		t.Fatalf("fresh doctor results %#v selected %q", fresh, selected)
	}
	for _, result := range fresh {
		if result.Error == "" {
			t.Fatalf("fresh probe unexpectedly used a cached success: %#v", result)
		}
	}
}

func TestReprobeFixedProtocolProbesOnlyConfiguredProtocol(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "probe upstream unavailable", http.StatusBadGateway)
	}))
	defer server.Close()
	provider := Provider{Name: "fixed-provider", Protocol: ProtocolOpenAIChat, BaseURL: server.URL}
	results, _, err := Reprobe(t.Context(), provider, "fixed-model")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Protocol != ProtocolOpenAIChat {
		t.Fatalf("results = %#v, want single %s entry", results, ProtocolOpenAIChat)
	}
	if got := requests.Load(); got != 4 {
		t.Fatalf("fixed-protocol Reprobe made %d requests, want 4", got)
	}
}
