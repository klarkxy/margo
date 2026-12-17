package tray

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoSettingsDraftChangesTrimAndUndo(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{
		{
			Name:        "org/app",
			Path:        "/work/app",
			Watch:       true,
			WatchMode:   store.RepoWatchInclude,
			Timeout:     " 15m ", // untouched literal must stay verbatim
			IdleTimeout: " 3m ",
		},
		{
			Name:      "org/other",
			Path:      "/work/other",
			Watch:     true,
			WatchMode: store.RepoWatchInclude,
		},
	}
	m, _ := phaseBFixture(t, cfg)
	r := &m.cfgForm.Repos[0]
	r.Effort = "high"
	r.Intensity = store.IntensityMedium
	r.Plan = "groups"
	r.Timeout = " 10m "
	r.IdleTimeout = " 5m "
	r.Language = "ja"
	r.TokensPerDay = 2_000_000
	m.stageConfigEdit()

	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if next.Repos[0].Timeout != "10m" || next.Repos[0].IdleTimeout != "5m" {
		t.Fatalf("modified repo durations not trimmed: %+v", next.Repos[0])
	}

	wantFields := []string{
		"repos.org/app.effort",
		"repos.org/app.idle_timeout",
		"repos.org/app.intensity",
		"repos.org/app.language",
		"repos.org/app.plan",
		"repos.org/app.timeout",
		"repos.org/app.tokens_per_day",
	}
	checkDraftFields(t, m, wantFields...)

	// Group summary includes new non-empty fields.
	summary := m.configGroupSummary(next.Repos)
	for _, want := range []string{"high", "medium", "groups", "10m", "5m", "ja", "2M/d"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("configGroupSummary missing %q: %q", want, summary)
		}
	}

	// Undo each field independently and confirm remaining fields stay intact.
	for i, field := range wantFields {
		base := newConfigForm(m.cfgBase)
		change := m.configChange(field, &base)
		if change.title == "" || change.undo == nil {
			t.Fatalf("missing change/undo for %s: %+v", field, change)
		}
		change.undo()
		m.stageConfigEdit()
		checkDraftFields(t, m, wantFields[i+1:]...)
	}
	// Restored untouched literals match base verbatim.
	afterUndo, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if afterUndo.Repos[0].Timeout != " 15m " || afterUndo.Repos[0].IdleTimeout != " 3m " {
		t.Fatalf("untouched literals were altered: %+v", afterUndo.Repos[0])
	}
}

