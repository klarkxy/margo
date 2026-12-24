package tray

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func checkDraftFields(t *testing.T, m *Model, want ...string) {
	t.Helper()
	got, err := m.cfgForm.changedFields(m.cfgBase)
	if err != nil || !slices.Equal(got, want) || m.cfgDirty != (len(want) != 0) {
		t.Fatalf("fields=%v dirty=%t err=%v, want %v", got, m.cfgDirty, err, want)
	}
}

func TestLogOnlyApplyPreservesInheritance(t *testing.T) {
	for _, mode := range []string{"inherit", "empty", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.IdleTimeout = "90s"
			cfg.Watch.Limits.PerHour, cfg.Watch.Limits.PerDay = 1000, 10000
			cfg.Logs.Debug = true
			switch mode {
			case "empty":
				cfg.Watch.Authors = []string{}
				wait := false
				cfg.Watch.WaitForChecks = &wait
			case "explicit":
				cfg.Intensity, cfg.Watch.Who = store.IntensityLight, "mine"
				cfg.Watch.Authors = []string{"owner", "Member", "COLLABORATOR"}
				cfg.Watch.Owners = []string{" AcMe ", "acme"}
				cfg.Repos = []store.RepoConfig{{Name: "Acme/app", Model: "custom", Effort: "high"}}
				wait := true
				cfg.Watch.WaitForChecks = &wait
			}
			m, client := phaseBFixture(t, cfg)
			m.SetConfigSubPage(ConfigSubUI)
			view := ui.NewTester(m.View, 1164, 751)
			if err := view.Click(m.Text("limitDiagnostics")); err != nil {
				t.Fatal(err)
			}
			editLimit(t, view, m.Text("qKeepDays"), "30")
			m.SetConfigSubPage(ConfigSubReview)
			view.Frame()
			checkDraftFields(t, m, "logs.keep_days")
			if client.saveCalls != 0 {
				t.Fatal("navigating wrote the draft")
			}
			done := make(chan struct{}, 1)
			m.Redraw = func() { done <- struct{}{} }
			clickConfigApply(t, m, view)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("Apply did not complete")
			}
			view.Frame()
			checkDraftFields(t, m)
			want := cfg
			want.Logs.KeepDays = 30
			if client.saveCalls != 1 || !reflect.DeepEqual(client.cfg, want) || !reflect.DeepEqual(m.cfgBase, want) {
				t.Fatalf("log-only Apply: calls=%d cfg=%#v; want %#v", client.saveCalls, client.cfg, want)
			}
			if mode == "explicit" {
				w, err := store.ResolveWatch(client.cfg)
				if err != nil || !slices.Equal(w.Authors, store.DefaultWatchAuthors()) || !client.cfg.Repos[0].EffectivelyWatched(client.cfg.Watch) {
					t.Fatalf("preserving literals changed runtime scope: %+v, %v", w, err)
				}
			}
		})
	}
}

func TestConfigDraftStableKeysAndPartialUndo(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "Org/A", Model: "a-model"}, {Name: "org/B", Model: "b-model"}}
	m, client := phaseBFixture(t, cfg)
	f := &m.cfgForm
	f.WatchWaitForChecks = false
	f.IntensityIdx, f.WatchWhoIdx = 1, 1
	f.LimitPerHour = "3"
	m.stageConfigEdit()
	checkDraftFields(t, m, "intensity", "watch.limits.per_hour", "watch.wait_for_checks", "watch.who")
	f.IntensityIdx, f.WatchWhoIdx = 0, 0
	f.WatchWaitForChecks = true
	f.Repos[0], f.Repos[1] = f.Repos[1], f.Repos[0]
	f.Repos[0].Model = "edited-model"
	m.stageConfigEdit()
	checkDraftFields(t, m, "repos.order", "repos.org/b.model", "watch.limits.per_hour")
	f.LimitPerHour = ""
	f.Repos[0], f.Repos[1] = f.Repos[1], f.Repos[0]
	m.stageConfigEdit()
	checkDraftFields(t, m, "repos.org/b.model")
	f.Repos[1].Model = "b-model"
	m.stageConfigEdit()
	checkDraftFields(t, m)
	got, err := f.toConfig(m.cfgBase)
	if err != nil || !reflect.DeepEqual(got, cfg) || client.saveCalls != 0 {
		t.Fatalf("reverted candidate=%#v err=%v saves=%d", got, err, client.saveCalls)
	}
}

