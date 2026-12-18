package tray

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func manualTestModel(t *testing.T) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Model, cfg.Effort, cfg.Intensity = "base", "high", store.IntensityLight
	cfg.Watch.AutoPost = true
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}, {Name: "another/r"}}
	cfg.Routes = []store.RouteConfig{{Repos: []string{"o/r"}, Authors: []string{"@author"}, Model: "matched", Intensity: store.IntensityMedium}}
	client := &fakeClient{
		cfg: cfg, hasCfg: true, prs: []engine.PRView{testPRView("o/r", 7)},
		status: api.Status{Language: "en", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion},
	}
	m := NewModel(client)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	return m, client
}

func TestManualLinkInheritsAndPreviewNeverEntersPayload(t *testing.T) {
	m, client := manualTestModel(t)
	m.cfgForm.Model = "unsaved"
	m.stageConfigEdit()
	m.setManualReviewOpen(true)
	v := ui.NewTester(m.View, 1164, 751)
	if v.HasText("another/r") || v.HasText(m.Text("fullReviewCheckbox")) || !v.HasText(m.Text("qManualDraft")) {
		t.Fatalf("unexpected initial controls: %q", v.Texts())
	}
	v.Type("https://github.com/o/r/pull/7")
	v.Frame()
	summary := m.manualSummary(m.enqueuePR)
	if !v.HasText(summary) || !strings.Contains(summary, "matched") || !strings.Contains(summary, "12") || strings.Contains(summary, "unsaved") || v.HasText("another/r") {
		t.Fatalf("unexpected preview %q: %q", summary, v.Texts())
	}
	v.Key(0, ui.KeyEnter)
	waitPhaseB(t, func() bool { v.Frame(); return m.enqueueSuccess == "o/r#7" })
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.reviewRequests) != 1 || client.reviewRequests[0] != (reviewRequest{pr: "o/r#7", via: "tray"}) || client.saveCalls != 0 || client.postCalls != 0 || !m.cfgDirty {
		t.Fatalf("inherited request=%+v saves=%d posts=%d", client.reviewRequests, client.saveCalls, client.postCalls)
	}
}

func TestManualOverridesOnlyApplyOnce(t *testing.T) {
	m, client := manualTestModel(t)
	m.setManualReviewOpen(true)
	v := ui.NewTester(m.View, 480, 750)
	click := func(text string) {
		t.Helper()
		if err := v.Click(text); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	v.Type("o/r#7")
	click(m.Text("manualAdjust"))
	click(m.Text("effortLow"))
	click(m.Text("intensityLight"))
	click(m.Text("fullReviewCheckbox"))
	click(m.Text("manualReset"))
	if m.manualEnqueueForm().params() != (state.ReviewParams{}) {
		t.Fatal("reset left overrides")
	}
	click(m.Text("effortLow"))
	click(m.Text("fullReviewCheckbox"))
	click(m.Text("manualAdjust"))
	if !strings.Contains(m.manualSummary(m.enqueuePR), "12") {
		t.Fatal("full review removed the group limit")
	}
	click(m.Text("qEnqueueBtn"))
	waitPhaseB(t, func() bool { v.Frame(); return m.enqueueSuccess == "o/r#7" })
	if m.manualInput != (manualInput{}) {
		t.Fatalf("successful override was retained: %+v", m.manualInput)
	}
	clickTestFieldPlaceholder(t, v, m.Text("qPRPlaceholder"))
	v.Type("https://github.com/unseen/project/pull/13")
	click(m.Text("qEnqueueBtn"))
	waitPhaseB(t, func() bool { v.Frame(); return m.enqueueSuccess == "unseen/project#13" })
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.reviewRequests) != 2 || client.reviewRequests[0].params != (state.ReviewParams{Effort: "low", Full: true}) || client.reviewRequests[1].params != (state.ReviewParams{}) || client.saveCalls != 0 || client.postCalls != 0 {
		t.Fatalf("unexpected overrides, writes or posts: %+v, %d, %d", client.reviewRequests, client.saveCalls, client.postCalls)
	}
}

func TestManualRepositorySelectionUsesOnlyDistinctNamedRepos(t *testing.T) {
	m := NewModel(&fakeClient{})
	m.discovery.inventory = api.WatchInventory{State: "complete", Repos: []api.WatchRepo{{}, {Name: "o/r", InScope: true}, {Name: "O/R"}, {Name: "incomplete"}}}
	choices := func(raw string) []api.WatchRepo {
		repos, _ := m.manualRepoChoices(store.Config{}, raw, false)
		return repos
	}
	if options := choices("#17"); len(options) != 1 || m.selectedEnqRepo != "o/r" || !m.autoRepo {
		t.Fatalf("single usable repo: %v, %q", options, m.selectedEnqRepo)
	}
	m.discovery.inventory.Repos = append(m.discovery.inventory.Repos, api.WatchRepo{Name: "other/project"})
	if options := choices("17"); len(options) != 2 || m.selectedEnqRepo != "" {
		t.Fatalf("implicit selection survived new ambiguity: %v, %q", options, m.selectedEnqRepo)
	}
	m.selectedEnqRepo = "other/project"
	if options := choices("o/r#17"); len(options) != 0 || m.selectedEnqRepo != "" {
		t.Fatal("complete reference retained a hidden repository choice")
	}
}

