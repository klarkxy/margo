package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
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
		{"auto route uses catalog window", "auto/gpt-6.3-astra", -1, 1050000},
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
				wantEffort := tc.route == magpieCodexAstra || tc.route == "auto/gpt-6.3-astra"
				if r.ContextWindow != tc.want || r.Client.EffortScopedCache(r.Model) != wantEffort {
					t.Fatalf("mismatched cache policy for %q", r.Model)
				}
			}
		})
	}
}

func TestAutoAstraCacheRequiresMagpieResponses(t *testing.T) {
	const model = "auto/gpt-6.3-astra"
	for _, tc := range []struct {
		name, protocol string
		want           bool
	}{
		{"magpie", ProtocolOpenAIResponses, true},
		{"magpie", ProtocolOpenAIChat, false},
		{"magpie", ProtocolAnthropic, false},
		{"magpie", "", false},
		{"external", ProtocolOpenAIResponses, false},
	} {
		c := Client{Provider: Provider{Name: tc.name, Protocol: tc.protocol}}
		if got := c.EffortScopedCache(model); got != tc.want {
			t.Errorf("provider %q protocol %q cache policy = %v, want %v", tc.name, tc.protocol, got, tc.want)
		}
	}
}

func TestAstraRouteDoesNotAffectOtherProviders(t *testing.T) {
	c := Client{Provider: Provider{Name: "other"}}
	if c.EffortScopedCache(magpieCodexAstra) {
		t.Fatal("inherited Magpie policy from model name alone")
	}
}

func TestAstraReviewTaskBoundaryOnWire(t *testing.T) {
	for _, tc := range []struct {
		name, provider, model string
		split                 bool
	}{
		{"direct", "magpie", magpieCodexAstra, true},
		{"other provider", "other", magpieCodexAstra, false},
		{"auto route", "magpie", "auto/gpt-6.3-astra", true},
		{"auto on other provider", "other", "auto/gpt-6.3-astra", false},
		{"other auto model", "magpie", "auto/gpt-6.3-astra-other", false},
		{"group route", "magpie", "remote-magpie/group/gpt-6.3-astra", false},
		{"other model", "magpie", "codex/other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type requestBody struct {
				Input        json.RawMessage
				Instructions string
				Key          string `json:"prompt_cache_key"`
				Choice       string `json:"tool_choice"`
			}
			bodies := make(chan requestBody, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var p requestBody
				if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
					t.Error(err)
				}
				bodies <- p
				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, `{"type":"response.completed","response":{}}`)
			}))
			defer server.Close()
			client := &Client{Provider: Provider{Name: tc.provider, Protocol: ProtocolOpenAIResponses, BaseURL: server.URL, APIKey: "test-key"}}
			for _, filter := range []bool{false, true} {
				task := "survey"
				if filter {
					task = "filter"
				}
				history := []Message{{Role: "user", Parts: []Part{
					{Kind: PartText, Text: "repo\n", Cache: filter},
					{Kind: PartText, Text: "change\n", Cache: true},
					{Kind: PartText, Text: task},
				}}}
				if !filter {
					history = append(history, TextMessage("assistant", "answer"), TextMessage("user", "plan"))
				}
				want := history
				if tc.split {
					want = append([]Message{
						{Role: "user", Parts: []Part{{Kind: PartText, Text: "repo\n"}, {Kind: PartText, Text: "change\n"}}},
						TextMessage("user", task),
					}, history[1:]...)
				}
				req := Request{System: "system", Model: tc.model, Messages: history, Tools: []ToolDef{{Name: "read", Schema: json.RawMessage(`{"type":"object"}`)}}}
				if filter {
					req.ToolChoice = ToolChoiceNone
				}
				collectEvents(t, client, req)
				p := <-bodies
				expected, err := json.Marshal(openAIResponsesInput(want))
				if err != nil || string(p.Input) != string(expected) {
					t.Errorf("request input = %s, want %s (error %v)", p.Input, expected, err)
				}
				if p.Choice != req.ToolChoice || p.Key != PromptCacheKey("system", "repo\n") || p.Instructions != "system" {
					t.Errorf("unexpected tool choice, cache key or instructions: %+v", p)
				}
				if len(history[0].Parts) != 3 || !history[0].Parts[1].Cache || history[0].Parts[2].Text != task {
					t.Fatalf("mutated original history: %+v", history)
				}
			}
		})
	}
}

func TestAstraPrefixPreservesUnmarkedAndMixedMessages(t *testing.T) {
	for _, m := range []Message{
		TextMessage("user", "task"),
		{Role: "user", Parts: []Part{{Kind: PartText}, {Kind: PartText}, {Kind: PartText, Text: "task"}}},
		{Role: "user", Parts: []Part{{Kind: PartText}, {Kind: PartText, Cache: true}, {Kind: PartToolResult}}},
		{Role: "assistant", Parts: []Part{{Kind: PartText}, {Kind: PartText, Cache: true}, {Kind: PartText, Text: "task"}}},
	} {
		if got := splitAstraReviewPrefix([]Message{m}); len(got) != 1 || !reflect.DeepEqual(got[0], m) {
			t.Fatalf("changed unrelated message: %+v", got)
		}
	}
}
