package tray

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestRunPreviewMatchesResolverPerField(t *testing.T) {
	cfg := store.Config{
		Model: "global", Effort: "low", Intensity: "medium", Plan: "groups", Timeout: "20m",
		Repos:  []store.RepoConfig{{Name: "org/app", Model: "repo"}},
		People: []store.PersonConfig{{Login: "alex", Effort: "low"}},
		Routes: []store.RouteConfig{
			{Name: "team", Repos: []string{"org/*"}, Model: "team"},
			{Name: "owner", Authors: []string{"OWNER"}, Effort: "high", Model: "secondary"},
		},
		Models: map[string]store.ModelSettings{"team": {IdleTimeout: "1m"}},
	}
	cfg.Watch.JobTimeout = "45m"
	scope := store.RunScope{RepoName: "Org/App", Author: "alex", AuthorAssociation: "OWNER"}
	for _, flags := range []store.RunFlags{{}, {Model: "once", Effort: "medium", Intensity: "heavy", Plan: "survey", Timeout: "0s"}, {Intensity: "light"}} {
		scope.Flags = flags
		got, err := resolveRunPreview(cfg, scope)
		if err != nil {
			t.Fatal(err)
		}
		full := scope
		full.Repo, full.Person = &cfg.Repos[0], &cfg.People[0]
		run, err := store.ResolveRunFor(cfg, full)
		if err != nil {
			t.Fatal(err)
		}
		watch, err := store.ResolveWatch(cfg)
		if err != nil {
			t.Fatal(err)
		}
		want := runPreview{
			Model:       previewField{Value: run.Model, Source: run.ModelExplain},
			Effort:      previewField{Value: run.Effort, Source: run.EffortSource},
			Plan:        previewField{Value: run.Plan, Source: run.PlanSource},
			Intensity:   previewField{Value: run.Intensity, Source: run.IntensitySource},
			Language:    previewField{Value: run.Language, Source: run.LanguageSource},
			Timeout:     previewField{Value: run.Timeout.String(), Source: run.TimeoutSource},
			IdleTimeout: previewField{Value: run.IdleTimeout.String(), Source: run.IdleSource},
			JobTimeout:  previewField{Value: watch.JobTimeout.String(), Source: "config"},
		}
		if got != want {
			t.Fatalf("flags=%+v: got %+v, want %+v", flags, got, want)
		}
		if flags == (store.RunFlags{}) && (got.Model.Source != "routes[0] (team)" || got.Effort.Source != "routes[1] (owner)" || got.Intensity.Source != "config") {
			t.Fatal(got)
		}
	}
}

