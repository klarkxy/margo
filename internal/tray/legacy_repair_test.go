package tray

import (
	"fmt"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestLegacyRepoNameRepair(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  string
		warning string
	}{
		{"rename", "acme/service", ""},
		{"invalid", "still-wrong", "repoNameInvalid"},
		{"collision", "OTHER/Used", "repoRenameTaken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := store.DefaultConfig()
			original := store.RepoConfig{Name: "bad-name", Path: "/repos/service", Model: "custom", Effort: "high", Watch: true}
			cfg.Repos = []store.RepoConfig{{Name: "other/used"}, original, {Path: "/local"}}
			m, f := phaseBFixture(t, cfg)
			m.SetActivePage(PageRepos)
			m.repoQuery = "bad-name"
			v := ui.NewTester(m.View, 1164, 1050)
			clickTestFieldPlaceholder(t, v, "owner/repo")
			v.Type(tc.target)
			v.Frame()
			if m.cfgForm.Repos[1] != original || m.cfgBase.Repos[1] != original || f.saveCalls != 0 {
				t.Fatal("typing mutated saved settings")
			}
			if tc.warning != "" {
				if !v.HasText(m.Text(tc.warning)) || v.HasText(m.Text("repoRename")) {
					t.Fatalf("expected %s", tc.warning)
				}
				if _, err := m.cfgForm.toConfig(cfg); err == nil {
					t.Fatal("invalid repair bypassed strict write")
				}
				return
			}
			if err := v.Click(m.Text("repoRename")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			want := slices.Clone(cfg.Repos)
			want[1].Name = tc.target
			next, err := m.cfgForm.toConfig(cfg)
			if err != nil || !slices.Equal(next.Repos, want) || m.cfgBase.Repos[1] != original || !m.cfgDirty || f.saveCalls != 0 || v.HasText("bad-name") || !v.HasText(tc.target) {
				t.Fatalf("rename lost settings or exposed a stale row: %+v, %v", next.Repos, err)
			}
		})
	}
}

func TestLegacyRepoRepairAfterConflict(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "bad", Model: "keep", WatchMode: store.RepoWatchExclude}, {Name: "BAD", Path: "/from-second", Effort: "medium"}}
	m, f := phaseBFixture(t, cfg)
	m.SetActivePage(PageRepos)
	m.resolveRepoConflict([]int{0, 1}, repoChoices{Name: 1, Model: 1, Path: 2, Effort: 2, Mode: 1})
	if _, err := m.cfgForm.toConfig(cfg); err == nil {
		t.Fatal("invalid merged name should still block Apply")
	}
	v := ui.NewTester(m.View, 1040, 940)
	clickTestFieldPlaceholder(t, v, "owner/repo")
	v.Type("acme/repo")
	v.Frame()
	if err := v.Click(m.Text("repoRename")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	next, err := m.cfgForm.toConfig(cfg)
	want := store.RepoConfig{Name: "acme/repo", Model: "keep", WatchMode: store.RepoWatchExclude, Path: "/from-second", Effort: "medium"}
	if err != nil || len(next.Repos) != 1 || next.Repos[0] != want || f.saveCalls != 0 {
		t.Fatalf("lost selected fields: %+v, %v", next.Repos, err)
	}
}

