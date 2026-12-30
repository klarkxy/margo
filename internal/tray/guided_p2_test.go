package tray

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func TestSettingValuePreservesRuleNameAndModelID(t *testing.T) {
	a := NewApp(sampleClient())
	if got := a.settingValue(store.EffectiveSetting{Key: "routes[0].name", Value: "skip"}); got != "skip" {
		t.Fatalf("route name translated to %q", got)
	}
	if got := a.settingValue(store.EffectiveSetting{Key: "routes[0].model", Value: "light"}); got != "light" {
		t.Fatalf("route model translated to %q", got)
	}
	if got := a.settingValue(store.EffectiveSetting{Key: "repo:acme/app|model", Value: "light"}); got != "light" {
		t.Fatalf("repo model translated to %q", got)
	}
	if got := a.settingName("watch.owners"); got != a.T("repo.owners") {
		t.Fatalf("watch.owners name = %q, want %q", got, a.T("repo.owners"))
	}
	if got := a.settingName("watch.include_forks"); got != a.T("repo.forks") {
		t.Fatalf("watch.include_forks name = %q, want %q", got, a.T("repo.forks"))
	}
}

func TestChangeDisplayUsesEffectiveWatchMode(t *testing.T) {
	a := NewApp(sampleClient())
	before := store.Config{
		Watch: store.WatchConfig{Owners: []string{"acme"}},
		Repos: []store.RepoConfig{{Name: "acme/app", Watch: true}},
	}
	after := store.Config{
		Watch: store.WatchConfig{Owners: []string{"acme"}},
		Repos: []store.RepoConfig{{Name: "acme/app"}},
	}
	diff := assistant.ConfigChanges(before, after)
	if len(diff) != 1 {
		t.Fatalf("diff = %+v", diff)
	}
	rows := a.changeDisplay(diff[0])
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want 1 effective watch mode change", rows)
	}
	if gotBefore := a.settingValue(store.EffectiveSetting{Key: rows[0].Field, Value: rows[0].Before}); gotBefore != a.T("repo.always") {
		t.Fatalf("before = %q, want %q", gotBefore, a.T("repo.always"))
	}
	if gotAfter := a.settingValue(store.EffectiveSetting{Key: rows[0].Field, Value: rows[0].After}); gotAfter != a.T("repo.follow") {
		t.Fatalf("after = %q, want %q", gotAfter, a.T("repo.follow"))
	}
}

func TestCompletedAtUsesReviewFinishedTime(t *testing.T) {
	finished := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	published := finished.Add(3 * time.Hour)
	it := PRItem{
		Activity: published,
		View:     engine.PRView{Last: &engine.AttemptView{FinishedAt: finished}},
	}
	if got := completedAt(it); !got.Equal(finished) {
		t.Fatalf("completedAt = %v, want %v", got, finished)
	}
}

func TestSettingsSearchFocusClearsHiddenSection(t *testing.T) {
	a := NewApp(sampleClient())
	a.page = string(PageSettings)
	a.settings.section = 2
	a.settings.search = "timeout"
	if got := a.currentFocus(); got != (assistant.Focus{Area: "settings"}) {
		t.Fatalf("focus during settings search = %+v", got)
	}
}
