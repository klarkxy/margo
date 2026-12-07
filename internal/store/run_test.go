package store

import (
	"strings"
	"testing"
	"time"
)

func TestResolveRunPrecedence(t *testing.T) {
	repo := &RepoConfig{Name: "owner/repo", Path: "/repo", Model: "repo-model", Effort: "repo-effort"}
	cfg := Config{
		Model:       "config-model",
		Effort:      "config-effort",
		IdleTimeout: "3m",
		Timeout:     "20m",
		Models: map[string]ModelSettings{
			"flag-model":   {Effort: "model-effort", IdleTimeout: "4m"},
			"repo-model":   {Effort: "model-effort", IdleTimeout: "4m"},
			"config-model": {Effort: "model-effort", IdleTimeout: "4m"},
		},
	}
	tests := []struct {
		name    string
		cfg     Config
		repo    *RepoConfig
		flags   RunFlags
		want    RunSettings
		wantErr string
	}{
		{
			name:  "flag model wins over repo and config",
			cfg:   cfg,
			repo:  repo,
			flags: RunFlags{Model: "flag-model"},
			want:  RunSettings{Model: "flag-model", ModelSource: "flag", Effort: "repo-effort", IdleTimeout: 4 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name: "repo model wins over config and source uses name",
			cfg:  cfg,
			repo: repo,
			want: RunSettings{Model: "repo-model", ModelSource: "repo owner/repo", Effort: "repo-effort", IdleTimeout: 4 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name: "repo model source uses path when name empty",
			cfg:  cfg,
			repo: &RepoConfig{Path: "/repo", Model: "repo-model"},
			want: RunSettings{Model: "repo-model", ModelSource: "repo /repo", Effort: "model-effort", IdleTimeout: 4 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name: "config model fallback",
			cfg:  cfg,
			want: RunSettings{Model: "config-model", ModelSource: "config", Effort: "model-effort", IdleTimeout: 4 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name:    "missing model",
			cfg:     Config{},
			wantErr: "no model configured; run margo models or pass --model",
		},
		{
			name:  "flag effort wins over repo model and config",
			cfg:   cfg,
			repo:  repo,
			flags: RunFlags{Model: "flag-model", Effort: "flag-effort"},
			want:  RunSettings{Model: "flag-model", ModelSource: "flag", Effort: "flag-effort", IdleTimeout: 4 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name: "repo effort wins over model and config",
			cfg:  cfg,
			repo: repo,
			want: RunSettings{Model: "repo-model", ModelSource: "repo owner/repo", Effort: "repo-effort", IdleTimeout: 4 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name: "model effort wins over config",
			cfg:  cfg,
			want: RunSettings{Model: "config-model", ModelSource: "config", Effort: "model-effort", IdleTimeout: 4 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name: "config effort fallback",
			cfg:  Config{Model: "config-model", Effort: "config-effort"},
			want: RunSettings{Model: "config-model", ModelSource: "config", Effort: "config-effort", IdleTimeout: 2 * time.Minute},
		},
		{
			name: "model idle wins over global idle",
			cfg:  cfg,
			want: RunSettings{Model: "config-model", ModelSource: "config", Effort: "model-effort", IdleTimeout: 4 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name: "global idle fallback",
			cfg:  Config{Model: "config-model", IdleTimeout: "3m"},
			want: RunSettings{Model: "config-model", ModelSource: "config", IdleTimeout: 3 * time.Minute},
		},
		{
			name: "default idle",
			cfg:  Config{Model: "config-model"},
			want: RunSettings{Model: "config-model", ModelSource: "config", IdleTimeout: 2 * time.Minute},
		},
		{
			name:  "flag timeout wins over global",
			cfg:   cfg,
			flags: RunFlags{Model: "flag-model", Timeout: "5m"},
			want:  RunSettings{Model: "flag-model", ModelSource: "flag", Effort: "model-effort", IdleTimeout: 4 * time.Minute, Timeout: 5 * time.Minute},
		},
		{
			name: "global timeout fallback",
			cfg:  Config{Model: "config-model", Timeout: "20m"},
			want: RunSettings{Model: "config-model", ModelSource: "config", IdleTimeout: 2 * time.Minute, Timeout: 20 * time.Minute},
		},
		{
			name: "zero timeout means none",
			cfg:  Config{Model: "config-model"},
			want: RunSettings{Model: "config-model", ModelSource: "config", IdleTimeout: 2 * time.Minute, Timeout: 0},
		},
		{
			name:    "invalid model idle",
			cfg:     Config{Model: "config-model", Models: map[string]ModelSettings{"config-model": {IdleTimeout: "bad"}}},
			wantErr: `models["config-model"].idle_timeout`,
		},
		{
			name:    "negative model idle",
			cfg:     Config{Model: "config-model", Models: map[string]ModelSettings{"config-model": {IdleTimeout: "-1s"}}},
			wantErr: `models["config-model"].idle_timeout`,
		},
		{
			name:    "invalid global idle",
			cfg:     Config{Model: "config-model", IdleTimeout: "bad"},
			wantErr: "idle_timeout",
		},
		{
			name:    "negative global idle",
			cfg:     Config{Model: "config-model", IdleTimeout: "-1s"},
			wantErr: "idle_timeout",
		},
		{
			name:    "invalid timeout",
			cfg:     Config{Model: "config-model", Timeout: "bad"},
			wantErr: "timeout",
		},
		{
			name:    "negative timeout",
			cfg:     Config{Model: "config-model", Timeout: "-1s"},
			wantErr: "timeout",
		},
		{
			name:    "invalid flag timeout",
			cfg:     Config{Model: "config-model"},
			flags:   RunFlags{Timeout: "bad"},
			wantErr: "timeout",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveRun(tc.cfg, tc.repo, nil, tc.flags)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v does not contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %#v want %#v", got, tc.want)
			}
		})
	}
}

func TestResolveRunDefaultProviderModelOverrides(t *testing.T) {
	cfg := Config{
		Model:       "//vendor/model",
		Effort:      "low",
		IdleTimeout: "2m",
		Models: map[string]ModelSettings{
			"vendor/model": {Effort: "high", IdleTimeout: "4m"},
		},
	}
	got, err := ResolveRun(cfg, nil, nil, RunFlags{})
	if err != nil || got.Model != cfg.Model || got.Effort != "high" || got.IdleTimeout != 4*time.Minute {
		t.Fatalf("bare ID overrides: got %#v, %v", got, err)
	}
	cfg.Models[cfg.Model] = ModelSettings{Effort: "medium", IdleTimeout: "3m"}
	got, err = ResolveRun(cfg, nil, nil, RunFlags{})
	if err != nil || got.Effort != "medium" || got.IdleTimeout != 3*time.Minute {
		t.Fatalf("exact selection overrides: got %#v, %v", got, err)
	}
}

func TestResolveRunPersonPrecedence(t *testing.T) {
	cfg := Config{
		Model:  "config-model",
		Effort: "config-effort",
		Models: map[string]ModelSettings{
			"person-model": {Effort: "model-effort"},
			"repo-model":   {Effort: "model-effort"},
		},
		People: []PersonConfig{{Login: "Alice", Model: "person-model", Effort: "person-effort"}},
	}
	person := FindPerson(cfg, "alice")
	if person == nil || person.Login != "Alice" {
		t.Fatalf("FindPerson did not match case-insensitively: %#v", person)
	}
	got, err := ResolveRun(cfg, nil, person, RunFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "person-model" || got.ModelSource != "person Alice" || got.Effort != "person-effort" {
		t.Fatalf("person settings %#v", got)
	}
	repo := &RepoConfig{Name: "owner/repo", Model: "repo-model", Effort: "repo-effort"}
	got, err = ResolveRun(cfg, repo, person, RunFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "repo-model" || got.ModelSource != "repo owner/repo" || got.Effort != "repo-effort" {
		t.Fatalf("repo did not beat person: %#v", got)
	}
	personNoEffort := &PersonConfig{Login: "alice", Model: "person-model"}
	got, err = ResolveRun(cfg, nil, personNoEffort, RunFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Effort != "model-effort" {
		t.Fatalf("models[model] effort did not follow person effort: %#v", got)
	}
	cfg.Models = nil
	got, err = ResolveRun(cfg, nil, personNoEffort, RunFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Effort != "config-effort" {
		t.Fatalf("top-level effort did not follow models effort: %#v", got)
	}
	if FindPerson(cfg, "missing") != nil {
		t.Fatal("FindPerson matched missing login")
	}
}
