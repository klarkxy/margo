package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	original := store.DefaultConfig()
	original.AllowLocalMagpie = true
	if err := store.SaveConfig(original); err != nil {
		t.Fatal(err)
	}
	edit := original
	edit.Repos = append(edit.Repos, store.RepoConfig{Name: "other/repo"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hello" {
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if err := store.SaveConfig(edit); err != nil {
			t.Errorf("concurrent config edit: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"name":"magpie","instance_id":"test-gateway"}`)
	}))
	defer server.Close()
	dir := filepath.Join(xdg, "magpie")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"port":%d,"instance_id":"test-gateway"}`, server.Listener.Addr().(*net.TCPAddr).Port)
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runModels([]string{"--set", "model-b"}); code != 1 {
		t.Fatalf("exit %d, want 1 for a stale revision", code)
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
	if ms, key := store.LookupModelSettings(loaded.Models, "first/m1", "m1"); key == "" || ms.Protocol != store.ProtocolAnthropic || ms.Effort != "medium" || ms.MaxConcurrency != 16 {
		t.Fatalf("LookupModelSettings after qualified update = (%+v, %q), models=%+v", ms, key, loaded.Models)
	}
	if got := store.ModelConcurrency(loaded, "first/m1"); got != 16 {
		t.Fatalf("ModelConcurrency = %d, want 16", got)
	}

	// Double-slash selection migrates to bare key so both LookupModelSettings and ModelConcurrency hit it.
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
	if ms, key := store.LookupModelSettings(loaded.Models, "//vendor/x", "vendor/x"); key != "vendor/x" || ms.Protocol != store.ProtocolAnthropic || ms.MaxConcurrency != 12 {
		t.Fatalf("LookupModelSettings after // update = (%+v, %q), models=%+v", ms, key, loaded.Models)
	}
	if got := store.ModelConcurrency(loaded, store.CanonicalModelEndpoint(loaded, "//vendor/x")); got != 12 {
		t.Fatalf("ModelConcurrency(canon) = %d, want 12", got)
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

func initRepoWithRemote(t *testing.T, remote string) string {
	t.Helper()
	dir := t.TempDir()
	runGitCommand(t, dir, "init")
	if remote != "" {
		runGitCommand(t, dir, "remote", "add", "origin", remote)
	}
	return dir
}
