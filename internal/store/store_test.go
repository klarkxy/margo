package store

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestLoadConfigIgnoresLegacyPTCField(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	path, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"model":"model","ptc":true}` + "\n",
		`{"model":"model","ptc":false}` + "\n",
	} {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		unknown, err := UnknownConfigKeys([]byte(raw))
		if err != nil {
			t.Fatalf("UnknownConfigKeys(%s): %v", strings.TrimSpace(raw), err)
		}
		if len(unknown) != 0 {
			t.Fatalf("UnknownConfigKeys(%s): unexpected unknown keys %+v", strings.TrimSpace(raw), unknown)
		}
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", strings.TrimSpace(raw), err)
		}
		if cfg.Model != "model" {
			t.Fatalf("LoadConfig(%s): got model=%q, want model", strings.TrimSpace(raw), cfg.Model)
		}
		if issues := ValidateConfigDraft(cfg); len(issues) != 0 {
			t.Fatalf("ValidateConfigDraft(%s): unexpected issues %+v", strings.TrimSpace(raw), issues)
		}
		if _, err := ResolveRun(cfg, nil, nil, RunFlags{}); err != nil {
			t.Fatalf("ResolveRun(%s): %v", strings.TrimSpace(raw), err)
		}
		if err := SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig(%s): %v", strings.TrimSpace(raw), err)
		}
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(saved), `"ptc"`) {
			t.Fatalf("SaveConfig(%s) kept legacy ptc key: %s", strings.TrimSpace(raw), saved)
		}
	}
	// Non-legacy nested or similarly named keys must still be flagged.
	if unknown, err := UnknownConfigKeys([]byte(`{"watch":{"ptc":true}}`)); err != nil || len(unknown) != 1 || unknown[0].Path != "watch.ptc" {
		t.Fatalf("expected nested watch.ptc to remain unknown, got unknown=%+v err=%v", unknown, err)
	}
}

func TestLoadConfigIgnoresLegacyVerifyField(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	configDir := filepath.Join(dir, "margo")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"model":"model","language":"en","verify":"independent","plan":"groups"}` + "\n")
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "model" || cfg.Language != "en" || cfg.Plan != "groups" || cfg.Concurrency != 2 {
		t.Fatalf("bad config: %#v", cfg)
	}
}

func TestConfigAcceptsWatchedRepoWithoutOwner(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	data := []byte(`{"watch":{"owners":[" AcMe "]},"repos":[{"name":"acme/widget","watch":true}]}`)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("saving discovered repo without path: %v", err)
	}
	cfg.Watch.Owners = []string{"other"}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("saving watched repo without a configured owner: %v", err)
	}
}

func TestLoadConfigIgnoresLegacyRepoPathAndDropsBlankNames(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	data := []byte(`{"repos":[{"name":"acme/r","path":"D:/x","watch_mode":"include"},{"path":"only-path"}]}`)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Name != "acme/r" || cfg.Repos[0].EffectiveWatchMode() != RepoWatchInclude {
		t.Fatalf("legacy repos normalized incorrectly: %#v", cfg.Repos)
	}
	if issues := ValidateConfigDraft(cfg); len(issues) != 0 {
		t.Fatalf("legacy config does not validate: %#v", issues)
	}
	keys, err := UnknownConfigKeys(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("legacy path keys reported unknown: %#v", keys)
	}
}

