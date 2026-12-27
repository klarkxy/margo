package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func boolPtr(v bool) *bool { return &v }

func TestEmbeddedModelsSnapshotValidAndOffline(t *testing.T) {
	if bytes.Contains(embeddedModelsSnapshotJSON, []byte("\r")) {
		t.Fatal("embedded models snapshot must use LF line endings")
	}
	snap := DefaultModelsSnapshot()
	if snap.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", snap.SchemaVersion)
	}
	if snap.Source != "https://models.dev/api.json" {
		t.Fatalf("source = %q", snap.Source)
	}
	if len(snap.InputSHA256) != 64 {
		t.Fatalf("input_sha256 = %q, want 64 hex chars", snap.InputSHA256)
	}
	if snap.RefreshCommand != "go generate ./internal/llm" {
		t.Fatalf("refresh_command = %q", snap.RefreshCommand)
	}
	for _, pid := range []string{"openai", "anthropic", "deepseek", "google", "xai", "mistral", "openrouter", "zhipuai", "alibaba", "groq"} {
		if len(snap.Providers[pid]) == 0 {
			t.Errorf("expected non-empty models for official provider %q", pid)
		}
	}

	// Verify real official provider entries and Google "models/" prefix handling.
	gpt41, ok := snap.LookupByProviderID("openai", "gpt-4.1")
	if !ok || gpt41.ContextWindow != 1047576 || gpt41.MaxOutput != 32768 {
		t.Fatalf("openai/gpt-4.1 = (%+v, %v)", gpt41, ok)
	}
	if gpt41.Reasoning == nil || *gpt41.Reasoning || gpt41.ToolCall == nil || !*gpt41.ToolCall || gpt41.StructuredOutput == nil || !*gpt41.StructuredOutput {
		t.Fatalf("openai/gpt-4.1 capabilities = %+v", gpt41)
	}

	sonnet, ok := snap.LookupByProviderID("anthropic", "claude-sonnet-4-6")
	if !ok || sonnet.ContextWindow != 1000000 || sonnet.MaxOutput != 128000 || sonnet.Reasoning == nil || !*sonnet.Reasoning {
		t.Fatalf("anthropic/claude-sonnet-4-6 = (%+v, %v)", sonnet, ok)
	}

	ds, ok := snap.LookupByProviderID("deepseek", "deepseek-v4-flash")
	if !ok || ds.ContextWindow != 1048576 || ds.MaxOutput != 393216 || ds.ToolCall == nil || !*ds.ToolCall {
		t.Fatalf("deepseek/deepseek-v4-flash = (%+v, %v)", ds, ok)
	}

	gem1, ok1 := snap.LookupByProviderID("google", "gemini-2.5-flash")
	gem2, ok2 := snap.LookupByProviderID("gemini", "models/gemini-2.5-flash")
	if !ok1 || !ok2 || gem1.ContextWindow != 1048576 || gem2.ContextWindow != gem1.ContextWindow || gem2.MaxOutput != gem1.MaxOutput {
		t.Fatalf("google lookup mismatch: direct=(%+v,%v) prefixed=(%+v,%v)", gem1, ok1, gem2, ok2)
	}

	// Missing fields remain unknown (0 / nil), never coerced to defaults.
	img, ok := snap.LookupByProviderID("openai", "gpt-image-2")
	if !ok || img.ContextWindow != 0 || img.MaxOutput != 0 {
		t.Fatalf("openai/gpt-image-2 limits should stay unknown: %+v, %v", img, ok)
	}
	if img.Reasoning == nil || *img.Reasoning || img.ToolCall == nil || *img.ToolCall {
		t.Fatalf("openai/gpt-image-2 explicit false flags lost: %+v", img)
	}
	if img.StructuredOutput != nil {
		t.Fatalf("openai/gpt-image-2 missing structured_output should stay nil, got %v", *img.StructuredOutput)
	}

	// Same-named models across distinct official providers keep their own values.
	zhipuGLM, okZ := snap.LookupByProviderID("zhipuai", "glm-5.4")
	alibabaGLM, okA := snap.LookupByProviderID("alibaba", "glm-5.4")
	if !okZ || !okA || zhipuGLM.ContextWindow != 1000000 || alibabaGLM.ContextWindow != 1048576 {
		t.Fatalf("same-named glm-5.4 collision: zhipuai=(%+v,%v) alibaba=(%+v,%v)", zhipuGLM, okZ, alibabaGLM, okA)
	}
	groqQwen, okG := snap.LookupByProviderID("groq", "qwen/qwen3.8-27b")
	orQwen, okO := snap.LookupByProviderID("openrouter", "qwen/qwen3.8-27b")
	if !okG || !okO || groqQwen.ContextWindow != 131072 || orQwen.ContextWindow != 1024000 || groqQwen.MaxOutput != 16384 || orQwen.MaxOutput != 131072 {
		t.Fatalf("same-named qwen/qwen3.8-27b collision: groq=(%+v,%v) openrouter=(%+v,%v)", groqQwen, okG, orQwen, okO)
	}
}