func TestConfigDraftCollectionsAreIndependent(t *testing.T) {
	wait := true
	base := store.Config{
		Watch:     store.WatchConfig{WaitForChecks: &wait, Authors: []string{"OWNER"}, Owners: []string{"org"}},
		Models:    map[string]store.ModelSettings{"m": {Effort: "high"}},
		Pools:     map[string]store.PoolConfig{"p": {Models: []string{"m"}}},
		Routes:    []store.RouteConfig{{Name: " keep ", Repos: []string{"org/*"}, Authors: []string{"MEMBER"}}},
		Providers: []store.ProviderConfig{{Name: "service"}},
		People:    []store.PersonConfig{{Login: "person"}},
		Repos:     []store.RepoConfig{{Name: "org/app"}},
	}
	f := newConfigForm(base)
	next, err := f.toConfig(base)
	if err != nil || !reflect.DeepEqual(next, base) {
		t.Fatalf("unchanged projection=%#v, err=%v", next, err)
	}
	next.Watch.Authors[0], next.Watch.Owners[0], *next.Watch.WaitForChecks = "NONE", "other", false
	next.Models["m"] = store.ModelSettings{}
	next.Pools["p"].Models[0] = "changed"
	next.Routes[0].Repos[0], next.Routes[0].Authors[0] = "changed", "changed"
	next.Providers[0].Name, next.People[0].Login, next.Repos[0].Model = "changed", "changed", "changed"
	if again, err := f.toConfig(base); err != nil || !reflect.DeepEqual(again, base) || !wait || base.Watch.Authors[0] != "OWNER" || base.Watch.Owners[0] != "org" {
		t.Fatal("candidate mutated the draft or baseline")
	}
	f.Models["m"] = store.ModelSettings{}
	f.Pools["p"].Models[0] = "edited"
	f.Routes[0].Authors[0] = "edited"
	if base.Models["m"].Effort != "high" || base.Pools["p"].Models[0] != "m" || base.Routes[0].Authors[0] != "MEMBER" {
		t.Fatal("editing nested fields changed the confirmed snapshot")
	}
}

func applyRejectedDraft(t *testing.T, m *Model, want error) {
	t.Helper()
	m.cfgForm.LogsKeepDays = "30"
	m.stageConfigEdit()
	done := make(chan struct{}, 1)
	m.Redraw = func() { done <- struct{}{} }
	m.saveForm()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Apply did not complete")
	}
	m.syncConfigFormUI()
	if !errors.Is(m.configApplyError(), want) || m.cfgBase.Logs.KeepDays != 0 || m.cfgForm.LogsKeepDays != "30" {
		t.Fatalf("rejected save: error=%v baseline=%d input=%q", m.configApplyError(), m.cfgBase.Logs.KeepDays, m.cfgForm.LogsKeepDays)
	}
	checkDraftFields(t, m, "logs.keep_days")
}

