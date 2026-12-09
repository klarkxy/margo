package tray

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func clickTestField(t *testing.T, view *ui.Tester) {
	t.Helper()
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleTextField {
			view.ClickAt(a.Bounds.X+a.Bounds.W/2, a.Bounds.Y+a.Bounds.H/2)
			return
		}
	}
	t.Fatal("text field missing")
}

func clickTestFieldPlaceholder(t *testing.T, view *ui.Tester, placeholder string) {
	t.Helper()
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleTextField && a.Placeholder == placeholder {
			view.ClickAt(a.Bounds.X+a.Bounds.W/2, a.Bounds.Y+a.Bounds.H/2)
			return
		}
	}
	t.Fatalf("text field with placeholder %q missing", placeholder)
}

func TestCfgFieldCommitsOnBlurAndEnterOnce(t *testing.T) {
	newHarness := func() (*Model, *string, *int, *ui.Tester) {
		m := NewModel(&fakeClient{})
		value := ""
		commits := 0
		view := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Padding(20).Gap(10).Children(func() {
				m.cfgField(c, "test.field", "Field", &value, "placeholder", func() { commits++ })
				dohnaButton(c, "outside", variantSecondary)
			})
		}, 500, 200)
		return m, &value, &commits, view
	}
	_, value, commits, view := newHarness()
	clickTestField(t, view)
	view.Type("abc")
	if *commits != 0 {
		t.Fatalf("save while focused: %d", *commits)
	}
	if err := view.Click("outside"); err != nil {
		t.Fatalf("blur field: %v", err)
	}
	if *commits != 1 || *value != "abc" {
		t.Fatalf("blur commits=%d value=%q, want one save", *commits, *value)
	}
	view.Frame()
	view.Frame()
	if *commits != 1 {
		t.Fatalf("commit repeated on later frames: %d", *commits)
	}

	_, _, commits, view = newHarness()
	clickTestField(t, view)
	view.Type("x")
	view.Key(0, ui.KeyEnter)
	if *commits != 1 {
		t.Fatalf("enter commits=%d, want 1", *commits)
	}
	if err := view.Click("outside"); err == nil && *commits != 1 {
		t.Fatalf("enter commit repeated on blur: %d", *commits)
	}
}

func settingsStep4Fixture(t *testing.T, autoPost bool) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = autoPost
	f := &fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m, f
}

func TestSettingsSaveStatusAndTopBarAutoPostNavigation(t *testing.T) {
	m, _ := settingsStep4Fixture(t, false)
	m.SetActivePage(PageConfig)
	view := ui.NewTester(m.View, 1180, 760)
	if view.HasText("Save Config ->") {
		t.Fatal("save button still rendered")
	}
	if view.HasText("Discard changes") {
		t.Fatal("discard rendered while clean")
	}
	m.cfgDirty = true
	view.Frame()
	if !view.HasText("Discard changes") {
		t.Fatal("discard missing while dirty")
	}
	if err := view.Click("Auto-post: off"); err != nil {
		t.Fatalf("auto-post pill: %v", err)
	}
	if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubPublish {
		t.Fatalf("pill navigation page=%d sub=%d", m.ActivePage(), m.ConfigSubPage())
	}

	m, _ = settingsStep4Fixture(t, true)
	view = ui.NewTester(m.View, 1180, 760)
	if !view.HasText("Auto-post: on") {
		t.Fatalf("enabled auto-post pill missing: %q", view.Texts())
	}
}

func TestAutoPostSwitchOnlyOnPublishSubpage(t *testing.T) {
	m, _ := settingsStep4Fixture(t, false)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	view := ui.NewTester(m.View, 1180, 760)
	if view.HasText(m.Text("cfgAutoPost")) {
		t.Fatal("auto-post switch still on timing page")
	}
	m.SetConfigSubPage(ConfigSubPublish)
	view.Frame()
	if !view.HasText(m.Text("cfgAutoPost")) {
		t.Fatal("auto-post switch missing on publish page")
	}
}

func TestRepoPathFieldStaysOpenWhileEditingAndCommitsOnBlur(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "acme/app", WatchMode: store.RepoWatchInclude}}
	f := &fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	view := ui.NewTester(m.View, 1180, 760)
	clickTestFieldPlaceholder(t, view, m.Text("cfgRepoPath"))
	view.Type("x")
	view.Frame()
	fieldFound := false
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleTextField && a.Value == "x" {
			fieldFound = true
		}
	}
	if !fieldFound || !m.editingRepoPaths["acme/app"] {
		t.Fatalf("path field disappeared mid-edit: fields=%v editing=%v", view.AccessAll(), m.editingRepoPaths)
	}
	if f.saveCalls != 0 {
		t.Fatalf("path saved before blur: %d", f.saveCalls)
	}

	redraw := make(chan struct{}, 2)
	m.Redraw = func() {
		select {
		case redraw <- struct{}{}:
		default:
		}
	}
	if err := view.Click("+"); err != nil {
		t.Fatalf("blur by opening manual-add card: %v", err)
	}
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("path save did not finish")
	}
	view.Frame()
	if f.saveCalls != 1 || len(f.cfg.Repos) != 1 || f.cfg.Repos[0].Path != "x" {
		t.Fatalf("blur save calls=%d repos=%#v, want one saved path", f.saveCalls, f.cfg.Repos)
	}
	if m.editingRepoPaths["acme/app"] {
		t.Fatal("editing flag remained after save")
	}
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleTextField && a.Value == "x" {
			t.Fatalf("path editor still rendered after save: %#v", a)
		}
	}
}