func TestParseModelsSnapshotRejectsInvalidAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace", "  \n\t "},
		{"invalid json", `{"schema_version":1`},
		{"trailing content", `{"schema_version":1,"providers":{"openai":{"m":{"context":100}}}} extra`},
		{"wrong schema version", `{"schema_version":2,"providers":{"openai":{"m":{"context":100}}}}`},
		{"empty providers", `{"schema_version":1,"providers":{}}`},
		{"empty models", `{"schema_version":1,"providers":{"openai":{}}}`},
		{"empty provider id", `{"schema_version":1,"providers":{"":{"m":{"context":100}}}}`},
		{"empty model id", `{"schema_version":1,"providers":{"openai":{"":{"context":100}}}}`},
		{"negative context", `{"schema_version":1,"providers":{"openai":{"m":{"context":-1}}}}`},
		{"negative output", `{"schema_version":1,"providers":{"openai":{"m":{"output":-1}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseModelsSnapshot([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestSnapshotSameNamedModelAcrossProvidersAndHostResolution(t *testing.T) {
	localSnap, err := ParseModelsSnapshot([]byte(`{
		"schema_version": 1,
		"source": "local-sample",
		"input_sha256": "0000000000000000000000000000000000000000000000000000000000000000",
		"refresh_command": "go generate ./internal/llm",
		"providers": {
			"openai": {
				"shared-model": {"context": 200000, "output": 16384, "reasoning": true, "tool_call": true, "structured_output": true}
			},
			"anthropic": {
				"shared-model": {"context": 500000, "output": 64000, "reasoning": false, "tool_call": true}
			},
			"google": {
				"partial-model": {"context": 300000}
			}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(setModelsSnapshotForTest(localSnap))

	// Exact official BaseURL host wins even when provider Name differs.
	meta, ok := LookupModelSnapshot(Provider{Name: "anthropic", BaseURL: "https://api.openai.com/v1"}, "shared-model")
	if !ok || meta.ContextWindow != 200000 || meta.MaxOutput != 16384 || meta.Reasoning == nil || !*meta.Reasoning {
		t.Fatalf("official host should win over name: (%+v, %v)", meta, ok)
	}
	// Mutating returned pointers must not affect subsequent lookups.
	*meta.Reasoning = false
	*meta.ToolCall = false
	metaAgain, _ := LookupModelSnapshot(Provider{Name: "my-openai", BaseURL: "https://api.openai.com/v1"}, "shared-model")
	if metaAgain.Reasoning == nil || !*metaAgain.Reasoning || metaAgain.ToolCall == nil || !*metaAgain.ToolCall {
		t.Fatalf("snapshot pointer mutated through returned metadata: %+v", metaAgain)
	}

	// Same model ID under a different official provider returns that provider's values.
	anth, ok := LookupModelSnapshot(Provider{Name: "anthropic", BaseURL: "https://api.anthropic.com"}, "shared-model")
	if !ok || anth.ContextWindow != 500000 || anth.MaxOutput != 64000 || anth.Reasoning == nil || *anth.Reasoning || anth.StructuredOutput != nil {
		t.Fatalf("anthropic shared-model = (%+v, %v)", anth, ok)
	}

	// Margo "gemini" preset alias resolves to official "google" provider when BaseURL is empty
	// or points to the official Google host, preserving missing fields as unknown.
	partial, ok := LookupModelSnapshot(Provider{Name: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai"}, "partial-model")
	if !ok || partial.ContextWindow != 300000 || partial.MaxOutput != 0 || partial.Reasoning != nil || partial.ToolCall != nil || partial.StructuredOutput != nil {
		t.Fatalf("partial-model missing fields should stay unknown: (%+v, %v)", partial, ok)
	}
	if partialByName, ok := LookupModelSnapshot(Provider{Name: "gemini"}, "partial-model"); !ok || partialByName.ContextWindow != 300000 {
		t.Fatalf("empty BaseURL gemini alias lookup = (%+v, %v)", partialByName, ok)
	}

	// Spoofed host, custom gateway (even if named "openai"/"gemini"), and Magpie never match snapshot entries.
	for _, p := range []Provider{
		{Name: "gateway", BaseURL: "https://gateway.example.com/v1"},
		{Name: "openai", BaseURL: "https://gateway.example.com/v1"},
		{Name: "gemini", BaseURL: "http://127.0.0.1:9999/v1"},
		{Name: "custom", BaseURL: "https://api.openai.com.evil.example/v1"},
		{Name: store.LocalMagpieProviderName, BaseURL: "http://127.0.0.1:3425/v1"},
		{Name: "", BaseURL: "https://relay.example.com/v1"},
	} {
		if got, found := LookupModelSnapshot(p, "shared-model"); found || got.ContextWindow != 0 {
			t.Fatalf("provider %+v unexpectedly matched snapshot: (%+v, %v)", p, got, found)
		}
	}

	// Unknown model on an official provider returns found=false.
	if got, found := LookupModelSnapshot(Provider{Name: "openai", BaseURL: "https://api.openai.com/v1"}, "unknown-model"); found || got.ContextWindow != 0 {
		t.Fatalf("unknown model should not match snapshot: (%+v, %v)", got, found)
	}
}

func TestMetadataPrecedenceExplicitConfigProviderSnapshotAndDefaults(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	store.IsolateUserDirsForTest(t)

	localSnap, err := ParseModelsSnapshot([]byte(`{
		"schema_version": 1,
		"source": "local-sample",
		"input_sha256": "1111111111111111111111111111111111111111111111111111111111111111",
		"refresh_command": "go generate ./internal/llm",
		"providers": {
			"openai": {
				"m-full": {"context": 400000, "output": 32768, "reasoning": true, "tool_call": true, "structured_output": true},
				"m-partial": {"context": 256000, "reasoning": true},
				"m-no-tools": {"context": 16000, "tool_call": false}
			}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(setModelsSnapshotForTest(localSnap))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"id":"m-full","context_window":64000,"max_output_tokens":4096,"reasoning":false,"tool_call":false,"structured_output":false},
			{"id":"m-partial","context_window":0,"max_output_tokens":-5},
			{"id":"m-unknown"}
		]}`))
	}))
	defer server.Close()
	SetOfficialProviderHostForTest(t, server.URL, "openai")

	t.Setenv("MARGO_TEST_PRECEDENCE_KEY", "test-key")
	provider := Provider{Name: "openai", Protocol: ProtocolOpenAIChat, BaseURL: server.URL + "/v1", APIKeyEnv: "MARGO_TEST_PRECEDENCE_KEY"}

	// 1. ListProviderModels enriches ONLY already-listed models (never injects unlisted m-no-tools),
	// preserves valid provider info over snapshot, and fills missing/non-positive fields from snapshot.
	listed, err := ListProviderModels(context.Background(), provider, false)
	if err != nil {
		t.Fatalf("ListProviderModels: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("catalog must not alter availability; got %d models: %+v", len(listed), listed)
	}
	byID := map[string]ProviderModel{}
	for _, m := range listed {
		byID[m.ID] = m
	}
	if _, injected := byID["m-no-tools"]; injected {
		t.Fatal("snapshot must not inject unlisted models into ListProviderModels")
	}

	full := byID["m-full"]
	if full.ContextWindow != 64000 || full.MaxOutput != 4096 {
		t.Fatalf("valid provider limits must beat snapshot: %+v", full)
	}
	if full.Reasoning == nil || *full.Reasoning || full.ToolCall == nil || *full.ToolCall || full.StructuredOutput == nil || *full.StructuredOutput {
		t.Fatalf("valid provider boolean flags (false) must beat snapshot (true): %+v", full)
	}

	partial := byID["m-partial"]
	if partial.ContextWindow != 256000 || partial.MaxOutput != 0 {
		t.Fatalf("non-positive provider limits should fall back to snapshot (leaving missing output 0): %+v", partial)
	}
	if partial.Reasoning == nil || !*partial.Reasoning || partial.ToolCall != nil || partial.StructuredOutput != nil {
		t.Fatalf("partial snapshot capabilities = %+v", partial)
	}

	unk := byID["m-unknown"]
	if unk.ContextWindow != 0 || unk.MaxOutput != 0 || unk.Reasoning != nil || unk.ToolCall != nil || unk.StructuredOutput != nil {
		t.Fatalf("unknown model should keep zero/nil defaults: %+v", unk)
	}

	// 2. ClientForModel precedence with warm provider cache:
	// explicit user config > valid provider info > models.dev snapshot > unknown default (0).
	cfg := store.Config{
		Providers: []store.ProviderConfig{{
			Name:      "openai",
			Protocol:  ProtocolOpenAIChat,
			BaseURL:   server.URL + "/v1",
			APIKeyEnv: "MARGO_TEST_PRECEDENCE_KEY",
		}},
		Models: map[string]store.ModelSettings{
			"openai/m-full": {ContextWindow: 512000, MaxOutput: 12000},
		},
	}

	// Explicit user config wins over both provider (64000/4096) and snapshot (400000/32768).
	resOverride, err := ClientForModel(context.Background(), cfg, "openai/m-full")
	if err != nil {
		t.Fatalf("ClientForModel override: %v", err)
	}
	if resOverride.ContextWindow != 512000 || resOverride.MaxOutput != 12000 || resOverride.ContextWindowSource != MetadataSourceConfig {
		t.Fatalf("explicit config did not win: window=%d maxOut=%d source=%q", resOverride.ContextWindow, resOverride.MaxOutput, resOverride.ContextWindowSource)
	}
	// Provider capabilities still win over snapshot when not overridden by user config.
	if resOverride.ToolCall == nil || *resOverride.ToolCall || resOverride.Reasoning == nil || *resOverride.Reasoning {
		t.Fatalf("expected provider capability flags on m-full: %+v", resOverride)
	}

	// Without explicit user override, valid provider info (64000/4096) wins over snapshot (400000/32768).
	cfgNoOverride := store.Config{Providers: cfg.Providers}
	resProv, err := ClientForModel(context.Background(), cfgNoOverride, "openai/m-full")
	if err != nil {
		t.Fatalf("ClientForModel provider: %v", err)
	}
	if resProv.ContextWindow != 64000 || resProv.MaxOutput != 4096 || resProv.ContextWindowSource != MetadataSourceProvider {
		t.Fatalf("provider info did not win over snapshot: window=%d maxOut=%d source=%q", resProv.ContextWindow, resProv.MaxOutput, resProv.ContextWindowSource)
	}

	// Missing provider info falls back to snapshot.
	resSnap, err := ClientForModel(context.Background(), cfgNoOverride, "openai/m-partial")
	if err != nil {
		t.Fatalf("ClientForModel snapshot: %v", err)
	}
	if resSnap.ContextWindow != 256000 || resSnap.MaxOutput != 0 || resSnap.ContextWindowSource != MetadataSourceSnapshot {
		t.Fatalf("snapshot fallback mismatch: window=%d maxOut=%d source=%q", resSnap.ContextWindow, resSnap.MaxOutput, resSnap.ContextWindowSource)
	}
	if resSnap.Reasoning == nil || !*resSnap.Reasoning || resSnap.ToolCall != nil || resSnap.StructuredOutput != nil {
		t.Fatalf("missing fields should remain unknown: %+v", resSnap)
	}

	// Catalog never blocks a model with tool_call=false or alters protocol/URL/key.
	resNoTools, err := ClientForModel(context.Background(), cfgNoOverride, "openai/m-no-tools")
	if err != nil {
		t.Fatalf("catalog must not block tool_call=false model: %v", err)
	}
	if resNoTools.Protocol != ProtocolOpenAIChat || resNoTools.Provider.BaseURL != server.URL+"/v1" || resNoTools.ContextWindow != 16000 {
		t.Fatalf("catalog altered client settings: %+v", resNoTools)
	}

	// Unknown model keeps old zero/nil defaults.
	resUnk, err := ClientForModel(context.Background(), cfgNoOverride, "openai/m-unknown")
	if err != nil {
		t.Fatalf("ClientForModel unknown: %v", err)
	}
	if resUnk.ContextWindow != 0 || resUnk.MaxOutput != 0 || resUnk.ContextWindowSource != "" || resUnk.Reasoning != nil || resUnk.ToolCall != nil || resUnk.StructuredOutput != nil {
		t.Fatalf("unknown model should keep empty defaults: %+v", resUnk)
	}
}

func TestSnapshotNeverDerivesEffortOrDefaultRequestMaxTokens(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	store.IsolateUserDirsForTest(t)

	var seenBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&seenBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	SetOfficialProviderHostForTest(t, server.URL, "openai")

	// openai/gpt-5.4 in the embedded snapshot has reasoning=true and output=128000.
	cfg := store.Config{
		Model: "openai/gpt-5.4",
		Providers: []store.ProviderConfig{{
			Name:     "openai",
			Protocol: ProtocolOpenAIChat,
			BaseURL:  server.URL + "/v1",
		}},
	}
	runSettings, err := store.ResolveRun(cfg, nil, nil, store.RunFlags{})
	if err != nil {
		t.Fatalf("ResolveRun: %v", err)
	}
	if runSettings.Effort != "" {
		t.Fatalf("reasoning=true in snapshot must not derive default effort, got %q", runSettings.Effort)
	}

	resolved, err := ClientForModel(context.Background(), cfg, cfg.Model)
	if err != nil {
		t.Fatalf("ClientForModel: %v", err)
	}
	if resolved.ContextWindow != 1050000 || resolved.MaxOutput != 128000 || resolved.Reasoning == nil || !*resolved.Reasoning {
		t.Fatalf("expected embedded snapshot metadata for openai/gpt-5.4: %+v", resolved)
	}

	for _, streamErr := range resolved.Client.Stream(context.Background(), Request{
		Model:    resolved.Model,
		System:   "sys",
		Messages: []Message{TextMessage("user", "hi")},
	}) {
		if streamErr != nil {
			t.Fatalf("stream error: %v", streamErr)
		}
	}
	for _, forbidden := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "reasoning_effort"} {
		if _, present := seenBody[forbidden]; present {
			t.Fatalf("snapshot must never inject %s into default request payload: %+v", forbidden, seenBody)
		}
	}
}

func TestLookupRemoteContextWindowSnapshotFallbackPreservesCacheAndCancel(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)

	var failCalls atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()
	SetOfficialProviderHostForTest(t, failSrv.URL, "openai")

	// Official provider returns 503: negative cache avoids repeated fetches,
	// while known model falls back to snapshot and unknown model returns 0.
	p := Provider{Name: "openai", Protocol: ProtocolOpenAIChat, BaseURL: failSrv.URL + "/v1", APIKey: "k"}
	if got := LookupRemoteContextWindow(context.Background(), p, "gpt-4.1"); got != 1047576 {
		t.Fatalf("first fallback lookup = %d, want 1047576", got)
	}
	if got := LookupRemoteContextWindow(context.Background(), p, "gpt-4.1"); got != 1047576 {
		t.Fatalf("second fallback lookup = %d, want 1047576", got)
	}
	if got := LookupRemoteContextWindow(context.Background(), p, "unknown-model"); got != 0 {
		t.Fatalf("unknown model lookup = %d, want 0", got)
	}
	if failCalls.Load() != 1 {
		t.Fatalf("negative cache should prevent repeated fetches, got %d calls", failCalls.Load())
	}

	// Cancelled caller context returns 0 rather than masking cancellation with snapshot.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := LookupRemoteContextWindow(cancelled, p, "gpt-4.1"); got != 0 {
		t.Fatalf("cancelled lookup = %d, want 0", got)
	}

	// Valid provider context window wins over snapshot.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1","context_length":96000},{"id":"gpt-4o"}]}`))
	}))
	defer okSrv.Close()
	SetOfficialProviderHostForTest(t, okSrv.URL, "openai")

	pOK := Provider{Name: "openai", Protocol: ProtocolOpenAIChat, BaseURL: okSrv.URL + "/v1", APIKey: "k"}
	if got := LookupRemoteContextWindow(context.Background(), pOK, "gpt-4.1"); got != 96000 {
		t.Fatalf("provider context_length should beat snapshot: got %d, want 96000", got)
	}
	if got := LookupRemoteContextWindow(context.Background(), pOK, "gpt-4o"); got != 128000 {
		t.Fatalf("omitted provider context should fall back to snapshot: got %d, want 128000", got)
	}
}

