package tray

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestSectionNavigationRestoresTabsAndHonorsShortcuts(t *testing.T) {
	m, _ := phaseBFixture(t, store.DefaultConfig())
	m.setup.escaped = true // navigation test uses an existing installation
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
	click("wbModePRs")
	click("navRuns")
	if m.destination() != navRuns || m.ActivePage() != PageRuns {
		t.Fatal("runs should be their own primary destination")
	}
	click("navWorkbench")
	if m.destination() != navReviews || m.WBMode() != wbModePRs || !v.HasText(m.Text("wbModePRs")) {
		t.Fatal("review navigation lost the selected PR mode")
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

func TestReviewHistoryKeepsSelectionAndHidesDraftActions(t *testing.T) {
	d := draft("history")
	a := testAttempt("run", "o/r", 7, state.OutcomeSucceeded)
	a.DraftID = d.ID
	m := NewModel(&fakeClient{drafts: []store.Draft{d}, attempts: []engine.AttemptView{a}})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	v := ui.NewTester(m.View, 1180, 760)
	for deadline := time.Now().Add(2 * time.Second); !v.HasText(m.Text("localOnly")) && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
		v.Frame()
	}
	click := func(label string) {
		t.Helper()
		if err := v.Click(label); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	click(m.Text("publish"))
	click(fmt.Sprintf("%s 1", m.Text("historyTab")))
	if m.historyDraft != d.ID || v.HasText(m.Text("discardDraft")) || v.HasText(m.Text("draftPreviewPublish")) {
		t.Fatal("history exposed draft actions")
	}
	click(fmt.Sprintf("%s 3", m.Text("resultsTab")))
	if !v.HasText(fmt.Sprintf(m.Text("draftWillPublish"), 1, 2)) || !v.HasText(m.Text("discardDraft")) {
		t.Fatal("selection or actions lost on return")
	}
}