func TestDiscardChangesWhileEditingTextFieldDoesNotAutoSave(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"alice"}
	f := &fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	view := ui.NewTester(m.View, 1180, 760)
	clickTestFieldPlaceholder(t, view, "org-or-user")
	view.Type(", bob")
	view.Frame()
	if err := view.Click(m.Text("cfgDiscardReload")); err != nil {
		t.Fatalf("click discard changes: %v", err)
	}
	view.Frame()
	if !m.confirmReload {
		t.Fatal("discard confirmation dialog did not open")
	}
	if f.saveCalls != 0 {
		t.Fatalf("clicking discard changes auto-saved the edited field: saveCalls=%d owners=%v", f.saveCalls, f.cfg.Watch.Owners)
	}
}

func TestNavigatingAwayFromFocusedCfgFieldAutoSaves(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"alice"}
	f := &fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	redraw := make(chan struct{}, 2)
	m.Redraw = func() {
		select {
		case redraw <- struct{}{}:
		default:
		}
	}
	view := ui.NewTester(m.View, 1180, 760)
	clickTestFieldPlaceholder(t, view, "org-or-user")
	view.Type(", bob")
	view.Frame()
	if err := view.Click(m.Text("navWorkbench")); err != nil {
		t.Fatalf("click workbench nav tab: %v", err)
	}
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("navigating away from edited field did not trigger auto-save")
	}
	if f.saveCalls != 1 || len(f.cfg.Watch.Owners) != 2 || f.cfg.Watch.Owners[1] != "bob" {
		t.Fatalf("saveCalls=%d owners=%v, want [alice bob]", f.saveCalls, f.cfg.Watch.Owners)
	}
}

func TestConfigRepairModeExposesAndSavesRepair(t *testing.T) {
	cfg := store.DefaultConfig()
	f := &configReadClient{
		fakeClient: fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}},
		snapshot:   api.ConfigSnapshot{Config: cfg, Revision: "current"},
		err:        &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"},
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	redraw := make(chan struct{}, 2)
	m.Redraw = func() {
		select {
		case redraw <- struct{}{}:
		default:
		}
	}
	view := ui.NewTester(m.View, 1180, 760)
	if !view.HasText(m.Text("cfgSaveRepair")) {
		t.Fatalf("repair mode missing explicit save button: %q", view.Texts())
	}
	if err := view.Click(m.Text("cfgSaveRepair")); err != nil {
		t.Fatalf("click save repair: %v", err)
	}
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("repair save did not complete")
	}
	if f.saveCalls != 1 {
		t.Fatalf("repair saveCalls=%d, want 1", f.saveCalls)
	}
}

func TestCustomModelIsVisibleAndOpensEditor(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "//klarkxy/deepseek-v4.1-flash"
	f := &fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	view := ui.NewTester(m.View, 1180, 760)
	if !view.HasText("//klarkxy/deepseek-v4.1-flash") {
		t.Fatalf("active custom model not visible on model settings page: %q", view.Texts())
	}
	if err := view.Click("//klarkxy/deepseek-v4.1-flash"); err != nil {
		t.Fatalf("click custom model pill: %v", err)
	}
	if !m.customModelOpen {
		t.Fatal("clicking custom model pill did not open custom model input")
	}
}

func TestCfgFieldRevertingToStartClearsDirtyOnBlur(t *testing.T) {
	m := NewModel(&fakeClient{})
	value := "alice"
	commits := 0
	view := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Padding(20).Gap(10).Children(func() {
			m.cfgField(c, "test.revert", "Field", &value, "placeholder", func() { commits++ })
			dohnaButton(c, "outside", variantSecondary)
		})
	}, 500, 200)
	clickTestField(t, view)
	view.Type("x")
	if !m.cfgDirty {
		t.Fatal("editing field did not mark config dirty")
	}
	view.Key(0, ui.KeyBackspace)
	if err := view.Click("outside"); err != nil {
		t.Fatalf("blur field: %v", err)
	}
	if commits != 0 || m.cfgDirty {
		t.Fatalf("reverting to original value left commits=%d dirty=%v, want 0/false", commits, m.cfgDirty)
	}
}