func TestRepoSettingsEditorControlsValidationAndUsage(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"org"}
	f := &fakeClient{
		cfg:    cfg,
		hasCfg: true,
		status: api.Status{
			Language:   "en",
			APIVersion: api.APIVersion,
		},
	}
	f.status.Watch.RepoDayTokens = map[string]int64{
		"Org/App": 1_500_000,
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()

	// Discovered repo not yet in cfg.Repos (row.Index == -1).
	row := repoRow{Name: "org/app", Owner: "org", Index: -1, Mode: store.RepoWatchInherit, Watched: true, Status: repoRowWatchedByOwner}
	v := ui.NewTester(func(c *ui.Context) { m.repoEditor(c, pal(c), row) }, 960, 900)

	// Today's repo usage renders even before a limit is set.
	if !v.HasText(fmt.Sprintf(m.Text("repoTokenUsage"), "1.5M")) {
		t.Fatalf("missing repo token usage: %v", v.Texts())
	}

	// Clicking Effort High creates RepoConfig with inherit watch mode.
	if err := v.Click(m.Text("effortHigh")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchInherit || m.cfgForm.Repos[0].Effort != "high" {
		t.Fatalf("discovered repo edit did not initialize inherit config: %+v", m.cfgForm.Repos)
	}

	// Clicking Intensity 12 groups and Token Budget 2M updates the same repo entry.
	if err := v.Click(m.Text("intensityMedium")); err != nil {
		t.Fatal(err)
	}
	if err := v.Click("2M"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.cfgForm.Repos[0].Intensity != store.IntensityMedium || m.cfgForm.Repos[0].TokensPerDay != 2_000_000 {
		t.Fatalf("unexpected repo settings: %+v", m.cfgForm.Repos[0])
	}
	if !v.HasText(fmt.Sprintf(m.Text("repoTokenUsageWithLimit"), "1.5M", "2M")) {
		t.Fatalf("missing repo token usage with limit: %v", v.Texts())
	}

	// Typing invalid token count shows inline error and blocks toConfig / Apply.
	editLimit(t, v, "org/app · "+m.Text("quotaTokensDay"), "bad-tok")
	if _, err := m.cfgForm.toConfig(m.cfgBase); err == nil {
		t.Fatal("invalid repo token input should fail toConfig")
	}
	if fields := m.pendingConfigFields(); !slices.Contains(fields, "repos.org/app.tokens_per_day") {
		t.Fatalf("pendingConfigFields missing invalid repo token field: %v", fields)
	}
	if !strings.Contains(strings.Join(v.Texts(), " "), "invalid repos.org/app.tokens_per_day") {
		t.Fatalf("inline validation error not shown: %v", v.Texts())
	}

	// Undo on invalid repo token field clears RepoTokenInputs and resets budget.
	base := newConfigForm(m.cfgBase)
	change := m.configChange("repos.org/app.tokens_per_day", &base)
	if change.undo == nil {
		t.Fatalf("missing undo for new repo invalid token field: %+v", change)
	}
	change.undo()
	m.stageConfigEdit()
	v.Frame()
	if _, err := m.cfgForm.toConfig(m.cfgBase); err != nil {
		t.Fatalf("undo did not clear invalid token input: %v", err)
	}

	// More settings disclosure is closed by default, opens on click, and edits Plan/Language/Timeout/IdleTimeout.
	if v.HasText(m.Text("planGroups")) {
		t.Fatal("more settings should start closed when no advanced repo overrides are set")
	}
	if err := v.Click(m.Text("repoMoreSettings")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(m.Text("planGroups")); err != nil {
		t.Fatal(err)
	}
	if err := v.Click("ja"); err != nil {
		t.Fatal(err)
	}
	editLimit(t, v, "org/app · "+m.Text("cfgTimeout"), "-5s")
	if err := validateConfigDraft(func() store.Config { c, _ := m.cfgForm.toConfig(m.cfgBase); return c }()); err == nil {
		t.Fatal("negative repo timeout should fail validateConfigDraft")
	}
	m.saveForm()
	if !m.hasConfigFieldError("repos.org/app.timeout") || f.saveCalls != 0 {
		t.Fatalf("invalid repo timeout not blocked: err=%v saves=%d", m.configApplyError(), f.saveCalls)
	}

	// jumpToConfigField navigates to Repos page and opens More settings for timeout errors.
	m.SetActivePage(PageConfig)
	m.repoMoreOpen = nil
	m.jumpToConfigField("repos.org/app.timeout")
	if m.ActivePage() != PageRepos || !m.repoMoreOpen["org/app"] || m.repoQuery != "org/app" {
		t.Fatalf("jumpToConfigField failed: page=%d more=%v query=%q", m.ActivePage(), m.repoMoreOpen, m.repoQuery)
	}
}

func TestUndoInvalidTokenOnDiscoveredRepoDropsEmptyShell(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"org"}
	m, _ := phaseBFixture(t, cfg)
	row := repoRow{Name: "org/app", Owner: "org", Index: -1, Mode: store.RepoWatchInherit, Watched: true, Status: repoRowWatchedByOwner}
	v := ui.NewTester(func(c *ui.Context) { m.repoEditor(c, pal(c), row) }, 960, 900)
	editLimit(t, v, "org/app · "+m.Text("quotaTokensDay"), "bad-tok")
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchInherit {
		t.Fatalf("expected inherit shell, got %#v", m.cfgForm.Repos)
	}
	if !m.cfgDirty {
		t.Fatal("invalid token input should mark the draft dirty")
	}
	fields := m.pendingConfigFields()
	if !slices.Contains(fields, "repos.org/app") || !slices.Contains(fields, "repos.org/app.tokens_per_day") {
		t.Fatalf("pending fields = %v", fields)
	}
	base := newConfigForm(m.cfgBase)
	change := m.configChange("repos.org/app.tokens_per_day", &base)
	if change.undo == nil {
		t.Fatalf("missing undo: %+v", change)
	}
	change.undo()
	m.stageConfigEdit()
	if len(m.cfgForm.Repos) != 0 {
		t.Fatalf("undo left empty shell: %#v", m.cfgForm.Repos)
	}
	if _, ok := m.cfgForm.RepoTokenInputs["org/app"]; ok {
		t.Fatal("undo left token input")
	}
	if m.cfgDirty {
		t.Fatal("undo left cfgDirty")
	}
	if fields := m.pendingConfigFields(); len(fields) != 0 {
		t.Fatalf("pending fields after undo = %v", fields)
	}

	off := false
	for _, tc := range []struct {
		name string
		repo store.RepoConfig
	}{
		{name: "effort", repo: store.RepoConfig{Name: "org/app", Effort: "high"}},
		{name: "path", repo: store.RepoConfig{Name: "org/app", Path: "/work/app"}},
		{name: "include", repo: store.RepoConfig{Name: "org/app", Watch: true, WatchMode: store.RepoWatchInclude}},
		{name: "auto_post false", repo: store.RepoConfig{Name: "org/app", AutoPost: &off}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.cfgForm.Repos = []store.RepoConfig{tc.repo}
			m.cfgForm.RepoTokenInputs = map[string]string{"org/app": "bad-tok"}
			m.stageConfigEdit()
			base := newConfigForm(m.cfgBase)
			change := m.configChange("repos.org/app.tokens_per_day", &base)
			if change.undo == nil {
				t.Fatalf("missing undo: %+v", change)
			}
			change.undo()
			m.stageConfigEdit()
			if len(m.cfgForm.Repos) != 1 || !store.EqualRepoConfig(m.cfgForm.Repos[0], tc.repo) {
				t.Fatalf("undo removed override %#v, left %#v", tc.repo, m.cfgForm.Repos)
			}
			if _, ok := m.cfgForm.RepoTokenInputs["org/app"]; ok {
				t.Fatal("undo left token input")
			}
			if !m.cfgDirty {
				t.Fatal("remaining override should stay dirty")
			}
		})
	}
}

func TestRepoCollapsedSummaryMoreAutoOpenAndUndoMode(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"org"}
	cfg.Repos = []store.RepoConfig{{
		Name:         "org/app",
		Model:        "openai/gpt-5",
		Effort:       "high",
		Intensity:    store.IntensityMedium,
		Plan:         "groups",
		TokensPerDay: 2_000_000,
	}}
	m, _ := phaseBFixture(t, cfg)

	// Collapsed inventory row displays compact override summary.
	d := discoveryRead{
		inventory: api.WatchInventory{
			State:          "complete",
			ConfigRevision: m.cfgRevision,
			Repos: []api.WatchRepo{{
				Name:        "org/app",
				InScope:     true,
				WatchMode:   store.RepoWatchInherit,
				ScopeReason: "owner",
				Scan:        "success",
			}},
		},
	}
	v := ui.NewTester(func(c *ui.Context) { m.inventoryList(c, pal(c), d, nil) }, 960, 700)
	summary := m.repoOverrideSummary(cfg.Repos[0])
	if !v.HasText(summary) || !strings.Contains(summary, "openai/gpt-5") || !strings.Contains(summary, "2M/d") {
		t.Fatalf("collapsed inventory row missing summary %q: %v", summary, v.Texts())
	}

	// More settings auto-opens when Plan is non-empty.
	row := repoRow{Name: "org/app", Owner: "org", Index: 0, Mode: store.RepoWatchInherit, Watched: true}
	ed := ui.NewTester(func(c *ui.Context) { m.repoEditor(c, pal(c), row) }, 960, 900)
	if !ed.HasText(m.Text("planGroups")) {
		t.Fatalf("more settings did not auto-open for non-empty Plan: %v", ed.Texts())
	}

	// undoMode keeps an unsaved repo entry if it still has review overrides (e.g. TokensPerDay).
	m2, _ := phaseBFixture(t, store.DefaultConfig())
	m2.cfgForm.Repos = []store.RepoConfig{{Name: "org/new", WatchMode: store.RepoWatchInclude, Watch: true, TokensPerDay: 500_000}}
	m2.undoMode(repoRow{Name: "org/new", Index: 0}, store.RepoWatchInherit)
	if len(m2.cfgForm.Repos) != 1 || m2.cfgForm.Repos[0].TokensPerDay != 500_000 {
		t.Fatalf("undoMode dropped repo with review overrides: %+v", m2.cfgForm.Repos)
	}
	m2.cfgForm.Repos[0].TokensPerDay = 0
	m2.undoMode(repoRow{Name: "org/new", Index: 0}, store.RepoWatchInherit)
	if len(m2.cfgForm.Repos) != 0 {
		t.Fatalf("undoMode did not delete empty inherit repo: %+v", m2.cfgForm.Repos)
	}
}

