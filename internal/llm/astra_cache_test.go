package llm

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestDirectAstraUsesStandardWindowOnlyWhenUndeclared(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	for _, tc := range []struct {
		name, route string
		listed      int
		want        int
	}{
		{"direct route not listed", magpieCodexAstra, -1, 272000},
		{"no window", magpieCodexAstra, 0, 272000},
		{"respect smaller upstream limit", magpieCodexAstra, 96000, 96000},
		{"explicit extended window", magpieCodexAstra, 1050000, 1050000},
		{"unknown direct model", "codex/other", -1, 0},
		{"another provider route", "custom/gpt-6.3-astra", -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/models" {
					t.Errorf("unexpected probe %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", 400)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":[{"id":"auto/gpt-6.3-astra","tool_call":true,"context_window":1050000}`)
				if tc.listed >= 0 {
					fmt.Fprintf(w, `,{"id":%q,"tool_call":true,"context_window":%d}`, tc.route, tc.listed)
				}
				fmt.Fprint(w, `]}`)
			}))
			defer server.Close()
			cfg := store.Config{Providers: []store.ProviderConfig{{Name: "magpie", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}}}
			resolved, err := ClientForModel(t.Context(), cfg, "magpie/"+tc.route)
			if err != nil || resolved.ContextWindow != tc.want || resolved.Model != tc.route || resolved.Protocol != ProtocolOpenAIResponses {
				t.Fatalf("route %s: resolution error %v or incorrect window (want %d)", tc.route, err, tc.want)
			}
			alias, err := ClientForModel(t.Context(), cfg, "//"+tc.route)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range []*ResolvedModel{resolved, alias} {
				if r.ContextWindow != tc.want || r.Client.EffortScopedCache(r.Model) != (tc.route == magpieCodexAstra) {
					t.Fatalf("mismatched cache policy for %q", r.Model)
				}
			}
		})
	}
}

func TestAstraRouteDoesNotAffectOtherProviders(t *testing.T) {
	c := Client{Provider: Provider{Name: "other"}}
	if c.EffortScopedCache(magpieCodexAstra) {
		t.Fatal("inherited Magpie policy from model name alone")
	}
}
