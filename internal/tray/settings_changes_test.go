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
			// The link opens the job limit editor without rewriting the draft.
			if err := v.Click(m.Text("cfgEditTotal")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.ConfigSubPage() != ConfigSubPolling || !m.advPollingOpen || m.cfgForm.WatchTimeout != "" || m.cfgForm.Timeout != "45m" {
				t.Fatalf("unexpected budget navigation: %d %v", m.ConfigSubPage(), m.advPollingOpen)
			}
			for _, a := range v.AccessAll() {
				if a.Role == ui.RoleTextField && a.Focused && a.Name == m.Text("qJobTimeout") {
					return
				}
			}
			t.Fatal("job limit editor did not get focus")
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
	click("10m")
	click(m.Text("subPolling"))
	click(fmt.Sprintf(m.Text("cfgPRCount"), "3"))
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
	click(m.Text("cfgGoFillRepo"))
	if m.ActivePage() != PageRepos || m.repoQuery != "acme/app.v2" {
		t.Fatal("path jump failed")
	}
	v.Type("/repos/app")
	v.Key(0, ui.KeyEnter)
	v.Frame()
	checkDraftFields(t, m, "repos.acme/app.v2.path", "timeout")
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
	want.Repos = slices.Clone(cfg.Repos)
	want.Repos[0].Path = "/repos/app"
	if f.saveCalls != 1 || !reflect.DeepEqual(f.cfg, want) || m.cfgDirty {
		t.Fatalf("expected only path and budget to change; got %#v", f.cfg)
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
	cfg.Repos = []store.RepoConfig{{Name: "acme/app.one", Path: "/previous"}, {Name: "acme/app.two", Path: "/second"}, {Name: "acme/app.three"}}
	m, _ := phaseBFixture(t, cfg)
	m.cfgForm.Repos = slices.Delete(m.cfgForm.Repos, 1, 2)
	m.cfgForm.Repos[0].Path = "/candidate"
	m.cfgForm.Repos[0].Model = "vendor/other"
	m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: "acme/new"})
	m.stageConfigEdit()
	for _, key := range []string{"repos.acme/app.one.path", "repos.acme/app.two", "repos.acme/new"} {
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
