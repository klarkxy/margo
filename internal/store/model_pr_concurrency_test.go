package store

import (
	"strings"
	"testing"
)

func TestModelPRConcurrencyValidationAndInheritance(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Concurrency = 10
	cfg.WorkerConcurrency = 40
	cfg.Providers = []ProviderConfig{
		{Name: "p1", Protocol: ProtocolOpenAIChat, BaseURL: "https://api.example.com/v1"},
		{Name: "p2", Protocol: ProtocolOpenAIChat, BaseURL: "https://api2.example.com/v1"},
	}
	cfg.Models = map[string]ModelSettings{
		"p1/model-a": {MaxPRConcurrency: 8, MaxConcurrency: 32},
		"model-b":    {MaxPRConcurrency: 4, MaxConcurrency: 16},
		"p1/model-b": {MaxPRConcurrency: 6},
	}
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("validateConfig valid: %v", err)
	}
	if got := ModelPRConcurrency(cfg, "p1/model-a"); got != 8 {
		t.Fatalf("ModelPRConcurrency(p1/model-a) = %d, want 8", got)
	}
	// Bare alias resolves to default provider p1.
	if got := ModelPRConcurrency(cfg, "model-a"); got != 8 {
		t.Fatalf("ModelPRConcurrency(model-a) = %d, want 8", got)
	}
	// Inherited bare key applies field-by-field on default provider p1 without clobbering provider-specific override.
	ms := ResolveModelSettings(cfg, "p1/model-b")
	if ms.MaxPRConcurrency != 6 || ms.PRConcurrencyKey != "p1/model-b" {
		t.Fatalf("p1/model-b PR cap = %d (%q), want 6 (p1/model-b)", ms.MaxPRConcurrency, ms.PRConcurrencyKey)
	}
	if ms.MaxConcurrency != 16 || ms.ConcurrencyKey != "model-b" {
		t.Fatalf("p1/model-b worker cap = %d (%q), want 16 (model-b)", ms.MaxConcurrency, ms.ConcurrencyKey)
	}
	// Non-default provider p2 does not inherit bare key belonging to default provider p1.
	if got := ModelPRConcurrency(cfg, "p2/model-b"); got != 0 {
		t.Fatalf("p2/model-b should not inherit default-provider bare key, got %d", got)
	}
	// Clearing p1/model-b's max_pr_concurrency leaves fallback on bare "model-b".
	cleared := cfg
	cleared.Models = map[string]ModelSettings{
		"model-b":    {MaxPRConcurrency: 4, MaxConcurrency: 16},
		"p1/model-b": {},
	}
	if limit, key := ModelPRConcurrencyFallback(cleared, "p1/model-b"); limit != 4 || key != "model-b" {
		t.Fatalf("ModelPRConcurrencyFallback = (%d, %q), want (4, model-b)", limit, key)
	}

	// Negative and @pool rejected.
	neg := cfg
	neg.Models = map[string]ModelSettings{"p1/model-a": {MaxPRConcurrency: -1}}
	if err := validateConfig(neg); err == nil || !strings.Contains(err.Error(), "max_pr_concurrency") {
		t.Fatalf("expected negative max_pr_concurrency error, got %v", err)
	}
	poolCfg := cfg
	poolCfg.Pools = map[string]PoolConfig{"daily": {Models: []string{"p1/model-a"}}}
	poolCfg.Models = map[string]ModelSettings{"@daily": {MaxPRConcurrency: 4}}
	if err := validateConfig(poolCfg); err == nil || !strings.Contains(err.Error(), "max_pr_concurrency") {
		t.Fatalf("expected @pool max_pr_concurrency error, got %v", err)
	}

	// ExplainConfig shows effective capped value when model limit exceeds global concurrency.
	highCap := cfg
	highCap.Concurrency = 5
	highCap.Model = "p1/model-a"
	explained, err := ExplainConfig(highCap, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if err != nil {
		t.Fatalf("ExplainConfig: %v", err)
	}
	found := false
	for _, s := range explained {
		if s.Key == "model.max_pr_concurrency" {
			found = true
			if s.Value != "5" || s.Explicit != "8" || !strings.Contains(s.Note, "capped by concurrency 5") {
				t.Fatalf("unexpected explained model.max_pr_concurrency: %+v", s)
			}
		}
	}
	if !found {
		t.Fatalf("model.max_pr_concurrency missing from ExplainConfig: %+v", explained)
	}
}