func TestLegacyRoleRepairGate(t *testing.T) {
	cfg := store.DefaultConfig()
	// CONTRIBUTOR is a valid explicit role, not one of the defaults.
	cfg.Watch.Authors = []string{"FUTURE_ROLE", "CONTRIBUTOR"}
	m, f := phaseBFixture(t, cfg)
	m.SetActivePage(PageRepos)
	m.repoTab = reposScope
	v := ui.NewTester(m.View, 1164, 1100)
	click := func(label string) {
		t.Helper()
		if err := v.Click(label); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	if !v.HasText(fmt.Sprintf(m.Text("repoInvalidRole"), "FUTURE_ROLE")) || v.HasText(m.Text("repoConfirmRoles")) {
		t.Fatal("invalid mapping offered for confirmation")
	}
	click("FUTURE_ROLE")
	if _, err := m.cfgForm.toConfig(cfg); err == nil {
		t.Fatal("unconfirmed correction allowed")
	}
	click(m.Text("repoConfirmRoles"))
	next, err := m.cfgForm.toConfig(cfg)
	if err != nil || !slices.Equal(next.Watch.Authors, []string{"CONTRIBUTOR"}) {
		t.Fatalf("wrong role mapping: %v, %v", next.Watch.Authors, err)
	}
	click(m.Text("roleContrib"))
	if m.cfgForm.ConfirmRoleRepair || !v.HasText(m.Text("repoRolesEmpty")) {
		t.Fatal("chip change retained confirmation or hid explicit deny-all")
	}
	if _, err := m.cfgForm.toConfig(cfg); err == nil {
		t.Fatal("stale confirmation reused")
	}
	click(m.Text("repoConfirmRoles"))
	next, err = m.cfgForm.toConfig(cfg)
	if err != nil || next.Watch.Authors == nil || len(next.Watch.Authors) != 0 {
		t.Fatal("custom empty list reset to defaults")
	}
	click(m.Text("repoRolesDefault"))
	if m.cfgForm.ConfirmRoleRepair || !v.HasText(m.Text("repoConfirmRoles")) {
		t.Fatal("mode change retained confirmation")
	}
	click(m.Text("repoConfirmRoles"))
	next, err = m.cfgForm.toConfig(cfg)
	if err != nil || next.Watch.Authors != nil || f.saveCalls != 0 {
		t.Fatal("default roles were not explicitly staged")
	}
}

func TestLegacyDirtyRevertKeepsStrictSave(t *testing.T) {
	for name, setup := range map[string]func(*store.Config){
		"repo":      func(c *store.Config) { c.Repos = []store.RepoConfig{{Name: "broken", Watch: true}} },
		"duplicate": func(c *store.Config) { c.Repos = []store.RepoConfig{{Name: "a/r"}, {Name: "A/R"}} },
		"owner":     func(c *store.Config) { c.Watch.Owners = []string{"a,b"} },
		"role":      func(c *store.Config) { c.Watch.Authors = []string{" ROLE "} },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := store.DefaultConfig()
			setup(&cfg)
			m, f := phaseBFixture(t, cfg)
			m.cfgForm.NewRepoName = "pending/editor"
			before := m.cfgForm.WatchWhoIdx
			m.cfgForm.WatchWhoIdx = (before + 1) % len(whoValues)
			m.stageConfigEdit()
			if !m.cfgDirty {
				t.Fatal("ignored a real edit")
			}
			if _, err := m.cfgForm.toConfig(cfg); err == nil {
				t.Fatal("write allowed with unrepaired baseline")
			}
			m.cfgForm.WatchWhoIdx = before
			m.stageConfigEdit()
			if m.cfgDirty || m.cfgForm.NewRepoName != "pending/editor" || f.saveCalls != 0 {
				t.Fatal("legacy baseline prevented revert or lost unrelated typing")
			}
			if _, err := m.cfgForm.toConfig(cfg); err == nil {
				t.Fatal("clean UI must not mean a valid write")
			}
		})
	}
}

func TestLegacyPartialOwnersCoverPathsOnly(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "acme/r", WatchMode: store.RepoWatchInclude}}
	f := newConfigForm(cfg)
	for _, raw := range []string{"ACME,", "acme\n", "bad login，acme", "acme,@other"} {
		f.WatchOwners = raw
		if f.repoNeedsPath(cfg.Repos[0]) {
			t.Errorf("lost recognized owner in %q", raw)
		}
		if !f.repoNeedsPath(store.RepoConfig{Name: "other/r", Watch: true}) {
			t.Errorf("invalid token covered another owner in %q", raw)
		}
		if _, err := f.toConfig(cfg); err == nil {
			t.Errorf("partial owner list saved: %q", raw)
		}
	}
}
