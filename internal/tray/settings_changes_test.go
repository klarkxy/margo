package tray

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestReviewDefaultsKeyboardAndBudgetWarning(t *testing.T) {
	for _, width := range []int{480, 1164} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Effort, cfg.Intensity, cfg.Plan, cfg.Timeout = "high", "light", "survey", "20m"
			cfg.Concurrency = 2
			m, f := phaseBFixture(t, cfg)
			m.SetConfigSubPage(ConfigSubReview)
			v := ui.NewTester(m.View, width, 750)
			for _, label := range []string{m.Text("cfgExecution"), m.Text("cfgAdvancedLimits"), fmt.Sprintf(m.Text("cfgTotalLimit"), "45m"), m.Text("cfgEditTotal")} {
				visibleLabel(t, v, label, float32(width), 750)
			}
			if !v.HasText(m.Text("intensityLight")) || !v.HasText(m.Text("planSurvey")) || m.cfgDirty || f.saveCalls != 0 || v.HasText(m.Text("cfgTotalWarning")) {
				t.Fatal("unexpected defaults or writes")
			}
			tab := func(label string) {
				t.Helper()
				for i := 0; i < 80 && !v.Focused(label); i++ {
					v.Key(0, ui.KeyTab)
				}
				if !v.Focused(label) {
					t.Fatalf("%q is not keyboard reachable", label)
				}
			}
			tab(m.Text("cfgExecution"))
			v.Key(0, ui.KeyEnter)
			v.Frame()
			if !m.executionOpen || !v.HasText(m.Text("cfgPlanDesc")) {
				t.Fatal("keyboard did not open execution details")
			}
			editLimit(t, v, m.Text("cfgTimeout"), "45m")
			if !v.HasText(m.Text("cfgTotalWarning")) {
				t.Fatal("equal limits should warn")
			}
			tab(m.Text("cfgApplyChanges"))
			if f.saveCalls != 0 {
				t.Fatal("Tab must not submit")
			}
			v.Key(0, ui.KeyTab)
			// The link focuses the current job limit mode without rewriting the draft.
			if err := v.Click(m.Text("cfgEditTotal")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.ConfigSubPage() != ConfigSubPolling || !m.advPollingOpen || m.cfgForm.WatchTimeout != "" || m.cfgForm.Timeout != "45m" {
				t.Fatalf("unexpected budget navigation: %d %v", m.ConfigSubPage(), m.advPollingOpen)
			}
			label := m.Text("qJobTimeout")
			if !v.Focused(label+": "+m.Text("limitFollowDefault")) || hasLimitEditor(v, label) {
				t.Fatal("job limit link did not focus the inherited mode")
			}
			tab(label + ": " + m.Text("limitCustomValue"))
			v.Key(0, ui.KeyEnter)
			v.Frame()
			if !hasLimitEditor(v, label) || !v.Focused(label) || m.cfgForm.WatchTimeout != "45m" || f.saveCalls != 0 {
				t.Fatal("keyboard did not open and focus the custom editor without saving")
			}
		})
	}
}

func TestConfigBarUndoAndRepairPath(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Concurrency = 2
	cfg.Timeout = "20m"
	cfg.Repos = []store.RepoConfig{{Name: "acme/app.v2", WatchMode: store.RepoWatchInclude}}
	m, f := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubReview)
	v := ui.NewTester(m.View, 480, 750)
	click := func(label string) {
		t.Helper()
		if err := v.Click(label); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	editLimit(t, v, m.Text("cfgTimeout"), "10m")
	click(m.Text("subPolling"))
	editLimit(t, v, m.Text("cfgConcurrency"), "3")
	checkDraftFields(t, m, "concurrency", "timeout")
	fixed := visibleLabel(t, v, m.Text("cfgApplyChanges"), 480, 750)
	v.Scroll(210, 350, 0, 450)
	if r := visibleLabel(t, v, m.Text("cfgApplyChanges"), 480, 750); r != fixed {
		t.Fatalf("Apply moved on scroll: %+v / %+v", fixed, r)
	}
	click(fmt.Sprintf(m.Text("cfgChangeCount"), 2))
	if !v.HasText("2 → 3") || !v.HasText("20m → 10m") {
		t.Fatalf("missing cross-page changes: %v", v.Texts())
	}
	click(m.Text("cfgRevertOne"))
	checkDraftFields(t, m, "timeout")
	checkDraftFields(t, m, "timeout")
	if f.saveCalls != 0 {
		t.Fatal("editing navigated or saved before Apply")
	}
	done := make(chan struct{}, 2)
	m.Redraw = func() { done <- struct{}{} }
	clickConfigApply(t, m, v)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Apply did not finish")
	}
	v.Frame()
	want := cfg
	want.Timeout = "10m"
	if f.saveCalls != 1 || !reflect.DeepEqual(f.cfg, want) || m.cfgDirty {
		t.Fatalf("expected only the budget to change; got %#v", f.cfg)
	}
}

