package tray

import (
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoAdvancedValuesAndOrigins(t *testing.T) {
	const name = "org/app"
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			cfg := store.Config{
				Model: "global", MaxLines: 850,
				Repos: []store.RepoConfig{{Name: name, Effort: "medium", MaxLines: 42, TokensPerDay: 900, InlineMinSeverity: store.InlineMinSeverityError}},
			}
			cfg.Watch.Limits.TokensPerDay = 2000000
			m := &Model{cfgBase: cfg, cfgForm: newConfigForm(cfg), status: api.Status{Language: lang}}
			m.cfgForm.RepoTokenInputs = map[string]string{name: "0"}
			m.cfgForm.RepoMaxLinesInputs = map[string]string{name: "0"}
			v := m.repoAdvancedValues("Org/App")
			contains := func(got string, parts ...string) {
				t.Helper()
				for _, part := range parts {
					if part == "" || !strings.Contains(got, part) {
						t.Fatalf("%q missing %q", got, part)
					}
				}
			}
			contains(v.Model, "global", m.Text("sourceGlobalDefault"))
			contains(v.Effort, m.Text("effortMed"), m.Text("sourceRepoShort"))
			contains(v.Language, m.Text("sourceBuiltinDefault"))
			contains(v.Budget, m.Text("repoAdvNoBudget"), "2M")
			contains(v.MaxLines, "850", m.Text("sourceGlobalDefault"))
			contains(v.Inline, m.Text("severityError"), m.Text("sourceRepoShort"), m.Text("repoAdvInlineHint"))
			contains(v.ModelSummary, "global", "1")
			contains(v.InlineSummary, "1")
			contains(v.ResourceSummary, "850", "2M")
			m.cfgForm.Model = "changed"
			m.cfgForm.RepoTokenInputs[name] = "garbage"
			v = m.repoAdvancedValues(name)
			if v.FullModel != "changed" || v.Budget != m.Text("repoAdvUnavailable") || m.cfgDirty || m.cfgForm.RepoTokenInputs[name] != "garbage" {
				t.Fatalf("invalid budget affected unrelated values or draft: %+v", v)
			}
			m.cfgForm.Repos[0].Model = "local"
			m.cfgForm.Model = "new-global"
			if got := m.repoAdvancedValues(name).FullModel; got != "local" {
				t.Fatalf("global change replaced local model: %q", got)
			}
			m.cfgForm.Routes = []store.RouteConfig{
				{Name: "team", Repos: []string{"org/*"}, Model: "team-model"},
				{Authors: []string{"OWNER"}, Model: "other", Plan: "groups"},
			}
			v = m.repoAdvancedValues(name)
			contains(v.Model, "team-model", "team")
			if v.Plan != m.Text("previewRole") || v.FullModel != "team-model" {
				t.Fatalf("role-dependent rule: %+v", v)
			}
			m.cfgForm.Routes = nil
			m.cfgForm.Repos[0].Model = ""
			m.cfgForm.People = []store.PersonConfig{{Login: "alex", Model: "personal"}}
			if v = m.repoAdvancedValues(name); v.Model != m.Text("previewAuthor") || v.FullModel != "" {
				t.Fatalf("missing author: %+v", v)
			}
			m.cfgForm.People = nil
			m.cfgForm.Model = "@daily"
			m.cfgForm.Pools = map[string]store.PoolConfig{"daily": {Models: []string{"first", "second"}, Strategy: store.PoolStrategyRoundRobin}}
			m.cfgForm.Models = map[string]store.ModelSettings{"second": {IdleTimeout: "10s"}}
			if v = m.repoAdvancedValues(name); v.FullModel != "@daily" || v.IdleTimeout != m.Text("previewMember") {
				t.Fatalf("pool selection: %+v", v)
			}
			m.cfgForm.Providers = []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}, {Name: "q", BaseURL: "https://q.example/v1"}}
			for _, path := range []string{"p/shared", "q/shared"} {
				m.cfgForm.Model = path
				v = m.repoAdvancedValues(name)
				contains(v.Model, path)
				contains(v.ModelSummary, "shared")
				if v.FullModel != path {
					t.Fatalf("copy path = %q, want %q", v.FullModel, path)
				}
			}
			m.cfgForm.Repos[0].Timeout = "invalid"
			if v = m.repoAdvancedValues(name); v.Timeout != m.Text("repoAdvUnavailable") {
				t.Fatalf("invalid timeout: %+v", v)
			}
		})
	}
}

func TestRepoAdvancedPartialDraft(t *testing.T) {
	const name = "org/app"
	cfg := store.DefaultConfig()
	cfg.Model = ""
	cfg.Repos = []store.RepoConfig{{Name: name, Language: "ja", Plan: "groups", Timeout: "12m", MaxLines: 42, TokensPerDay: 900}, {Name: "org/other", IdleTimeout: "bad"}}
	m := &Model{cfgBase: cfg, cfgForm: newConfigForm(cfg), status: api.Status{Language: "en"}}
	v := m.repoAdvancedValues(name)
	if v.FullModel != "" || v.Model != m.Text("repoAdvNoModel") || !strings.Contains(v.Language, "日本語") || !strings.Contains(v.Timeout, "12m") || !strings.Contains(v.Plan, m.Text("sourceRepoShort")) {
		t.Fatalf("missing model hid resolved values: %+v", v)
	}
	f := &m.cfgForm
	f.Model = "review"
	f.Repos[0].Timeout = "10"
	f.Concurrency = "bad"
	partial := m.repoAdvancedValues(name)
	if partial.FullModel != "review" || partial.Timeout != m.Text("repoAdvUnavailable") || partial.Language != v.Language || partial.Plan != v.Plan || partial.Budget != v.Budget || partial.MaxLines != v.MaxLines || partial.Inline != v.Inline {
		t.Fatalf("partial draft hid unrelated settings: %+v", partial)
	}
	f.RepoTokenInputs = map[string]string{name: "5x"}
	f.RepoMaxLinesInputs = map[string]string{name: "-8"}
	if got := m.repoAdvancedValues(name).ResourceSummary; !strings.Contains(got, fmt.Sprintf(m.Text("repoAdvCount"), 3)) {
		t.Fatal(got)
	}
	if f.Repos[0].Timeout != "10" || f.Repos[1].IdleTimeout != "bad" {
		t.Fatal("preview changed draft")
	}
}