func TestMagpieExplicitConfigOverrideWinsWithoutSnapshotCrossTalk(t *testing.T) {
	ResetMagpieCache()
	t.Cleanup(ResetMagpieCache)
	store.IsolateUserDirsForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1","tool_call":true,"context_window":0,"native_endpoints":["/v1/responses"]},{"id":"codex/gpt-6.3-astra","tool_call":true,"context_window":272000,"native_endpoints":["/v1/responses"]}]}`))
	}))
	defer server.Close()

	// Magpie is not an official models.dev provider, so gpt-4.1 with 0 window stays unknown (0).
	cfg := store.Config{
		Providers: []store.ProviderConfig{{Name: "magpie", Protocol: ProtocolOpenAIResponses, BaseURL: server.URL}},
	}
	res, err := ClientForModel(context.Background(), cfg, "magpie/gpt-4.1")
	if err != nil {
		t.Fatalf("ClientForModel magpie/gpt-4.1: %v", err)
	}
	if res.ContextWindow != 0 {
		t.Fatalf("magpie should not cross-match openai snapshot, got context=%d", res.ContextWindow)
	}

	// Explicit user config overrides Magpie's reported context window.
	cfg.Models = map[string]store.ModelSettings{
		"magpie/codex/gpt-6.3-astra": {ContextWindow: 500000, MaxOutput: 16384},
	}
	resOverride, err := ClientForModel(context.Background(), cfg, "magpie/codex/gpt-6.3-astra")
	if err != nil {
		t.Fatalf("ClientForModel magpie override: %v", err)
	}
	if resOverride.ContextWindow != 500000 || resOverride.MaxOutput != 16384 || resOverride.ContextWindowSource != MetadataSourceConfig {
		t.Fatalf("explicit config did not override Magpie: %+v", resOverride)
	}
	if strings.Contains(strings.Join(resOverride.Warnings, ";"), "unknown") {
		t.Fatalf("unexpected warnings: %v", resOverride.Warnings)
	}
}