func TestChangeFieldsInvalidInputAndSecretIsolation(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "fake", BaseURL: "https://example.org/v1"}}
	m, f := phaseBFixture(t, cfg)
	m.providerAddKey = "do-not-show"
	m.cfgForm.Providers[0].BaseURL = "https://user:secret@other.test/v1?private"
	m.cfgForm.Concurrency = "not a number"
	m.cfgForm.emptyLimits = map[string]bool{"timeout": true}
	m.cfgForm.LimitPerHour = "4"
	m.stageConfigEdit()
	m.changesOpen = true
	m.SetConfigSubPage(ConfigSubReview)
	v := ui.NewTester(m.View, 1164, 751)
	if fields := m.pendingConfigFields(); !slices.Equal(fields, []string{"concurrency", "providers", "timeout", "watch.limits.per_hour"}) {
		t.Fatalf("bad fields: %v", fields)
	}
	for _, s := range []string{"secret", "private", "do-not-show"} {
		if strings.Contains(strings.Join(v.Texts(), " "), s) {
			t.Fatal("changes exposed a secret")
		}
	}
	clickConfigApply(t, m, v)
	v.Frame()
	if !m.hasConfigFieldError("timeout") || f.saveCalls != 0 {
		t.Fatal("invalid input was saved or not flagged")
	}
	m.cfgForm.emptyLimits = nil
	m.stageConfigEdit()
	clickConfigApply(t, m, v)
	v.Frame()
	if err := v.Click(m.Text("cfgLocate")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.ConfigSubPage() != ConfigSubPolling || m.changesOpen || m.cfgForm.Concurrency != "not a number" || !m.hasConfigFieldError("concurrency") {
		t.Fatal("error jump lost the original field")
	}
}

func TestChangeUndoIsScopedByRepositoryAndField(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "acme/app.one", Effort: "low"}, {Name: "acme/app.two", Effort: "medium"}, {Name: "acme/app.three"}}
	m, _ := phaseBFixture(t, cfg)
	m.cfgForm.Repos = slices.Delete(m.cfgForm.Repos, 1, 2)
	m.cfgForm.Repos[0].Effort = "high"
	m.cfgForm.Repos[0].Model = "vendor/other"
	m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: "acme/new"})
	m.stageConfigEdit()
	for _, key := range []string{"repos.acme/app.one.effort", "repos.acme/app.two", "repos.acme/new"} {
		base := newConfigForm(m.cfgBase)
		change := m.configChange(key, &base)
		if change.undo == nil {
			t.Fatal("no undo for " + key)
		}
		change.undo()
		m.stageConfigEdit()
	}
	checkDraftFields(t, m, "repos.acme/app.one.model")
	if m.cfgForm.Repos[0].Model != "vendor/other" || !reflect.DeepEqual(m.cfgForm.Repos[1:], cfg.Repos[1:]) {
		t.Fatal("undo clobbered an independent field or row order")
	}
}

func TestChangeBarLocateProviderFromReviewPage(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "fake", BaseURL: "https://example.org/v1"}, {Name: "other", BaseURL: "https://other.test/v1"}}
	m, f := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubReview)
	m.cfgForm.Providers[1].BaseURL = "invalid"
	m.stageConfigEdit()
	v := ui.NewTester(m.View, 480, 750)
	clickConfigApply(t, m, v)
	v.Frame()
	if err := v.Click(m.Text("cfgLocate")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.ConfigSubPage() != ConfigSubModel || m.selectedProvider != "other" || m.focusConfigKey != "" || f.saveCalls != 0 {
		t.Fatalf("failed to reveal the right provider: %q, focus=%q", m.selectedProvider, m.focusConfigKey)
	}
}

func TestChangeUndoRestoresRouteProvenance(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Routes = []store.RouteConfig{{Name: " keep "}, {Name: "other"}}
	m, client := phaseBFixture(t, cfg)
	f := &m.cfgForm
	f.Routes = slices.Delete(f.Routes, 0, 1)
	f.routeOriginalNames = slices.Delete(f.routeOriginalNames, 0, 1)
	m.stageConfigEdit()
	checkDraftFields(t, m, "routes")
	base := newConfigForm(m.cfgBase)
	m.configChange("routes", &base).undo()
	m.stageConfigEdit()
	checkDraftFields(t, m)
	if !slices.Equal(f.routeOriginalNames, []string{" keep ", "other"}) || client.saveCalls != 0 {
		t.Fatal("undo must restore both route names without saving")
	}
	f.swapRoutes(0, 1)
	m.stageConfigEdit()
	after, err := f.toConfig(m.cfgBase)
	if err != nil || after.Routes[1].Name != " keep " {
		t.Fatal("reordering after undo must preserve untouched route names")
	}
}