func TestManualListEntryAndExplicitAdjustment(t *testing.T) {
	for _, adjust := range []bool{false, true} {
		t.Run(fmt.Sprint(adjust), func(t *testing.T) {
			m, client := manualTestModel(t)
			m.SetWBMode(wbModePRs)
			m.Select("o/r", 7)
			m.manualInput = manualInput{enqueuePR: "another/r#19", enqueueFull: true, enqueueEffortIdx: 1}
			original := m.manualInput
			done := make(chan struct{}, 1)
			m.Redraw = func() { done <- struct{}{} }
			v := ui.NewTester(m.View, 1164, 751)
			click := func(label string) {
				t.Helper()
				if err := v.Click(label); err != nil {
					t.Fatalf("click %q: %v %q", label, err, v.Texts())
				}
				v.Frame()
			}
			var want state.ReviewParams
			if adjust {
				click(m.Text("manualAdjust"))
				if m.enqueuePR != "o/r#7" || !m.enqueueOverridesOpen {
					t.Fatal("missing prefilled target")
				}
				click(m.Text("intensityLight"))
				want.Intensity = store.IntensityLight
				click(m.Text("qEnqueueBtn"))
			} else {
				click(m.Text("rerun"))
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("request did not complete")
			}
			v.Frame()
			if adjust {
				click(m.Text("cancel"))
			}
			if m.manualInput != original || len(client.reviewRequests) != 1 || client.reviewRequests[0] != (reviewRequest{pr: "o/r#7", params: want, via: "tray"}) {
				t.Fatalf("list request leaked another draft: %+v %+v", m.manualInput, client.reviewRequests)
			}
		})
	}
}

func TestManualRowEditorRestoresPastedDraftOnNavigation(t *testing.T) {
	for _, action := range []string{"link", "sidebar"} {
		t.Run(action, func(t *testing.T) {
			m, client := manualTestModel(t)
			other := testPRView("o/r", 8)
			other.Request = &state.Request{Via: "tray"}
			client.prs = append(client.prs, other)
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.SetWBMode(wbModePRs)
			m.Select("o/r", 7)
			original := manualInput{enqueuePR: "another/r#19", enqueueEffortIdx: 2, enqueueFull: true}
			m.manualInput = original
			v := ui.NewTester(m.View, 1164, 751)
			if err := v.Click(m.Text("manualAdjust")); err != nil {
				t.Fatal(err)
			}
			session := m.enqueueFormSession
			label := m.Text("customLinkToggle")
			if action == "sidebar" {
				label = other.Title
			}
			if err := v.Click(label); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.suspendedInput != nil || m.manualInput != original || m.enqueueFormSession == session {
				t.Fatalf("navigation did not restore the draft: %+v", m.manualInput)
			}
			if action == "sidebar" {
				if repo, n := m.Selection(); repo != "o/r" || n != 8 || m.enqueueAdvOpen {
					t.Fatalf("selected %s#%d with editor open=%t", repo, n, m.enqueueAdvOpen)
				}
			} else if !m.enqueueAdvOpen || !v.HasText(m.Text("refHint")) {
				t.Fatal("link editor missing")
			}
		})
	}
}

func TestManualRowReceiptPreservesPastedDraftGuard(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%t", late), func(t *testing.T) {
			m, client := manualTestModel(t)
			m.SetWBMode(wbModePRs)
			m.Select("o/r", 7)
			m.setManualReviewOpen(true)
			m.enqueuePR = "https://github.com/Another/R/pull/019"
			m.enqueueFull = true
			original := m.manualInput
			submit := m.prepareManualEnqueue()
			if submit == nil {
				t.Fatal("missing pasted-link request")
			}
			m.setManualReviewOpen(false)
			if err := submit(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.applyManualEnqueueResult()
			gate := &gatedEnqueueClient{fakeClient: client, started: make(chan struct{}), release: make(chan struct{})}
			m.client = gate
			v := ui.NewTester(m.View, 1164, 751)
			click := func(key string) {
				t.Helper()
				if err := v.Click(m.Text(key)); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			click("manualAdjust")
			click("qEnqueueBtn")
			select {
			case <-gate.started:
			case <-time.After(3 * time.Second):
				t.Fatal("missing row request")
			}
			if late {
				click("customLinkToggle")
				if m.suspendedInput == nil {
					t.Error("switched editors during submission")
				}
				click("cancel")
			}
			close(gate.release)
			waitPhaseB(t, func() bool { v.Frame(); return !m.manualEnqueueBusy() })
			v.Frame()
			if !late {
				if m.enqueueSuccess != "o/r#7" {
					t.Fatal("row success missing")
				}
				click("cancel")
			}
			click("customLinkToggle")
			submitButton, ok := v.AccessByRole(ui.RoleButton, m.Text("qEnqueueBtn"))
			if m.manualInput != original || !ok || !submitButton.Disabled || !v.HasText(m.Text("reviewAgain")) {
				t.Fatalf("pasted draft lost its repeat guard: %q", v.Texts())
			}
			v.Key(0, ui.KeyEnter)
			if m.prepareManualEnqueue() != nil || m.manualEnqueueBusy() {
				t.Fatal("unguarded repeat submitted")
			}
			if late {
				m.enqueuePR = "O/R#07"
				m.manualEnqueueEdited()
				v.Frame()
				if !v.HasText(m.Text("reviewAgain")) || m.prepareManualEnqueue() != nil {
					t.Fatal("late row success was not guarded")
				}
			}
			client.mu.Lock()
			defer client.mu.Unlock()
			if len(client.reviewRequests) != 2 || client.saveCalls != 0 || client.postCalls != 0 {
				t.Fatalf("unexpected requests=%+v saves=%d posts=%d", client.reviewRequests, client.saveCalls, client.postCalls)
			}
		})
	}
}
