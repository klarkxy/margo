package tray

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func onboardingModel(t *testing.T, lang string, setup func(*fakeClient)) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	f := &fakeClient{
		status: api.Status{Language: lang, APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"},
		cfg:    cfg, hasCfg: true,
	}
	if setup != nil {
		setup(f)
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetActivePage(PageWorkbench)
	return m, f
}

func onboardingIndex(texts []string, want string) int {
	for i, text := range texts {
		if text == want {
			return i
		}
	}
	return -1
}

// clickButtonBelow ignores a top bar control with the same label and clicks
// the action inside the workbench surface instead.
func clickButtonBelow(t *testing.T, v *ui.Tester, name string, minY float32) {
	t.Helper()
	for _, item := range v.AccessAll() {
		if item.Role == ui.RoleButton && item.Name == name && item.Bounds.Y >= minY && item.Bounds.W > 0 {
			v.ClickAt(item.Bounds.X+item.Bounds.W/2, item.Bounds.Y+item.Bounds.H/2)
			v.Frame()
			return
		}
	}
	t.Fatalf("button %q below y=%v missing: %q", name, minY, v.Texts())
}

func TestCompactAllPRsEmptyStatesOfferNextAction(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			m, _ := onboardingModel(t, lang, func(f *fakeClient) {
				f.prs = []engine.PRView{testPRView("o/r", 42)}
			})
			m.setup.progress.Hidden = true
			m.SetWBMode(wbModePRs)
			m.searchQuery = "no-match"
			v := ui.NewTester(m.View, 360, 550)
			v.Frame()
			if !v.HasText(m.Text("noMatchesHint")) {
				t.Fatalf("missing next step: %q", v.Texts())
			}
			if err := v.Click(m.Text("clearFilters")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.searchQuery != "" || v.HasText(m.Text("noMatchesHint")) {
				t.Fatalf("filters did not clear: %q", v.Texts())
			}
		})
	}
}