func TestRepoConflictEditorAndResolveNewFields(t *testing.T) {
	cfg := store.Config{
		Repos: []store.RepoConfig{
			{Name: "Org/App", Path: "/a", Intensity: store.IntensityLight, Plan: "survey", Language: "zh", TokensPerDay: 500_000, Watch: true, WatchMode: store.RepoWatchInclude},
			{Name: "org/app", Path: "/b", Intensity: store.IntensityHeavy, Plan: "survey", Language: "en", TokensPerDay: 2_000_000, WatchMode: store.RepoWatchExclude},
		},
	}
	m := NewModel(&fakeClient{status: api.Status{Language: "en"}})
	m.cfgForm = newConfigForm(cfg)

	v := ui.NewTester(func(c *ui.Context) {
		m.conflictEditor(c, pal(c), "org/app", []int{0, 1})
	}, 960, 700)

	// Agreeing field (plan) is auto-selected and hidden; differing fields are rendered.
	choice := m.repositoryChoices("org/app")
	if choice.Plan != 1 || choice.Timeout != 1 || choice.IdleTimeout != 1 {
		t.Fatalf("agreeing conflict fields not auto-selected: %+v", choice)
	}
	if !v.HasText("intensity") || !v.HasText("language") || !v.HasText("tokens_per_day") || v.HasText("plan") {
		t.Fatalf("unexpected conflict rows: %v", v.Texts())
	}

	// Resolving picks explicit new fields and falls back safely to ids[0] when omitted.
	m.resolveRepoConflict([]int{0, 1}, repoChoices{
		Name: 2, Mode: 1, Path: 1, Model: 1, Effort: 1,
		Intensity: 2, Language: 2, TokensPerDay: 2,
		// Plan left 0 -> must safely fall back to ids[0] ("survey")
	})
	if len(m.cfgForm.Repos) != 1 {
		t.Fatalf("expected 1 merged repo, got %+v", m.cfgForm.Repos)
	}
	got := m.cfgForm.Repos[0]
	if got.Intensity != store.IntensityHeavy || got.Plan != "survey" || got.Language != "en" || got.TokensPerDay != 2_000_000 {
		t.Fatalf("merged repo mismatch: %+v", got)
	}
}