func TestRunPreviewMissingContextMasksOnlyAffectedFields(t *testing.T) {
	cfg := store.Config{Model: "global", Routes: []store.RouteConfig{
		{Authors: []string{"@alex", "OWNER"}, Effort: "high"},
		{Authors: []string{"!OWNER"}, Plan: "groups", Effort: "low"},
		{Repos: []string{"/work/app"}, Model: "local"},
		{Repos: []string{"else/*"}, Authors: []string{"OWNER"}, Timeout: "1m"},
		{Authors: []string{"OWNER", "!@alex"}, Intensity: "heavy"},
	}}
	s := store.RunScope{RepoName: "org/app", Author: "@alex"}
	got, err := resolveRunPreview(cfg, s)
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != (previewField{Unknown: "previewPath"}) || got.Plan != (previewField{Unknown: "previewRole"}) || got.Effort.Value != "high" || got.Timeout.Value != "0s" || got.Intensity.Value != "light" {
		t.Fatalf("%+v", got)
	}
	s.Flags = store.RunFlags{Plan: "survey", Model: "once"}
	got, err = resolveRunPreview(cfg, s)
	if err != nil || got.Plan.Source != "flag" || got.Model.Source != "flag" {
		t.Fatalf("%+v, %v", got, err)
	}
	s.Flags = store.RunFlags{}
	s.AuthorAssociation = "CONTRIBUTOR"
	cfg.Repos = []store.RepoConfig{{Name: "ORG/APP"}}
	s.RepoPath = "/work/app"
	got, err = resolveRunPreview(cfg, s)
	if err != nil || got.Model.Value != "local" || got.Plan.Value != "groups" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestRunPreviewUsesCandidateIdentities(t *testing.T) {
	cfg := store.Config{Model: "global", Repos: []store.RepoConfig{{Name: "org/app", Model: "repo"}}, People: []store.PersonConfig{{Login: "alex", Effort: "high"}}}
	s := store.RunScope{RepoName: "org/app", Author: "@Alex", Repo: &store.RepoConfig{Model: "old"}, Person: &store.PersonConfig{Effort: "low"}}
	got, err := resolveRunPreview(cfg, s)
	if err != nil || got.Model.Value != "repo" || got.Effort.Value != "high" {
		t.Fatalf("%+v, %v", got, err)
	}
	got, err = resolveRunPreview(cfg, store.RunScope{})
	if err != nil || got.Model.Unknown != "previewRepo" || got.Effort.Unknown != "previewAuthor" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestRunPreviewDoesNotChoosePoolMember(t *testing.T) {
	pool := store.PoolConfig{Models: []string{"first", "p/second"}, Strategy: store.PoolStrategyRoundRobin}
	cfg := store.Config{
		Model: "@daily", Effort: "low", IdleTimeout: "3m",
		Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}},
		Pools:     map[string]store.PoolConfig{"daily": pool}, Models: map[string]store.ModelSettings{"second": {Effort: "high", IdleTimeout: "10s"}},
	}
	got, err := resolveRunPreview(cfg, store.RunScope{})
	if err != nil || got.Model.Value != "@daily" || got.Effort != (previewField{Unknown: "previewMember"}) || got.IdleTimeout != (previewField{Unknown: "previewMember"}) {
		t.Fatalf("%+v, %v", got, err)
	}
	pool.Effort, pool.IdleTimeout = "medium", "90s"
	cfg.Pools["daily"] = pool
	got, err = resolveRunPreview(cfg, store.RunScope{})
	if err != nil || got.Effort.Value != "medium" || got.IdleTimeout.Value != "1m30s" || got.Effort.Source != "pools[\"daily\"]" {
		t.Fatalf("%+v, %v", got, err)
	}
	got, err = resolveRunPreview(cfg, store.RunScope{Flags: store.RunFlags{Effort: "high"}})
	if err != nil || got.Effort.Source != "flag" || got.Effort.Value != "high" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestRunPreviewDraftFailureClearsPanelWithoutClient(t *testing.T) {
	cfg := store.Config{Model: "plain", Timeout: "12m"}
	m := &Model{cfgBase: cfg, cfgForm: newConfigForm(cfg), status: api.Status{Language: "en"}}
	v := ui.NewTester(func(c *ui.Context) { m.runPreviewPanel(c, lightPalette) }, 480, 750)
	if err := v.Click(m.Text("routeAllResults")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText("plain") {
		t.Fatal(v.Texts())
	}
	m.cfgForm.WatchTimeout = "0s"
	got, err := m.resolveRunPreview()
	var field *configFieldError
	if got != (runPreview{}) || !errors.As(err, &field) || field.field != "watch.job_timeout" {
		t.Fatalf("%+v, %v", got, err)
	}
	v.Frame()
	if v.HasText("plain") || !strings.Contains(strings.Join(v.Texts(), " "), "watch.job_timeout") {
		t.Fatal(v.Texts())
	}
	m.cfgForm.WatchTimeout = ""
	m.cfgForm.Routes = []store.RouteConfig{{Authors: []string{"@bob"}, Timeout: "bad"}}
	if got, err = m.resolveRunPreview(); got != (runPreview{}) || !errors.As(err, &field) || !strings.Contains(err.Error(), "routes[0].timeout") {
		t.Fatalf("%+v, %v", got, err)
	}
	if m.cfgDirty || !reflect.DeepEqual(m.cfgBase, cfg) {
		t.Fatal("preview modified settings")
	}
}

func TestRunPreviewKeyboardAndLocales(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		cfg := store.Config{Model: "plain", Language: lang, Routes: []store.RouteConfig{{Authors: []string{"@alex"}, Model: "personal"}}}
		m := &Model{cfgBase: cfg, cfgForm: newConfigForm(cfg), status: api.Status{Language: lang}}
		v := ui.NewTester(func(c *ui.Context) { m.runPreviewPanel(c, lightPalette) }, 480, 750)
		v.Key(0, ui.KeyTab)
		v.Key(0, ui.KeyTab)
		v.Type("org/app")
		v.Key(0, ui.KeyTab)
		v.Type("alex")
		v.Frame()
		if !v.HasText("personal") || v.HasText("45m0s") {
			t.Fatal(v.Texts())
		}
		if err := v.Click(m.Text("routeAllResults")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.runPreviewRepo != "org/app" || m.runPreviewAuthor != "alex" || !v.HasText("personal") || !v.HasText("6") || !v.HasText("45m0s") || m.cfgDirty {
			t.Fatalf("%s: %q, %q, %q", lang, m.runPreviewRepo, m.runPreviewAuthor, v.Texts())
		}
	}
}

func TestRunPreviewRoleOnlyModelDoesNotInventFallback(t *testing.T) {
	cfg := store.Config{Timeout: "10m", Routes: []store.RouteConfig{{Authors: []string{"OWNER"}, Model: "owner-only"}}, Models: map[string]store.ModelSettings{"owner-only": {IdleTimeout: "1m"}, "_unconfigured_": {IdleTimeout: "10s"}}}
	s := store.RunScope{RepoName: "org/app", Author: "alex"}
	got, err := resolveRunPreview(cfg, s)
	if err != nil || got.Model != (previewField{Unknown: "previewRole"}) || got.IdleTimeout.Unknown != "previewRole" || got.Effort.Source != "default" || got.Timeout.Value != "10m0s" {
		t.Fatalf("%+v, %v", got, err)
	}
	s.AuthorAssociation = "NONE"
	if got, err = resolveRunPreview(cfg, s); err == nil || got != (runPreview{}) {
		t.Fatalf("%+v, %v", got, err)
	}
	s.AuthorAssociation = "OWNER"
	if got, err = resolveRunPreview(cfg, s); err != nil || got.Model.Value != "owner-only" || got.IdleTimeout.Value != "1m0s" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestRunPreviewExactRepoPatternsWithoutLocalPath(t *testing.T) {
	cfg := store.Config{Model: "global", Routes: []store.RouteConfig{
		{Repos: []string{"org/other"}, Model: "other", Effort: "low"},
		{Repos: []string{"org/*", "!org/Old"}, Model: "team", Effort: "high"},
	}}
	for _, repo := range []string{"org/app", "org/OLD", "org/Other", "else/app"} {
		s := store.RunScope{RepoName: repo}
		run, err := store.ResolveRunFor(cfg, s)
		if err != nil {
			t.Fatal(err)
		}
		got, err := resolveRunPreview(cfg, s)
		if err != nil || got.Model != (previewField{Value: run.Model, Source: run.ModelExplain}) || got.Effort != (previewField{Value: run.Effort, Source: run.EffortSource}) {
			t.Fatalf("%s: %+v, %v; want %+v", repo, got, err, run)
		}
	}
	for _, pat := range []string{"/work/app", "./work", "../app", "~/repo", "C:\\work\\app", "\\\\server\\share", "!/work/app"} {
		if got := uncertainRoute(store.RouteConfig{Repos: []string{pat}}, store.RunScope{RepoName: "org/app"}); got != "previewPath" {
			t.Errorf("%s: got %q, want previewPath", pat, got)
		}
	}
}

func TestRunPreviewRebindsPointerIdentitiesAndIndices(t *testing.T) {
	cfg := store.Config{
		Model:  "global",
		Repos:  []store.RepoConfig{{Name: "org/other"}, {Name: " Org/App ", Model: "repo"}},
		People: []store.PersonConfig{{Login: "bob"}, {Login: " @Alex ", Effort: "high"}},
	}
	old := store.RunScope{
		Repo: &store.RepoConfig{Name: " org/app ", Model: "stale"}, RepoIndex: -1, RepoPath: " /new/app ",
		Person: &store.PersonConfig{Login: " @alex ", Effort: "low"}, PersonIndex: -1,
	}
	for _, s := range []store.RunScope{old, {RepoName: " org/app ", RepoPath: " /new/app ", Author: " @alex "}} {
		actual := previewScope(cfg, s)
		if actual.Repo != &cfg.Repos[1] || actual.RepoIndex != 1 || actual.Person != &cfg.People[1] || actual.PersonIndex != 1 || actual.RepoPath != "/new/app" || actual.Author != "alex" || actual.RepoName != "org/app" {
			t.Fatalf("unexpected binding: %+v", actual)
		}
		got, err := resolveRunPreview(cfg, s)
		if err != nil || got.Model.Value != "repo" || got.Effort.Value != "high" || !strings.HasPrefix(got.Model.Source, "repos[1]") || !strings.HasPrefix(got.Effort.Source, "people[1]") {
			t.Fatalf("%+v, %v", got, err)
		}
	}
	got, err := resolveRunPreview(store.Config{Model: "global"}, old)
	if err != nil || got.Model.Value != "global" || got.Effort.Source != "default" {
		t.Fatalf("removed overrides survived: %+v, %v", got, err)
	}
}

func TestRunPreviewRepoLevelOverridesAndMasking(t *testing.T) {
	cfg := store.Config{
		Model:       "global",
		Effort:      "low",
		Intensity:   store.IntensityLight,
		Plan:        "survey",
		Timeout:     "20m",
		IdleTimeout: "2m",
		Language:    "en",
		Repos: []store.RepoConfig{{
			Name:        "org/app",
			Model:       "repo-model",
			Effort:      "high",
			Intensity:   store.IntensityHeavy,
			Plan:        "groups",
			Timeout:     "10m",
			IdleTimeout: "5m",
			Language:    "ja",
		}},
	}
	got, err := resolveRunPreview(cfg, store.RunScope{RepoName: "org/app"})
	if err != nil {
		t.Fatal(err)
	}
	wantSrc := "repos[0] (org/app)"
	if got.Model != (previewField{Value: "repo-model", Source: wantSrc}) ||
		got.Effort != (previewField{Value: "high", Source: wantSrc}) ||
		got.Intensity != (previewField{Value: store.IntensityHeavy, Source: wantSrc}) ||
		got.Plan != (previewField{Value: "groups", Source: wantSrc}) ||
		got.Timeout != (previewField{Value: "10m0s", Source: wantSrc}) ||
		got.IdleTimeout != (previewField{Value: "5m0s", Source: wantSrc}) ||
		got.Language != (previewField{Value: "ja", Source: wantSrc}) {
		t.Fatalf("repo overrides not attributed: %+v", got)
	}

	// Without repo context, every repo-overridden field must be masked with previewRepo.
	masked, err := resolveRunPreview(cfg, store.RunScope{})
	if err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]previewField{
		"model":        masked.Model,
		"effort":       masked.Effort,
		"intensity":    masked.Intensity,
		"plan":         masked.Plan,
		"timeout":      masked.Timeout,
		"idle_timeout": masked.IdleTimeout,
		"language":     masked.Language,
	} {
		if f.Unknown != "previewRepo" {
			t.Errorf("%s not masked with previewRepo: %+v", name, f)
		}
	}

	// runPreviewRows includes review language.
	m := &Model{status: api.Status{Language: "en"}}
	rows := m.runPreviewRows(got)
	foundLang := false
	for _, r := range rows {
		if r.label == m.Text("runPreviewLanguage") && r.value == "ja" {
			foundLang = true
		}
	}
	if !foundLang {
		t.Fatalf("runPreviewRows missing language row: %+v", rows)
	}
}
