package tray

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// uiEndToEndFixture builds one settled desktop model with a provider, model
// pool, route, repository, two open PRs and an optional unpublished draft.
// Tests reuse it to walk the whole navigation and publishing surface without
// touching a real service.
func uiEndToEndFixture(t *testing.T, lang string, withDraft bool) (*Model, *fakeClient, *ui.Tester) {
	t.Helper()
	return uiEndToEndFixtureWithKeys(t, lang, withDraft, nil)
}

func uiEndToEndFixtureWithKeys(t *testing.T, lang string, withDraft bool, storedKeys map[string]string) (*Model, *fakeClient, *ui.Tester) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Model = "svc/m1"
	cfg.Providers = []store.ProviderConfig{{Name: "svc", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"svc/m1", "svc/m2"}}}
	cfg.Routes = []store.RouteConfig{{Name: "owners", Authors: []string{"OWNER"}, Model: "svc/m1"}}
	cfg.Repos = []store.RepoConfig{{Name: "acme/app", WatchMode: store.RepoWatchInclude}}

	status := api.Status{Language: lang, Version: "v2.0.0", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}
	status.Watch.Hour, status.Watch.HourLimit = 7, 20
	status.Watch.Day, status.Watch.DayLimit = 32, 100

	a, b := testPRView("acme/app", 12), testPRView("acme/app", 13)
	a.Title, a.Author, a.AuthorAssociation = "Fix tray navigation", "alice", "MEMBER"
	b.Title, b.Author, b.AuthorAssociation = "Add routing rules", "bob", "OWNER"
	var drafts []store.Draft
	if withDraft {
		d := draft("e2e-draft")
		d.Owner, d.Repo, d.Number, d.HeadSHA = "acme", "app", 12, "head"
		drafts = []store.Draft{d}
	}
	f := &fakeClient{
		status: status, cfg: cfg, hasCfg: true,
		prs:          []engine.PRView{a, b},
		drafts:       drafts,
		providerKeys: storedKeys,
		providerStatuses: []api.ProviderStatus{{
			Name: "svc", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL, KeySource: "keyring",
		}},
		providerModels: map[string][]llm.ProviderModel{"svc": {
			{ID: "m1", ContextWindow: 131072},
			{ID: "m2", ContextWindow: 131072},
		}},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.StartService = func() {}
	m.WindowControls = &WindowControls{Minimize: func() {}, ToggleMaximize: func() {}, Close: func() {}, IsMaximized: func() bool { return false }}
	m.setup.escaped = true
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	v := ui.NewTester(m.View, 1180, 760)
	baselineSettle(t, m, v, nil)
	return m, f, v
}

