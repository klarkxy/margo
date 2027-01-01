package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func isolateModelsTest(t *testing.T) {
	t.Helper()
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(restoreConfig)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("models --set unexpectedly requested %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "first", BaseURL: server.URL, Protocol: llm.ProtocolOpenAIResponses},
		{Name: "second", BaseURL: server.URL, Protocol: llm.ProtocolOpenAIChat},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = old
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestModelsSetSavesGlobalModel(t *testing.T) {
	isolateModelsTest(t)
	var code int
	out := captureStdout(t, func() {
		code = runModels([]string{"--set", "second/vendor/model-b"})
	})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "second/vendor/model-b" {
		t.Fatalf("model %q", cfg.Model)
	}
	if !strings.Contains(out, "default model saved: second/vendor/model-b") || !strings.Contains(out, "global default") {
		t.Fatalf("output does not say what was saved and where: %q", out)
	}
}

func TestModelsSetRejectsConcurrentConfigEdit(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	original := store.DefaultConfig()
	original.Providers = []store.ProviderConfig{{Name: "first", BaseURL: "https://api.example.com/v1"}}
	if err := store.SaveConfig(original); err != nil {
		t.Fatal(err)
	}
	loaded, revision, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	edit := original
	edit.Repos = append(edit.Repos, store.RepoConfig{Name: "other/repo"})
	if err := store.SaveConfig(edit); err != nil {
		t.Fatal(err)
	}
	if err := saveModelSelection(loaded, revision, modelTarget{kind: targetGlobal, index: -1, label: "global default"}, "model-b", "", "", nil, nil); !errors.Is(err, store.ErrConfigConflict) {
		t.Fatalf("saveModelSelection err = %v, want ErrConfigConflict", err)
	}
	cfg, err := store.LoadConfig()
	if err != nil || cfg.Model != "" || len(cfg.Repos) != 1 || cfg.Repos[0].Name != "other/repo" {
		t.Fatalf("config after stale selection: %#v, %v", cfg, err)
	}
}

func TestModelsSetRejectsUnknownProviderOrEmptyModel(t *testing.T) {
	isolateModelsTest(t)
	for _, selection := range []string{"missing/model", "second/", ""} {
		if code := runModels([]string{"--set", selection}); code != 2 {
			t.Fatalf("--set %q exit %d, want 2", selection, code)
		}
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "" {
		t.Fatalf("invalid selection was saved: %q", cfg.Model)
	}
}

func TestListToolModelsQualifiesNamespacedIDs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request path %q", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"vendor/model","tool_call":true},{"id":"simple","tool_call":true}]}`)
	}))
	defer server.Close()
	for _, tc := range []struct {
		provider, selection string
	}{
		{provider: "gateway", selection: "gateway/vendor/model"},
		{selection: "//vendor/model"},
	} {
		cfg := store.Config{Providers: []store.ProviderConfig{{Name: tc.provider, BaseURL: server.URL}}}
		models, err := listToolModelsFiltered(context.Background(), cfg, "", "")
		if err != nil || len(models) != 2 || models[0].ID != "simple" || models[1].ID != tc.selection {
			t.Fatalf("listToolModels with provider %q = %#v, %v", tc.provider, models, err)
		}
		provider, modelID, err := llm.ResolveModel(models[1].ID, []llm.Provider{{Name: tc.provider}})
		if err != nil || provider.Name != tc.provider || modelID != "vendor/model" {
			t.Fatalf("resolving listed selection %q: %q, %q, %v", models[1].ID, provider.Name, modelID, err)
		}
	}
}

