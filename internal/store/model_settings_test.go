package store

import (
	"maps"
	"testing"
	"time"
)

func TestModelSettingsAliasResolution(t *testing.T) {
	cfg := Config{
		Providers:   []ProviderConfig{{Name: "a"}, {Name: "b"}},
		IdleTimeout: "5m",
		Models: map[string]ModelSettings{
			"a/m": {Effort: "high", MaxConcurrency: 2, ContextWindow: 8192},
			"m":   {Effort: "low", IdleTimeout: "0s", MaxConcurrency: 4, ContextWindow: 4096, MaxOutput: 512},
		},
	}
	before := maps.Clone(cfg.Models)
	for _, selection := range []string{"m", "a/m", "//m"} {
		cfg.Model = selection
		run, err := ResolveRunFor(cfg, RunScope{})
		if err != nil {
			t.Fatal(err)
		}
		if run.Model != selection || run.Effort != "high" || run.EffortSource != `models["a/m"]` ||
			run.IdleTimeout != 2*time.Minute || run.IdleExplicit != "0s" || run.IdleSource != `models["m"]` {
			t.Errorf("%q: model=%q effort=%q (%s) idle=%s (%s, %q)", selection, run.Model,
				run.Effort, run.EffortSource, run.IdleTimeout, run.IdleSource, run.IdleExplicit)
		}
		if n := ModelConcurrency(cfg, selection); n != 2 {
			t.Errorf("%q: concurrency = %d", selection, n)
		}
		if window, output := LookupModelLimits(cfg, selection, "m"); window != 8192 || output != 512 {
			t.Errorf("%q: limits = (%d, %d)", selection, window, output)
		}
	}
	if !maps.Equal(cfg.Models, before) {
		t.Fatalf("resolution changed settings: %+v", cfg.Models)
	}
}

func TestModelSettingsProviderIsolation(t *testing.T) {
	other := ModelSettings{Protocol: ProtocolAnthropic, Effort: "high", IdleTimeout: "7m", MaxConcurrency: 3, ContextWindow: 4096, MaxOutput: 512}
	cfg := Config{
		Providers: []ProviderConfig{{Name: "a"}, {Name: "b"}},
		Models:    map[string]ModelSettings{"b/m": other, "x": other, "@daily": {Effort: "high"}},
	}
	for _, selection := range []string{"//b/m", "a/b/m", "b/x", "a/@daily"} {
		if got := ResolveModelSettings(cfg, selection).ModelSettings; got != (ModelSettings{}) {
			t.Errorf("%q inherited unrelated settings: %+v", selection, got)
		}
	}
	cfg.Models["//b/m"] = ModelSettings{IdleTimeout: "40s"}
	if got := ResolveModelSettings(cfg, "a/b/m").ModelSettings; got != cfg.Models["//b/m"] {
		t.Errorf("qualified selection missed the escaped override or leaked b/m: %+v", got)
	}
}

func TestModelSettingsLegacyAliases(t *testing.T) {
	models := map[string]ModelSettings{
		"vendor/m":   {Effort: "low", MaxConcurrency: 2},
		"//vendor/m": {Effort: "high", IdleTimeout: "50s"},
		"a/vendor/m": {},
	}
	if ms, key := LookupModelSettings(models, "a/vendor/m", "vendor/m"); key != "a/vendor/m" || ms != (ModelSettings{}) {
		t.Fatalf("raw lookup lost explicit empty entry: %q, %+v", key, ms)
	}
	merged := ModelSettings{Effort: "high", IdleTimeout: "50s", MaxConcurrency: 2}
	named := []ProviderConfig{{Name: "a"}, {Name: "b"}}
	unnamed := []ProviderConfig{{}}
	for _, tc := range []struct {
		providers []ProviderConfig
		selection string
		want      ModelSettings
	}{
		{named, "a/vendor/m", merged},
		{named, "//vendor/m", merged},
		{named, "b/vendor/m", models["vendor/m"]},
		{unnamed, "vendor/m", merged},
		{unnamed, "//vendor/m", merged},
	} {
		cfg := Config{Providers: tc.providers, Models: models}
		if got := ResolveModelSettings(cfg, tc.selection).ModelSettings; got != tc.want {
			t.Errorf("%q with %+v: got %+v, want %+v", tc.selection, tc.providers, got, tc.want)
		}
	}
}
