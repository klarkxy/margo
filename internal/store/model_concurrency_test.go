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