func TestConfigRejectsProviderWithoutURL(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	data := []byte(`{"providers":[{"name":"broken"}]}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), `provider "broken": base_url is required`) {
		t.Fatalf("loading provider without URL: %v", err)
	}

	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{Name: "working", BaseURL: "http://localhost:1234/v1"}}
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Providers = append(cfg.Providers, ProviderConfig{Name: "broken"})
	if err := SaveConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("saving provider without URL: %v", err)
	}
	if got, err := LoadConfig(); err != nil || len(got.Providers) != 1 || got.Providers[0].Name != "working" {
		t.Fatalf("loading config after rejected save: %#v, %v", got, err)
	}
}

func TestConfigRejectsInvalidModelIdleTimeout(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"models":{"m":{"idle_timeout":"bad"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, revision, err := LoadConfigRevision()
	if !errors.Is(err, ErrInvalidConfig) || revision != "" {
		t.Fatalf("loading invalid model idle timeout: revision %q, %v", revision, err)
	}
	cfg := DefaultConfig()
	cfg.Models = map[string]ModelSettings{"m": {IdleTimeout: "bad"}}
	if err := SaveConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("saving invalid model idle timeout: %v", err)
	}
}

func TestConfigValidatesProviderNames(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{names: []string{"corp/gateway"}, want: "invalid provider name"},
		{names: []string{"gateway "}, want: "invalid provider name"},
		{names: []string{"gateway", "gateway"}, want: "duplicate provider name"},
		{names: []string{"", "gateway"}},
		{names: []string{"gateway", ""}, want: "name is required"},
		{names: []string{""}},
	} {
		cfg := DefaultConfig()
		for _, name := range tc.names {
			cfg.Providers = append(cfg.Providers, ProviderConfig{Name: name, BaseURL: "https://gateway.example/v1"})
		}
		err := SaveConfig(cfg)
		if tc.want == "" && err != nil || tc.want != "" && (!errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("saving providers %q: got %v, want %q", tc.names, err, tc.want)
		}
	}
}

func TestConfigRejectsUnsupportedProviderProtocol(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{Name: "deepseek", Protocol: "openai-completions", BaseURL: "https://api.deepseek.com:8443/v1"}}
	if err := SaveConfig(cfg); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), `provider "deepseek": unsupported protocol "openai-completions"`) {
		t.Fatalf("saving unsupported protocol: %v", err)
	}
	cfg.Providers[0].Protocol = ProtocolOpenAIChat
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("saving supported chat protocol: %v", err)
	}
}

func TestLoadConfigMigratesLegacyDeepSeekTemplate(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	data := []byte(`{"providers":[{"name":"DeepSeek-custom","protocol":"openai-completions","base_url":"https://api.deepseek.com:443/v1/","api_key_env":"DEEPSEEK_API_KEY"}]}`)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, revision, err := LoadConfigRevision()
	if err != nil || len(cfg.Providers) != 1 || cfg.Providers[0].Protocol != ProtocolOpenAIChat {
		t.Fatalf("loading legacy DeepSeek template: %#v, %v", cfg.Providers, err)
	}
	cfg.Providers[0].Protocol = "openai-completions"
	if _, err := SaveConfigAtRevision(cfg, revision); err != nil {
		t.Fatalf("saving migrated config: %v", err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil || !strings.Contains(string(saved), `"protocol": "openai-chat"`) {
		t.Fatalf("migrated protocol not persisted; read error: %v", err)
	}
}

func TestLoadConfigMigratesLegacyGrokSelectionUnlessAutoProviderExists(t *testing.T) {
	for _, tc := range []struct {
		provider, want string
	}{
		{provider: "gateway", want: "//auto/grok-4.7"},
		{provider: "auto", want: "auto/grok-4.7"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			dir := t.TempDir()
			t.Cleanup(SetConfigDirForTest(dir))
			cfg := DefaultConfig()
			cfg.Model = "auto/grok-4.7"
			cfg.Providers = []ProviderConfig{{Name: tc.provider, BaseURL: "https://gateway.example/v1"}}
			cfg.Repos = []RepoConfig{{Name: "org/repo", Model: cfg.Model}, {Name: "org/another", Model: "other/model"}}
			cfg.People = []PersonConfig{{Login: "alice", Model: cfg.Model}}
			cfg.Models = map[string]ModelSettings{cfg.Model: {Effort: "high"}}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "config.json")
			data = append([]byte(`{"future_setting":12345678901234567890,`), data[1:]...)
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			got, revision, err := LoadConfigRevision()
			if err != nil {
				t.Fatal(err)
			}
			if got.Model != tc.want || got.Repos[0].Model != tc.want || got.Repos[1].Model != "//other/model" || got.People[0].Model != tc.want {
				t.Fatalf("models after loading: %q, %q, %q, %q", got.Model, got.Repos[0].Model, got.Repos[1].Model, got.People[0].Model)
			}
			if len(got.Models) != 1 || got.Models[tc.want].Effort != "high" {
				t.Fatalf("model overrides after loading: %#v", got.Models)
			}
			saved, err := os.ReadFile(path)
			if err != nil || revision != configRevision(data) || string(saved) != string(data) {
				t.Fatalf("read changed the file or its revision: %v", err)
			}
			// Exercise the actual transformed bytes when simulating an
			// external edit to a previously migrated provider list.
			saved, err = migrateLegacyModelSelections(data, cfg.Providers)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(saved), `"future_setting": 12345678901234567890`) {
				t.Fatal("migration lost or modified an unrelated config field")
			}
			otherProvider := "auto"
			if tc.provider == "auto" {
				otherProvider = "gateway"
			}
			edited := strings.Replace(string(saved), `"name": "`+tc.provider+`"`, `"name": "`+otherProvider+`"`, 1)
			if edited == string(saved) {
				t.Fatal("provider edit did not apply")
			}
			if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
				t.Fatal(err)
			}
			got, revision, err = LoadConfigRevision()
			if err != nil || got.Model != tc.want || revision != configRevision([]byte(edited)) {
				t.Fatalf("model after provider edit = %q, err %v; want unchanged %q", got.Model, err, tc.want)
			}
		})
	}
}

func TestReloadRejectsProviderChangeReinterpretingLegacyModelReferences(t *testing.T) {
	type slotCase struct {
		name         string
		initial      string
		updated      string
		wantSlot     string
		wantFallback func(Config) string
		wantVal      string
	}
	const (
		relayOnly     = `[{"name":"relay","base_url":"https://relay.example/v1"}]`
		relayAndVend  = `[{"name":"relay","base_url":"https://relay.example/v1"},{"name":"vendor","base_url":"https://vendor.example/v1"}]`
		vendorAndRel  = `[{"name":"vendor","base_url":"https://vendor.example/v1"},{"name":"relay","base_url":"https://relay.example/v1"}]`
		relayAndOther = `[{"name":"relay","base_url":"https://relay.example/v1"},{"name":"other","base_url":"https://other.example/v1"}]`
	)
	cases := []slotCase{
		{
			name:         "add matching provider for top-level model",
			initial:      `{"model":"vendor/model","providers":` + relayOnly + `}`,
			updated:      `{"model":"vendor/model","providers":` + relayAndVend + `}`,
			wantSlot:     "model",
			wantFallback: func(c Config) string { return c.Model },
			wantVal:      "//vendor/model",
		},
		{
			name:         "remove matching provider for top-level model",
			initial:      `{"model":"vendor/model","providers":` + vendorAndRel + `}`,
			updated:      `{"model":"vendor/model","providers":` + relayOnly + `}`,
			wantSlot:     "model",
			wantFallback: func(c Config) string { return c.Model },
			wantVal:      "vendor/model",
		},
		{
			name:         "add matching provider for repo model",
			initial:      `{"model":"gpt-5","providers":` + relayOnly + `,"repos":[{"name":"acme/app","model":"vendor/model"}]}`,
			updated:      `{"model":"gpt-5","providers":` + relayAndVend + `,"repos":[{"name":"acme/app","model":"vendor/model"}]}`,
			wantSlot:     "repos[0].model",
			wantFallback: func(c Config) string { return c.Repos[0].Model },
			wantVal:      "//vendor/model",
		},
		{
			name:         "add matching provider for person model",
			initial:      `{"model":"gpt-5","providers":` + relayOnly + `,"people":[{"login":"alice","model":"vendor/model"}]}`,
			updated:      `{"model":"gpt-5","providers":` + relayAndVend + `,"people":[{"login":"alice","model":"vendor/model"}]}`,
			wantSlot:     "people[0].model",
			wantFallback: func(c Config) string { return c.People[0].Model },
			wantVal:      "//vendor/model",
		},
		{
			name:         "add matching provider for route model",
			initial:      `{"model":"gpt-5","providers":` + relayOnly + `,"routes":[{"name":"r1","repos":["acme/*"],"action":"review","model":"vendor/model"}]}`,
			updated:      `{"model":"gpt-5","providers":` + relayAndVend + `,"routes":[{"name":"r1","repos":["acme/*"],"action":"review","model":"vendor/model"}]}`,
			wantSlot:     "routes[0].model",
			wantFallback: func(c Config) string { return c.Routes[0].Model },
			wantVal:      "//vendor/model",
		},
		{
			name:         "add matching provider for models override key",
			initial:      `{"model":"gpt-5","providers":` + relayOnly + `,"models":{"vendor/model":{"effort":"high"}}}`,
			updated:      `{"model":"gpt-5","providers":` + relayAndVend + `,"models":{"vendor/model":{"effort":"high"}}}`,
			wantSlot:     `models["vendor/model"]`,
			wantFallback: func(c Config) string { return c.Models["//vendor/model"].Effort },
			wantVal:      "high",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Cleanup(SetConfigDirForTest(dir))
			path := filepath.Join(dir, "config.json")
			if err := os.WriteFile(path, []byte(tc.initial), 0o600); err != nil {
				t.Fatal(err)
			}
			first, rev1, err := LoadConfigRevision()
			if err != nil {
				t.Fatal(err)
			}
			if got := tc.wantFallback(first); got != tc.wantVal {
				t.Fatalf("initial value = %q, want %q", got, tc.wantVal)
			}
			// Disk file must remain untouched in legacy format.
			raw, err := os.ReadFile(path)
			if err != nil || string(raw) != tc.initial || rev1 != configRevision([]byte(tc.initial)) {
				t.Fatalf("initial read modified disk file or revision: %v", err)
			}
			if err := os.WriteFile(path, []byte(tc.updated), 0o600); err != nil {
				t.Fatal(err)
			}
			reloaded, _, err := LoadConfigRevisionWithFallback(first)
			if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), tc.wantSlot) {
				t.Fatalf("reload err = %v, want ErrInvalidConfig mentioning %s", err, tc.wantSlot)
			}
			if got := tc.wantFallback(reloaded); got != tc.wantVal {
				t.Fatalf("fallback value = %q, want %q", got, tc.wantVal)
			}
		})
	}

	t.Run("unrelated provider addition and explicit escape succeed", func(t *testing.T) {
		dir := t.TempDir()
		t.Cleanup(SetConfigDirForTest(dir))
		path := filepath.Join(dir, "config.json")
		initial := `{"model":"vendor/model","providers":` + relayOnly + `,"models":{"vendor/model":{"effort":"high"}}}`
		if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		first, rev, err := LoadConfigRevision()
		if err != nil {
			t.Fatal(err)
		}
		// Adding an unrelated provider keeps the same legacy interpretation.
		unrelated := `{"model":"vendor/model","providers":` + relayAndOther + `,"models":{"vendor/model":{"effort":"high"}}}`
		if err := os.WriteFile(path, []byte(unrelated), 0o600); err != nil {
			t.Fatal(err)
		}
		second, rev, err := LoadConfigRevisionWithFallback(first)
		if err != nil {
			t.Fatalf("unrelated provider edit failed: %v", err)
		}
		if second.Model != "//vendor/model" || second.Models["//vendor/model"].Effort != "high" {
			t.Fatalf("unexpected config after unrelated provider edit: %+v", second)
		}
		// Explicit save persists migration marker and escaped references, allowing provider "vendor" to be added safely.
		if _, err := SaveConfigAtRevision(second, rev); err != nil {
			t.Fatalf("explicit save failed: %v", err)
		}
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		addedVendor := strings.Replace(string(saved), `"name": "other"`, `"name": "vendor"`, 1)
		if err := os.WriteFile(path, []byte(addedVendor), 0o600); err != nil {
			t.Fatal(err)
		}
		third, _, err := LoadConfigRevisionWithFallback(second)
		if err != nil {
			t.Fatalf("reload after explicit save failed: %v", err)
		}
		if third.Model != "//vendor/model" || third.Models["//vendor/model"].Effort != "high" {
			t.Fatalf("unexpected config after explicit save and provider edit: %+v", third)
		}
	})
}

func TestLoadConfigMergesLegacyGrokOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	for _, tc := range []struct {
		current, want ModelSettings
	}{
		{current: ModelSettings{Effort: "low"}, want: ModelSettings{Effort: "low", IdleTimeout: "4m"}},
		{current: ModelSettings{IdleTimeout: "0s"}, want: ModelSettings{Effort: "high", IdleTimeout: "0s"}},
	} {
		cfg := DefaultConfig()
		cfg.Models = map[string]ModelSettings{
			"auto/grok-4.7":   {Effort: "high", IdleTimeout: "4m"},
			"//auto/grok-4.7": tc.current,
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Models) != 1 || got.Models["//auto/grok-4.7"] != tc.want {
			t.Errorf("migrated overrides = %#v, want %#v", got.Models, tc.want)
		}
	}
}

func TestLoadConfigMigratesLegacyModelSelections(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	data := []byte(`{
		"grok_selection_migrated":true,
		"legacy_removed_option":true,
		"model":"vendor/model",
		"providers":[{"name":"relay","base_url":"https://relay.example/v1"}],
		"repos":[{"name":"acme/r","model":"relay/nested/model"},{"name":"acme/x","model":"//already/escaped"}],
		"people":[{"model":"other/review"},{"model":"bare"}],
		"models":{"vendor/model":{"effort":"high"},"other/review":{"idle_timeout":"4m"},"relay/nested/model":{"effort":"low"}}
	}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	preview, fingerprint, err := InspectConfigRevision()
	if err != nil || preview.Model != "//vendor/model" || fingerprint != configRevision(data) {
		t.Fatalf("startup inspection did not validate the existing revision: %q %v", preview.Model, err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(data) {
		t.Fatalf("startup inspection persisted a migration: %v", err)
	}
	cfg, revision, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "//vendor/model" || cfg.Repos[0].Model != "relay/nested/model" ||
		cfg.Repos[1].Model != "//already/escaped" || cfg.People[0].Model != "//other/review" || cfg.People[1].Model != "bare" {
		t.Fatalf("incorrect migrated selections: model=%q repos=%+v people=%+v", cfg.Model, cfg.Repos, cfg.People)
	}
	if len(cfg.Models) != 3 || cfg.Models["//vendor/model"].Effort != "high" ||
		cfg.Models["//other/review"].IdleTimeout != "4m" || cfg.Models["relay/nested/model"].Effort != "low" {
		t.Fatalf("incorrect migrated override keys: %+v", cfg.Models)
	}
	saved, err := os.ReadFile(path)
	if err != nil || revision != configRevision(data) || string(saved) != string(data) {
		t.Fatalf("loading legacy model selections changed the file: %v", err)
	}
}

func TestModelSelectionMigrationPreservesUnknownFields(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	data := []byte(`{
		"model":"vendor/model",
		"providers":[
			{"name":"other","base_url":"https://gateway.example/v1","protocol":"anthropic"},
			{"name":"deepseek","base_url":"https://api.deepseek.com:443/v1/","protocol":"openai-completions","future_setting":true}
		]
	}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, revision, err := LoadConfigRevision()
	if err != nil || cfg.Model != "//vendor/model" || cfg.Providers[1].Protocol != ProtocolOpenAIChat {
		t.Fatalf("unexpected migrated config: %+v, %v", cfg, err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || revision != configRevision(data) || string(saved) != string(data) {
		t.Fatalf("loading changed the file: %v", err)
	}
	var original Config
	if err := json.Unmarshal(data, &original); err != nil {
		t.Fatal(err)
	}
	saved, err = migrateLegacyModelSelections(data, original.Providers)
	if err != nil ||
		!strings.Contains(string(saved), `"protocol": "openai-chat"`) ||
		!strings.Contains(string(saved), `"protocol": "anthropic"`) ||
		!strings.Contains(string(saved), `"future_setting": true`) {
		t.Fatalf("migration did not normalize protocol while preserving other provider fields: %v", err)
	}
}

func TestSaveConfigKeepsExplicitGrokSelectionAfterProviderRemoval(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	cfg := DefaultConfig()
	cfg.Model = "auto/grok-4.7"
	cfg.Providers = []ProviderConfig{{Name: "auto", BaseURL: "https://gateway.example/v1"}}
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Providers = nil
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil || got.Model != cfg.Model {
		t.Fatalf("model after removing auto provider = %q, err %v", got.Model, err)
	}
}

func TestLoadConfigUsesMigratedGrokSelectionWhenWriteFails(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	data := []byte(`{"model":"auto/grok-4.7"}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, revision, err := LoadConfigRevision()
	if err != nil || cfg.Model != "//auto/grok-4.7" || revision != configRevision(data) {
		t.Fatalf("load with failed migration write: model=%q revision=%q err=%v", cfg.Model, revision, err)
	}
	if err := os.Remove(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfigAtRevision(cfg, revision); err != nil {
		t.Fatalf("save after restoring write access: %v", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(saved), `"model": "//auto/grok-4.7"`) {
		t.Fatalf("migration not persisted on save; read error: %v", err)
	}
}

func TestInvalidConfigWithoutFallbackCannotBeOverwritten(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	data := `{"model":"keep-me","repos":[}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	_, revision, err := LoadConfigRevision()
	if !errors.Is(err, ErrInvalidConfig) || revision != "" {
		t.Fatalf("invalid config without fallback: revision %q, error %v", revision, err)
	}
	if _, err := SaveConfigAtRevision(DefaultConfig(), revision); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("save without a revision: got %v, want conflict", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != data {
		t.Fatalf("invalid config changed: %q, %v", got, err)
	}
}

func TestSaveConfigCreatesPrivateDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose Unix directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "margo")
	t.Cleanup(SetConfigDirForTest(dir))
	if _, err := SaveConfigAtRevision(DefaultConfig(), MissingConfigRevision); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		t.Fatalf("config directory permissions %o allow group or other access", mode)
	}
}

func TestConfigReplacementMode(t *testing.T) {
	if got := configReplacementMode(0o444, "windows"); got != 0o644 {
		t.Fatalf("Windows replacement permissions = %o, want 644", got)
	}
	if got := configReplacementMode(0o444, "linux"); got != 0o444 {
		t.Fatalf("Unix replacement permissions = %o, want 444", got)
	}
}

func TestSaveConfigReplacesFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "margo")
	t.Cleanup(SetConfigDirForTest(dir))
	cfg := DefaultConfig()
	cfg.Model = "old"
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	var old *os.File
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got&0o077 != 0 {
			t.Fatalf("new config permissions = %o, want no group or other permissions", got)
		}
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatal(err)
		}
		old, err = os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer old.Close()
	}

	cfg.Model = "new"
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "new" {
		t.Fatalf("saved model = %q, want new", got.Model)
	}
	if old != nil {
		if err := json.NewDecoder(old).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Model != "old" {
			t.Fatalf("model from original file descriptor = %q, want old", got.Model)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Fatalf("replacement permissions = %o, want 640", got)
		}
	}
}

func TestSaveConfigCleansUpOnReplacementFailure(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(DefaultConfig()); err == nil {
		t.Fatal("SaveConfig replaced an existing directory")
	}
	entries, err := filepath.Glob(filepath.Join(dir, "config-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary files not cleaned up: %v", entries)
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Fatalf("config destination changed: %v %v", info, err)
	}
}

func TestConfigReplacementVerifiesDestinationWithIdenticalBytes(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
	raw := []byte(`{"model":"before"}`)
	for _, target := range []string{a, b} {
		if err := os.WriteFile(target, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	rev := configRevision(raw)
	if err := verifyConfigReplacement(b, a, rev); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("accepted identical content at a different destination: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // The Windows retry test covers the link when permitted.
	}
	link := filepath.Join(dir, "config.json")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	target, _, err := configDestination(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyConfigReplacement(link, target, rev); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	if err := verifyConfigReplacement(link, target, rev); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("accepted a changed symlink destination: %v", err)
	}
}

func TestSaveConfigPreservesSymlink(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	target := filepath.Join(t.TempDir(), "target.json")
	path := filepath.Join(dir, "config.json")
	if err := os.Symlink(target, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("create symlink: %v", err)
		}
		t.Fatal(err)
	}
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected a configuration read error for a broken symlink")
	}
	if err := os.WriteFile(target, []byte(`{"model":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, revision, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Model = "new"
	if _, err := SaveConfigAtRevision(cfg, revision); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatalf("config link = %q, %v; want %q", got, err, target)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil || cfg.Model != "new" {
		t.Fatalf("symlink target = %s, %v; want new model", data, err)
	}
}

func TestRepoWatchModeCompatibilityAndValidation(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	watch := WatchConfig{Owners: []string{"acme"}}

	var omitted RepoConfig
	if err := json.Unmarshal([]byte(`{"name":"acme/app","model":"m"}`), &omitted); err != nil {
		t.Fatal(err)
	}
	if omitted.EffectiveWatchMode() != "" || !omitted.EffectivelyWatched(watch) || omitted.EffectivelyWatched(WatchConfig{}) {
		t.Fatalf("omitted=%+v want follow-discovery (watched via owner only)", omitted)
	}

	var legacyTrue RepoConfig
	if err := json.Unmarshal([]byte(`{"name":"other/app","path":"/p","watch":true}`), &legacyTrue); err != nil {
		t.Fatal(err)
	}
	if legacyTrue.EffectiveWatchMode() != RepoWatchInclude || !legacyTrue.EffectivelyWatched(WatchConfig{}) {
		t.Fatalf("legacyTrue=%+v want include+watched", legacyTrue)
	}

	var excluded RepoConfig
	excluded.Name = "acme/app"
	excluded.SetWatchMode(RepoWatchExclude)
	if excluded.EffectiveWatchMode() != RepoWatchExclude || excluded.Watch || excluded.EffectivelyWatched(watch) {
		t.Fatalf("excluded=%+v want exclude+unwatched", excluded)
	}

	cfg := DefaultConfig()
	cfg.Watch.Owners = []string{"acme"}
	cfg.Repos = []RepoConfig{excluded}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("save excluded repo: %v", err)
	}

	for _, bad := range []RepoConfig{
		{Name: "acme/app", Watch: true, WatchMode: RepoWatchExclude},
		{Name: "acme/app", WatchMode: "inherit"},
		{Name: "acme/app", WatchMode: "bogus"},
		{Name: "not-a-repo", WatchMode: RepoWatchExclude},
	} {
		c := DefaultConfig()
		c.Repos = []RepoConfig{bad}
		if err := SaveConfig(c); err == nil {
			t.Errorf("SaveConfig(%+v) succeeded, want error", bad)
		}
	}
}

func TestTypedSaveDoesNotDiscardUnknownConfigFields(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	path, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"model_selections_migrated":true,"rules_migrated":true,"future_field":true,"providers":[{"name":"p","base_url":"https://example.com/v1","future_option":"keep"}]}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Language = "en"
	_, err = SaveConfigAtRevision(cfg, rev)
	if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "future_field") || !strings.Contains(err.Error(), "future_option") {
		t.Fatalf("save with unknown fields = %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(raw) {
		t.Fatalf("rejected write changed original content: %q, %v", got, err)
	}
}

func TestRevisionSaveMigratesLegacyRolesAndPreservesOwners(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	raw := []byte(`{"model_selections_migrated":true,"watch":{"owners":[" AcMe ","acme"],"authors":["owner","Member"]}}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Routes) != 1 || cfg.Routes[0].Action != RouteActionReview || !slices.Equal(cfg.Routes[0].Authors, []string{"OWNER", "MEMBER"}) || !slices.Equal(cfg.Routes[0].Who, []string{RouteWhoMe}) {
		t.Fatalf("migrated routes = %+v", cfg.Routes)
	}
	cfg.Logs.KeepDays = 30
	saved, err := SaveConfigAtRevision(cfg, rev)
	if err != nil {
		t.Fatal(err)
	}
	current, gotRev, err := LoadConfigRevision()
	if err != nil || gotRev != saved || current.Logs.KeepDays != 30 || current.Watch.Authors != nil || !slices.Equal(current.Watch.Owners, []string{" AcMe ", "acme"}) {
		t.Fatalf("unrelated change rewrote scope: %+v, %v", current.Watch, err)
	}
	if _, err := SaveConfigAtRevision(cfg, rev); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("stale edit: %v", err)
	}
}

func TestEmergencyStopRequiresExactRevisionAndUnchangedSettings(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	const raw = `{"watch":{"owners":["@acme"]},"routes":[{"action":"review","auto_post":true}]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	stop, rev, err := LoadConfigRevision()
	if err != nil || !stop.DisableAllAutoPost() {
		t.Fatalf("load posting grant: %v", err)
	}
	if err := SaveConfig(stop); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("unconditional save = %v", err)
	}
	mixed := stop
	mixed.GitHub.User = "reviewer"
	if _, err := SaveConfigAtRevision(mixed, rev); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("mixed edit = %v", err)
	}
	if _, err := SaveConfigAtRevision(stop, rev); err != nil {
		t.Fatalf("rule-only stop: %v", err)
	}
	if _, err := SaveConfigAtRevision(stop, rev); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("stale stop = %v", err)
	}

	future := strings.Replace(raw, `"auto_post":true`, `"auto_post":true,"future_field":1`, 1)
	if err := os.WriteFile(path, []byte(future), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfigAtRevision(stop, configRevision([]byte(future))); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "future_field") {
		t.Fatalf("unknown field = %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != future {
		t.Fatalf("rejected stop changed file: %q, %v", got, err)
	}

	// A failed decode can still populate the posting flags and owners.
	broken := []byte(`{"watch":{"owners":["@acme"],"auto_post":true},"language":123}`)
	if err := os.WriteFile(path, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	partial := Config{Watch: WatchConfig{Owners: []string{"@acme"}}}
	if _, err := SaveConfigAtRevision(partial, configRevision(broken)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("stop based on a partial decode = %v", err)
	}

	// Preserving rules_migrated=true keeps empty watch.authors=[] blocking
	// default review rules after reload.
	migrated := `{"rules_migrated":true,"watch":{"authors":[],"owners":["@acme"],"auto_post":true},"repos":[{"name":"acme/app","watch":true}],"routes":[{"name":"default","authors":["MEMBER"],"action":"review"}]}`
	if err := os.WriteFile(path, []byte(migrated), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, migratedRev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	if len(EffectiveRoutes(loaded)) != 0 {
		t.Fatalf("expected empty effective routes before stop, got %+v", EffectiveRoutes(loaded))
	}
	stopMigrated := loaded
	if !stopMigrated.DisableAllAutoPost() {
		t.Fatal("expected auto_post to be disabled")
	}
	if _, err := SaveConfigAtRevision(stopMigrated, migratedRev); err != nil {
		t.Fatalf("stop migrated config: %v", err)
	}
	reloaded, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.AnyAutoPostEnabled() || len(EffectiveRoutes(reloaded)) != 0 {
		t.Fatalf("reload after stop restored default rule or posting: auto=%v routes=%+v", reloaded.AnyAutoPostEnabled(), EffectiveRoutes(reloaded))
	}

	// Huge JSON numbers (beyond float64) in unknown fields must still block overwrite.
	hugeUnknown := `{"rules_migrated":true,"model_selections_migrated":true,"watch":{"owners":["@acme"],"auto_post":true},"future_field":1e400}`
	if err := os.WriteFile(path, []byte(hugeUnknown), 0o600); err != nil {
		t.Fatal(err)
	}
	hugeCfg, hugeRev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	hugeStop := hugeCfg
	hugeStop.DisableAllAutoPost()
	if _, err := SaveConfigAtRevision(hugeStop, hugeRev); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "future_field") {
		t.Fatalf("huge unknown number allowed overwrite: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != hugeUnknown {
		t.Fatalf("rejected stop modified huge unknown file: %q, %v", got, err)
	}
}

func TestRevisionSaveRequiresLegacyRoleRepair(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	raw := []byte(`{"model_selections_migrated":true,"watch":{"owners":[" AcMe "],"authors":[" member "]},"logs":{"keep_days":30}}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfigAtRevision(cfg, rev); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("unrepaired role: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(raw) {
		t.Fatalf("invalid write changed file: %q, %v", after, err)
	}
	cfg.Watch.Authors = []string{strings.TrimSpace(cfg.Watch.Authors[0])}
	if _, err := SaveConfigAtRevision(cfg, rev); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil || len(got.Routes) != 1 || !slices.Equal(got.Routes[0].Authors, []string{"MEMBER"}) || !slices.Equal(got.Watch.Owners, []string{" AcMe "}) || got.Logs.KeepDays != 30 {
		t.Fatalf("unexpected repair migration: routes=%+v watch=%+v keep=%d err=%v", got.Routes, got.Watch, got.Logs.KeepDays, err)
	}
}

func TestConfigConservativeFilterEnabledDefaultAndOptOut(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))

	def := DefaultConfig()
	if !def.ConservativeFilterEnabled() {
		t.Fatal("ConservativeFilterEnabled should default to true")
	}

	disabled := false
	def.ConservativeFilter = &disabled
	if def.ConservativeFilterEnabled() {
		t.Fatal("ConservativeFilterEnabled should be false when explicitly disabled")
	}
	if err := SaveConfig(def); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	loaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if loaded.ConservativeFilter == nil || *loaded.ConservativeFilter || loaded.ConservativeFilterEnabled() {
		t.Fatalf("expected persisted conservative_filter=false, got %+v", loaded.ConservativeFilter)
	}

	enabled := true
	loaded.ConservativeFilter = &enabled
	if !loaded.ConservativeFilterEnabled() {
		t.Fatal("ConservativeFilterEnabled should be true when explicitly enabled")
	}
}

func TestModelSettingsContextWindowAndMaxOutputValidation(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))

	cfg := DefaultConfig()
	cfg.Models = map[string]ModelSettings{
		"openai/gpt-4.1": {ContextWindow: 256000, MaxOutput: 16384},
	}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig valid model limits: %v", err)
	}
	loaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := loaded.Models["openai/gpt-4.1"]; got.ContextWindow != 256000 || got.MaxOutput != 16384 {
		t.Fatalf("loaded model limits = %+v", got)
	}

	for _, tc := range []struct {
		name   string
		models map[string]ModelSettings
	}{
		{"negative context_window", map[string]ModelSettings{"openai/gpt-4.1": {ContextWindow: -1}}},
		{"negative max_output", map[string]ModelSettings{"openai/gpt-4.1": {MaxOutput: -1}}},
		{"pool context_window", map[string]ModelSettings{"@daily": {ContextWindow: 128000}}},
		{"pool max_output", map[string]ModelSettings{"@daily": {MaxOutput: 8192}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := DefaultConfig()
			bad.Models = tc.models
			if err := SaveConfig(bad); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("SaveConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}

	// LookupModelLimits resolves default-provider canonical keys and bare keys without crossing providers.
	aliasCfg := Config{
		Providers: []ProviderConfig{
			{Name: "gateway", BaseURL: "https://gateway.example.com/v1"},
			{Name: "vendor", BaseURL: "https://vendor.example.com/v1"},
		},
		Models: map[string]ModelSettings{
			"gateway/gpt-4.1": {ContextWindow: 96000},
			"gpt-4.1":         {MaxOutput: 4096},
			"vendor/x":        {ContextWindow: 32000, MaxOutput: 2048},
		},
	}
	if cw, mo := LookupModelLimits(aliasCfg, "gpt-4.1", "gpt-4.1"); cw != 96000 || mo != 4096 {
		t.Fatalf("LookupModelLimits(gpt-4.1) = (%d, %d), want (96000, 4096)", cw, mo)
	}
	if cw, mo := LookupModelLimits(aliasCfg, "//vendor/x", "vendor/x"); cw != 0 || mo != 0 {
		t.Fatalf("LookupModelLimits(//vendor/x) crossed into vendor/x: (%d, %d)", cw, mo)
	}
}

func makeStoreDirLink(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J %s -> %s: %v: %s", link, target, err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink(%q, %q): %v", target, link, err)
	}
}

func TestUserDirGuardAllowsLinkedTempDirAndRejectsOutside(t *testing.T) {
	target := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "temp-link")
	makeStoreDirLink(t, target, linkDir)

	// Existing and nonexistent directories under a linked temp dir must not panic.
	testUserDirGuard("cache", linkDir)
	testUserDirGuard("config", filepath.Join(linkDir, "nonexistent", "margo"))

	// Directory outside os.TempDir() must panic.
	outside := filepath.Dir(os.TempDir())
	if outside == os.TempDir() {
		outside = filepath.Join(string(filepath.Separator), "nonexistent-user-home-for-test")
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		testUserDirGuard("config", outside)
	}()
	if !panicked {
		t.Fatalf("testUserDirGuard(%q) did not panic for directory outside os.TempDir()", outside)
	}
}