func TestProviderCatalogToleratesNonStandardFieldsMergesDuplicatesAndPreservesAvailability(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"id":"gpt-4.1"},
			{"id":"gpt-4.1","context_window":64000,"max_output":"unknown","reasoning":{"enabled":true}},
			{"id":"gpt-image-2"},
			{"id":"explicit-no-tools","tool_call":false,"structured_output":{"type":"json_schema"},"limit":"128k"}
		]}`))
	}))
	defer srv.Close()
	SetOfficialProviderHostForTest(t, srv.URL, "openai")

	p := Provider{Name: "openai", Protocol: ProtocolOpenAIChat, BaseURL: srv.URL + "/v1", APIKey: "k"}

	// Cold duplicate lookup must scan past the windowless first entry and keep provider's 64000 over snapshot's 1047576.
	if got := LookupRemoteContextWindow(context.Background(), p, "gpt-4.1"); got != 64000 {
		t.Fatalf("LookupRemoteContextWindow duplicate entry = %d, want 64000", got)
	}

	models, err := ListProviderModels(context.Background(), p, false)
	if err != nil {
		t.Fatalf("ListProviderModels with non-standard optional fields failed: %v", err)
	}
	byID := map[string]ProviderModel{}
	for _, m := range models {
		byID[m.ID] = m
	}

	// Snapshot tool_call=false on gpt-image-2 is preserved as metadata with ToolCallSource=snapshot,
	// so ProviderRejectsTools() stays false and CLI/tray never hide a provider-listed model.
	img, ok := byID["gpt-image-2"]
	if !ok {
		t.Fatalf("gpt-image-2 missing from listed models: %+v", models)
	}
	if img.ToolCall == nil || *img.ToolCall || img.ToolCallSource != MetadataSourceSnapshot {
		t.Fatalf("gpt-image-2 metadata = %+v, want tool_call=false source=snapshot", img)
	}
	if img.ProviderRejectsTools() {
		t.Fatal("snapshot tool_call=false must not make ProviderRejectsTools return true")
	}

	// Explicit provider tool_call=false still rejects tools.
	noTools, ok := byID["explicit-no-tools"]
	if !ok || !noTools.ProviderRejectsTools() {
		t.Fatalf("explicit provider tool_call=false should reject tools: %+v", noTools)
	}
}

func TestClientForModelUsesFinalProtocolCacheAndAliasLimits(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	store.IsolateUserDirsForTest(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("x-api-key") != "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1","context_window":64000,"tool_call":false}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1","context_window":200000,"tool_call":true}]}`))
	}))
	defer srv.Close()
	SetOfficialProviderHostForTest(t, srv.URL, "openai")

	t.Setenv("MARGO_TEST_PROTO_CACHE_KEY", "test-key")
	chatProv := Provider{Name: "openai", Protocol: ProtocolOpenAIChat, BaseURL: srv.URL + "/v1", APIKeyEnv: "MARGO_TEST_PROTO_CACHE_KEY"}
	anthProv := Provider{Name: "openai", Protocol: ProtocolAnthropic, BaseURL: srv.URL + "/v1", APIKeyEnv: "MARGO_TEST_PROTO_CACHE_KEY"}

	if _, err := ListProviderModels(context.Background(), chatProv, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ListProviderModels(context.Background(), anthProv, false); err != nil {
		t.Fatal(err)
	}

	// Per-model protocol override to anthropic must read the anthropic cache (64000, tool_call=false),
	// not the provider default openai-chat cache (200000, tool_call=true).
	cfg := store.Config{
		Providers: []store.ProviderConfig{{
			Name:      "openai",
			Protocol:  ProtocolOpenAIChat,
			BaseURL:   srv.URL + "/v1",
			APIKeyEnv: "MARGO_TEST_PROTO_CACHE_KEY",
		}},
		Models: map[string]store.ModelSettings{
			"openai/gpt-4.1": {Protocol: ProtocolAnthropic},
		},
	}
	res, err := ClientForModel(context.Background(), cfg, "openai/gpt-4.1")
	if err != nil {
		t.Fatalf("ClientForModel protocol override: %v", err)
	}
	if res.Protocol != ProtocolAnthropic || res.ContextWindow != 64000 || res.ToolCall == nil || *res.ToolCall {
		t.Fatalf("expected anthropic cached metadata (64000, tool_call=false), got protocol=%q window=%d tool=%v", res.Protocol, res.ContextWindow, res.ToolCall)
	}

	// Default-provider bare selection ("gpt-4.1") inherits explicit limits from canonical "openai/gpt-4.1".
	cfgAlias := store.Config{
		Providers: cfg.Providers,
		Models: map[string]store.ModelSettings{
			"openai/gpt-4.1": {ContextWindow: 96000, MaxOutput: 4096},
		},
	}
	resBare, err := ClientForModel(context.Background(), cfgAlias, "gpt-4.1")
	if err != nil {
		t.Fatalf("ClientForModel bare alias: %v", err)
	}
	if resBare.ContextWindow != 96000 || resBare.MaxOutput != 4096 || resBare.ContextWindowSource != MetadataSourceConfig {
		t.Fatalf("bare alias did not resolve canonical explicit limits: window=%d maxOut=%d source=%q", resBare.ContextWindow, resBare.MaxOutput, resBare.ContextWindowSource)
	}

	// Qualified entry setting only effort does not shadow bare entry's context_window/max_output.
	cfgSplit := store.Config{
		Providers: cfg.Providers,
		Models: map[string]store.ModelSettings{
			"openai/gpt-4.1": {Effort: "high"},
			"gpt-4.1":        {ContextWindow: 88000, MaxOutput: 2048},
		},
	}
	resSplit, err := ClientForModel(context.Background(), cfgSplit, "openai/gpt-4.1")
	if err != nil {
		t.Fatalf("ClientForModel split limits: %v", err)
	}
	if resSplit.ContextWindow != 88000 || resSplit.MaxOutput != 2048 || resSplit.ContextWindowSource != MetadataSourceConfig {
		t.Fatalf("qualified effort entry shadowed bare limits: window=%d maxOut=%d source=%q", resSplit.ContextWindow, resSplit.MaxOutput, resSplit.ContextWindowSource)
	}
}
