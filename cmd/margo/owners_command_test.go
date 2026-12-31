package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func scopedCLI(t *testing.T, args ...string) string {
	t.Helper()
	var code int
	out, stderr := captureOutput(t, func() { code = run(args) })
	if code != 0 {
		t.Fatalf("%v: exit %d: %s", args, code, stderr)
	}
	return out
}

func TestOwnersCLIInheritance(t *testing.T) {
	isolateModelsTest(t)
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Watch.Owners = []string{"acme"}
	cfg.Routes = []store.RouteConfig{{Name: "skip docs", Repos: []string{"acme/docs"}, Action: store.RouteActionSkip}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	scopedCLI(t, "owners", "set", "--include-forks", "off", "acme", "--auto-review", "on", "--auto-post", "off", "--tokens-per-day", "2M", "--model", "second/model-b", "--max-lines", "100", "--language", "ja", "--effort", "high", "--plan", "groups", "--timeout", "20m", "--idle-timeout", "3m", "--inline-min-severity", "error")
	scopedCLI(t, "owners", "set", "ACME", "--intensity", "heavy")
	out := scopedCLI(t, "owners", "--json")
	var list struct{ Owners []store.OwnerConfig }
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Owners) != 1 {
		t.Fatal(out)
	}
	o := list.Owners[0]
	if o.Name != "acme" || o.IncludeForks == nil || *o.IncludeForks || o.AutoReview == nil || !*o.AutoReview || o.AutoPost == nil || *o.AutoPost || o.TokensPerDay != 2000000 || o.Language != "ja" || o.Model != "second/model-b" || o.MaxLines != 100 || o.Intensity != "heavy" || o.Effort != "high" || o.Plan != "groups" || o.Timeout != "20m" || o.IdleTimeout != "3m" || o.InlineMinSeverity != "error" {
		t.Fatal(out)
	}
	if out := scopedCLI(t, "owners", "ls"); !strings.Contains(out, "auto_review=true") || !strings.Contains(out, "include_forks=false") {
		t.Fatal(out)
	}
	check := func(repo, key, value, source string) {
		t.Helper()
		out := scopedCLI(t, "config", "explain", "--repo", repo, "--json")
		var result struct{ Settings []store.EffectiveSetting }
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		for _, s := range result.Settings {
			if s.Key == key {
				if s.Value != value || !strings.HasPrefix(s.Source, source) {
					t.Fatalf("%s %s: got %+v, want %s from %s", repo, key, s, value, source)
				}
				return
			}
		}
		t.Fatalf("missing %s in %s", key, out)
	}
	check("acme/docs", "review.decision", "skip", "routes[0]")
	check("acme/app", "review.decision", "review", "owners[0]")
	check("acme/app", "model", "second/model-b", "owners[0]")
	check("acme/app", "owner.tokens_per_day", "2000000", "owners[0]")
	check("acme/app", "repo.tokens_per_day", "unlimited", "default")
	scopedCLI(t, "repos", "set", "acme/app", "--auto-review", "off", "--auto-post", "on", "--max-lines", "500")
	check("acme/app", "review.decision", "skip", "repos[0]")
	check("acme/app", "repo.auto_post", "true", "repos[0]")
	scopedCLI(t, "repos", "set", "acme/app", "--auto-review", "inherit", "--auto-post", "default")
	check("acme/app", "repo.auto_review", "true", "owners[0]")
	check("acme/app", "repo.auto_post", "false", "owners[0]")
	scopedCLI(t, "owners", "set", "acme", "--include-forks", "inherit", "--auto-review", "default")
	if out := scopedCLI(t, "owners", "list"); strings.Contains(out, "include_forks") || strings.Contains(out, "auto_review") {
		t.Fatal(out)
	}
	scopedCLI(t, "owners", "clear", "Acme")
	cfg, err = store.LoadConfig()
	if err != nil || len(cfg.Owners) != 0 || !cfg.Watch.HasOwner("acme") || len(cfg.Repos) != 1 || cfg.Repos[0].MaxLines != 500 {
		t.Fatalf("clear modified unrelated settings: %v %+v %+v", err, cfg.Owners, cfg.Repos)
	}
}

func TestOwnersExplainLocalCheckout(t *testing.T) {
	isolateModelsTest(t)
	dir := initRepoWithRemote(t, "https://github.com/acme/app.git")
	scopedCLI(t, "owners", "set", "acme", "--auto-review", "off", "--language", "ja")
	for _, overridden := range []bool{false, true} {
		if overridden {
			scopedCLI(t, "repos", "set", "acme/app", "--auto-review", "on")
		}
		local := scopedCLI(t, "config", "explain", "--path", dir, "--json")
		named := scopedCLI(t, "config", "explain", "--repo", "acme/app", "--json")
		if local != named || !strings.Contains(local, "owners[0]") {
			t.Fatalf("explain mismatch for override=%t: path %s, repo %s", overridden, local, named)
		}
	}
}

func TestOwnersCLIInvalidEdits(t *testing.T) {
	isolateModelsTest(t)
	before := scopedCLI(t, "owners", "list", "--json")
	for _, args := range [][]string{
		{"owners", "set", "acme/app", "--auto-review", "on"},
		{"owners", "set", "acme", "--watch", "include"},
		{"owners", "set", "acme", "--include-forks", "maybe"},
		{"owners", "set", "acme", "--auto-post", "on", "--auto-review", "invalid"},
		{"owners", "clear", "acme/app"},
		{"repos", "set", "acme/app", "--auto-review", "maybe"},
		{"repos", "set", "acme/app", "--include-forks", "on"},
	} {
		var code int
		captureOutput(t, func() { code = run(args) })
		if code != 2 {
			t.Errorf("%v returned %d", args, code)
		}
	}
	if got := scopedCLI(t, "owners", "list", "--json"); got != before {
		t.Fatalf("invalid edit persisted: %s", got)
	}
}

func TestOwnersCLIEmptyInheritance(t *testing.T) {
	isolateModelsTest(t)
	for _, mode := range []string{"inherit", "off", "default"} {
		scopedCLI(t, "owners", "set", "acme", "--include-forks", mode, "--auto-review", "inherit")
		cfg, err := store.LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if (store.FindOwner(cfg, "acme") != nil) != (mode == "off") {
			t.Fatalf("mode %s, owners %+v", mode, cfg.Owners)
		}
	}
}
