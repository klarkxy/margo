package tray

import (
	"errors"
	"fmt"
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
				cfg.Repos = []store.RepoConfig{{Name: "Acme/app", Path: " /repo ", Model: "custom", Effort: "high"}}
				wait := true
				cfg.Watch.WaitForChecks = &wait
			}
			m, client := phaseBFixture(t, cfg)
			m.SetConfigSubPage(ConfigSubUI)
			view := ui.NewTester(m.View, 1164, 751)
			if err := view.Click("30d"); err != nil {
				t.Fatal(err)
			}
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
	cfg.Repos = []store.RepoConfig{{Name: "Org/A", Path: "/a"}, {Name: "org/B", Path: "/b"}}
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
	f.Repos[0].Path = "/edited"
	m.stageConfigEdit()
	checkDraftFields(t, m, "repos.order", "repos.org/b.path", "watch.limits.per_hour")
	f.LimitPerHour = ""
	f.Repos[0], f.Repos[1] = f.Repos[1], f.Repos[0]
	m.stageConfigEdit()
	checkDraftFields(t, m, "repos.org/b.path")
	f.Repos[1].Path = "/b"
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
		Repos:     []store.RepoConfig{{Name: "org/app", Path: "/app"}},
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
	next.Providers[0].Name, next.People[0].Login, next.Repos[0].Path = "changed", "changed", "changed"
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
	for _, authors := range [][]string{nil, {}, {"owner", "Member", "MEMBER", "collaborator"}} {
		cfg := store.DefaultConfig()
		cfg.Watch.Authors = authors
		m, client := phaseBFixture(t, cfg)
		m.SetActivePage(PageRepos)
		m.repoTab = reposScope
		m.advRepoRulesOpen = true
		view := ui.NewTester(m.View, 1180, 1300)
		for i := 0; i < 2; i++ {
			if err := view.Click(m.Text("roleMember")); err != nil {
				t.Fatal(err)
			}
			view.Frame()
			if i == 0 {
				checkDraftFields(t, m, "watch.authors")
			}
		}
		checkDraftFields(t, m)
		got, err := m.cfgForm.toConfig(m.cfgBase)
		if err != nil || !reflect.DeepEqual(got.Watch.Authors, authors) || client.saveCalls != 0 {
			t.Fatalf("authors=%#v want %#v err=%v saves=%d", got.Watch.Authors, authors, err, client.saveCalls)
		}
	}
}

func TestPresetUndoRestoresInitialValue(t *testing.T) {
	for _, tc := range []struct {
		page                int
		field, other, start string
	}{
		{ConfigSubPolling, "concurrency", "3", "2"},
		{ConfigSubPolling, "watch.interval", "15m", "2m"},
		{ConfigSubPolling, "watch.job_timeout", "30m", "45m"},
		{ConfigSubPolling, "watch.limits.per_hour", "10", "3"},
		{ConfigSubUI, "logs.keep_days", "30d", "14d"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Concurrency = 0
			cfg.Watch.JobTimeout = "45m0s"
			m, client := phaseBFixture(t, cfg)
			m.SetConfigSubPage(tc.page)
			m.advPollingOpen = true
			if tc.field == "concurrency" {
				tc.other = fmt.Sprintf(m.Text("cfgPRCount"), tc.other)
				tc.start = fmt.Sprintf(m.Text("cfgPRCount"), tc.start)
			}
			view := ui.NewTester(m.View, 1180, 1300)
			if err := view.Click(tc.other); err != nil {
				t.Fatal(err)
			}
			view.Frame()
			checkDraftFields(t, m, tc.field)
			if err := view.Click(tc.start); err != nil {
				t.Fatal(err)
			}
			view.Frame()
			checkDraftFields(t, m)
			if client.saveCalls != 0 {
				t.Fatal("preset selection wrote configuration")
			}
		})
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
	m, client := phaseBFixture(t, store.DefaultConfig())
	m.SetActivePage(PageRepos)
	m.repoTab = reposScope
	m.advRepoRulesOpen = true
	v := ui.NewTester(m.View, 1180, 1300)
	click := func(key string) {
		t.Helper()
		if err := v.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	click("roleMember")
	if m.cfgForm.usesDefaultAuthors() {
		t.Fatal("modified defaults still shown as inherited")
	}
	click("roleMember")
	checkDraftFields(t, m)
	if !m.cfgForm.usesDefaultAuthors() {
		t.Fatal("chip undo did not restore inherited mode")
	}
	click("repoRolesCustom")
	checkDraftFields(t, m, "watch.authors")
	click("roleMember")
	click("roleMember")
	checkDraftFields(t, m, "watch.authors")
	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil || m.cfgForm.usesDefaultAuthors() || next.Watch.Authors == nil || watchAuthorsCustomized(m.cfgForm.WatchAuthors) {
		t.Fatalf("explicit custom mode lost after undo: %#v, %v", next.Watch.Authors, err)
	}
	click("repoRolesDefault")
	checkDraftFields(t, m)
	if client.saveCalls != 0 {
		t.Fatal("mode change saved the draft")
	}
}

func TestRepoRepairPreservesSelectedLiterals(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "bad", Path: " keep this path ", Model: "custom"}, {Name: "BAD", Effort: "high"}, {Path: " local one "}, {Path: " local two "}}
	m, client := phaseBFixture(t, cfg)
	m.resolveRepoConflict([]int{0, 1}, repoChoices{Name: 1, Mode: 2, Path: 1, Model: 1, Effort: 2})
	if _, err := m.cfgForm.toConfig(cfg); err == nil {
		t.Fatal("invalid merged name bypassed scope validation")
	}
	m.cfgForm.Repos[0].Name = "org/app"
	m.stageConfigEdit()
	got, err := m.cfgForm.toConfig(cfg)
	want := []store.RepoConfig{{Name: "org/app", Path: " keep this path ", Model: "custom", Effort: "high"}, cfg.Repos[2], cfg.Repos[3]}
	if err != nil || !slices.Equal(got.Repos, want) || client.saveCalls != 0 {
		t.Fatalf("rename rewrote selected or local fields: %#v, %v", got.Repos, err)
	}
}
