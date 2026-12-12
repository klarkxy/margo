package store

import (
	"strings"
	"testing"
	"time"
)

func TestPoolsAndRoutesValidationAndMatching(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))

	cfg := DefaultConfig()
	cfg.Model = "@daily"
	cfg.Providers = []ProviderConfig{
		{Name: "upstream", BaseURL: "https://upstream.example/v1"},
		{Name: "a6api", BaseURL: "https://a6api.example/v1"},
	}
	cfg.Pools = map[string]PoolConfig{
		"daily": {
			Strategy:    PoolStrategyFailover,
			Models:      []string{"upstream/deepseek-v4.1-flash", "a6api/glm-5.3-flash"},
			Effort:      "medium",
			IdleTimeout: "90s",
		},
		"heavy": {
			Strategy: PoolStrategyRoundRobin,
			Models:   []string{"upstream/claude-opus-5.5", "a6api/claude-opus-5.5"},
			Effort:   "high",
		},
	}
	cfg.Routes = []RouteConfig{
		{
			Name:      "bot-fast",
			Authors:   []string{"@*bot*"},
			Model:     "upstream/deepseek-v4.1-flash",
			Intensity: IntensityLight,
			Effort:    "low",
		},
		{
			Name:      "external-contributor",
			Authors:   []string{"CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "!@trusted-partner"},
			Intensity: IntensityHeavy,
			Effort:    "high",
			Timeout:   "25m",
		},
		{
			Name:  "feicraft-org",
			Repos: []string{"Fei-Craft/*", "!Fei-Craft/legacy-*"},
			Model: "@heavy",
			Plan:  "survey",
		},
		{
			Name:  "dsh-repos",
			Repos: []string{"klarkxy/dsh-*"},
			Model: "@daily",
		},
	}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig valid pools/routes: %v", err)
	}

	raw, err := encodeConfigData(configOnDisk{Config: &cfg, ModelSelectionsMigrated: true})
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := UnknownConfigKeys(raw)
	if err != nil || len(unknown) != 0 {
		t.Fatalf("UnknownConfigKeys = %#v, err = %v", unknown, err)
	}

	// Composable route layering: external CONTRIBUTOR on Fei-Craft/DS-Bot gets
	// intensity/effort/timeout from route[1] and model=@heavy + plan=survey from route[2]!
	resolved, err := ResolveRunFor(cfg, RunScope{
		RepoName:          "Fei-Craft/DS-Bot",
		Author:            "ext-dev",
		AuthorAssociation: "CONTRIBUTOR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Model != "@heavy" || resolved.ModelSource != "route feicraft-org" {
		t.Fatalf("model = %q (%s), want @heavy (route feicraft-org)", resolved.Model, resolved.ModelSource)
	}
	if resolved.Intensity != IntensityHeavy || resolved.IntensitySource != "routes[1] (external-contributor)" {
		t.Fatalf("intensity = %q (%s)", resolved.Intensity, resolved.IntensitySource)
	}
	if resolved.Effort != "high" || resolved.EffortSource != "routes[1] (external-contributor)" {
		t.Fatalf("effort = %q (%s)", resolved.Effort, resolved.EffortSource)
	}
	if resolved.Timeout != 25*time.Minute {
		t.Fatalf("timeout = %v, want 25m", resolved.Timeout)
	}

	// Negated repo exclusion: Fei-Craft/legacy-app skips feicraft-org route and falls back to global @daily + pool effort/idle_timeout
	legacyRun, err := ResolveRunFor(cfg, RunScope{
		RepoName:          "Fei-Craft/legacy-app",
		Author:            "klarkxy",
		AuthorAssociation: "OWNER",
	})
	if err != nil {
		t.Fatal(err)
	}
	if legacyRun.Model != "@daily" || legacyRun.Effort != "medium" || legacyRun.IdleTimeout != 90*time.Second {
		t.Fatalf("legacy fallback = %+v", legacyRun)
	}

	// Bot login wildcard matches route[0]
	botRun, err := ResolveRunFor(cfg, RunScope{
		RepoName: "Fei-Craft/DS-Bot",
		Author:   "dependabot[bot]",
	})
	if err != nil {
		t.Fatal(err)
	}
	if botRun.Model != "upstream/deepseek-v4.1-flash" || botRun.Intensity != IntensityLight || botRun.Effort != "low" {
		t.Fatalf("bot route = %+v", botRun)
	}

	// ExplainConfig includes pool note and route source
	explained, err := ExplainConfig(cfg, ExplainScope{
		RepoName:          "Fei-Craft/DS-Bot",
		Author:            "ext-dev",
		AuthorAssociation: "CONTRIBUTOR",
	})
	if err != nil {
		t.Fatal(err)
	}
	var modelSetting EffectiveSetting
	for _, s := range explained {
		if s.Key == "model" {
			modelSetting = s
		}
	}
	if modelSetting.Value != "@heavy" || modelSetting.Source != "routes[2] (feicraft-org)" || !strings.Contains(modelSetting.Note, "strategy=round_robin") {
		t.Fatalf("explained model = %#v", modelSetting)
	}

	// Reject nested pool cycle and unknown route pool
	badNested := cfg
	badNested.Pools = map[string]PoolConfig{
		"a": {Models: []string{"@b"}},
		"b": {Models: []string{"upstream/m"}},
	}
	if err := SaveConfig(badNested); err == nil || !strings.Contains(err.Error(), "nested pool") {
		t.Fatalf("expected nested pool error, got %v", err)
	}
	badRoute := cfg
	badRoute.Routes = []RouteConfig{{Name: "missing-pool", Model: "@nonexistent"}}
	if err := SaveConfig(badRoute); err == nil || !strings.Contains(err.Error(), "unknown model pool") {
		t.Fatalf("expected unknown pool error, got %v", err)
	}
}

func TestRevisionSaveRejectsRemovingProviderUsedByUnchangedPool(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	cfg := DefaultConfig()
	cfg.Model = "@daily"
	cfg.Providers = []ProviderConfig{{Name: "primary", BaseURL: "https://primary.example/v1"}}
	cfg.Pools = map[string]PoolConfig{"daily": {Models: []string{"primary/model"}}}
	if _, err := SaveConfigAtRevision(cfg, MissingConfigRevision); err != nil {
		t.Fatal(err)
	}
	_, rev, err := LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	next := cfg
	next.Providers = nil
	if _, err := SaveConfigAtRevision(next, rev); err == nil || !strings.Contains(err.Error(), `unknown model provider "primary"`) {
		t.Fatalf("provider removal error = %v", err)
	}
	got, after, err := LoadConfigRevision()
	if err != nil || after != rev || len(got.Providers) != 1 {
		t.Fatalf("rejected save changed storage: %v, %q, %v", got, after, err)
	}
}
