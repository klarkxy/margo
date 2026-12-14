package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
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
				uiButton(c, "outside", btnSecondary)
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

func clickConfigApply(t *testing.T, m *Model, view *ui.Tester) {
	t.Helper()
	view.Frame()
	if err := view.Click(m.Text("cfgApplyChanges")); err != nil {
		t.Fatalf("apply draft: %v", err)
	}
}

func clickLowestButton(t *testing.T, view *ui.Tester, label string) {
	t.Helper()
	var target *ui.AccessInfo
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleButton && a.Name == label && (target == nil || a.Bounds.Y > target.Bounds.Y) {
			copy := a
			target = &copy
		}
	}
	if target == nil {
		t.Fatalf("button %q missing: %q", label, view.Texts())
	}
	view.ClickAt(target.Bounds.X+target.Bounds.W/2, target.Bounds.Y+target.Bounds.H/2)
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
	if view.HasText(m.Text("cfgApplyChanges")) {
		t.Fatal("apply button rendered while clean")
	}
	if view.HasText("Discard changes") {
		t.Fatal("discard rendered while clean")
	}
	m.cfgDirty = true
	view.Frame()
	if !view.HasText("Discard changes") || !view.HasText(m.Text("cfgApplyChanges")) || !view.HasText(m.Text("cfgPendingChanges")) {
		t.Fatal("apply, discard, or pending status missing while dirty")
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

func TestRepoPathFieldStaysOpenWhileEditingAndStagesOnBlur(t *testing.T) {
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
	if err := view.Click(m.Text("manualAddToggle")); err != nil {
		t.Fatalf("blur by opening manual-add card: %v", err)
	}
	if m.editingRepoPaths["acme/app"] {
		t.Fatal("blur did not finish editing the repository path before Apply")
	}
	if f.saveCalls != 0 || !m.cfgDirty || m.cfgForm.Repos[0].Path != "x" {
		t.Fatalf("blur did not preserve the draft: calls=%d repos=%#v", f.saveCalls, m.cfgForm.Repos)
	}
	if err := view.Click(m.Text("cfgApplyChanges")); err != nil {
		t.Fatalf("apply draft: %v", err)
	}
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("path save did not finish")
	}
	view.Frame()
	if f.saveCalls != 1 || len(f.cfg.Repos) != 1 || f.cfg.Repos[0].Path != "x" {
		t.Fatalf("apply save calls=%d repos=%#v, want one saved path", f.saveCalls, f.cfg.Repos)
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
	if err := view.Click(m.Text("repoDiscoveryTab")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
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

func TestNavigatingAwayFromFocusedCfgFieldKeepsDraft(t *testing.T) {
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
	if err := view.Click(m.Text("repoDiscoveryTab")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	clickTestFieldPlaceholder(t, view, "org-or-user")
	view.Type(", bob")
	view.Frame()
	if err := view.Click(m.Text("navWorkbench")); err != nil {
		t.Fatalf("click workbench nav tab: %v", err)
	}
	if f.saveCalls != 0 || m.cfgForm.WatchOwners != "alice, bob" {
		t.Fatalf("navigation wrote or lost the draft: calls=%d owners=%q", f.saveCalls, m.cfgForm.WatchOwners)
	}
	m.SetActivePage(PageRepos)
	view.Frame()
	if err := view.Click(m.Text("cfgApplyChanges")); err != nil {
		t.Fatalf("apply draft: %v", err)
	}
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("explicit Apply did not finish")
	}
	view.Frame()
	if !view.HasText(m.Text("cfgApplied")) {
		t.Fatal("applied status is missing")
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
	// Provider status also triggers a redraw on the default settings tab.
	// The click registers an in-flight save synchronously; only inspect
	// the result after that operation has finished.
	deadline := time.After(time.Second)
	for {
		select {
		case <-redraw:
			if m.configSaveInFlight() {
				continue
			}
			f.mu.Lock()
			calls := f.saveCalls
			f.mu.Unlock()
			if calls != 1 {
				t.Fatalf("repair saveCalls=%d, want 1", calls)
			}
			return
		case <-deadline:
			t.Fatal("repair save did not complete")
		}
	}
}

func TestCfgFieldRevertingToStartClearsDirtyOnBlur(t *testing.T) {
	m := NewModel(&fakeClient{})
	value := "alice"
	commits := 0
	view := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Padding(20).Gap(10).Children(func() {
			m.cfgField(c, "test.revert", "Field", &value, "placeholder", func() { commits++ })
			uiButton(c, "outside", btnSecondary)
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

func TestConfigApplyShowsFieldErrorThenAppliesCorrection(t *testing.T) {
	m, f := settingsStep4Fixture(t, false)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	view := ui.NewTester(m.View, 1180, 900)

	m.cfgForm.Concurrency = "-2"
	m.stageConfigEdit()
	clickConfigApply(t, m, view)
	view.Frame()
	want := `invalid concurrency "-2": expected a non-negative integer`
	if f.saveCalls != 0 || !m.cfgDirty || !m.hasConfigFieldError("concurrency") || !view.HasText(want) {
		t.Fatalf("invalid config did not produce inline feedback: calls=%d texts=%q", f.saveCalls, view.Texts())
	}
	redraw := make(chan struct{}, 1)
	m.Redraw = func() { redraw <- struct{}{} }
	if err := view.Click(fmt.Sprintf(m.Text("cfgPRCount"), "3")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if view.HasText(want) || m.configApplyError() != nil || !view.HasText(m.Text("cfgPendingChanges")) {
		t.Fatalf("correcting a field did not clear stale validation feedback: %q", view.Texts())
	}
	clickConfigApply(t, m, view)
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("corrected config was not applied")
	}
	view.Frame()
	if f.saveCalls != 1 || f.cfg.Concurrency != 3 || m.cfgDirty || view.HasText(want) || !view.HasText(m.Text("cfgApplied")) {
		t.Fatalf("unexpected post-save state: calls=%d concurrency=%d dirty=%v texts=%q", f.saveCalls, f.cfg.Concurrency, m.cfgDirty, view.Texts())
	}
}

func TestProviderOnboardingFailureStaysInItsForm(t *testing.T) {
	m, f := settingsStep4Fixture(t, false)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	_ = ui.Render(m.View, 1180, 1050, 1)
	waitPhaseB(t, func() bool {
		return m.providerStatusReady()
	})
	m.cfgSavedKey = "configSaved"
	view := ui.NewTester(m.View, 1180, 1050)
	view.Frame()
	if err := view.Click("+ " + m.Text("customProvider")); err != nil {
		t.Fatal(err)
	}
	if err := view.Click(m.Text("cfgAddApplyProvider")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	errText := m.Text("cfgProviderNameInvalid")
	if !view.HasText(errText) || !view.HasText(m.Text("cfgApplied")) || m.ActionError() != nil {
		t.Fatalf("onboarding validation was not scoped: %q", view.Texts())
	}
	if err := view.Click(m.Text("cancel")); err != nil {
		t.Fatal(err)
	}
	m.cfgForm.Concurrency = "5"
	m.stageConfigEdit()
	view.Frame()
	if view.HasText(errText) || !view.HasText(m.Text("cfgPendingChanges")) || m.configApplyError() != nil {
		t.Fatalf("onboarding error survived cancel: %q", view.Texts())
	}
	if f.saveCalls != 0 {
		t.Fatal("invalid provider onboarding wrote configuration")
	}
}

func TestConfigApplyIdentifiesInvalidProviderFromOtherSettingsPage(t *testing.T) {
	m, f := settingsStep4Fixture(t, false)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubReview)
	view := ui.NewTester(m.View, 1180, 900)
	m.cfgForm.Providers = []store.ProviderConfig{
		{Name: "wrong-provider", BaseURL: "api.example.test/v1"},
		{Name: "other-provider", BaseURL: "https://other.example.test/v1"},
	}
	m.stageConfigEdit()
	clickConfigApply(t, m, view)
	view.Frame()
	want := fmt.Sprintf(m.Text("cfgApplyFailed"), `provider "wrong-provider": invalid base_url: missing host`)
	if !strings.Contains(strings.Join(view.Texts(), " "), want) || !m.hasConfigFieldError("provider.url.wrong-provider") || f.saveCalls != 0 {
		t.Fatalf("provider failure did not identify the field from another page: %q", view.Texts())
	}
}

func TestRevertingASettingsChoiceClearsDirty(t *testing.T) {
	m, f := settingsStep4Fixture(t, false)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	view := ui.NewTester(m.View, 1180, 900)
	if err := view.Click(fmt.Sprintf(m.Text("cfgPRCount"), "3")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !m.cfgDirty || !view.HasText(m.Text("cfgApplyChanges")) {
		t.Fatal("new choice did not stage the edit")
	}
	if err := view.Click(fmt.Sprintf(m.Text("cfgPRCount"), "2")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if m.cfgDirty || view.HasText(m.Text("cfgApplyChanges")) || f.saveCalls != 0 {
		t.Fatal("reverting to baseline left the draft dirty or persisted it")
	}
}

func TestUnchangedFocusedFieldDoesNotClearOtherDraftEdits(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "acme/existing", Path: "/repos/existing", WatchMode: store.RepoWatchInclude}}
	m, f := phaseBFixture(t, cfg)
	m.SetActivePage(PageRepos)
	m.editingRepoPaths["acme/existing"] = true
	view := ui.NewTester(m.View, 1180, 1300)
	if err := view.Click(m.Text("manualAddToggle")); err != nil {
		t.Fatal(err)
	}
	m.cfgForm.NewRepoName, m.cfgForm.NewRepoPath = "acme/added", "/repos/added"
	view.Frame()
	clickTestFieldPlaceholder(t, view, m.Text("cfgRepoPath"))
	clickLowestButton(t, view, m.Text("cfgAddRepo"))
	view.Frame()
	if !m.cfgDirty || !view.HasText(m.Text("cfgApplyChanges")) || len(m.cfgForm.Repos) != 2 || f.saveCalls != 0 {
		t.Fatalf("blur lost staged repository: dirty=%t repos=%#v", m.cfgDirty, m.cfgForm.Repos)
	}
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if len(m.cfgForm.Repos) != 2 || m.cfgForm.Repos[1].Name != "acme/added" {
		t.Fatal("background refresh replaced the repository draft")
	}
}

func TestDetachedRepoFormDoesNotHideConfigApplyFailure(t *testing.T) {
	for _, tc := range []struct {
		name, concurrency, message string
		serverError                bool
	}{
		{"validation", "-2", `invalid concurrency "-2": expected a non-negative integer`, false},
		{"server", "3", "settings save rejected", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := settingsStep4Fixture(t, false)
			m.SetActivePage(PageConfig)
			m.SetConfigSubPage(ConfigSubPolling)
			redraw := make(chan struct{}, 1)
			if tc.serverError {
				f.saveErr = errors.New(tc.message)
				m.Redraw = func() { redraw <- struct{}{} }
			}
			view := ui.NewTester(m.View, 1180, 1300)
			m.cfgForm.Concurrency = tc.concurrency
			m.stageConfigEdit()
			clickConfigApply(t, m, view)
			if tc.serverError {
				select {
				case <-redraw:
				case <-time.After(time.Second):
					t.Fatal("daemon Apply failure did not complete")
				}
			}
			view.Frame()
			message := fmt.Sprintf(m.Text("cfgApplyFailed"), tc.message)
			if !view.HasText(message) {
				t.Fatalf("Apply failure not visible: %q", view.Texts())
			}
			m.SetActivePage(PageRepos)
			view.Frame()
			if err := view.Click(m.Text("manualAddToggle")); err != nil {
				t.Fatal(err)
			}
			editRev, draftRev := m.cfgEditRev, m.cfgDraftRev
			clickTestFieldPlaceholder(t, view, "owner/repo")
			view.Type("acme")
			view.Frame()
			if m.cfgForm.NewRepoName != "acme" || m.cfgEditRev <= editRev || m.cfgDraftRev != draftRev {
				t.Fatal("detached repo input must advance form protection but not the submitted draft")
			}
			if m.cfgForm.Concurrency != tc.concurrency || !view.HasText(message) {
				t.Fatalf("unrelated typing hid a still-relevant Apply failure: %q", view.Texts())
			}
			if !tc.serverError {
				m.SetActivePage(PageConfig)
				view.Frame()
				if !m.hasConfigFieldError("concurrency") || !view.HasText(tc.message) {
					t.Fatal("unrelated typing hid the inline field validation message")
				}
			}
			m.SetActivePage(PageRepos)
			view.Frame()
			if err := view.Click(m.Text("repoDiscoveryTab")); err != nil {
				t.Fatal(err)
			}
			if m.repoTab != reposScope || m.cfgForm.NewRepoName != "acme" || !view.HasText(message) {
				t.Fatal("switching to Scope lost the detached repo input or Apply failure")
			}
			clickTestFieldPlaceholder(t, view, "org-or-user")
			view.Type("acme")
			view.Frame()
			if m.cfgDraftRev <= draftRev || m.configApplyError() != nil || view.HasText(message) {
				t.Fatal("editing the submitted draft did not dismiss the previous Apply failure")
			}
		})
	}
}
