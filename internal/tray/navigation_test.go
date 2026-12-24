package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestSectionNavigationRestoresTabsAndHonorsShortcuts(t *testing.T) {
	m, _ := phaseBFixture(t, store.DefaultConfig())
	v := ui.NewTester(m.View, 1180, 760)
	click := func(key string) {
		t.Helper()
		if err := v.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	click("poolQuickPick")
	click("navConfig")
	click("subPolling")
	click("navRepos")
	click("routesTab")
	click("navTelemetry")
	click("uLocalResources")
	click("navWorkbench")
	if m.destination() != navReviews || m.ActivePage() != PageWorkbench || !v.HasText(m.Text("ovRecentRuns")) {
		t.Fatalf("overview navigation failed: dest=%d page=%d", m.destination(), m.ActivePage())
	}
	click("navRuns")
	if m.destination() != navRuns || m.ActivePage() != PageRuns {
		t.Fatal("runs should be their own primary destination")
	}
	click("navTelemetry")
	if m.telemetryTab != telemetryResources {
		t.Fatal("lost resource tab")
	}
	click("navRepos")
	if m.repoTab != reposRoutes {
		t.Fatal("lost route tab")
	}
	click("subModel")
	if m.destination() != navModels || m.modelTab != modelsPools {
		t.Fatal("lost pools tab")
	}
	click("navConfig")
	if m.ConfigSubPage() != ConfigSubPolling {
		t.Fatal("lost scheduling tab")
	}
	m.JumpToModelSettings()
	if m.destination() != navModels || m.modelTab != modelsProviders {
		t.Fatal("model setup must show providers")
	}
	m.openRepoList("o/r")
	if m.destination() != navRepositories || m.repoTab != reposList || m.repoQuery != "o/r" {
		t.Fatal("repository link must open list")
	}
}