func TestUIEndToEndNavigation(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			m, f, v := uiEndToEndFixture(t, lang, true)
			click := func(label string) {
				t.Helper()
				v.Frame()
				if err := v.Click(label); err != nil {
					t.Fatalf("click %q: %v (texts=%q)", label, err, v.Texts())
				}
				v.Frame()
			}
			if m.destination() != navReviews || m.ActivePage() != PageWorkbench {
				t.Fatalf("initial destination = %d page=%d", m.destination(), m.ActivePage())
			}

			// Settings: change a scheduling field into the shared draft.
			click(m.Text("navConfig"))
			if m.destination() != navSettings {
				t.Fatalf("settings destination = %d", m.destination())
			}
			click(m.Text("subPolling"))
			if m.ConfigSubPage() != ConfigSubPolling {
				t.Fatalf("scheduling subpage = %d", m.ConfigSubPage())
			}
			editLimit(t, v, m.Text("cfgConcurrency"), "3")
			if m.cfgForm.Concurrency != "3" || !m.cfgDirty {
				t.Fatalf("scheduling edit not staged: concurrency=%q dirty=%v", m.cfgForm.Concurrency, m.cfgDirty)
			}

			// Models: open the pools tab from the shared config model.
			click(m.Text("subModel"))
			if m.destination() != navModels {
				t.Fatalf("models destination = %d", m.destination())
			}
			click(m.Text("poolQuickPick"))
			if m.modelTab != modelsPools {
				t.Fatalf("pools tab = %d", m.modelTab)
			}

			// Repositories: switch to routing rules.
			click(m.Text("navRepos"))
			if m.destination() != navRepositories {
				t.Fatalf("repositories destination = %d", m.destination())
			}
			click(m.Text("routesTab"))
			if m.repoTab != reposRoutes {
				t.Fatalf("routing tab = %d", m.repoTab)
			}

			// Navigation memory: models, repositories and settings each return
			// to their own subpage, and the staged edit survives the tour.
			click(m.Text("subModel"))
			if m.destination() != navModels || m.modelTab != modelsPools {
				t.Fatalf("models memory lost: destination=%d tab=%d", m.destination(), m.modelTab)
			}
			click(m.Text("navRepos"))
			if m.destination() != navRepositories || m.repoTab != reposRoutes {
				t.Fatalf("repository memory lost: destination=%d tab=%d", m.destination(), m.repoTab)
			}
			click(m.Text("navConfig"))
			if m.destination() != navSettings || m.ConfigSubPage() != ConfigSubPolling {
				t.Fatalf("settings memory lost: destination=%d sub=%d", m.destination(), m.ConfigSubPage())
			}
			if m.cfgForm.Concurrency != "3" || !m.cfgDirty {
				t.Fatalf("staged edit lost across pages: concurrency=%q dirty=%v", m.cfgForm.Concurrency, m.cfgDirty)
			}

			// Reviews: select PR #13 (b, the first row under the reversed All PRs
			// order), then return to the remembered scheduling subpage and open
			// PR preview on the review defaults subpage.
			click(m.Text("navWorkbench"))
			if m.destination() != navReviews {
				t.Fatalf("reviews destination = %d", m.destination())
			}
			click(m.Text("wbModePRs"))
			if m.WBMode() != wbModePRs {
				t.Fatalf("review mode = %d", m.WBMode())
			}
			click("Add routing rules")
			if repo, number := m.Selection(); repo != "acme/app" || number != 13 {
				t.Fatalf("selection = %s#%d", repo, number)
			}
			click(m.Text("navConfig"))
			if m.ConfigSubPage() != ConfigSubPolling {
				t.Fatalf("settings memory after reviews = %d", m.ConfigSubPage())
			}
			click(m.Text("subReview"))
			if m.ConfigSubPage() != ConfigSubReview {
				t.Fatalf("review defaults subpage = %d", m.ConfigSubPage())
			}
			if v.HasText(m.Text("prApplied")) || m.prPreview.open {
				t.Fatal("PR preview opened without the header toggle")
			}
			click(m.Text("prPreviewToggle"))
			baselineSettle(t, m, v, func(v *ui.Tester) bool {
				return v.HasText(m.Text("prApplied")) && v.HasText(m.Text("prDraft"))
			})
			if !m.prPreview.open {
				t.Fatal("PR preview toggle did not open the comparison")
			}
			s := m.prPreviewSnapshot()
			selected, ok := m.prPreview.current(s)
			if !ok || selected.Key.Number != 13 {
				t.Fatalf("PR preview bound to %+v (ok=%v), want acme/app#13", selected.Key, ok)
			}

			// Leaving and returning keeps the preview bound to the selected PR,
			// the settings subpage and the staged edit.
			click(m.Text("navRepos"))
			click(m.Text("navConfig"))
			if m.ConfigSubPage() != ConfigSubReview || !m.prPreview.open {
				t.Fatalf("preview memory lost: sub=%d open=%v", m.ConfigSubPage(), m.prPreview.open)
			}
			s = m.prPreviewSnapshot()
			selected, ok = m.prPreview.current(s)
			if !ok || selected.Key.Number != 13 {
				t.Fatalf("PR preview after return bound to %+v (ok=%v)", selected.Key, ok)
			}

			// Explicit jumps override the remembered subpage and model section.
			m.JumpToModelSettings()
			v.Frame()
			if m.destination() != navModels || m.modelTab != modelsProviders {
				t.Fatalf("JumpToModelSettings landed on destination=%d tab=%d", m.destination(), m.modelTab)
			}
			click(m.Text("navConfig"))
			if m.ConfigSubPage() != ConfigSubReview {
				t.Fatalf("settings memory changed by model jump: %d", m.ConfigSubPage())
			}
			m.JumpToLimits()
			v.Frame()
			if m.destination() != navSettings || m.ConfigSubPage() != ConfigSubPolling {
				t.Fatalf("JumpToLimits landed on destination=%d sub=%d", m.destination(), m.ConfigSubPage())
			}
			m.JumpToPublishSettings()
			v.Frame()
			if m.ConfigSubPage() != ConfigSubPublish {
				t.Fatalf("JumpToPublishSettings landed on sub=%d", m.ConfigSubPage())
			}
			m.openRepoList("acme/app")
			v.Frame()
			if m.destination() != navRepositories || m.repoTab != reposList || m.repoQuery != "acme/app" || !m.repoShortcutQuery {
				t.Fatalf("openRepoList lost target: destination=%d tab=%d query=%q shortcut=%v", m.destination(), m.repoTab, m.repoQuery, m.repoShortcutQuery)
			}
			m.navigate(navTelemetry)
			v.Frame()
			if m.repoShortcutQuery {
				t.Fatal("leaving a repository shortcut kept the filter")
			}
			m.navigate(navSettings)
			v.Frame()
			if m.ConfigSubPage() != ConfigSubPublish {
				t.Fatalf("publish subpage memory lost: %d", m.ConfigSubPage())
			}
			m.navigate(navReviews)
			v.Frame()
			if m.WBMode() != wbModePRs || v.HasText(m.Text("prApplied")) {
				t.Fatalf("review mode lost or preview leaked to workbench: mode=%d", m.WBMode())
			}

			// Navigation, preview and explicit jumps must stay read-only.
			f.mu.Lock()
			saves, posts, reconciled := f.saveCalls, f.postCalls, len(f.reconciled)
			reviews, cancels, probes, keys := len(f.reviewRequests), len(f.cancelRequests), len(f.probeCalls), len(f.setKeyOrder)
			f.mu.Unlock()
			if saves+posts+reconciled+reviews+cancels+probes+keys != 0 {
				t.Fatalf("navigation caused side effects: saves=%d posts=%d reconciled=%d reviews=%d cancels=%d probes=%d keys=%d", saves, posts, reconciled, reviews, cancels, probes, keys)
			}
			if m.cfgForm.Concurrency != "3" || !m.cfgDirty {
				t.Fatalf("staged edit disappeared: concurrency=%q dirty=%v", m.cfgForm.Concurrency, m.cfgDirty)
			}
			if m.cfgBase.Concurrency == 3 {
				t.Fatal("fixture base already matched the staged value")
			}
		})
	}
}