func TestModelsSetRepoByNameCreatesAndReusesEntry(t *testing.T) {
	isolateModelsTest(t)
	if code := runModels([]string{"--set", "model-a", "--repo", "Owner/Repo"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if code := runModels([]string{"--set", "model-b", "--repo", "owner/repo"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 {
		t.Fatalf("repos %#v", cfg.Repos)
	}
	entry := cfg.Repos[0]
	if entry.Name != "Owner/Repo" || entry.Model != "model-b" {
		t.Fatalf("repo entry %#v", entry)
	}
}

func TestModelsSetRepoByPathCreatesEntryFromRemote(t *testing.T) {
	isolateModelsTest(t)
	repoDir := initRepoWithRemote(t, "https://github.com/Owner/Repo.git")
	var code int
	out := captureStdout(t, func() {
		code = runModels([]string{"--set", "model-a", "--repo", repoDir})
	})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 {
		t.Fatalf("repos %#v", cfg.Repos)
	}
	entry := cfg.Repos[0]
	if entry.Name != "Owner/Repo" || entry.Model != "model-a" {
		t.Fatalf("repo entry %#v", entry)
	}
	if !strings.Contains(out, "model saved: model-a") || !strings.Contains(out, "repo Owner/Repo") {
		t.Fatalf("output does not say what was saved and where: %q", out)
	}
}

func TestModelsModelFlagUpdatesConcreteSettingsWithoutChangingDefault(t *testing.T) {
	isolateModelsTest(t)
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Model = "@daily"
	cfg.Pools = map[string]store.PoolConfig{
		"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"second/vendor/model-b"}},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	var code int
	out := captureStdout(t, func() {
		code = runModels([]string{"--model", "second/vendor/model-b", "--max-concurrency", "20", "--effort", "high", "--protocol", "anthropic"})
	})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, "model settings saved: second/vendor/model-b") {
		t.Fatalf("unexpected output: %q", out)
	}
	loaded, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Model != "@daily" {
		t.Fatalf("global default model was overwritten: %q", loaded.Model)
	}
	ms := loaded.Models["second/vendor/model-b"]
	if ms.MaxConcurrency != 20 || ms.Effort != "high" || ms.Protocol != store.ProtocolAnthropic {
		t.Fatalf("saved model settings = %+v", ms)
	}

	// Clearing all per-model fields deletes the empty map cleanly without touching @daily.
	if code := runModels([]string{"--model", "second/vendor/model-b", "--max-concurrency", "0", "--effort", "default", "--protocol", "auto"}); code != 0 {
		t.Fatalf("clear exit %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Model != "@daily" || len(loaded.Models) != 0 {
		t.Fatalf("after clear: model=%q models=%+v", loaded.Model, loaded.Models)
	}

	// Mixed-case protocol/effort normalize to lowercase on save.
	if code := runModels([]string{"--model", "second/vendor/model-b", "--protocol", "Anthropic", "--effort", "High"}); code != 0 {
		t.Fatalf("mixed-case exit %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if ms := loaded.Models["second/vendor/model-b"]; ms.Protocol != store.ProtocolAnthropic || ms.Effort != "high" {
		t.Fatalf("mixed-case not normalized: %+v", ms)
	}
	if code := runModels([]string{"--model", "second/vendor/model-b", "--protocol", "auto", "--effort", "default"}); code != 0 {
		t.Fatalf("reset exit %d", code)
	}

	// Updating max-concurrency preserves existing bare Protocol/Effort keys for LookupModelSettings.
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Model = "m1"
	cfg.Models = map[string]store.ModelSettings{
		"m1": {Protocol: store.ProtocolAnthropic, Effort: "medium"},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if code := runModels([]string{"--model", "first/m1", "--max-concurrency", "16"}); code != 0 {
		t.Fatalf("bare-preservation exit %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Models["first/m1"] != (store.ModelSettings{MaxConcurrency: 16}) {
		t.Fatalf("persisted qualified override = %+v, want only MaxConcurrency=16", loaded.Models["first/m1"])
	}
	if ms := store.ResolveModelSettings(loaded, "first/m1"); ms.Protocol != store.ProtocolAnthropic || ms.Effort != "medium" || ms.MaxConcurrency != 16 {
		t.Fatalf("ResolveModelSettings after qualified update = %+v, models=%+v", ms, loaded.Models)
	}
	if got := store.ModelConcurrency(loaded, "first/m1"); got != 16 {
		t.Fatalf("ModelConcurrency = %d, want 16", got)
	}
	if loaded.Models["m1"] != cfg.Models["m1"] || store.ModelConcurrency(loaded, "second/m1") != 0 {
		t.Fatalf("qualified update changed shared settings: %+v", loaded.Models)
	}
	_, stderr := captureOutput(t, func() {
		code = runModels([]string{"--model", "first/m1", "--max-concurrency=0"})
	})
	loaded, err = store.LoadConfig()
	if code != 0 || stderr != "" || err != nil || loaded.Models["m1"] != cfg.Models["m1"] || store.ModelConcurrency(loaded, "first/m1") != 0 {
		t.Fatalf("clear without inherited limit: exit %d, stderr %q, models %+v, err %v", code, stderr, loaded.Models, err)
	}
	if _, ok := loaded.Models["first/m1"]; ok {
		t.Fatalf("cleared qualified override still persisted: %+v", loaded.Models)
	}

	// Migrating //vendor/x to vendor/x would also limit second/vendor/x.
	cfg.Models = map[string]store.ModelSettings{
		"//vendor/x": {Protocol: store.ProtocolAnthropic},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if code := runModels([]string{"--model", "//vendor/x", "--max-concurrency", "12"}); code != 0 {
		t.Fatalf("double-slash exit %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if ms, key := store.LookupModelSettings(loaded.Models, "//vendor/x", "vendor/x"); key != "//vendor/x" || ms.Protocol != store.ProtocolAnthropic {
		t.Fatalf("LookupModelSettings after // update = (%+v, %q), models=%+v", ms, key, loaded.Models)
	}
	if got := store.ModelConcurrency(loaded, store.CanonicalModelEndpoint(loaded, "//vendor/x")); got != 12 {
		t.Fatalf("ModelConcurrency(canon) = %d, want 12", got)
	}
	if got := store.ModelConcurrency(loaded, "second/vendor/x"); got != 0 {
		t.Fatalf("unrelated provider inherited %d", got)
	}
	// With only one provider, preserve the legacy bare-key migration.
	cfg.Providers = cfg.Providers[:1]
	limit := 12
	applyConcreteModelSettings(&cfg, "//vendor/x", "", nil, &limit, nil)
	if ms, key := store.LookupModelSettings(cfg.Models, "//vendor/x", "vendor/x"); key != "vendor/x" || ms.Protocol != store.ProtocolAnthropic || ms.MaxConcurrency != 12 {
		t.Fatalf("single-provider migration = (%+v, %q)", ms, key)
	}

	// Validation errors return exit code 2 without modifying config.
	for _, args := range [][]string{
		{"--model", "@daily", "--max-concurrency", "20"},
		{"--model", "second/vendor/model-b"},
		{"--model", "second/vendor/model-b", "--set", "second/vendor/model-b", "--max-concurrency", "20"},
		{"--model", "second/vendor/model-b", "--repo", "owner/repo", "--max-concurrency", "20"},
		{"--model", "second/vendor/model-b", "--effort", "bogus"},
		{"--model", "second/vendor/model-b", "--protocol", "bogus"},
	} {
		if code := runModels(args); code != 2 {
			t.Fatalf("args %v exit %d, want 2", args, code)
		}
	}
}

func TestModelsClearConcurrencyKeepsSharedLimit(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	for _, tc := range []struct {
		flag, model, shared string
		override            int
	}{
		{"--model", "first/m", "m", 2},
		{"--set", "first/m", "m", 0},
		{"--model", "m", "first/m", 2},
		{"--model", "//vendor/m", "vendor/m", 2},
	} {
		t.Run(tc.flag+" "+tc.model, func(t *testing.T) {
			isolateModelsTest(t)
			cfg, err := store.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			shared := store.ModelSettings{MaxConcurrency: 5, Effort: "medium"}
			cfg.Models = map[string]store.ModelSettings{tc.shared: shared}
			if tc.override != 0 {
				cfg.Models[tc.model] = store.ModelSettings{MaxConcurrency: tc.override}
			}
			if err := store.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			var code int
			out, stderr := captureOutput(t, func() {
				code = runModels([]string{tc.flag, tc.model, "--max-concurrency", "0"})
			})
			if code != 0 || !strings.Contains(out, "saved:") || !strings.Contains(stderr, tc.model) ||
				!strings.Contains(stderr, "inherited") || !strings.Contains(stderr, `5 from models["`+tc.shared+`"]`) {
				t.Errorf("exit %d, stdout %q, stderr %q", code, out, stderr)
			}
			got, err := store.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Models) != 1 || got.Models[tc.shared] != shared ||
				store.ModelConcurrency(got, store.CanonicalModelEndpoint(got, tc.model)) != 5 {
				t.Errorf("clearing %q changed shared settings: %+v", tc.model, got.Models)
			}
		})
	}
}

func TestClearConcurrencyDoesNotClaimAnotherProvidersLimit(t *testing.T) {
	isolateModelsTest(t)
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Models = map[string]store.ModelSettings{"m": {MaxConcurrency: 5}, "second/m": {MaxConcurrency: 2}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	var code int
	_, stderr := captureOutput(t, func() { code = runModels([]string{"--set", "second/m", "--max-concurrency", "0"}) })
	got, err := store.LoadConfig()
	if err != nil || code != 0 || stderr != "" || store.ModelConcurrency(got, "second/m") != 0 || store.ModelConcurrency(got, "first/m") != 5 {
		t.Fatalf("cross-provider limit on clear: exit=%d err=%v message=%q", code, err, stderr)
	}
}

func TestModelsEscapedConcurrencyStaysWithFirstProvider(t *testing.T) {
	for _, inherited := range []int{0, 5} {
		cfg := store.Config{Providers: []store.ProviderConfig{{Name: "first"}, {Name: "second"}}}
		if inherited > 0 {
			cfg.Models = map[string]store.ModelSettings{"vendor/m": {MaxConcurrency: inherited}}
		}
		for _, limit := range []int{2, 0} {
			applyConcreteModelSettings(&cfg, "//vendor/m", "auto", nil, &limit, nil)
			want := limit
			if limit == 0 {
				want = inherited
			}
			if store.ModelConcurrency(cfg, "first/vendor/m") != want || store.ModelConcurrency(cfg, "second/vendor/m") != inherited {
				t.Fatalf("setting %d with fallback %d: %+v", limit, inherited, cfg.Models)
			}
		}
	}
}

func TestModelsHelpDescribesConcurrencyInheritance(t *testing.T) {
	for lang, want := range map[string]string{"en": "inherited", "zh": "继承", "ja": "継承"} {
		t.Setenv("MARGO_UI_LANG", lang)
		if got := captureCLIHelp(t, "models", "--help"); !strings.Contains(strings.ToLower(got), want) {
			t.Errorf("%s help does not explain inherited limits: %s", lang, got)
		}
	}
}

func TestDoubleSlashSettingsDoNotCollideWithConfiguredProvider(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	cfg := store.Config{
		Providers: []store.ProviderConfig{
			{Name: "gateway", BaseURL: "https://gateway.example.com/v1"},
			{Name: "vendor", BaseURL: "https://vendor.example.com/v1"},
		},
		Models: map[string]store.ModelSettings{
			"//vendor/x": {ContextWindow: 64000, MaxOutput: 4096},
			"vendor/x":   {Effort: "high", MaxConcurrency: 5},
		},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if code := runModels([]string{"--model", "//vendor/x", "--max-concurrency", "2"}); code != 0 {
		t.Fatalf("update //vendor/x exit %d", code)
	}
	loaded, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Models["//vendor/x"]; got.ContextWindow != 64000 || got.MaxOutput != 4096 || got.MaxConcurrency != 2 {
		t.Fatalf("//vendor/x settings lost or moved: %+v", loaded.Models)
	}
	if got := loaded.Models["vendor/x"]; got.Effort != "high" || got.MaxConcurrency != 5 || got.ContextWindow != 0 || got.MaxOutput != 0 {
		t.Fatalf("vendor/x polluted by //vendor/x edit: %+v", loaded.Models)
	}
	// Clearing //vendor/x max-concurrency must not clear vendor/x max-concurrency.
	if code := runModels([]string{"--model", "//vendor/x", "--max-concurrency", "0"}); code != 0 {
		t.Fatalf("clear //vendor/x max-concurrency exit %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Models["vendor/x"]; got.MaxConcurrency != 5 {
		t.Fatalf("vendor/x max_concurrency cleared unexpectedly: %+v", loaded.Models)
	}
}

func TestListToolModelsDoesNotHideSnapshotOnlyToolCallFalse(t *testing.T) {
	llm.ResetRemoteModelsCacheForTest()
	t.Cleanup(llm.ResetRemoteModelsCacheForTest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"qwen-long"},{"id":"explicit-disabled","tool_call":false}]}`)
	}))
	defer srv.Close()
	llm.SetOfficialProviderHostForTest(t, srv.URL, "alibaba-cn")

	cfg := store.Config{
		Providers: []store.ProviderConfig{{
			Name:     "alibaba-cn",
			Protocol: store.ProtocolOpenAIChat,
			BaseURL:  srv.URL + "/v1",
		}},
	}
	models, err := listToolModelsFiltered(context.Background(), cfg, "", "")
	if err != nil {
		t.Fatalf("listToolModelsFiltered: %v", err)
	}
	if len(models) != 1 || models[0].ID != "qwen-long" {
		t.Fatalf("snapshot tool_call=false must not hide provider-listed model; got %+v", models)
	}
	if models[0].ToolCall == nil || *models[0].ToolCall || models[0].ToolCallSource != llm.MetadataSourceSnapshot {
		t.Fatalf("expected snapshot metadata preserved on qwen-long: %+v", models[0])
	}
}

func TestModelsConcurrencyDoesNotFreezeInheritedAliases(t *testing.T) {
	isolateModelsTest(t)
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Models = map[string]store.ModelSettings{
		"vendor/m":   {Effort: "low"},
		"//vendor/m": {Effort: "high"},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if code := runModels([]string{"--model", "first/vendor/m", "--max-concurrency", "2"}); code != 0 {
		t.Fatalf("set concurrency exit %d", code)
	}
	loaded, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Models["first/vendor/m"]; got != (store.ModelSettings{MaxConcurrency: 2}) {
		t.Fatalf("persisted first/vendor/m = %+v, want only MaxConcurrency=2", got)
	}
	if ms := store.ResolveModelSettings(loaded, "first/vendor/m"); ms.Effort != "high" || ms.MaxConcurrency != 2 {
		t.Fatalf("resolved = %+v, want Effort=high MaxConcurrency=2", ms)
	}
	if code := runModels([]string{"--model", "first/vendor/m", "--max-concurrency", "0"}); code != 0 {
		t.Fatalf("clear concurrency exit %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Models["first/vendor/m"]; ok {
		t.Fatalf("cleared entry lingered: %+v", loaded.Models)
	}
	if ms := store.ResolveModelSettings(loaded, "first/vendor/m"); ms.Effort != "high" || ms.MaxConcurrency != 0 {
		t.Fatalf("resolved after clear = %+v, want Effort=high MaxConcurrency=0", ms)
	}
}

func TestModelsSingleProviderDoubleSlashRepeatedConcurrency(t *testing.T) {
	isolateModelsTest(t)
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Providers = cfg.Providers[:1]
	cfg.Models = nil
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if code := runModels([]string{"--model", "//vendor/m", "--protocol", store.ProtocolAnthropic, "--max-concurrency", "5"}); code != 0 {
		t.Fatalf("initial set exit %d", code)
	}
	if code := runModels([]string{"--model", "//vendor/m", "--max-concurrency", "2"}); code != 0 {
		t.Fatalf("update concurrency exit %d", code)
	}
	loaded, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := store.ModelConcurrency(loaded, "first/vendor/m"); got != 2 {
		t.Fatalf("ModelConcurrency after update = %d, want 2 (models=%+v)", got, loaded.Models)
	}
	if code := runModels([]string{"--model", "//vendor/m", "--max-concurrency", "0"}); code != 0 {
		t.Fatalf("clear concurrency exit %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := store.ModelConcurrency(loaded, "first/vendor/m"); got != 0 {
		t.Fatalf("ModelConcurrency after clear = %d, want 0 (models=%+v)", got, loaded.Models)
	}
	if ms := store.ResolveModelSettings(loaded, "first/vendor/m"); ms.Protocol != store.ProtocolAnthropic {
		t.Fatalf("Protocol lost after clear: %+v (models=%+v)", ms, loaded.Models)
	}
}

func TestModelsMaxPRConcurrencyCLI(t *testing.T) {
	isolateModelsTest(t)
	// Reject negative value.
	if code := runModels([]string{"--model", "first/m1", "--max-pr-concurrency", "-1"}); code != 2 {
		t.Fatalf("negative --max-pr-concurrency exit = %d, want 2", code)
	}
	// Set max_pr_concurrency alongside max_concurrency without clobbering other fields.
	if code := runModels([]string{"--model", "first/m1", "--max-pr-concurrency", "8", "--max-concurrency", "32", "--effort", "high"}); code != 0 {
		t.Fatalf("set max-pr-concurrency exit = %d", code)
	}
	loaded, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if ms := loaded.Models["first/m1"]; ms.MaxPRConcurrency != 8 || ms.MaxConcurrency != 32 || ms.Effort != "high" {
		t.Fatalf("saved model settings = %+v, want PR=8 worker=32 effort=high", ms)
	}
	// Clear max_pr_concurrency with 0 preserves max_concurrency and effort.
	if code := runModels([]string{"--model", "first/m1", "--max-pr-concurrency", "0"}); code != 0 {
		t.Fatalf("clear max-pr-concurrency exit = %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if ms := loaded.Models["first/m1"]; ms.MaxPRConcurrency != 0 || ms.MaxConcurrency != 32 || ms.Effort != "high" {
		t.Fatalf("after clear model settings = %+v, want PR=0 worker=32 effort=high", ms)
	}
	// Regression: clearing explicit //ID max_concurrency must work even when canon holds max_pr_concurrency.
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Models = map[string]store.ModelSettings{
		"first/vendor/m": {MaxPRConcurrency: 6},
		"//vendor/m":     {MaxConcurrency: 10},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if code := runModels([]string{"--model", "//vendor/m", "--max-concurrency", "0"}); code != 0 {
		t.Fatalf("clear //vendor/m max-concurrency exit = %d", code)
	}
	loaded, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := store.ModelConcurrency(loaded, "first/vendor/m"); got != 0 {
		t.Fatalf("ModelConcurrency(first/vendor/m) after clearing //vendor/m = %d, want 0 (models=%+v)", got, loaded.Models)
	}
	if got := store.ModelPRConcurrency(loaded, "first/vendor/m"); got != 6 {
		t.Fatalf("ModelPRConcurrency(first/vendor/m) lost after clearing //vendor/m: got %d, want 6", got)
	}
}

func TestMixedEscapedModelLimits(t *testing.T) {
	for _, tc := range []struct{ worker, pr int }{{0, 8}, {32, 0}} {
		cfg := store.Config{Providers: []store.ProviderConfig{{Name: "first"}}}
		canonical, escaped := store.ModelSettings{MaxPRConcurrency: 6}, store.ModelSettings{MaxConcurrency: 10}
		if tc.pr == 0 {
			canonical, escaped = escaped, canonical
		}
		cfg.Models = map[string]store.ModelSettings{"first/vendor/m": canonical, "//vendor/m": escaped}
		applyConcreteModelSettings(&cfg, "//vendor/m", "", nil, &tc.worker, &tc.pr)
		if store.ModelConcurrency(cfg, "first/vendor/m") != tc.worker || store.ModelPRConcurrency(cfg, "first/vendor/m") != tc.pr || len(cfg.Models) != 1 {
			t.Fatalf("want worker=%d pr=%d, got %+v", tc.worker, tc.pr, cfg.Models)
		}
	}
}

func initRepoWithRemote(t *testing.T, remote string) string {
	t.Helper()
	dir := t.TempDir()
	runGitCommand(t, dir, "init")
	if remote != "" {
		runGitCommand(t, dir, "remote", "add", "origin", remote)
	}
	return dir
}