func boolPtr(v bool) *bool { return &v }

func TestRepoAutoPostDraftCloneUndoAndSummary(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"org"}
	cfg.Repos = []store.RepoConfig{
		{
			Name:      "org/app",
			Path:      "/work/app",
			Watch:     true,
			WatchMode: store.RepoWatchInclude,
			AutoPost:  boolPtr(true),
		},
	}
	m, _ := phaseBFixture(t, cfg)

	// Distinct pointer with equal value must not be treated as a change or alias cfgBase.
	if m.cfgForm.Repos[0].AutoPost == m.cfgBase.Repos[0].AutoPost {
		t.Fatal("newConfigForm aliased RepoConfig.AutoPost pointer")
	}
	checkDraftFields(t, m)

	// Mutating the form pointer must not mutate cfgBase or outgoing toConfig snapshot.
	nextBefore, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if nextBefore.Repos[0].AutoPost == m.cfgForm.Repos[0].AutoPost {
		t.Fatal("toConfig aliased RepoConfig.AutoPost pointer")
	}
	*m.cfgForm.Repos[0].AutoPost = false
	if !*m.cfgBase.Repos[0].AutoPost || !*nextBefore.Repos[0].AutoPost {
		t.Fatal("mutating form AutoPost leaked into base or toConfig output")
	}
	m.stageConfigEdit()
	checkDraftFields(t, m, "repos.org/app.auto_post")

	// Summary includes repo auto-post state for both on and off.
	summaryOff := m.configGroupSummary(m.cfgForm.Repos)
	if !strings.Contains(summaryOff, m.Text("repoAutoPostSummaryOff")) {
		t.Fatalf("configGroupSummary missing off label: %q", summaryOff)
	}
	if got := m.repoOverrideSummary(m.cfgForm.Repos[0]); !strings.Contains(got, m.Text("repoAutoPostSummaryOff")) {
		t.Fatalf("repoOverrideSummary missing off label: %q", got)
	}
	if got := m.repoOverrideSummary(m.cfgBase.Repos[0]); !strings.Contains(got, m.Text("repoAutoPostSummaryOn")) {
		t.Fatalf("repoOverrideSummary missing on label: %q", got)
	}

	// Change entry displays localized from/to and undo deep-copies the restored pointer.
	baseForm := newConfigForm(m.cfgBase)
	change := m.configChange("repos.org/app.auto_post", &baseForm)
	if change.from != m.Text("cfgOn") || change.to != m.Text("cfgOff") || change.undo == nil {
		t.Fatalf("unexpected auto_post change: %+v", change)
	}
	change.undo()
	if m.cfgForm.Repos[0].AutoPost == nil || !*m.cfgForm.Repos[0].AutoPost {
		t.Fatalf("undo did not restore AutoPost=true: %+v", m.cfgForm.Repos[0].AutoPost)
	}
	if m.cfgForm.Repos[0].AutoPost == baseForm.Repos[0].AutoPost {
		t.Fatal("undo aliased AutoPost pointer with base form")
	}
	m.stageConfigEdit()
	checkDraftFields(t, m)

	// Tri-state editor clicks cycle inherit -> on -> off -> inherit on a discovered repo.
	row := repoRow{Name: "org/new", Owner: "org", Index: -1, Mode: store.RepoWatchInherit, Watched: true, Status: repoRowWatchedByOwner}
	v := ui.NewTester(func(c *ui.Context) { m.repoEditor(c, pal(c), row) }, 960, 900)
	if err := v.Click(m.Text("cfgOn")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if len(m.cfgForm.Repos) != 2 || m.cfgForm.Repos[1].AutoPost == nil || !*m.cfgForm.Repos[1].AutoPost {
		t.Fatalf("clicking On did not set AutoPost=true: %+v", m.cfgForm.Repos)
	}
	if err := v.Click(m.Text("cfgOff")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.cfgForm.Repos[1].AutoPost == nil || *m.cfgForm.Repos[1].AutoPost {
		t.Fatalf("clicking Off did not set AutoPost=false: %+v", m.cfgForm.Repos[1].AutoPost)
	}
	// Click followDefault inside the auto-post row (sits horizontally between repoAutoPostLabel and cfgOn).
	labelRect, ok1 := v.Find(m.Text("repoAutoPostLabel"))
	onRect, ok2 := v.Find(m.Text("cfgOn"))
	if !ok1 || !ok2 {
		t.Fatalf("missing auto-post row bounds: %v", v.Texts())
	}
	v.ClickAt((labelRect.X+labelRect.W+onRect.X)/2, onRect.Y+onRect.H/2)
	v.Frame()
	if m.cfgForm.Repos[1].AutoPost != nil {
		t.Fatalf("clicking followDefault did not reset AutoPost to nil: %+v", m.cfgForm.Repos[1].AutoPost)
	}
}

func TestRepoConflictEditorAndResolveAutoPost(t *testing.T) {
	cfg := store.Config{
		Repos: []store.RepoConfig{
			{Name: "Org/App", Path: "/a", AutoPost: boolPtr(true), Watch: true, WatchMode: store.RepoWatchInclude},
			{Name: "org/app", Path: "/b", AutoPost: boolPtr(false), WatchMode: store.RepoWatchExclude},
		},
	}
	m := NewModel(&fakeClient{status: api.Status{Language: "en"}})
	m.cfgForm = newConfigForm(cfg)

	v := ui.NewTester(func(c *ui.Context) {
		m.conflictEditor(c, pal(c), "org/app", []int{0, 1})
	}, 960, 700)
	if !v.HasText("auto_post") || !v.HasText(`[0] "true"`) || !v.HasText(`[1] "false"`) {
		t.Fatalf("missing auto_post conflict row: %v", v.Texts())
	}

	// Explicit selection picks [1] (false) with deep copy.
	origPtr := m.cfgForm.Repos[1].AutoPost
	m.resolveRepoConflict([]int{0, 1}, repoChoices{
		Name: 1, Mode: 1, Path: 1, Model: 1, Effort: 1,
		Intensity: 1, Plan: 1, Timeout: 1, IdleTimeout: 1, Language: 1, TokensPerDay: 1,
		AutoPost: 2,
	})
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].AutoPost == nil || *m.cfgForm.Repos[0].AutoPost {
		t.Fatalf("resolved AutoPost mismatch: %+v", m.cfgForm.Repos)
	}
	if m.cfgForm.Repos[0].AutoPost == origPtr {
		t.Fatal("resolveRepoConflict aliased AutoPost pointer")
	}

	// Fallback when choice.AutoPost == 0 picks ids[0] safely.
	m.cfgForm = newConfigForm(cfg)
	m.resolveRepoConflict([]int{0, 1}, repoChoices{
		Name: 1, Mode: 1, Path: 1, Model: 1, Effort: 1,
	})
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].AutoPost == nil || !*m.cfgForm.Repos[0].AutoPost {
		t.Fatalf("fallback resolved AutoPost mismatch: %+v", m.cfgForm.Repos)
	}
}
