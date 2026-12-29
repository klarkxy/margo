package store

import (
	"testing"
	"time"
)

func explainMap(t *testing.T, cfg Config, scope ExplainScope) map[string]EffectiveSetting {
	t.Helper()
	settings, err := ExplainConfig(cfg, scope)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]EffectiveSetting{}
	for _, s := range settings {
		out[s.Key] = s
	}
	return out
}

func baseExplainConfig() Config {
	cfg := Config{Model: "gpt-base", Effort: "low", Concurrency: 5}
	cfg.Models = map[string]ModelSettings{"gpt-base": {Effort: "high", IdleTimeout: "90s"}}
	return cfg
}

func TestExplainConfigMatchesResolvers(t *testing.T) {
	cfg := baseExplainConfig()
	cfg.Timeout = "30m"
	cfg.IdleTimeout = "4m"
	cfg.Watch.Interval = "5m"
	cfg.Watch.JobTimeout = "1h"
	cfg.Watch.Limits.PerHour = 7
	cfg.Repos = []RepoConfig{{Name: "o/r", Model: "gpt-repo", Effort: "medium"}}
	cfg.People = []PersonConfig{{Login: "me", Model: "gpt-person", Effort: "xhigh"}}

	run, err := ResolveRun(cfg, &cfg.Repos[0], &cfg.People[0], RunFlags{})
	if err != nil {
		t.Fatal(err)
	}
	got := explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[0], RepoIndex: 0, Person: &cfg.People[0], PersonIndex: 0})
	if got["model"].Value != run.Model || got["model"].Value != "gpt-repo" {
		t.Errorf("model %#v", got["model"])
	}
	if got["model"].Source != `repos[0] (o/r)` {
		t.Errorf("model source %q", got["model"].Source)
	}
	if got["effort"].Value != "medium" || got["effort"].Source != `repos[0] (o/r)` {
		t.Errorf("effort %#v", got["effort"])
	}
	if got["idle_timeout"].Value != run.IdleTimeout.String() || got["idle_timeout"].Source != "config" {
		t.Errorf("idle %#v resolver %v", got["idle_timeout"], run.IdleTimeout)
	}
	if got["timeout"].Value != "30m0s" || got["timeout"].Source != "config" {
		t.Errorf("timeout %#v", got["timeout"])
	}
	if got["watch.max_jobs"].Value != "5" || got["watch.max_jobs"].Source != "deprecated" {
		t.Errorf("max_jobs %#v", got["watch.max_jobs"])
	}

	got = explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[0], RepoIndex: 0, Person: &cfg.People[0], PersonIndex: 0, Flags: RunFlags{Model: "gpt-flag", Effort: "flaglow", Timeout: "1h"}})
	if got["model"].Value != "gpt-flag" || got["model"].Source != "flag" {
		t.Errorf("flag model %#v", got["model"])
	}
	if got["effort"].Value != "flaglow" || got["effort"].Source != "flag" {
		t.Errorf("flag effort %#v", got["effort"])
	}
	if got["timeout"].Value != time.Hour.String() || got["timeout"].Explicit != "1h" {
		t.Errorf("flag timeout %#v", got["timeout"])
	}
}

