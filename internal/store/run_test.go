package store

import (
	"strings"
	"testing"
	"time"
)

func TestResolveRunPrecedence(t *testing.T) {
	repo := &RepoConfig{Name: "owner/repo", Model: "repo-model", Effort: "repo-effort"}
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
			want := tc.want
			if want.Language == "" {
				want.Language = "zh"
			}
			if got != want {
				t.Fatalf("got %#v want %#v", got, want)
			}
		})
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

func TestResolveRunForRepoReviewOverrides(t *testing.T) {
	cfg := Config{
		Model:       "@fast",
		Effort:      "low",
		Intensity:   IntensityLight,
		Plan:        "survey",
		Timeout:     "20m",
		IdleTimeout: "3m",
		Language:    "en",
		Pools: map[string]PoolConfig{
			"fast": {Models: []string{"m1"}, Effort: "medium", IdleTimeout: "4m"},
		},
		Models: map[string]ModelSettings{
			"m1": {Effort: "high", IdleTimeout: "5m"},
		},
		Repos: []RepoConfig{{
			Name:        "owner/repo",
			Intensity:   IntensityHeavy,
			Plan:        "groups",
			Timeout:     "15m",
			IdleTimeout: "6m",
			Language:    "ja",
		}},
		Routes: []RouteConfig{{
			Name:      "urgent",
			Repos:     []string{"owner/*"},
			Authors:   []string{"alice"},
			Intensity: IntensityMedium,
			Plan:      "survey",
			Timeout:   "10m",
		}},
	}

	got, err := ResolveRunFor(cfg, RunScope{
		Repo:      &cfg.Repos[0],
		RepoIndex: 0,
		RepoName:  "owner/repo",
		Author:    "bob",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Plan != "groups" || got.PlanSource != "repos[0] (owner/repo)" || got.PlanExplicit != "groups" {
		t.Errorf("repo plan = %q (%q, %q)", got.Plan, got.PlanSource, got.PlanExplicit)
	}
	if got.Intensity != IntensityHeavy || got.IntensitySource != "repos[0] (owner/repo)" || got.IntensityExplicit != IntensityHeavy {
		t.Errorf("repo intensity = %q (%q, %q)", got.Intensity, got.IntensitySource, got.IntensityExplicit)
	}
	if got.Timeout != 15*time.Minute || got.TimeoutSource != "repos[0] (owner/repo)" || got.TimeoutExplicit != "15m" {
		t.Errorf("repo timeout = %v (%q, %q)", got.Timeout, got.TimeoutSource, got.TimeoutExplicit)
	}
	if got.IdleTimeout != 6*time.Minute || got.IdleSource != "repos[0] (owner/repo)" || got.IdleExplicit != "6m" {
		t.Errorf("repo idle_timeout = %v (%q, %q)", got.IdleTimeout, got.IdleSource, got.IdleExplicit)
	}
	if got.Language != "ja" || got.LanguageSource != "repos[0] (owner/repo)" || got.LanguageExplicit != "ja" {
		t.Errorf("repo language = %q (%q, %q)", got.Language, got.LanguageSource, got.LanguageExplicit)
	}

	gotRoute, err := ResolveRunFor(cfg, RunScope{
		Repo:      &cfg.Repos[0],
		RepoIndex: 0,
		RepoName:  "owner/repo",
		Author:    "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotRoute.Plan != "survey" || gotRoute.PlanSource != "routes[0] (urgent)" {
		t.Errorf("route plan did not beat repo: %q (%q)", gotRoute.Plan, gotRoute.PlanSource)
	}
	if gotRoute.Intensity != IntensityMedium || gotRoute.IntensitySource != "routes[0] (urgent)" {
		t.Errorf("route intensity did not beat repo: %q (%q)", gotRoute.Intensity, gotRoute.IntensitySource)
	}
	if gotRoute.Timeout != 10*time.Minute || gotRoute.TimeoutSource != "routes[0] (urgent)" {
		t.Errorf("route timeout did not beat repo: %v (%q)", gotRoute.Timeout, gotRoute.TimeoutSource)
	}
	if gotRoute.IdleTimeout != 6*time.Minute || gotRoute.Language != "ja" {
		t.Errorf("repo idle/language should still apply when route matches: idle=%v lang=%q", gotRoute.IdleTimeout, gotRoute.Language)
	}

	gotFlag, err := ResolveRunFor(cfg, RunScope{
		Repo:      &cfg.Repos[0],
		RepoIndex: 0,
		RepoName:  "owner/repo",
		Author:    "alice",
		Flags:     RunFlags{Plan: "groups", Intensity: IntensityLight, Timeout: "7m"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotFlag.Plan != "groups" || gotFlag.PlanSource != "flag" ||
		gotFlag.Intensity != IntensityLight || gotFlag.IntensitySource != "flag" ||
		gotFlag.Timeout != 7*time.Minute || gotFlag.TimeoutSource != "flag" {
		t.Errorf("flags did not beat route and repo: %#v", gotFlag)
	}

	gotConfigLang, err := ResolveRunFor(cfg, RunScope{RepoIndex: -1})
	if err != nil {
		t.Fatal(err)
	}
	if gotConfigLang.Language != "en" || gotConfigLang.LanguageSource != "config" || gotConfigLang.LanguageExplicit != "en" {
		t.Errorf("config language = %q (%q, %q)", gotConfigLang.Language, gotConfigLang.LanguageSource, gotConfigLang.LanguageExplicit)
	}
	if gotConfigLang.IdleTimeout != 4*time.Minute || gotConfigLang.IdleSource != `pools["fast"]` {
		t.Errorf("pool idle_timeout = %v (%q)", gotConfigLang.IdleTimeout, gotConfigLang.IdleSource)
	}

	badTimeout := &RepoConfig{Name: "owner/repo", Timeout: "-1s"}
	if _, err := ResolveRunFor(cfg, RunScope{Repo: badTimeout, RepoIndex: -1}); err == nil || !strings.Contains(err.Error(), "repo owner/repo.timeout") {
		t.Errorf("invalid repo timeout error = %v", err)
	}
	badIdle := &RepoConfig{Name: "owner/repo", IdleTimeout: "bad"}
	if _, err := ResolveRunFor(cfg, RunScope{Repo: badIdle, RepoIndex: -1}); err == nil || !strings.Contains(err.Error(), "repo owner/repo.idle_timeout") {
		t.Errorf("invalid repo idle_timeout error = %v", err)
	}
}

func TestResolveModelForRoutesAndPendingContext(t *testing.T) {
	cfg := Config{
		Model: "prov/model-a",
		Routes: []RouteConfig{
			{
				Name:    "repo-and-author",
				Repos:   []string{"acme/app"},
				Authors: []string{"alice"},
				Action:  RouteActionReview,
				Model:   "prov/model-b",
			},
			{
				Name:   "requested-only",
				Who:    []string{RouteWhoRequested},
				Action: RouteActionReview,
				Model:  "prov/model-c",
			},
			{
				Name:   "action-only",
				Repos:  []string{"acme/other"},
				Action: RouteActionReview,
			},
		},
	}

	// R01: 4 combinations of repos AND authors.
	cases := []struct {
		name       string
		repo       string
		author     string
		wantModel  string
		wantSource string
		wantRule   int
	}{
		{"both match", "acme/app", "alice", "prov/model-b", "route", 0},
		{"repo only", "acme/app", "bob", "prov/model-a", "config", -1},
		{"author only", "other/repo", "alice", "prov/model-a", "config", -1},
		{"neither matches", "other/repo", "bob", "prov/model-a", "config", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveModelFor(cfg, RunScope{
				RepoName:       tc.repo,
				Author:         tc.author,
				Me:             "reviewer",
				ReviewersKnown: true,
			})
			if err != nil {
				t.Fatalf("ResolveModelFor: %v", err)
			}
			if got.Selection != tc.wantModel || got.SourceKind != tc.wantSource || got.RuleIndex != tc.wantRule {
				t.Fatalf("got = %+v, want selection=%q source=%q rule=%d", got, tc.wantModel, tc.wantSource, tc.wantRule)
			}
		})
	}

	// Missing identity or reviewers records PendingContext when an earlier route sets Model.
	unknownID, err := ResolveModelFor(cfg, RunScope{RepoName: "acme/other", Author: "bob"})
	if err != nil {
		t.Fatalf("ResolveModelFor unknown identity: %v", err)
	}
	if unknownID.PendingContext != "identity_unknown" {
		t.Fatalf("PendingContext = %q, want identity_unknown", unknownID.PendingContext)
	}

	unknownRev, err := ResolveModelFor(cfg, RunScope{RepoName: "acme/other", Author: "bob", Me: "reviewer", ReviewersKnown: false})
	if err != nil {
		t.Fatalf("ResolveModelFor unknown reviewers: %v", err)
	}
	if unknownRev.PendingContext != "reviewers_unknown" {
		t.Fatalf("PendingContext = %q, want reviewers_unknown", unknownRev.PendingContext)
	}

	// Explicit flag override wins cleanly without pending context.
	override, err := ResolveModelFor(cfg, RunScope{
		RepoName: "acme/other",
		Author:   "bob",
		Flags:    RunFlags{Model: "prov/manual"},
	})
	if err != nil {
		t.Fatalf("ResolveModelFor flag: %v", err)
	}
	if override.Selection != "prov/manual" || override.SourceKind != "flag" || override.PendingContext != "" || override.RuleIndex != -1 {
		t.Fatalf("override = %+v", override)
	}

	// Two separate rules express OR cleanly.
	orCfg := Config{
		Model: "prov/model-a",
		Routes: []RouteConfig{
			{Name: "by-repo", Repos: []string{"acme/app"}, Action: RouteActionReview, Model: "prov/model-b"},
			{Name: "by-author", Authors: []string{"alice"}, Action: RouteActionReview, Model: "prov/model-b"},
		},
	}
	gotRepoOnly, _ := ResolveModelFor(orCfg, RunScope{RepoName: "acme/app", Author: "bob", Me: "reviewer", ReviewersKnown: true})
	gotAuthorOnly, _ := ResolveModelFor(orCfg, RunScope{RepoName: "other/repo", Author: "alice", Me: "reviewer", ReviewersKnown: true})
	if gotRepoOnly.Selection != "prov/model-b" || gotRepoOnly.RuleIndex != 0 {
		t.Fatalf("OR repo-only = %+v, want prov/model-b rule 0", gotRepoOnly)
	}
	if gotAuthorOnly.Selection != "prov/model-b" || gotAuthorOnly.RuleIndex != 1 {
		t.Fatalf("OR author-only = %+v, want prov/model-b rule 1", gotAuthorOnly)
	}

	// Verify ResolveModelFor and ResolveRunFor always agree on Model and ModelSource.
	for _, sc := range []RunScope{
		{RepoName: "acme/app", Author: "alice", Me: "reviewer", ReviewersKnown: true, RepoIndex: -1, PersonIndex: -1},
		{RepoName: "acme/other", Author: "bob", Me: "reviewer", ReviewersKnown: true, RepoIndex: -1, PersonIndex: -1},
		{RepoName: "acme/other", Author: "bob", Flags: RunFlags{Model: "prov/manual"}, RepoIndex: -1, PersonIndex: -1},
	} {
		rm, rmErr := ResolveModelFor(cfg, sc)
		rr, rrErr := ResolveRunFor(cfg, sc)
		if (rmErr == nil) != (rrErr == nil) || rm.Selection != rr.Model || rm.SourceLabel != rr.ModelSource {
			t.Fatalf("parity mismatch for %+v: model=%+v (%v) run=%+v (%v)", sc, rm, rmErr, rr, rrErr)
		}
	}
}