func TestChangeUndoRestoresRoleAndOwnerMode(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{" AcMe ", "acme"}
	cfg.Repos = []store.RepoConfig{{Name: "org/app"}}
	m, client := phaseBFixture(t, cfg)
	base := newConfigForm(cfg)
	m.cfgForm.UseDefaultAuthors = false
	m.cfgForm.ConfirmRoleRepair = true
	m.cfgForm.ConfirmOwnerRepair = true
	m.cfgForm.WatchOwners = "other"
	m.cfgForm.Timeout = "10m"
	m.stageConfigEdit()
	checkDraftFields(t, m, "timeout", "watch.authors", "watch.owners")
	for _, field := range []string{"watch.authors", "watch.owners"} {
		m.configChange(field, &base).undo()
		m.stageConfigEdit()
	}
	checkDraftFields(t, m, "timeout")
	got, err := m.cfgForm.toConfig(cfg)
	if err != nil || !m.cfgForm.usesDefaultAuthors() || m.cfgForm.ConfirmRoleRepair || m.cfgForm.ConfirmOwnerRepair ||
		got.Watch.Authors != nil || !slices.Equal(got.Watch.Owners, cfg.Watch.Owners) || !store.EqualRepoConfig(got.Repos[0], cfg.Repos[0]) || client.saveCalls != 0 {
		t.Fatal("undo changed raw scope values, retained a repair decision or wrote the draft")
	}
}

func TestChangeBarLegacyLimitUndoAndLocateRole(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Authors = []string{" owner "}
	m, client := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubPolling)
	v := ui.NewTester(m.View, 1164, 900)
	editLimit(t, v, m.Text("cfgConcurrency"), "")
	if got := m.pendingConfigFields(); !slices.Equal(got, []string{"concurrency"}) {
		t.Fatalf("legacy role is not a new change: %v", got)
	}
	click := func(label string) {
		t.Helper()
		if err := v.Click(label); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	click(fmt.Sprintf(m.Text("cfgChangeCount"), 1))
	click(m.Text("cfgRevertOne"))
	if m.cfgDirty || m.cfgForm.emptyLimits != nil || client.saveCalls != 0 {
		t.Fatal("undo did not restore original empty-limit state")
	}
	editLimit(t, v, m.Text("cfgConcurrency"), "9")
	clickConfigApply(t, m, v)
	v.Frame()
	if !m.hasConfigFieldError("watch.authors") || client.saveCalls != 0 {
		t.Fatal("legacy role must block Apply")
	}
	click(m.Text("cfgLocate"))
	if m.ActivePage() != PageRepos || m.repoTab != reposRoutes || !v.HasText(m.Text("repoConfirmRoles")) || m.cfgForm.ConfirmRoleRepair || m.cfgForm.Concurrency != "9" {
		t.Fatal("role repair must open without losing the draft or granting consent")
	}
}

func TestChangeBarLocateClosesProviderTemplate(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "fake", BaseURL: "https://example.org/v1"}}
	m, f := phaseBFixture(t, cfg)
	v := ui.NewTester(m.View, 1180, 1100)
	waitPhaseB(t, m.providerStatusReady)
	v.Frame()
	clickTestFieldPlaceholder(t, v, "https://api.openai.com/v1")
	v.Key(ui.Cmd, ui.KeyA)
	v.Type("invalid")
	v.Frame()
	clickOnboarding(t, v, "+ OpenAI")
	clickTestFieldPlaceholder(t, v, "sk-...")
	v.Type("synthetic-input")
	v.Frame()
	if m.providerAddKey == "" || !m.customProvOpen || m.providerDetailTarget.BaseURL != "invalid" {
		t.Fatal("expected a pending key beside an invalid provider draft")
	}
	generation := m.providerKeyGeneration
	clickConfigApply(t, m, v)
	v.Frame()
	clickOnboarding(t, v, m.Text("cfgLocate"))
	if m.selectedProvider != "fake" || m.customProvOpen || !m.cfgDirty || m.cfgForm.Providers[0].BaseURL != "invalid" {
		t.Fatal("locate must keep the invalid address and return to its editor")
	}
	if m.providerAddKey != "" || m.providerKeyGeneration == generation || len(f.actionOrderSnapshot()) != 0 {
		t.Fatal("locating the previous target retained or saved a dismissed template key")
	}
}