// TestUIEndToEndAcceptance covers the sample PR #154 acceptance walk: unselect
// one finding, open run history, return to the finding list, switch PRs and
// come back with the selection and totals intact.
func TestUIEndToEndAcceptance(t *testing.T) {
	d := draft("acceptance-154")
	d.Owner, d.Repo, d.Number, d.HeadSHA = "klarkxy", "margo", 154, "32cca84"
	d.Title = "fix(tray): keep draft selection across refreshes"
	pr154 := testPRView("klarkxy/margo", 154)
	pr154.Head, pr154.Title = d.HeadSHA, d.Title
	pr160 := testPRView("klarkxy/margo", 160)
	pr160.Head, pr160.Title = "head160", "feat(engine): reuse review checkpoints"
	a := testAttempt("run-154", "klarkxy/margo", 154, state.OutcomeSucceeded)
	a.DraftID = d.ID
	status := api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}
	f := &fakeClient{status: status, drafts: []store.Draft{d}, attempts: []engine.AttemptView{a}, prs: []engine.PRView{pr154, pr160}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.setup.escaped = true
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Select("klarkxy/margo", 154)
	v := ui.NewTester(m.View, 1180, 760)
	baselineSettle(t, m, v, nil)
	click := func(label string) {
		t.Helper()
		v.Frame()
		if err := v.Click(label); err != nil {
			t.Fatalf("click %q: %v (texts=%q)", label, err, v.Texts())
		}
		v.Frame()
	}

	click(m.Text("publish"))
	selected := fmt.Sprintf(m.Text("draftWillPublish"), 1, 2)
	if !v.HasText(selected) {
		t.Fatalf("unselecting one finding lost the 1/2 count: %q", v.Texts())
	}
	click(fmt.Sprintf("%s 1", m.Text("historyTab")))
	if v.HasText(m.Text("discardDraft")) || v.HasText(m.Text("draftPreviewPublish")) {
		t.Fatalf("run history exposed draft actions: %q", v.Texts())
	}
	click(fmt.Sprintf("%s 3", m.Text("resultsTab")))
	if !v.HasText(selected) || !v.HasText(m.Text("discardDraft")) {
		t.Fatalf("returning from history lost selection or actions: %q", v.Texts())
	}

	click(m.Text("wbModePRs"))
	click(pr160.Title)
	if repo, number := m.Selection(); repo != "klarkxy/margo" || number != 160 {
		t.Fatalf("selection did not move to PR 160: %s#%d", repo, number)
	}
	click(pr154.Title)
	if repo, number := m.Selection(); repo != "klarkxy/margo" || number != 154 {
		t.Fatalf("selection did not return to PR 154: %s#%d", repo, number)
	}
	if !v.HasText(selected) || !v.HasText(fmt.Sprintf(m.Text("findingsScope"), 3, 2, 1)) {
		t.Fatalf("switching PRs lost the selection or finding totals: %q", v.Texts())
	}
	f.mu.Lock()
	saves, posts := f.saveCalls, f.postCalls
	f.mu.Unlock()
	if saves != 0 || posts != 0 {
		t.Fatalf("acceptance walk wrote through the client: saves=%d posts=%d", saves, posts)
	}
}