func TestConfigDraftRejectsStaleApplyAndRetainsInput(t *testing.T) {
	client := &revisionClient{cfg: store.DefaultConfig(), revision: "original"}
	m := NewModel(client)
	m.SetWindowVisible(true)
	if err := m.prepareConfigReload()(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	client.revision = "cli-update"
	client.cfg.Logs.KeepDays = 90
	applyRejectedDraft(t, m, store.ErrConfigConflict)
	if client.cfg.Logs.KeepDays != 90 || m.cfgRevision != "original" {
		t.Fatalf("overwrote or adopted CLI update: server=%d revision=%s", client.cfg.Logs.KeepDays, m.cfgRevision)
	}

	m, f := phaseBFixture(t, store.DefaultConfig())
	f.saveErr = store.ErrInvalidConfig
	applyRejectedDraft(t, m, store.ErrInvalidConfig)
	if f.saveCalls != 0 {
		t.Fatal("wrote configuration after rejection")
	}
}

func TestReadRecoveryDoesNotDiscardEdits(t *testing.T) {
	for _, when := range []string{"before failure", "during failure", "after recovery read"} {
		t.Run(when, func(t *testing.T) {
			client := &configReadClient{snapshot: api.ConfigSnapshot{Config: store.DefaultConfig(), Revision: "original"}}
			m := NewModel(client)
			m.SetWindowVisible(true)
			refresh := func() {
				t.Helper()
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			edit := func(at string) {
				if at == when {
					m.cfgForm.LogsKeepDays = "30"
					m.stageConfigEdit()
				}
			}
			refresh()
			m.syncConfigFormUI()
			edit("before failure")
			client.err = errors.New("invalid configuration")
			client.snapshot = api.ConfigSnapshot{}
			refresh()
			m.syncConfigFormUI()
			edit("during failure")
			refresh() // A repeated failure must not make this draft disposable either.
			m.syncConfigFormUI()
			client.err = nil
			client.snapshot = api.ConfigSnapshot{Config: store.DefaultConfig(), Revision: "repaired"}
			client.snapshot.Config.Logs.KeepDays = 90
			refresh()
			edit("after recovery read")
			m.syncConfigFormUI()
			checkDraftFields(t, m, "logs.keep_days")
			if m.cfgForm.LogsKeepDays != "30" || m.cfgBase.Logs.KeepDays != 0 || m.cfgRevision != "original" || m.configLoadError() != nil {
				t.Fatalf("recovery replaced or rebased edits: input=%q base=%d revision=%q err=%v", m.cfgForm.LogsKeepDays, m.cfgBase.Logs.KeepDays, m.cfgRevision, m.configLoadError())
			}
		})
	}
}

func TestAuthorChipRoundTripRestoresOriginal(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Routes = []store.RouteConfig{{Name: "team", Authors: []string{"OWNER", "MEMBER"}, Action: store.RouteActionReview}}
	m, client := phaseBFixture(t, cfg)
	m.SetActivePage(PageRepos)
	m.repoTab = reposRoutes
	m.routeEditing["route-edit:0"] = true
	view := ui.NewTester(m.View, 1180, 1300)
	for i := 0; i < 2; i++ {
		if err := view.Click(m.Text("roleContrib")); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		if i == 0 {
			checkDraftFields(t, m, "routes")
		}
	}
	checkDraftFields(t, m)
	got, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil || !slices.Equal(got.Routes[0].Authors, []string{"OWNER", "MEMBER"}) || client.saveCalls != 0 {
		t.Fatalf("authors=%#v err=%v saves=%d", got.Routes[0].Authors, err, client.saveCalls)
	}
}

func TestNumericLimitSourceRoundTrip(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Concurrency = 0
	cfg.Watch.JobTimeout = "45m0s"
	cfg.Watch.Limits.PerDay = 20
	m, client := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubPolling)
	m.advPollingOpen = true
	v := ui.NewTester(m.View, 1180, 1300)
	v.Frame()
	concurrency := m.Text("cfgConcurrency")
	if hasLimitEditor(v, concurrency) {
		t.Fatal("inherited field unexpectedly has an editor")
	}
	chooseLimit(t, v, concurrency, m.Text("limitCustomValue"))
	if !hasLimitEditor(v, concurrency) || m.cfgForm.Concurrency != "2" {
		t.Fatal("Custom did not reveal its single numeric editor seeded with the default")
	}
	checkDraftFields(t, m, "concurrency")
	chooseLimit(t, v, concurrency, m.Text("limitFollowDefault"))
	checkDraftFields(t, m)
	for _, tc := range []struct {
		label, field, original string
		value                  *string
	}{
		{"qJobTimeout", "watch.job_timeout", "45m0s", &m.cfgForm.WatchTimeout},
		{"quotaDay", "watch.limits.per_day", "20", &m.cfgForm.LimitPerDay},
	} {
		label := m.Text(tc.label)
		chooseLimit(t, v, label, m.Text("limitFollowDefault"))
		checkDraftFields(t, m, tc.field)
		chooseLimit(t, v, label, m.Text("limitCustomValue"))
		if *tc.value != tc.original {
			t.Fatalf("%s changed to %q", tc.field, *tc.value)
		}
		checkDraftFields(t, m)
	}
	if client.saveCalls != 0 {
		t.Fatal("selecting a source wrote configuration")
	}
}

func TestDraftRouteNameTrimsOnlyEdits(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Routes = []store.RouteConfig{{Name: " keep "}, {Name: "other"}}
	m, _ := phaseBFixture(t, cfg)
	m.cfgForm.Routes[1].Name = " new name "
	m.cfgForm.swapRoutes(0, 1)
	m.stageConfigEdit()
	checkDraftFields(t, m, "routes")
	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil || next.Routes[1].Name != " keep " || next.Routes[0].Name != "new name" || m.cfgForm.Routes[0].Name != " new name " {
		t.Fatalf("projected routes=%+v err=%v", next.Routes, err)
	}
}

func TestProviderSaveDuringNewDraftDoesNotUndoOnApply(t *testing.T) {
	m, client := phaseBFixture(t, store.DefaultConfig())
	add := m.cfgBase
	add.Providers = []store.ProviderConfig{{Name: "service", BaseURL: "https://example.com"}}
	save := m.prepareConfigSave(add, m.cfgRevision)
	m.cfgForm.LogsKeepDays = "30"
	m.stageConfigEdit()
	if err := save(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	checkDraftFields(t, m, "logs.keep_days")
	got, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil || !slices.Equal(got.Providers, client.cfg.Providers) {
		t.Fatalf("next Apply would remove the just-saved provider: %#v, %v", got.Providers, err)
	}
}

func TestRoleModeSelectionAndChipUndo(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Authors = []string{"INVALID_ROLE"}
	m, client := phaseBFixture(t, cfg)
	m.SetActivePage(PageRepos)
	m.repoTab = reposRoutes
	v := ui.NewTester(m.View, 1180, 1300)
	if !v.HasText(m.Text("cfgAuthors")) || client.saveCalls != 0 {
		t.Fatal("legacy invalid role repair not visible on Rules tab")
	}
}

func TestRepoRepairPreservesSelectedLiterals(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "bad", Model: " custom "}, {Name: "BAD", Effort: "high"}}
	m, client := phaseBFixture(t, cfg)
	m.resolveRepoConflict([]int{0, 1}, repoChoices{Name: 1, Mode: 2, Model: 1, Effort: 2})
	if _, err := m.cfgForm.toConfig(cfg); err == nil {
		t.Fatal("invalid merged name bypassed scope validation")
	}
	m.cfgForm.Repos[0].Name = "org/app"
	m.stageConfigEdit()
	got, err := m.cfgForm.toConfig(cfg)
	want := []store.RepoConfig{{Name: "org/app", Model: " custom ", Effort: "high"}}
	if err != nil || !slices.EqualFunc(got.Repos, want, store.EqualRepoConfig) || client.saveCalls != 0 {
		t.Fatalf("rename rewrote selected fields: %#v, %v", got.Repos, err)
	}
}
