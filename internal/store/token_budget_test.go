package store

import (
	"math"
	"strings"
	"testing"
)

func TestParseTokenCount(t *testing.T) {
	valid := []struct {
		raw  string
		want int64
	}{
		{"", 0},
		{"   ", 0},
		{"0", 0},
		{"0k", 0},
		{"0.0M", 0},
		{"42", 42},
		{"500k", 500_000},
		{"500K", 500_000},
		{"1.5m", 1_500_000},
		{"1.5M", 1_500_000},
		{".5M", 500_000},
		{"0.25k", 250},
		{"2000000", 2_000_000},
		{"2,000,000", 2_000_000},
		{"2_000_000", 2_000_000},
		{"1,500k", 1_500_000},
		{"1.5b", 1_500_000_000},
		{"2B", 2_000_000_000},
		{"  1.5M  ", 1_500_000},
		{"9223372036854775807", math.MaxInt64},
		{"9223372036854775.807k", math.MaxInt64},
	}
	for _, tc := range valid {
		got, err := ParseTokenCount(tc.raw)
		if err != nil {
			t.Errorf("ParseTokenCount(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseTokenCount(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	invalid := []string{
		"-1",
		"-500k",
		"1.5",
		"1.0",
		"NaN",
		"Inf",
		"+Inf",
		"-Inf",
		"1e6",
		"k",
		"M",
		".",
		"1.M",
		"1.2.3M",
		"1.5x",
		",100",
		"100,",
		"1,,000",
		"_100",
		"100_",
		"1,.5M",
		"1.,5M",
		"9223372036854775808",
		"9223372036854775.808k",
		"10000000000B",
		"abc",
	}
	for _, raw := range invalid {
		if got, err := ParseTokenCount(raw); err == nil {
			t.Errorf("ParseTokenCount(%q) = %d, want error", raw, got)
		}
	}
}

func TestFormatTokenCount(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0"},
		{1, "1"},
		{999, "999"},
		{1_000, "1K"},
		{1_500, "1.5K"},
		{500_000, "500K"},
		{1_500_000, "1.5M"},
		{2_000_000, "2M"},
		{1_000_000_000, "1B"},
		{2_500_000_000, "2.5B"},
	}
	for _, tc := range cases {
		if got := FormatTokenCount(tc.n); got != tc.want {
			t.Errorf("FormatTokenCount(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

func TestRepoConfigHasReviewOverrides(t *testing.T) {
	base := RepoConfig{Name: "o/r", Path: "/repo", Watch: true, WatchMode: RepoWatchInclude}
	if base.HasReviewOverrides() {
		t.Fatal("base repo should not report review overrides")
	}
	cases := []RepoConfig{
		{Model: "m"},
		{Effort: "high"},
		{Intensity: IntensityMedium},
		{Plan: "groups"},
		{Timeout: "10m"},
		{IdleTimeout: "3m"},
		{Language: "en"},
		{TokensPerDay: 1000},
	}
	for i, tc := range cases {
		if !tc.HasReviewOverrides() {
			t.Errorf("case %d (%+v): expected HasReviewOverrides() == true", i, tc)
		}
	}
}

func TestValidateRepoReviewSettingsAndTokenBudgets(t *testing.T) {
	valid := DefaultConfig()
	valid.Watch.Limits.TokensPerDay = 2_000_000
	valid.Repos = []RepoConfig{{
		Name:         "owner/repo",
		Model:        "legacy/unknown-model",
		Effort:       "high",
		Intensity:    IntensityHeavy,
		Plan:         "groups",
		Timeout:      "15m",
		IdleTimeout:  "3m",
		Language:     "ja",
		TokensPerDay: 500_000,
	}}
	if err := validateConfig(valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	ws, err := ResolveWatch(valid)
	if err != nil {
		t.Fatalf("ResolveWatch valid failed: %v", err)
	}
	if ws.TokensPerDay != 2_000_000 {
		t.Fatalf("TokensPerDay = %d, want 2000000", ws.TokensPerDay)
	}

	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:    "padded repo model",
			mutate:  func(c *Config) { c.Repos[0].Model = " gpt-5 " },
			wantErr: "repos[0].model",
		},
		{
			name:    "invalid repo effort",
			mutate:  func(c *Config) { c.Repos[0].Effort = "extreme" },
			wantErr: "repos[0]: invalid effort",
		},
		{
			name:    "invalid repo intensity",
			mutate:  func(c *Config) { c.Repos[0].Intensity = "ultra" },
			wantErr: "repos[0]: invalid intensity",
		},
		{
			name:    "invalid repo plan",
			mutate:  func(c *Config) { c.Repos[0].Plan = "custom" },
			wantErr: "repos[0]: invalid plan",
		},
		{
			name:    "invalid repo timeout",
			mutate:  func(c *Config) { c.Repos[0].Timeout = "-5s" },
			wantErr: "repos[0].timeout",
		},
		{
			name:    "invalid repo idle_timeout",
			mutate:  func(c *Config) { c.Repos[0].IdleTimeout = "notaduration" },
			wantErr: "repos[0].idle_timeout",
		},
		{
			name:    "invalid repo language",
			mutate:  func(c *Config) { c.Repos[0].Language = "fr" },
			wantErr: "repos[0]: invalid language",
		},
		{
			name:    "negative repo tokens_per_day",
			mutate:  func(c *Config) { c.Repos[0].TokensPerDay = -10 },
			wantErr: "repos[0]: invalid tokens_per_day",
		},
		{
			name:    "negative global tokens_per_day",
			mutate:  func(c *Config) { c.Watch.Limits.TokensPerDay = -1 },
			wantErr: "invalid watch.limits.tokens_per_day",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			cfg.Repos = append([]RepoConfig(nil), valid.Repos...)
			tc.mutate(&cfg)
			err := validateConfig(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateConfig err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestUnknownConfigKeysAcceptsRepoReviewSettingsAndTokenBudgets(t *testing.T) {
	raw := []byte(`{
		"model": "m",
		"watch": {"limits": {"per_hour": 3, "per_day": 20, "tokens_per_day": 1500000}},
		"repos": [{
			"name": "o/r",
			"model": "m2",
			"effort": "high",
			"intensity": "heavy",
			"plan": "groups",
			"timeout": "15m",
			"idle_timeout": "3m",
			"language": "en",
			"tokens_per_day": 500000
		}]
	}`)
	unknown, err := UnknownConfigKeys(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 {
		t.Fatalf("unexpected unknown keys: %#v", unknown)
	}
}