func TestExplainConfigDefaults(t *testing.T) {
	got := explainMap(t, Config{Model: "m"}, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	checks := map[string][2]string{
		"concurrency":           {"2", "default"},
		"watch.max_jobs":        {"2", "deprecated"},
		"watch.debounce":        {"5m0s", "default"},
		"process_priority":      {"low", "default"},
		"watch.job_timeout":     {"45m0s", "default"},
		"watch.interval":        {"2m0s", "default"},
		"watch.limits.per_hour": {"3", "default"},
		"watch.limits.per_day":  {"20", "default"},
		"watch.wait_for_checks": {"true", "default"},
		"watch.followup":        {"true", "default"},
		"watch.auto_post":       {"false", "default"},
		"plan":                  {"survey", "default"},
		"intensity":             {"light", "default"},
		"language":              {"zh", "default"},
		"conservative_filter":   {"true", "default"},
		"idle_timeout":          {"2m0s", "default"},
		"timeout":               {"no limit", "default"},
		"logs.keep_days":        {"14", "default"},
	}
	for key, want := range checks {
		s, ok := got[key]
		if !ok {
			t.Errorf("missing key %s", key)
			continue
		}
		if s.Value != want[0] || s.Source != want[1] {
			t.Errorf("%s = %#v, want value %q source %q", key, s, want[0], want[1])
		}
	}

	disabled := false
	gotDisabled := explainMap(t, Config{Model: "m", ConservativeFilter: &disabled}, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if s := gotDisabled["conservative_filter"]; s.Value != "false" || s.Source != "config" || s.Explicit != "false" {
		t.Errorf("conservative_filter disabled = %#v, want value=false source=config explicit=false", s)
	}
}

func TestExplainConfigMaxJobsInheritance(t *testing.T) {
	got := explainMap(t, Config{Model: "m", Concurrency: 5}, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if got["watch.max_jobs"].Value != "5" || got["watch.max_jobs"].Source != "deprecated" {
		t.Errorf("inherited %#v", got["watch.max_jobs"])
	}
	cfg := Config{Model: "m", Concurrency: 5}
	cfg.Watch.MaxJobs = 2
	got = explainMap(t, cfg, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if got["watch.max_jobs"].Value != "2" || got["watch.max_jobs"].Source != "deprecated" {
		t.Errorf("explicit %#v", got["watch.max_jobs"])
	}
}

func TestExplainConfigModelLayers(t *testing.T) {
	cfg := Config{Model: "m", Effort: "low"}
	cfg.Models = map[string]ModelSettings{"m": {Effort: "high"}}
	got := explainMap(t, cfg, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if got["effort"].Value != "high" || got["effort"].Source != `models["m"]` {
		t.Errorf("model effort %#v", got["effort"])
	}
}

func TestUnknownConfigKeys(t *testing.T) {
	valid := []byte(`{"model":"m","watch":{"interval":"2m","limits":{"per_hour":3}},"repos":[{"name":"o/r"}],"models":{"x":{"effort":"high"}}}`)
	keys, err := UnknownConfigKeys(valid)
	if err != nil || len(keys) != 0 {
		t.Fatalf("valid file: %v %#v", err, keys)
	}
	broken := []byte(`{"modle":"m","watch":{"max_job":2},"repos":[{"name":"o/r"},{"name":"a/b","modle":"x"}],"models":{"x":{"efort":"high"}},"unknown":1}`)
	keys, err = UnknownConfigKeys(broken)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"modle":             "model",
		"watch.max_job":     "max_jobs",
		"repos[1].modle":    "model",
		`models["x"].efort`: "effort",
		"unknown":           "",
	}
	if len(keys) != len(want) {
		t.Fatalf("keys %#v", keys)
	}
	for _, k := range keys {
		suggestion, ok := want[k.Path]
		if !ok {
			t.Errorf("unexpected key %q", k.Path)
			continue
		}
		if k.Suggestion != suggestion {
			t.Errorf("%s suggestion %q, want %q", k.Path, k.Suggestion, suggestion)
		}
	}
}

func TestUnknownConfigKeysInvalidJSON(t *testing.T) {
	if _, err := UnknownConfigKeys([]byte(`{`)); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestExplainConfigNoProviderCredentials(t *testing.T) {
	cfg := Config{Model: "m"}
	cfg.Providers = []ProviderConfig{{Name: "secret-provider"}}
	settings, err := ExplainConfig(cfg, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range settings {
		if s.Key == "providers" || s.Value == "secret-provider" {
			t.Errorf("provider data leaked: %#v", s)
		}
	}
}

func TestUnknownConfigKeysAcceptsOnDiskMarkers(t *testing.T) {
	keys, err := UnknownConfigKeys([]byte(`{"model":"//auto/x","model_selections_migrated":true,"watch":{"max_jobs":2}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("unknown keys = %#v, want none", keys)
	}
}

func TestLegacyConfigNotices(t *testing.T) {
	raw := []byte(`{"repos":[{"path":"D:/a"},{"name":"  ","path":"D:/b"},{"name":"acme/r","path":"D:/c"},{"name":"acme/s"}],"routes":[{"repos":["acme/*","D:\\code\\x","!/home/u/x","acme/r","*","!acme/q","owneronly","org/repo/sub","https://github.com/acme/r","./local","~/src/app"]}]}`)
	got, err := LegacyConfigNotices(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := []ConfigNotice{
		{Field: "repos[0]", Code: NoticeLegacyPathOnlyRepo, Value: "D:/a"},
		{Field: "repos[1]", Code: NoticeLegacyPathOnlyRepo, Value: "D:/b"},
		{Field: "routes[0].repos[1]", Code: NoticeRoutePathPattern, Value: "D:\\code\\x"},
		{Field: "routes[0].repos[2]", Code: NoticeRoutePathPattern, Value: "!/home/u/x"},
		{Field: "routes[0].repos[6]", Code: NoticeInvalidRepoPattern, Value: "owneronly"},
		{Field: "routes[0].repos[7]", Code: NoticeInvalidRepoPattern, Value: "org/repo/sub"},
		{Field: "routes[0].repos[8]", Code: NoticeInvalidRepoPattern, Value: "https://github.com/acme/r"},
		{Field: "routes[0].repos[9]", Code: NoticeRoutePathPattern, Value: "./local"},
		{Field: "routes[0].repos[10]", Code: NoticeRoutePathPattern, Value: "~/src/app"},
	}
	if len(got) != len(want) {
		t.Fatalf("notices = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("notice %d = %#v, want %#v", i, got[i], want[i])
		}
	}
	empty, err := LegacyConfigNotices([]byte(`{}`))
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty notices = %#v, %v", empty, err)
	}
	if _, err := LegacyConfigNotices([]byte(`{`)); err == nil {
		t.Fatal("expected invalid JSON error")
	}
}

func TestExplainConfigRepoOverridesAndTokenBudgets(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	cfg := Config{Model: "m", Language: "en"}
	cfg.Watch.AutoPost = true
	cfg.Watch.Limits.TokensPerDay = 2_000_000
	cfg.Repos = []RepoConfig{
		{
			Name:         "o/r",
			Intensity:    IntensityHeavy,
			Plan:         "groups",
			Timeout:      "12m",
			IdleTimeout:  "5m",
			Language:     "ja",
			TokensPerDay: 500_000,
			AutoPost:     boolPtr(false),
		},
		{
			Name: "o/unlimited",
		},
		{
			Name:     "o/on",
			AutoPost: boolPtr(true),
		},
	}

	got := explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[0], RepoIndex: 0, RepoName: "o/r", PersonIndex: -1})
	if got["language"].Value != "ja" || got["language"].Source != "repos[0] (o/r)" || got["language"].Explicit != "ja" {
		t.Errorf("language = %#v", got["language"])
	}
	if got["intensity"].Value != IntensityHeavy || got["intensity"].Source != "repos[0] (o/r)" {
		t.Errorf("intensity = %#v", got["intensity"])
	}
	if got["plan"].Value != "groups" || got["plan"].Source != "repos[0] (o/r)" {
		t.Errorf("plan = %#v", got["plan"])
	}
	if got["timeout"].Value != "12m0s" || got["timeout"].Source != "repos[0] (o/r)" {
		t.Errorf("timeout = %#v", got["timeout"])
	}
	if got["idle_timeout"].Value != "5m0s" || got["idle_timeout"].Source != "repos[0] (o/r)" {
		t.Errorf("idle_timeout = %#v", got["idle_timeout"])
	}
	if got["watch.limits.tokens_per_day"].Value != "2000000" || got["watch.limits.tokens_per_day"].Source != "config" || got["watch.limits.tokens_per_day"].Explicit != "2000000" {
		t.Errorf("watch.limits.tokens_per_day = %#v", got["watch.limits.tokens_per_day"])
	}
	if got["repo.tokens_per_day"].Value != "500000" || got["repo.tokens_per_day"].Source != "repos[0].tokens_per_day" || got["repo.tokens_per_day"].Explicit != "500000" {
		t.Errorf("repo.tokens_per_day = %#v", got["repo.tokens_per_day"])
	}
	if got["repo.auto_post"].Value != "false" || got["repo.auto_post"].Source != "repos[0].auto_post" || got["repo.auto_post"].Explicit != "false" {
		t.Errorf("repo.auto_post = %#v", got["repo.auto_post"])
	}

	gotInheritGlobalOn := explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[1], RepoIndex: 1, RepoName: "o/unlimited", PersonIndex: -1})
	if gotInheritGlobalOn["repo.auto_post"].Value != "true" || gotInheritGlobalOn["repo.auto_post"].Source != "watch.auto_post" || gotInheritGlobalOn["repo.auto_post"].Explicit != "" {
		t.Errorf("inherited watch.auto_post=true repo.auto_post = %#v", gotInheritGlobalOn["repo.auto_post"])
	}

	gotUnlimited := explainMap(t, Config{Model: "m", Repos: cfg.Repos}, ExplainScope{Repo: &cfg.Repos[1], RepoIndex: 1, RepoName: "o/unlimited", PersonIndex: -1})
	if gotUnlimited["watch.limits.tokens_per_day"].Value != "unlimited" || gotUnlimited["watch.limits.tokens_per_day"].Source != "default" || gotUnlimited["watch.limits.tokens_per_day"].Explicit != "" {
		t.Errorf("default watch.limits.tokens_per_day = %#v", gotUnlimited["watch.limits.tokens_per_day"])
	}
	if gotUnlimited["repo.tokens_per_day"].Value != "unlimited" || gotUnlimited["repo.tokens_per_day"].Source != "default" || gotUnlimited["repo.tokens_per_day"].Explicit != "" {
		t.Errorf("default repo.tokens_per_day = %#v", gotUnlimited["repo.tokens_per_day"])
	}
	if gotUnlimited["repo.auto_post"].Value != "false" || gotUnlimited["repo.auto_post"].Source != "default" || gotUnlimited["repo.auto_post"].Explicit != "" {
		t.Errorf("default repo.auto_post = %#v", gotUnlimited["repo.auto_post"])
	}

	gotRepoOn := explainMap(t, Config{Model: "m", Repos: cfg.Repos}, ExplainScope{Repo: &cfg.Repos[2], RepoIndex: 2, RepoName: "o/on", PersonIndex: -1})
	if gotRepoOn["repo.auto_post"].Value != "true" || gotRepoOn["repo.auto_post"].Source != "repos[2].auto_post" || gotRepoOn["repo.auto_post"].Explicit != "true" {
		t.Errorf("repo auto_post=true = %#v", gotRepoOn["repo.auto_post"])
	}
}