// TestUIEndToEndLocalesAndThemes walks every destination in all three
// languages under light and dark rendering, checking that the localized entry
// points stay present and that the theme changes colors without changing
// content.
func TestUIEndToEndLocalesAndThemes(t *testing.T) {
	destinations := []struct {
		name  string
		dest  int
		marks []string
	}{
		{name: "reviews", dest: navReviews, marks: []string{"navWorkbench", "wbModePRs"}},
		{name: "runs", dest: navRuns, marks: []string{"navRuns", "customLinkToggle"}},
		{name: "repos", dest: navRepositories, marks: []string{"navRepos", "repoListTab", "routesTab"}},
		{name: "models", dest: navModels, marks: []string{"subModel", "defaultModelSec", "cfgProvSec", "poolQuickPick"}},
		{name: "usage", dest: navTelemetry, marks: []string{"navTelemetry", "usageTab", "uLocalResources"}},
		{name: "settings", dest: navSettings, marks: []string{"navConfig", "subReview", "subPolling", "subPublish", "subUI"}},
	}
	for _, lang := range baselineLanguages {
		for _, d := range destinations {
			t.Run(lang+"/"+d.name, func(t *testing.T) {
				var palettes [2]palette
				var texts [2][]string
				for i, dark := range []bool{false, true} {
					m, _, _ := uiEndToEndFixture(t, lang, false)
					// Pin the panel freshness clock so the usage timestamp is exact
					// and comparable across the two theme renders.
					fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.Local)
					m.mu.Lock()
					m.refresh.metrics.lastSuccess = fixed
					m.refresh.perf.lastSuccess = fixed
					m.mu.Unlock()
					m.navigate(d.dest)
					var got palette
					v := ui.NewTesterWith(func(c *ui.Context) {
						m.View(c)
						got = pal(c)
					}, 1180, 760, ui.TesterOptions{Dark: dark})
					baselineSettle(t, m, v, nil)
					for _, key := range d.marks {
						if !v.HasText(m.Text(key)) {
							t.Fatalf("%s %s dark=%v missing %q (%q): %q", lang, d.name, dark, key, m.Text(key), v.Texts())
						}
					}
					if d.dest == navTelemetry {
						if want := fmt.Sprintf(m.Text("uRefreshedAt"), fixed.Local().Format("15:04:05")); !v.HasText(want) {
							t.Fatalf("%s %s dark=%v missing pinned freshness %q: %q", lang, d.name, dark, want, v.Texts())
						}
					}
					palettes[i] = got
					texts[i] = v.Texts()
				}
				if palettes[0] == palettes[1] {
					t.Fatalf("%s %s light and dark render the same palette: %+v", lang, d.name, palettes[0])
				}
				if !slices.Equal(texts[0], texts[1]) {
					t.Fatalf("%s %s content differs between themes: light=%q dark=%q", lang, d.name, texts[0], texts[1])
				}
			})
		}
	}
}

// TestUIEndToEndNoSecretInLocalizedText guards the screenshots and rendered
// text: provider credentials and stored keys never reach a frame.
func TestUIEndToEndNoSecretInLocalizedText(t *testing.T) {
	const secret = "test-placeholder-credential-7f3a9c"
	for _, lang := range baselineLanguages {
		m, _, v := uiEndToEndFixtureWithKeys(t, lang, true, map[string]string{"svc": secret})
		for _, dest := range []int{navReviews, navRuns, navRepositories, navModels, navTelemetry, navSettings} {
			m.navigate(dest)
			v.Frame()
			if v.HasText(secret) {
				t.Fatalf("%s destination %d rendered a provider secret: %q", lang, dest, v.Texts())
			}
		}
	}
}
