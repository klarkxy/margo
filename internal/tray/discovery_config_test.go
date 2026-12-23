package tray

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscovery_T06ChooseEachField(t *testing.T) {
	cfg := store.Config{Repos: []store.RepoConfig{{Name: " A/R ", Effort: "high", Watch: true}, {Name: "a/r", Model: "test", WatchMode: "exclude"}}}
	m := NewModel(&fakeClient{})
	m.cfgForm = newConfigForm(cfg)
	m.resolveRepoConflict([]int{0, 1}, repoChoices{Name: 2, Model: 2, Effort: 1, Mode: 2})
	got := m.cfgForm.Repos
	if len(got) != 1 || !store.EqualRepoConfig(got[0], store.RepoConfig{Name: "a/r", Model: "test", Effort: "high", WatchMode: "exclude"}) || len(cfg.Repos) != 2 || cfg.Repos[0].Model != "" {
		t.Fatal(got)
	}
}

func TestDiscovery_T07EditExistingRepo(t *testing.T) {
	cfg := store.Config{Repos: []store.RepoConfig{{Name: " Acme/R ", Model: "mod", Effort: "high"}}, Watch: store.WatchConfig{Owners: []string{"acme"}}}
	m := NewModel(&fakeClient{})
	m.cfgForm = newConfigForm(cfg)
	m.cfgForm.NewRepoName = " acme/r "
	if err := m.addRepoDraft(); err != nil || len(m.cfgForm.Repos) != 1 || m.repoQuery != "acme/r" || m.cfgDirty {
		t.Fatal(m.cfgForm, err)
	}
	r := &m.cfgForm.Repos[0]
	for _, mode := range []int{0, 1, 0, 1} {
		m.applyRepoWatchMode(r, mode)
		if r.Model != "mod" || r.Effort != "high" || r.Watch != (mode == 0) {
			t.Fatal(*r)
		}
	}
	m.cfgForm = newConfigForm(cfg)
	if !store.EqualRepoConfig(m.cfgForm.Repos[0], cfg.Repos[0]) || cfg.Repos[0].Watch {
		t.Fatal("staging wrote to original")
	}
}

func TestDiscovery_T09OwnersAndRoleRoundTrip(t *testing.T) {
	owners, dupes, err := parseWatchOwners(" klarkxy，acme\r\n ACME ")
	if err != nil || !slices.Equal(owners, []string{"klarkxy", "acme"}) || !slices.Equal(dupes, []string{"ACME"}) {
		t.Fatal(owners, dupes, err)
	}
	for _, raw := range []string{"a,,b", "@a", "a b", "a/b", "https://github.com/a", ",a", "a,"} {
		if _, _, err := parseWatchOwners(raw); err == nil {
			t.Fatal("accepted", raw)
		}
	}
	if got := splitCSV("a，b"); !slices.Equal(got, []string{"a，b"}) {
		t.Fatal("route parser changed", got)
	}
	for _, raw := range []string{`{}`, `{"authors":null}`, `{"authors":[]}`, `{"authors":["owner"]}`} {
		cfg := store.DefaultConfig()
		if err := json.Unmarshal([]byte(raw), &cfg.Watch); err != nil {
			t.Fatal(err)
		}
		f := newConfigForm(cfg)
		f.WatchOwners = "acme，klarkxy"
		next, err := f.toConfig(cfg)
		if err != nil || (cfg.Watch.Authors == nil) != (next.Watch.Authors == nil) || len(next.Watch.Authors) != len(cfg.Watch.Authors) || len(next.Watch.Owners) != 2 {
			t.Fatal(raw, next, err)
		}
		if !slices.Equal(next.Watch.Authors, cfg.Watch.Authors) {
			t.Fatalf("unrelated owner edit rewrote raw roles: %#v", next.Watch.Authors)
		}
		if len(next.Watch.Authors) > 0 {
			resolved, err := store.ResolveWatch(next)
			if err != nil || !slices.Equal(resolved.Authors, []string{"OWNER"}) {
				t.Fatalf("runtime roles=%#v, err=%v", resolved.Authors, err)
			}
		}
	}
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"a,b"}
	cfg.Watch.Authors = []string{" MEMBER "}
	f := newConfigForm(cfg)
	if _, err := f.toConfig(cfg); err == nil || !strings.Contains(err.Error(), "watch.owners[0]") {
		t.Fatal(err)
	}
	f.ConfirmOwnerRepair = true
	if _, err := f.toConfig(cfg); err == nil || !strings.Contains(err.Error(), "watch.authors[0]") {
		t.Fatal(err)
	}
	f.ConfirmRoleRepair = true
	if next, err := f.toConfig(cfg); err != nil || !slices.Equal(next.Watch.Authors, []string{"MEMBER"}) {
		t.Fatal(next, err)
	}
	f.WatchAuthors = "bogus"
	if _, err := f.toConfig(cfg); err == nil {
		t.Fatal("invalid role")
	}
}

func TestDiscovery_T10LegacyRowsWithoutPREvidence(t *testing.T) {
	watched := []string{"klarkxy/margo"}
	for i := 1; i < 22; i++ {
		watched = append(watched, fmt.Sprintf("klarkxy/r%d", i))
	}
	cfg := store.Config{Repos: []store.RepoConfig{{Name: " Klarkxy/Margo "}}}
	prs := []engine.PRView{testPRView(watched[1], 1), testPRView(watched[2], 2), testPRView(watched[3], 3)}
	for _, pulls := range [][]engine.PRView{prs, nil} {
		rows := legacyRepoRows(cfg, watched, pulls)
		if len(rows) != 22 || rows[0].Name != "Klarkxy/Margo" || rows[0].Observed != 0 || !rows[0].Watched {
			t.Fatal(rows)
		}
		m := NewModel(&fakeClient{})
		m.cfgForm = newConfigForm(cfg)
		view := ui.NewTester(func(c *ui.Context) { m.repositoryList(c, pal(c), rows) }, 1180, 760)
		if !view.HasText(m.Text("repoUnconfirmed")) || !view.HasText("Klarkxy/Margo") {
			t.Fatal(view.Texts())
		}
	}
	if got := legacyRepoRows(cfg, nil, prs); len(got) != 1 || got[0].Watched {
		t.Fatal(got)
	}
}