func TestUIOnboardingSingleSurface(t *testing.T) {
	t.Run("fresh install renders one guide and can exit", func(t *testing.T) {
		m, f := onboardingModel(t, "zh", nil)
		saves := 0
		var last Prefs
		m.BindPrefs(Prefs{}, func(p Prefs) error { saves++; last = p; return nil })
		for _, size := range baselineSizes {
			v := ui.NewTester(m.View, size.w, size.h)
			baselineSettle(t, m, v, func(v *ui.Tester) bool {
				return exactTextCount(v.Texts(), m.Text("setupTitle")) == 1
			})
			baselineNoOverflow(t, v, size)
			if v.HasText(m.Text("emptyHint")) || v.HasText(fmt.Sprintf(m.Text("wbModeInbox"), 0)) {
				t.Fatalf("%dx%d showed a second empty surface: %q", size.w, size.h, v.Texts())
			}
			texts := v.Texts()
			model, scope, publish := onboardingIndex(texts, m.Text("setupModelTitle")), onboardingIndex(texts, m.Text("setupScopeTitle")), onboardingIndex(texts, m.Text("setupPublishTitle"))
			if model < 0 || scope <= model || publish <= scope {
				t.Fatalf("%dx%d setup steps out of order: %q", size.w, size.h, texts)
			}
			visibleLabel(t, v, m.Text("suggestModel"), float32(size.w), float32(size.h))
			visibleLabel(t, v, m.Text("setupHide"), float32(size.w), float32(size.h))
			if _, ok := v.AccessByRole(ui.RoleButton, m.Text("suggestModel")); !ok {
				t.Fatalf("%dx%d primary model action missing: %q", size.w, size.h, texts)
			}
		}

		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return exactTextCount(v.Texts(), m.Text("setupTitle")) == 1 })
		m.mu.Lock()
		gen := m.providerStatusGen
		m.mu.Unlock()
		if gen != 1 {
			t.Fatalf("provider status load generation = %d, want one load", gen)
		}
		for range 3 {
			v.Frame()
		}
		m.mu.Lock()
		if after := m.providerStatusGen; after != gen {
			m.mu.Unlock()
			t.Fatalf("rendering the guide reloaded provider statuses: gen %d -> %d", gen, after)
		}
		m.mu.Unlock()
		if !v.HasText(m.Text("setupStateNotDone")) || !v.HasText(m.Text("setupStatePending")) {
			t.Fatalf("step state basis missing: %q", v.Texts())
		}

		for range 3 {
			clickSetup(t, m, v, "setupSkip")
		}
		if m.setup.progress != (SetupProgress{SkipModel: true, SkipScope: true, SkipPublish: true}) {
			t.Fatalf("skip progress = %+v", m.setup.progress)
		}
		if !v.HasText(m.Text("setupSkipped")) || !v.HasText(m.Text("setupResume")) {
			t.Fatalf("skipped state not shown: %q", v.Texts())
		}
		for range 3 {
			clickSetup(t, m, v, "setupResume")
		}
		if m.setup.progress != (SetupProgress{}) {
			t.Fatalf("resume progress = %+v", m.setup.progress)
		}

		before := saves
		clickSetup(t, m, v, "setupHide")
		if saves != before+1 || !last.Setup.Hidden {
			t.Fatalf("hide wrote %d prefs saves, last=%+v", saves-before, last)
		}
		assertSetupReadOnly(t, m, f)
		if m.setupGuide() != nil || exactTextCount(v.Texts(), m.Text("setupTitle")) != 0 {
			t.Fatal("guide stayed visible after hiding")
		}
		if !v.HasText(m.Text("emptyHint")) || !v.HasText(m.Text("setupReopen")) {
			t.Fatalf("normal empty state or reopen path missing after hiding: %q", v.Texts())
		}
		if repo, number := m.Selection(); repo != "" || number != 0 {
			t.Fatalf("empty state pretended a PR was selected: %s#%d", repo, number)
		}
		if err := v.Click(m.Text("customLinkToggle")); err != nil {
			t.Fatalf("manual review quick action: %v", err)
		}
		v.Frame()
		if !m.enqueueAdvOpen {
			t.Fatal("manual review quick action did not open the editor")
		}
		v.Click(m.Text("cancel"))
		v.Frame()
		if m.enqueueAdvOpen {
			t.Fatal("manual review editor did not close")
		}
		m.navigate(navReviews)
		v.Frame()
		clickSetup(t, m, v, "setupReopen")
		if m.setupGuide() == nil || exactTextCount(v.Texts(), m.Text("setupTitle")) != 1 {
			t.Fatalf("explicit reopen did not show the guide: %q", v.Texts())
		}
		v.Key(0, ui.KeyEscape)
		v.Frame()
		if m.setupGuide() != nil || exactTextCount(v.Texts(), m.Text("setupTitle")) != 0 || !v.HasText(m.Text("emptyHint")) {
			t.Fatalf("escaping the reopened guide did not restore the empty state: %q", v.Texts())
		}
		if saves != before+1 {
			t.Fatalf("reopen and escape wrote prefs: saves=%d want %d", saves, before+1)
		}
		assertSetupReadOnly(t, m, f)
	})

	t.Run("pending work keeps content and collapses the guide", func(t *testing.T) {
		m, f := onboardingModel(t, "zh", func(f *fakeClient) {
			f.prs = []engine.PRView{errorPRView("o/r", 7, "failed-run")}
			f.prs[0].Title = "Broken pull request"
		})
		m.BindPrefs(Prefs{}, func(Prefs) error { return nil })
		m.Select("o/r", 7)
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText("Broken pull request") })
		if exactTextCount(v.Texts(), m.Text("setupTitle")) != 0 || v.HasText(m.Text("setupModelTitle")) {
			t.Fatalf("guide expanded over pending work: %q", v.Texts())
		}
		collapsed := fmt.Sprintf(m.Text("setupCollapsed"), 0, 3)
		if !v.HasText(collapsed) {
			t.Fatalf("collapsed guide line missing: %q", v.Texts())
		}
		if err := v.Click(collapsed); err != nil {
			t.Fatalf("expand guide line: %v", err)
		}
		v.Frame()
		if !v.HasText(m.Text("setupModelTitle")) || !v.HasText("Broken pull request") {
			t.Fatalf("expanded prompt hid pending work: %q", v.Texts())
		}
		if err := v.Click(m.Text("setupTitle")); err != nil {
			t.Fatalf("collapse guide panel: %v", err)
		}
		v.Frame()
		if v.HasText(m.Text("setupModelTitle")) || !v.HasText(collapsed) {
			t.Fatalf("collapsed prompt did not restore the one-line view: %q", v.Texts())
		}

		beforeRepo, beforeNumber := m.Selection()
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubUI)
		v.Frame()
		clickSetup(t, m, v, "setupReopen")
		if !v.HasText(m.Text("setupTitle")) || !v.HasText(m.Text("setupModelTitle")) || !v.HasText("Broken pull request") {
			t.Fatalf("explicit reopen lost the guide or current target: %q", v.Texts())
		}
		v.Key(0, ui.KeyEscape)
		v.Frame()
		if m.setupGuide() != nil || v.HasText(m.Text("setupModelTitle")) || !v.HasText("Broken pull request") {
			t.Fatalf("dismissing the guide did not restore the list and target: %q", v.Texts())
		}
		if repo, number := m.Selection(); repo != beforeRepo || number != beforeNumber {
			t.Fatalf("selection changed from %s#%d to %s#%d", beforeRepo, beforeNumber, repo, number)
		}
		assertSetupReadOnly(t, m, f)
	})

	t.Run("priority targets win over the full guide", func(t *testing.T) {
		t.Run("manual editor", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", nil)
			m.setManualReviewOpen(true)
			v := ui.NewTester(m.View, 1180, 760)
			v.Frame()
			if !v.HasText(m.Text("qEnqueueBtn")) || exactTextCount(v.Texts(), m.Text("setupTitle")) != 0 || v.HasText(m.Text("setupModelTitle")) {
				t.Fatalf("manual editor was covered by onboarding: %q", v.Texts())
			}
		})
		t.Run("notification target", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", nil)
			m.mu.Lock()
			m.notification = &notificationDetail{repo: "o/r", number: 7, loading: true}
			m.mu.Unlock()
			v := ui.NewTester(m.View, 1180, 760)
			v.Frame()
			if !v.HasText(m.Text("notificationLoading")) || !v.HasText("o/r#7") || exactTextCount(v.Texts(), m.Text("setupTitle")) != 0 || v.HasText(m.Text("setupModelTitle")) {
				t.Fatalf("notification target was covered by onboarding: %q", v.Texts())
			}
		})
		t.Run("explicit selection", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", func(f *fakeClient) {
				f.prs = []engine.PRView{testPRView("o/r", 7)}
			})
			m.Select("o/r", 7)
			v := ui.NewTester(m.View, 1180, 760)
			v.Frame()
			if exactTextCount(v.Texts(), m.Text("setupTitle")) != 0 || v.HasText(m.Text("setupModelTitle")) {
				t.Fatalf("explicit selection was covered by onboarding: %q", v.Texts())
			}
			if repo, number := m.Selection(); repo != "o/r" || number != 7 {
				t.Fatalf("selection changed to %s#%d", repo, number)
			}
		})
	})

	t.Run("existing manual-only install survives transient key read failure", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Model = "auto/grok-4.7"
		cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
		f := &fakeClient{status: api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"}, cfg: cfg, hasCfg: true}
		m := NewModel(f)
		m.SetWindowVisible(true)
		m.BindPrefs(Prefs{Setup: SetupProgress{ManualOnly: true, KeepLocal: true}}, func(Prefs) error { return nil })
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.metrics.Doctor = passingDoctorResults()
		m.configSnap.ActiveGitHubUser = "octocat"
		m.SetActivePage(PageWorkbench)
		m.mu.Lock()
		m.providerStatuses = []api.ProviderStatus{{Name: "auto", KeyStoreError: "keyring temporarily locked"}}
		m.providerStatusLoaded = true
		m.providerStatusLoading = false
		gen := m.providerStatusGen
		m.mu.Unlock()
		if g := m.setupGuide(); g != nil {
			t.Fatalf("existing installation re-enrolled by a transient key failure: %+v", g)
		}
		v := ui.NewTester(m.View, 1180, 760)
		for range 3 {
			v.Frame()
		}
		if exactTextCount(v.Texts(), m.Text("setupTitle")) != 0 || v.HasText(m.Text("setupModelTitle")) || !v.HasText(m.Text("emptyHint")) {
			t.Fatalf("existing installation saw onboarding again: %q", v.Texts())
		}
		m.mu.Lock()
		if after := m.providerStatusGen; after != gen {
			m.mu.Unlock()
			t.Fatalf("hidden guide reloaded provider statuses: %d -> %d", gen, after)
		}
		m.mu.Unlock()

		m.mu.Lock()
		m.providerStatuses = nil
		m.providerStatusesErr = fmt.Errorf("status read failed")
		m.mu.Unlock()
		m.setup.progress = SetupProgress{ManualOnly: true, KeepLocal: true}
		if g := m.setupGuide(); g != nil {
			t.Fatalf("existing installation re-enrolled by a transient status error: %+v", g)
		}
	})

	t.Run("empty states stay distinct and actionable", func(t *testing.T) {
		t.Run("no pull requests", func(t *testing.T) {
			m, f := onboardingModel(t, "zh", nil)
			m.BindPrefs(Prefs{Setup: SetupProgress{Hidden: true}}, func(Prefs) error { return nil })
			m.setup.progress.Hidden = true
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			if !v.HasText(m.Text("emptyHint")) || v.HasText(m.Text("setupModelTitle")) || v.HasText(m.Text("inboxEmpty")) {
				t.Fatalf("no-PR empty state wrong: %q", v.Texts())
			}
			if repo, number := m.Selection(); repo != "" || number != 0 {
				t.Fatalf("no-PR empty state selected %s#%d", repo, number)
			}
			clickButtonBelow(t, v, m.Text("customLinkToggle"), 100)
			if !m.enqueueAdvOpen {
				t.Fatal("no-PR empty state did not open manual review")
			}
			assertSetupReadOnly(t, m, f)
		})
		t.Run("inbox done", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", func(f *fakeClient) {
				f.prs = []engine.PRView{testPRView("klarkxy/margo", 151)}
				f.prs[0].Title = "Idle pull request"
			})
			m.BindPrefs(Prefs{Setup: SetupProgress{Hidden: true}}, func(Prefs) error { return nil })
			m.setup.progress.Hidden = true
			v := ui.NewTester(m.View, 1180, 760)
			v.Frame()
			if !v.HasText(m.Text("inboxEmpty")) || v.HasText("Idle pull request") || v.HasText(m.Text("emptyHint")) {
				t.Fatalf("finished inbox empty state wrong: %q", v.Texts())
			}
			if repo, number := m.Selection(); repo != "" || number != 0 {
				t.Fatalf("finished inbox selected %s#%d", repo, number)
			}
			clickButtonBelow(t, v, m.Text("wbModePRs"), 100)
			if m.WBMode() != wbModePRs || !v.HasText("Idle pull request") {
				t.Fatalf("view all PRs failed: mode=%d %q", m.WBMode(), v.Texts())
			}
		})
		t.Run("search no results", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", func(f *fakeClient) {
				f.prs = []engine.PRView{testPRView("klarkxy/margo", 151)}
				f.prs[0].Title = "Idle pull request"
			})
			m.BindPrefs(Prefs{Setup: SetupProgress{Hidden: true}}, func(Prefs) error { return nil })
			m.setup.progress.Hidden = true
			m.SetWBMode(wbModePRs)
			m.searchQuery = "no-such-pr"
			v := ui.NewTester(m.View, 1180, 760)
			v.Frame()
			if !v.HasText(m.Text("noMatches")) || v.HasText("Idle pull request") {
				t.Fatalf("no-match state wrong: %q", v.Texts())
			}
			if repo, number := m.Selection(); repo != "" || number != 0 {
				t.Fatalf("no-match state selected %s#%d", repo, number)
			}
			clickButtonBelow(t, v, m.Text("clearFilters"), 100)
			if m.searchQuery != "" || !v.HasText("Idle pull request") {
				t.Fatalf("clear filters failed: query=%q %q", m.searchQuery, v.Texts())
			}
		})
		t.Run("repository access blocked", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", func(f *fakeClient) {
				f.status.RepoAccess = []gh.RepoAccess{{Repo: "private/tools", Reviewer: "margo", ReadPulls: gh.AccessNoAccess, WriteReview: gh.AccessAvailable, Blocked: true}}
			})
			m.BindPrefs(Prefs{Setup: SetupProgress{Hidden: true}}, func(Prefs) error { return nil })
			m.setup.progress.Hidden = true
			v := ui.NewTester(m.View, 1180, 760)
			v.Frame()
			if !v.HasText(m.Text("attnAccess")) || !v.HasText("private/tools") || !v.HasText(m.Text("accessBlockedHint")) {
				t.Fatalf("access-blocked state missing: %q", v.Texts())
			}
			if repo, number := m.Selection(); repo != "" || number != 0 {
				t.Fatalf("access-blocked state selected %s#%d", repo, number)
			}
			clickButtonBelow(t, v, m.Text("openRepoAction"), 100)
			if m.ActivePage() != PageRepos || m.repoQuery != "private/tools" {
				t.Fatalf("access action opened page=%d query=%q", m.ActivePage(), m.repoQuery)
			}
		})
		t.Run("service offline", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", nil)
			m.BindPrefs(Prefs{Setup: SetupProgress{Hidden: true}}, func(Prefs) error { return nil })
			m.setup.progress.Hidden = true
			started := make(chan struct{}, 1)
			m.StartService = func() { started <- struct{}{} }
			m.setOffline(api.ErrNotRunning)
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			if !v.HasText(m.Text("serviceOffline")) || !v.HasText(m.Text("offlineHint")) || v.HasText(m.Text("emptyHint")) {
				t.Fatalf("offline state wrong: %q", v.Texts())
			}
			if repo, number := m.Selection(); repo != "" || number != 0 {
				t.Fatalf("offline state selected %s#%d", repo, number)
			}
			clickButtonBelow(t, v, m.Text("startService"), 100)
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("service recovery action did not run")
			}
		})
	})

	t.Run("reopen over an idle selection shows the full guide", func(t *testing.T) {
		m, _ := onboardingModel(t, "zh", func(f *fakeClient) {
			f.prs = []engine.PRView{testPRView("klarkxy/margo", 151)}
			f.prs[0].Title = "Idle pull request"
		})
		m.BindPrefs(Prefs{Setup: SetupProgress{Hidden: true}}, func(Prefs) error { return nil })
		m.setup.progress.Hidden = true
		m.SetWBMode(wbModePRs)
		m.Select("klarkxy/margo", 151)
		v := ui.NewTester(m.View, 1180, 760)
		v.Frame()
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubUI)
		v.Frame()
		clickSetup(t, m, v, "setupReopen")
		if m.WBMode() != wbModeInbox || m.setupGuide() == nil || !v.HasText(m.Text("setupIntro")) ||
			exactTextCount(v.Texts(), m.Text("setupTitle")) != 1 || v.HasText(m.Text("inboxEmpty")) {
			t.Fatalf("explicit reopen over an idle PR did not show the full guide: mode=%d %q", m.WBMode(), v.Texts())
		}
		if repo, number := m.Selection(); repo != "klarkxy/margo" || number != 151 {
			t.Fatalf("reopen changed the remembered selection: %s#%d", repo, number)
		}
		v.Key(0, ui.KeyEscape)
		v.Frame()
		if m.setupGuide() != nil || v.HasText(m.Text("setupModelTitle")) {
			t.Fatal("escape did not dismiss the reopened guide")
		}
		if repo, number := m.Selection(); repo != "klarkxy/margo" || number != 151 {
			t.Fatalf("dismissing the guide lost the selection: %s#%d", repo, number)
		}
	})

	t.Run("compact list ignores an older selection", func(t *testing.T) {
		m, _ := onboardingModel(t, "zh", func(f *fakeClient) {
			f.prs = []engine.PRView{testPRView("klarkxy/margo", 151)}
			f.prs[0].Title = "Idle pull request"
		})
		m.Select("klarkxy/margo", 151)
		v := ui.NewTester(m.View, 480, 750)
		v.Frame()
		if m.compactDetail || !v.HasText(m.Text("setupIntro")) || !v.HasText(m.Text("setupModelTitle")) ||
			exactTextCount(v.Texts(), m.Text("setupTitle")) != 1 || v.HasText(m.Text("inboxEmpty")) {
			t.Fatalf("compact list with an older selection did not show the full guide: %q", v.Texts())
		}
	})

	t.Run("compact empty inbox keeps tabs and runs reachable", func(t *testing.T) {
		m, _ := onboardingModel(t, "zh", func(f *fakeClient) {
			f.attempts = []engine.AttemptView{testAttempt("job-1", "o/r", 7, state.OutcomeSucceeded)}
		})
		m.BindPrefs(Prefs{Setup: SetupProgress{Hidden: true}}, func(Prefs) error { return nil })
		m.setup.progress.Hidden = true
		v := ui.NewTester(m.View, 480, 750)
		v.Frame()
		inbox := fmt.Sprintf(m.Text("wbModeInbox"), 0)
		if !v.HasText(inbox) || !v.HasText(m.Text("wbModePRs")) || !v.HasText(m.Text("navRuns")) {
			t.Fatalf("compact empty inbox dropped the mode tabs or runs entry: %q", v.Texts())
		}
		if err := v.Click(m.Text("navRuns")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.ActivePage() != PageRuns || !v.HasText("o/r#7") {
			t.Fatalf("runs unreachable from compact empty inbox: page=%d %q", m.ActivePage(), v.Texts())
		}
		v.Advance(300 * time.Millisecond)
		if err := v.Click(m.Text("navWorkbench")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.ActivePage() != PageWorkbench || m.WBMode() != wbModeInbox || !v.HasText(inbox) || !v.HasText(m.Text("wbModePRs")) ||
			!v.HasText(m.Text("navRuns")) || !v.HasText(m.Text("emptyHint")) {
			t.Fatalf("returning to empty inbox lost the mode tabs or runs entry: %q", v.Texts())
		}
	})

	t.Run("priority overlay keeps escape from dismissing the guide", func(t *testing.T) {
		t.Run("manual editor", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", func(f *fakeClient) {
				f.prs = []engine.PRView{errorPRView("o/r", 7, "failed-run")}
				f.prs[0].Title = "Broken pull request"
			})
			m.BindPrefs(Prefs{}, func(Prefs) error { return nil })
			m.Select("o/r", 7)
			m.setup.expanded = true
			m.setManualReviewOpen(true)
			v := ui.NewTester(m.View, 1180, 760)
			v.Frame()
			if m.setupGuide() == nil || m.ActivePage() != PageRuns || !v.HasText(m.Text("qEnqueueBtn")) {
				t.Fatalf("guide state or runs editor missing: %q", v.Texts())
			}
			v.Key(0, ui.KeyEscape)
			v.Frame()
			if m.setupGuide() == nil || m.enqueueAdvOpen {
				t.Fatalf("escape dismissed the guide or left the editor open: %q", v.Texts())
			}
			if err := v.Click(m.Text("navWorkbench")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if !v.HasText(m.Text("setupTitle")) {
				t.Fatalf("expanded inbox guide disappeared after the editor closed: %q", v.Texts())
			}
		})
		t.Run("notification target", func(t *testing.T) {
			m, _ := onboardingModel(t, "zh", nil)
			m.setup.expanded = true
			m.mu.Lock()
			m.notification = &notificationDetail{repo: "o/r", number: 7, loading: true}
			m.mu.Unlock()
			v := ui.NewTester(m.View, 1180, 760)
			v.Frame()
			if !v.HasText(m.Text("setupTitle")) || !v.HasText(m.Text("notificationLoading")) {
				t.Fatalf("expanded guide or notification target missing: %q", v.Texts())
			}
			v.Key(0, ui.KeyEscape)
			v.Frame()
			if m.setupGuide() == nil || !v.HasText(m.Text("setupTitle")) || !v.HasText(m.Text("notificationLoading")) {
				t.Fatalf("escape dismissed the guide or notification target: %q", v.Texts())
			}
		})
	})

	t.Run("localized strings stay complete", func(t *testing.T) {
		for _, key := range []string{"setupReopen", "setupHide", "setupIntro", "setupCollapsed", "offlineHint", "inboxEmptyHint", "accessBlockedHint", "openRepoAction"} {
			if strings.TrimSpace(mTextForTest(t, key)) != "" {
				continue
			}
			t.Fatalf("missing %q text", key)
		}
	})
}

func mTextForTest(t *testing.T, key string) string {
	t.Helper()
	for _, lang := range []string{"zh", "en", "ja"} {
		if stringTable[lang][key] == "" {
			t.Fatalf("missing %s text for %q", lang, key)
		}
	}
	return stringTable["zh"][key]
}
