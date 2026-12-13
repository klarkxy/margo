package tray

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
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
				cfg.Watch.Authors = []string{"OWNER", "MEMBER", "COLLABORATOR"}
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

func TestReadRecoveryDoesNotDiscardEditsMadeDuringFailure(t *testing.T) {
	m, client := phaseBFixture(t, store.DefaultConfig())
	client.cfgErr = errors.New("invalid configuration")
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	client.cfgErr = nil
	client.cfg.Logs.KeepDays = 90
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.cfgForm.LogsKeepDays = "30"
	m.stageConfigEdit()
	m.syncConfigFormUI()
	checkDraftFields(t, m, "logs.keep_days")
	if m.cfgForm.LogsKeepDays != "30" || m.cfgBase.Logs.KeepDays != 0 {
		t.Fatal("a late recovery replaced or rebased newer edits")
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
