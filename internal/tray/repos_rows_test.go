package tray

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoRowsEffectiveStateDedupeAndSort(t *testing.T) {
	form := configForm{
		WatchOwners: "klarkxy,acme",
		Repos: []store.RepoConfig{
			{Name: "other/explicit", WatchMode: store.RepoWatchInclude},
			{Name: "acme/inherited"},
			{Name: "other/not-matched"},
			{Name: "acme/excluded", WatchMode: store.RepoWatchExclude},
			{Name: "Klarkxy/Configured"},
		},
	}
	discovered := []string{"other/unconfigured", "klarkxy/discovered", "klarkxy/configured", "other/explicit", "acme/inherited"}
	rows := repoRows(form, discovered)
	if len(rows) != 7 {
		t.Fatalf("rows = %#v, want 7 deduplicated rows", rows)
	}
	wantNames := []string{
		"acme/excluded",
		"acme/inherited",
		"Klarkxy/Configured",
		"klarkxy/discovered",
		"other/explicit",
		"other/not-matched",
		"other/unconfigured",
	}
	byName := map[string]repoRow{}
	for i, row := range rows {
		if row.Name != wantNames[i] {
			t.Fatalf("rows[%d] = %s, want %s (all rows %#v)", i, row.Name, wantNames[i], rows)
		}
		byName[row.Name] = row
	}
	for name, want := range map[string]struct {
		status  repoRowStatus
		watched bool
		index   int
	}{
		"other/explicit":     {repoRowWatchedAlways, true, 0},
		"acme/inherited":     {repoRowWatchedByOwner, true, 1},
		"other/not-matched":  {repoRowNotMatched, false, 2},
		"acme/excluded":      {repoRowExcluded, false, 3},
		"Klarkxy/Configured": {repoRowWatchedByOwner, true, 4},
		"klarkxy/discovered": {repoRowWatchedByOwner, true, -1},
		"other/unconfigured": {repoRowWatchedByOwner, true, -1},
	} {
		row, ok := byName[name]
		if !ok {
			t.Fatalf("missing row %s in %#v", name, rows)
		}
		if row.Status != want.status || row.Watched != want.watched || row.Index != want.index {
			t.Errorf("%s = status %s watched %v index %d, want %s/%v/%d", name, row.Status, row.Watched, row.Index, want.status, want.watched, want.index)
		}
	}
}

func reposPageEffectiveFixture(t *testing.T) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Repos = nil
	view := testPRView("klarkxy/ds-dot", 7)
	f := &fakeClient{
		status: api.Status{Language: "en", WatchedRepos: []string{"klarkxy/ds-dot"}},
		cfg:    cfg,
		hasCfg: true,
		prs:    []engine.PRView{view},
	}
	m := NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m, f
}

func waitForRepoConfigSave(t *testing.T, redraw <-chan struct{}) {
	t.Helper()
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("repository config save did not finish")
	}
}

func testerHasPlaceholder(view *ui.Tester, placeholder string) bool {
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleTextField && a.Placeholder == placeholder {
			return true
		}
	}
	return false
}

func TestReposPageShowsEffectiveDiscoveredStateAndMaterializesExclude(t *testing.T) {
	m, f := reposPageEffectiveFixture(t)
	tester := ui.NewTester(m.View, 1180, 760)
	if !tester.HasText("klarkxy/ds-dot") || !tester.HasText(fmt.Sprintf(m.Text("repoStatusOwner"), "klarkxy")) {
		t.Fatalf("effective owner-discovered row missing: %q", tester.Texts())
	}
	if tester.HasText(m.Text("emptyRepos")) || exactTextCount(tester.Texts(), "Detected repos") != 0 || exactTextCount(tester.Texts(), "Watch") != 0 {
		t.Fatalf("old empty/discovered-repo UI still renders: %q", tester.Texts())
	}
	if tester.HasText(m.Text("repoRemoveSettings")) {
		t.Fatalf("unconfigured row exposes remove settings: %q", tester.Texts())
	}
	if !tester.HasText(fmt.Sprintf(m.Text("repoListCount"), 1, 1)) || tester.HasText(m.Text("cfgOwnersHint")) {
		t.Fatalf("repository list should show count and keep owner fields in scope: %q", tester.Texts())
	}
	if err := tester.Click(m.Text("repoDiscoveryTab")); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if !tester.HasText(m.Text("cfgOwners")) || !tester.HasText(m.Text("cfgOwnersHint")) {
		t.Fatalf("owner field missing: %q", tester.Texts())
	}
	var listTab *ui.AccessInfo
	for _, a := range tester.AccessAll() {
		if a.Role == ui.RoleTab && a.Name == m.Text("repoListTab") && (listTab == nil || a.Bounds.Y > listTab.Bounds.Y) {
			copy := a
			listTab = &copy
		}
	}
	if listTab == nil {
		t.Fatalf("repository list tab missing: %q", tester.Texts())
	}
	tester.ClickAt(listTab.Bounds.X+listTab.Bounds.W/2, listTab.Bounds.Y+listTab.Bounds.H/2)
	tester.Frame()
	if testerHasPlaceholder(tester, "owner/repo") {
		t.Fatalf("manual repository form should start collapsed: %q", tester.Texts())
	}
	if err := tester.Click(m.Text("manualAddToggle")); err != nil {
		t.Fatalf("open manual repository form: %v in %q", err, tester.Texts())
	}
	if !testerHasPlaceholder(tester, "owner/repo") {
		t.Fatalf("manual repository form did not open: %q", tester.Texts())
	}
	if err := tester.Click(m.Text("cancel")); err != nil {
		t.Fatalf("close manual repository form: %v", err)
	}
	if len(m.cfgForm.Repos) != 0 {
		t.Fatalf("fixture unexpectedly configured: %#v", m.cfgForm.Repos)
	}
	redraw := make(chan struct{}, 2)
	m.Redraw = func() {
		select {
		case redraw <- struct{}{}:
		default:
		}
	}
	if err := tester.Click("klarkxy/ds-dot"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if err := tester.Click(m.Text("repoWatchExclude")); err != nil {
		t.Fatalf("click never review: %v", err)
	}
	if len(f.cfg.Repos) != 0 {
		t.Fatal("excluding repository saved without applying")
	}
	clickConfigApply(t, m, tester)
	waitForRepoConfigSave(t, redraw)
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].Name != "klarkxy/ds-dot" || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchExclude {
		t.Fatalf("exclude did not materialize exclude config: %#v", m.cfgForm.Repos)
	}
	if len(f.cfg.Repos) != 1 || f.cfg.Repos[0].Name != "klarkxy/ds-dot" || f.cfg.Repos[0].EffectiveWatchMode() != store.RepoWatchExclude {
		t.Fatalf("exclude materialization was not saved: %#v", f.cfg.Repos)
	}
}
