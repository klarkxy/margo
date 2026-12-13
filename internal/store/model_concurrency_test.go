package store

import (
	"strings"
	"testing"
)

func TestModelConcurrency(t *testing.T) {
	cfg := Config{
		Providers: []ProviderConfig{{Name: "up"}},
		Models: map[string]ModelSettings{
			"up/fast":  {MaxConcurrency: 3},
			"bare-one": {MaxConcurrency: 5},
		},
	}
	for selection, want := range map[string]int{
		"up/fast":      3,
		"up/bare-one":  5,
		"up/unlimited": DefaultModelConcurrency,
	} {
		if got := ModelConcurrency(cfg, selection); got != want {
			t.Errorf("ModelConcurrency(%q) = %d, want %d", selection, got, want)
		}
	}
}

func TestValidateConfigRejectsNegativeModelConcurrency(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Models = map[string]ModelSettings{"up/fast": {MaxConcurrency: -1}}
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "max_concurrency") {
		t.Fatalf("err = %v", err)
	}
}

func TestModelConcurrencyMergesBareAndCanonicalEntries(t *testing.T) {
	cfg := Config{
		Model:     "up/m1",
		Providers: []ProviderConfig{{Name: "up"}},
		Models: map[string]ModelSettings{
			"up/m1": {Protocol: ProtocolAnthropic},
			"m1":    {MaxConcurrency: 2},
		},
	}
	if got := ModelConcurrency(cfg, "up/m1"); got != 2 {
		t.Fatalf("ModelConcurrency(up/m1) = %d, want 2 from bare entry", got)
	}
	if got := ModelConcurrency(cfg, "m1"); got != 2 {
		t.Fatalf("ModelConcurrency(m1) = %d, want 2", got)
	}
	if got := DefaultWorkerLimit(cfg); got != 2 {
		t.Fatalf("DefaultWorkerLimit = %d, want 2", got)
	}
}

func TestValidateConfigRejectsPoolModelMaxConcurrencyAndDuplicateCanonicalPoolMembers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{Name: "p1"}}
	cfg.Pools = map[string]PoolConfig{"daily": {Models: []string{"p1/m1"}}}
	cfg.Models = map[string]ModelSettings{"@daily": {MaxConcurrency: 2}}
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "@pool") {
		t.Fatalf("expected @pool max_concurrency error, got %v", err)
	}

	cfg.Models = nil
	cfg.Pools = map[string]PoolConfig{"daily": {Models: []string{"p1/m1", "m1"}}}
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "duplicate model member") {
		t.Fatalf("expected duplicate canonical pool member error, got %v", err)
	}
}
