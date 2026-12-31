package store

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func scopeBool(v bool) *bool { return &v }

func TestOwnerConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"APPDATA", "XDG_CONFIG_HOME", "HOME"} {
		t.Setenv(key, dir)
	}
	cfg := DefaultConfig()
	cfg.Owners = []OwnerConfig{{Name: "Acme", IncludeForks: scopeBool(false), AutoReview: scopeBool(true), AutoPost: scopeBool(false), Model: "fast", TokensPerDay: 500, GeneratedGlobs: []string{"build/**"}}}
	cfg.Repos = []RepoConfig{{Name: "acme/app", AutoReview: scopeBool(false)}}
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	data, err := ReadConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if unknown, err := UnknownConfigKeys(data); err != nil || len(unknown) > 0 {
		t.Fatalf("%v %v", unknown, err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	o := FindOwner(got, " ACME/app ")
	if o == nil || o != FindOwner(got, "acme") || !EqualOwnerConfig(*o, cfg.Owners[0]) || len(got.Watch.Owners) != 0 || !EqualRepoConfig(got.Repos[0], cfg.Repos[0]) {
		t.Fatalf("owners=%+v repos=%+v", got.Owners, got.Repos)
	}
	clone := CloneOwners(got.Owners)
	*clone[0].IncludeForks = true
	*clone[0].AutoReview = false
	*clone[0].AutoPost = true
	clone[0].GeneratedGlobs[0] = "other"
	if !EqualOwnerConfig(*o, cfg.Owners[0]) || EqualOwnerConfig(*o, clone[0]) {
		t.Fatal("clone aliases original")
	}
	if !got.Repos[0].HasReviewOverrides() || !o.HasReviewOverrides() {
		t.Fatal("explicit false lost")
	}
}

func TestOwnerValidation(t *testing.T) {
	for _, o := range []OwnerConfig{
		{}, {Name: "@acme"}, {Name: "acme/app"}, {Name: " acme"}, {Name: "acme", Model: " x"},
		{Name: "acme", Effort: "invalid"}, {Name: "acme", Intensity: "invalid"}, {Name: "acme", Plan: "invalid"},
		{Name: "acme", Timeout: "bad"}, {Name: "acme", IdleTimeout: "bad"}, {Name: "acme", MaxLines: -1},
		{Name: "acme", TokensPerDay: -1}, {Name: "acme", Language: "invalid"}, {Name: "acme", InlineMinSeverity: "bad"},
		{Name: "acme", GeneratedGlobs: []string{"["}},
	} {
		if err := validateConfig(Config{Owners: []OwnerConfig{o}}); err == nil || !strings.Contains(err.Error(), "owners[0]") {
			t.Errorf("%+v: %v", o, err)
		}
	}
	cfg := Config{Owners: []OwnerConfig{{Name: "acme"}, {Name: "Acme"}}}
	if validateConfig(cfg) == nil || FindOwner(cfg, "acme/app") != nil {
		t.Fatal("duplicate owner chosen")
	}
	cfg.Owners = cfg.Owners[:1]
	cfg.Owners[0].Model = "@missing"
	if err := ValidateModelTransition(Config{}, cfg); err == nil || !strings.Contains(err.Error(), "owners[0].model") {
		t.Fatalf("model transition: %v", err)
	}
	if FindOwner(cfg, "acme/app/extra") != nil || EffectiveRepo(cfg, "acme") != nil || FindOwner(cfg, "acme/") != nil {
		t.Fatal("invalid repository matched")
	}
}

func TestOwnerReviewResolution(t *testing.T) {
	cfg := DefaultConfig()
	cfg.GeneratedGlobs = []string{"global"}
	cfg.Model = "global"
	cfg.Owners = []OwnerConfig{{Name: "acme", Model: "team", Effort: "high", Plan: "groups", Intensity: "heavy", Language: "ja", Timeout: "7m", IdleTimeout: "3m", MaxLines: 123, InlineMinSeverity: "error", TokensPerDay: 500, AutoPost: scopeBool(true), AutoReview: scopeBool(false), GeneratedGlobs: []string{"owner"}}}
	cfg.Repos = []RepoConfig{{Name: "acme/app", Language: "ja", TokensPerDay: 20, GeneratedGlobs: []string{"app"}}}
	person := &PersonConfig{Login: "author", Model: "personal", Effort: "low"}
	for _, name := range []string{"acme/new", "acme/app"} {
		r := EffectiveRepo(cfg, name)
		if r == nil || r.Name != name || r.Model != "team" || r.Watch || r.MaxLines != 123 || *r.AutoReview || !*r.AutoPost {
			t.Fatalf("effective %+v", r)
		}
		want := []string{"global", "owner"}
		if name == "acme/app" {
			want = append(want, "app")
			if r.TokensPerDay != 20 {
				t.Fatal("repo limit lost")
			}
		} else if r.TokensPerDay != 0 {
			t.Fatal("shared budget copied")
		}
		if globs := GeneratedGlobsFor(cfg, r); !slices.Equal(globs, want) {
			t.Fatalf("globs %v", globs)
		}
		*r.AutoPost = false
		r.GeneratedGlobs[0] = "changed"
		if !*cfg.Owners[0].AutoPost || cfg.Owners[0].GeneratedGlobs[0] != "owner" {
			t.Fatal("snapshot aliases config")
		}
		for _, repo := range []*RepoConfig{nil, FindRepo(cfg, name), EffectiveRepo(cfg, name)} {
			run, err := ResolveRunFor(cfg, RunScope{RepoName: name, Repo: repo, Person: person})
			if err != nil || run.Model != "team" || run.Effort != "high" || run.Plan != "groups" || run.Intensity != "heavy" || run.Language != "ja" || run.IdleTimeout != 3*time.Minute || run.Timeout != 7*time.Minute || run.MaxLines != 123 || run.InlineMinSeverity != "error" {
				t.Fatalf("run %+v %v", run, err)
			}
			got := explainMap(t, cfg, ExplainScope{RepoName: name, Repo: repo, Person: person})
			for _, key := range []string{"model", "effort", "plan", "intensity", "timeout", "idle_timeout", "max_lines", "inline_min_severity", "review.decision", "repo.auto_review", "review.auto_post", "repo.auto_post", "owner.tokens_per_day"} {
				if !strings.HasPrefix(got[key].Source, "owners[0]") {
					t.Errorf("%s: %s %+v", name, key, got[key])
				}
			}
			if name == "acme/app" && (!strings.HasPrefix(got["language"].Source, "repos[0]") || got["generated_globs"].Source != "config+owner+repo") {
				t.Errorf("sources %+v %+v", got["language"], got["generated_globs"])
			}
		}
	}
	if DraftInlineMinSeverity(Draft{Owner: "acme", Repo: "new"}, cfg) != "error" {
		t.Fatal("missing owner severity")
	}
	cfg.Repos[0].Model = "repo"
	cfg.Repos[0].InlineMinSeverity = "info"
	cfg.Routes = []RouteConfig{{Model: "rule", Authors: []string{"author"}}}
	for _, tc := range []struct{ author, flag, want string }{{"other", "", "repo"}, {"author", "", "rule"}, {"author", "flag", "flag"}} {
		run, err := ResolveRunFor(cfg, RunScope{RepoName: "acme/app", Author: tc.author, Flags: RunFlags{Model: tc.flag}})
		if err != nil || run.Model != tc.want || run.InlineMinSeverity != "info" {
			t.Errorf("%+v %v", run, err)
		}
	}
}

func TestScopedReviewRules(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Owners = []OwnerConfig{{Name: "acme", AutoReview: scopeBool(false), AutoPost: scopeBool(true)}}
	cfg.Repos = []RepoConfig{{Name: "acme/app", AutoReview: scopeBool(true), AutoPost: scopeBool(false)}}
	ctx := RouteContext{RepoName: "acme/new", Author: "author", Me: "author"}
	if d := EvaluateReviewRulesFor(cfg, ctx); d.Action != RouteActionSkip {
		t.Fatalf("owner %+v", d)
	}
	ctx.RepoName = "acme/app"
	ctx.Me = "reviewer"
	if d := EvaluateReviewRulesFor(cfg, ctx); d.Action != RouteActionReview || cfg.EffectiveAutoPost(ctx.RepoName) {
		t.Fatalf("repo %+v", d)
	}
	cfg.Routes = append([]RouteConfig{{Who: []string{"requested"}, Action: RouteActionSkip, AutoPost: scopeBool(true)}}, cfg.Routes...)
	if d := EvaluateReviewRulesFor(cfg, ctx); d.State != RuleEvalReviewersUnknown {
		t.Fatalf("unknown %+v", d)
	}
	ctx.ReviewersKnown = true
	ctx.RequestedReviewers = []string{"reviewer"}
	if d := EvaluateReviewRulesFor(cfg, ctx); d.Action != RouteActionSkip || d.Index != 0 {
		t.Fatalf("explicit %+v", d)
	}
	if post, src := cfg.EffectiveAutoPostFor(ctx); !post || !strings.HasPrefix(src, "routes[0]") {
		t.Fatalf("post %v %s", post, src)
	}
	if !EqualRouteConfig(cfg.Routes[1], DefaultRoutes()[0]) {
		t.Fatal("mutated rules")
	}
	cfg.Watch.Who = "requested"
	ctx.RepoName = "acme/new"
	cfg.Routes = nil
	if d := EvaluateReviewRulesFor(cfg, ctx); d.Action != RouteActionSkip {
		t.Fatalf("legacy %+v", d)
	}
	ctx.RepoName = "other/app"
	if !slices.EqualFunc(EffectiveRoutesFor(cfg, ctx.RepoName), EffectiveRoutes(cfg), EqualRouteConfig) {
		t.Fatal("unrelated repo changed")
	}
}

func TestOwnerAutoPostSafety(t *testing.T) {
	cfg := Config{Owners: []OwnerConfig{{Name: "acme", AutoPost: scopeBool(true), AutoReview: scopeBool(true)}}}
	if !cfg.AnyAutoPostEnabled() || !AutoPostMayExpand(Config{}, cfg) || AutoPostMayExpand(cfg, cfg) {
		t.Fatal("owner expansion")
	}
	stopped := cfg
	if !stopped.DisableAllAutoPost() || stopped.AnyAutoPostEnabled() || !cfg.AnyAutoPostEnabled() || !IsAutoPostStop(cfg, stopped) {
		t.Fatal("stop all")
	}
	for _, base := range []Config{
		{Owners: []OwnerConfig{{Name: "acme", AutoPost: scopeBool(false)}}},
		{Owners: []OwnerConfig{{Name: "acme", AutoPost: scopeBool(true), AutoReview: scopeBool(false)}}},
		{Owners: cfg.Owners, Repos: []RepoConfig{{Name: "acme/app", AutoPost: scopeBool(false)}}},
		{Owners: cfg.Owners, Routes: []RouteConfig{{Action: RouteActionReview, AutoPost: scopeBool(false)}}},
	} {
		if !AutoPostMayExpand(base, cfg) {
			t.Fatalf("missed expansion %+v", base)
		}
	}
}

func TestConflictingReposKeepOwnerDefaults(t *testing.T) {
	cfg := Config{Owners: []OwnerConfig{{Name: "acme", MaxLines: 120, InlineMinSeverity: "error"}}, Repos: []RepoConfig{{Name: "acme/app", MaxLines: 1}, {Name: "ACME/App", MaxLines: 2}}}
	got := EffectiveRepo(cfg, "acme/app")
	if got == nil || got.MaxLines != 120 || got.InlineMinSeverity != "error" || FindRepo(cfg, "acme/app") != nil {
		t.Fatalf("effective repo: %+v", got)
	}
}
