package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestOrderedRulesUIAndStopAutoPost(t *testing.T) {
	on := true
	off := false
	cfg := store.DefaultConfig()
	cfg.Model = "p1/gpt-5"
	cfg.Providers = []store.ProviderConfig{{Name: "p1", BaseURL: "https://example.com/v1"}}
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Watch.AutoPost = false
	cfg.Repos = []store.RepoConfig{
		{Name: "Fei-Craft/DS-Bot", WatchMode: store.RepoWatchInclude},
		{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude},
	}
	cfg.Routes = []store.RouteConfig{
		{Name: "skip-bots", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip},
		{Name: "requested", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview, AutoPost: &on},
		{Name: "ds-bot-ext", Repos: []string{"Fei-Craft/DS-Bot"}, Authors: []string{"CONTRIBUTOR", "NONE"}, Action: store.RouteActionReview, AutoPost: &off, Model: "p1/gpt-5"},
	}

	m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
	f.preview = api.WatchPreview{
		Revision:           m.cfgRevision,
		InventoryVersion:   "inv.1",
		Login:              "reviewer[bot]",
		UnknownCountsKnown: true,
		RuleHits: []api.WatchRuleHit{
			{Index: 0, Name: "skip-bots", Action: store.RouteActionSkip, OpenPRs: 2, Skip: 2},
			{Index: 1, Name: "requested", Action: store.RouteActionReview, OpenPRs: 1, Review: 1},
			{Index: 2, Name: "ds-bot-ext", Action: store.RouteActionReview, OpenPRs: 4, Review: 4},
		},
		UnmatchedOpenPRs: 3,
		RepoHits: []api.WatchRepoPreview{
			{Name: "Fei-Craft/DS-Bot", OpenPRs: 9, ReviewPRs: 5, SkipPRs: 2, UnmatchedPRs: 2},
		},
	}

	// 1. Rules tab renders rule cards, badges, live hit counts, and unmatched summary.
	m.repoTab = reposRoutes
	v := ui.NewTester(m.View, 1164, 900)
	v.Frame()
	waitPhaseB(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.rulePreviewValid
	})
	v.Frame()
	texts := strings.Join(v.Texts(), " | ")
	for _, want := range []string{
		"#1 skip-bots",
		"#2 requested",
		"#3 ds-bot-ext",
		m.Text("ruleActionSkip"),
		m.Text("ruleActionReview"),
		fmt.Sprintf(m.Text("ruleHitsOpenPRs"), 2),
		fmt.Sprintf(m.Text("ruleHitsOpenPRs"), 4),
		fmt.Sprintf(m.Text("ruleUnmatchedOpenPRs"), 3),
	} {
		if !strings.Contains(texts, want) {
			t.Fatalf("rules tab missing %q in %s", want, texts)
		}
	}

	// 2. Emergency stop auto-post clears route-level auto_post too.
	if !m.cfgForm.anyAutoPostEnabled() || !m.cfgBase.AnyAutoPostEnabled() {
		t.Fatal("route auto_post=true must be detected by anyAutoPostEnabled")
	}
	stop := m.prepareStopAutoPost()
	if stop == nil {
		t.Fatal("prepareStopAutoPost returned nil for route-level auto_post")
	}
	if err := stop(t.Context()); err != nil {
		t.Fatalf("stop auto-post: %v", err)
	}
	m.syncConfigFormUI()
	saved := f.cfgSnapshot()
	if saved.AnyAutoPostEnabled() || saved.Routes[1].AutoPost != nil {
		t.Fatalf("route auto_post survived emergency stop: %+v", saved.Routes)
	}
	if m.cfgForm.anyAutoPostEnabled() || m.cfgForm.Routes[1].AutoPost != nil {
		t.Fatalf("form route auto_post survived emergency stop: %+v", m.cfgForm.Routes)
	}

	// 3. Post-add repo prompt shows open PR hit counts & quick-add rule button.
	m.repoTab = reposList
	m.justAddedRepo = "Fei-Craft/DS-Bot"
	v.Frame()
	waitPhaseB(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.rulePreviewValid && !m.rulePreviewBusy
	})
	v.Frame()
	wantPrompt := fmt.Sprintf(m.Text("repoPostAddPrompt"), "Fei-Craft/DS-Bot", 9, 5)
	if !v.HasText(wantPrompt) || !v.HasText(m.Text("repoPostAddQuickRule")) {
		t.Fatalf("post-add prompt missing %q: %q", wantPrompt, v.Texts())
	}
	if err := v.Click(m.Text("repoPostAddQuickRule")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.repoTab != reposRoutes || !m.routeAddOpen || m.cfgForm.NewRouteRepos != "Fei-Craft/DS-Bot" || m.cfgForm.NewRouteAction != store.RouteActionReview {
		t.Fatalf("quick-add rule failed: tab=%d open=%v repos=%q action=%q", m.repoTab, m.routeAddOpen, m.cfgForm.NewRouteRepos, m.cfgForm.NewRouteAction)
	}
}

func TestPRListMatchedRuleAndCreateRuleFromPR(t *testing.T) {
	idx0 := 0
	cfg := store.DefaultConfig()
	cfg.Routes = []store.RouteConfig{{Name: "skip-bots", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip}}
	prs := []engine.PRView{
		{
			Key:               state.NewPRKey("Fei-Craft", "DS-Bot", 42),
			Title:             "Bump deps",
			Author:            "dependabot[bot]",
			AuthorAssociation: "NONE",
			State:             "open",
			Action:            policy.ActionIdle,
			Reason:            policy.ReasonRuleSkip,
			RuleReason:        policy.ReasonRuleSkip,
			MatchedRuleIndex:  &idx0,
			MatchedRuleName:   "skip-bots",
		},
		{
			Key:               state.NewPRKey("Fei-Craft", "DS-Bot", 99),
			Title:             "Fix parser",
			Author:            "alice",
			AuthorAssociation: "CONTRIBUTOR",
			State:             "open",
			Action:            policy.ActionIdle,
			Reason:            policy.ReasonNoRuleMatched,
			RuleReason:        policy.ReasonNoRuleMatched,
		},
	}
	f := &fakeClient{
		status: api.Status{Language: "zh", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion},
		cfg:    cfg,
		hasCfg: true,
		prs:    prs,
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetActivePage(PageWorkbench)
	m.SetWBMode(wbModePRs)
	m.Select("Fei-Craft/DS-Bot", 99)
	v := ui.NewTester(m.View, 1164, 751)
	v.Frame()
	texts := strings.Join(v.Texts(), " | ")
	if !strings.Contains(texts, fmt.Sprintf(m.Text("prMatchedRuleSkip"), 1, "skip-bots")) {
		t.Fatalf("PR list missing matched skip rule text: %s", texts)
	}
	if !strings.Contains(texts, m.Text("prNoRuleMatched")) {
		t.Fatalf("PR list missing no_rule_matched text: %s", texts)
	}
	if err := v.Click(m.Text("prCreateRuleFrom")); err != nil {
		t.Fatalf("click create rule from PR: %v", err)
	}
	v.Frame()
	if m.ActivePage() != PageRepos || m.repoTab != reposRoutes || !m.routeAddOpen {
		t.Fatalf("create rule from PR did not open rules editor: page=%d tab=%d open=%v", m.ActivePage(), m.repoTab, m.routeAddOpen)
	}
	if !strings.EqualFold(m.cfgForm.NewRouteRepos, "Fei-Craft/DS-Bot") || m.cfgForm.NewRouteAuthors != "CONTRIBUTOR" || m.cfgForm.NewRouteAction != store.RouteActionReview {
		t.Fatalf("create rule prefill mismatch: repos=%q authors=%q action=%q", m.cfgForm.NewRouteRepos, m.cfgForm.NewRouteAuthors, m.cfgForm.NewRouteAction)
	}
}

func TestOrderedRulesReviewReworkRegressions(t *testing.T) {
	on, off := true, false

	// 1. Repo overview reflects rule-level auto_post (mixed -> depends on rules, single on -> GitHub).
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = false
	cfg.Routes = []store.RouteConfig{
		{Name: "r-on", Repos: []string{"o/mixed"}, Authors: []string{"OWNER"}, Action: store.RouteActionReview, AutoPost: &on},
		{Name: "r-off", Repos: []string{"o/mixed"}, Authors: []string{"CONTRIBUTOR"}, Action: store.RouteActionReview, AutoPost: &off},
		{Name: "r-only-on", Repos: []string{"o/post"}, Action: store.RouteActionReview, AutoPost: &on},
	}
	m := NewModel(&fakeClient{status: api.Status{Language: "en"}, cfg: cfg, hasCfg: true})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	if p := m.overviewPolicy("o/mixed", cfg); p.destination != m.Text("overviewDependsOnRules") || !p.autoPost {
		t.Fatalf("mixed rule auto_post overview = %+v", p)
	}
	if p := m.overviewPolicy("o/post", cfg); p.destination != m.Text("overviewGitHub") || !p.autoPost {
		t.Fatalf("rule auto_post=true overview = %+v", p)
	}

	// 2. Hit counts & post-add stats stay pending/unknown until server PreviewWatch responds.
	m.prs = []engine.PRView{{Key: state.NewPRKey("o", "mixed", 1), State: "open", Author: "a"}}
	if _, _, _, _, hasData, _ := m.ruleLiveHitCounts(); hasData {
		t.Fatal("ruleLiveHitCounts fabricated counts without valid server preview")
	}
	if _, _, _, known := m.repoPostAddStats("o/mixed", discoveryRead{}); known {
		t.Fatal("repoPostAddStats fabricated counts without valid server preview")
	}

	// 2b. Unknown PR counts surface explicitly and older servers omitting UnknownCountsKnown stay pending.
	m.cfgRevision = "rev1"
	_, curKey, _ := m.rulePreviewCandidate(false)
	m.rulePreview = api.WatchPreview{
		RuleHits:       make([]api.WatchRuleHit, len(m.cfgForm.Routes)),
		UnknownOpenPRs: 2,
		RepoHits:       []api.WatchRepoPreview{{Name: "o/mixed", OpenPRs: 3, ReviewPRs: 1, UnknownPRs: 2}},
	}
	m.rulePreviewKey = curKey
	m.rulePreviewValid = true
	if _, _, _, _, hasData, _ := m.ruleLiveHitCounts(); hasData {
		t.Fatal("ruleLiveHitCounts accepted preview without UnknownCountsKnown")
	}
	if _, _, _, known := m.repoPostAddStats("o/mixed", discoveryRead{}); known {
		t.Fatal("repoPostAddStats accepted preview without UnknownCountsKnown")
	}
	m.rulePreview.UnknownCountsKnown = true
	if _, _, _, unk, hasData, _ := m.ruleLiveHitCounts(); !hasData || unk != 2 {
		t.Fatalf("ruleLiveHitCounts unknown = %d hasData=%v, want 2/true", unk, hasData)
	}
	if openC, revC, unkC, known := m.repoPostAddStats("o/mixed", discoveryRead{}); !known || openC != 3 || revC != 1 || unkC != 2 {
		t.Fatalf("repoPostAddStats = (%d,%d,%d,%v), want (3,1,2,true)", openC, revC, unkC, known)
	}

	// 3. Bot self-only warning derives from active rules, not deprecated WatchWhoIdx.
	cfgBot := store.DefaultConfig()
	cfgBot.Routes = []store.RouteConfig{{Name: "req", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview}}
	m.cfgBase, m.cfgForm = cfgBot, newConfigForm(cfgBot)
	if m.rulesOnlyMatchSelf() {
		t.Fatal("who:requested rule must not trigger self-only bot warning")
	}
	cfgBot.Routes = store.DefaultRoutes()
	m.cfgBase, m.cfgForm = cfgBot, newConfigForm(cfgBot)
	if !m.rulesOnlyMatchSelf() {
		t.Fatal("default who:me rule should trigger self-only bot warning")
	}

	// 4. autoPostSourceLabel localizes watch.auto_post instead of raw "watch".
	if got := m.autoPostSourceLabel("watch.auto_post"); got != m.Text("sourceGlobalDefault") {
		t.Fatalf("autoPostSourceLabel(watch.auto_post) = %q, want %q", got, m.Text("sourceGlobalDefault"))
	}

	// 5. ruleWhoEditor strips contradictory !me when clicking Created by me.
	who := []string{"!" + store.RouteWhoMe}
	vWho := ui.NewTester(func(c *ui.Context) { m.ruleWhoEditor(c, lightPalette, &who, false) }, 600, 200)
	if err := vWho.Click(m.Text("ruleWhoMe")); err != nil {
		t.Fatal(err)
	}
	if len(who) != 1 || who[0] != store.RouteWhoMe {
		t.Fatalf("toggling me on !me left contradictory who=%v", who)
	}

	// 6. Empty review rules render None (not Unknown) in confirmation dialog.
	cfgNoRules := store.DefaultConfig()
	cfgNoRules.Routes = nil
	vConfirm := ui.NewTester(func(c *ui.Context) {
		m.scopeDetails(c, watchConfirmation{cfg: cfgNoRules, preview: api.WatchPreview{Added: []string{}, Removed: []string{}, UnknownOwners: []string{}}})
	}, 600, 600)
	joinedConfirm := strings.Join(vConfirm.Texts(), " | ")
	if strings.Contains(joinedConfirm, m.Text("ruleActiveSummary")+" · "+m.Text("impactUnknown")) {
		t.Fatalf("empty rules rendered as unknown in confirmation: %s", joinedConfirm)
	}

	// 7. undoMode restores follow-discovery ("") on override-only repo instead of explicit include.
	m.cfgBase = store.DefaultConfig()
	m.cfgForm = newConfigForm(m.cfgBase)
	m.cfgForm.Repos = []store.RepoConfig{{Name: "acme/app", WatchMode: store.RepoWatchExclude, Model: "p/m"}}
	m.undoMode(repoRow{Name: "acme/app", Index: 0}, "")
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].EffectiveWatchMode() != "" || m.cfgForm.Repos[0].Model != "p/m" {
		t.Fatalf("undoMode did not restore follow-discovery: %+v", m.cfgForm.Repos)
	}

	// 8. Rule card renders plan and timeout overrides.
	cfgPT := store.DefaultConfig()
	cfgPT.Routes = []store.RouteConfig{{Name: "deep", Action: store.RouteActionReview, Plan: "groups", Timeout: "20m"}}
	m.cfgBase, m.cfgForm = cfgPT, newConfigForm(cfgPT)
	vCard := ui.NewTester(func(c *ui.Context) { m.renderRuleConditionChips(c, lightPalette, cfgPT.Routes[0]) }, 800, 200)
	if vCard.HasText(m.Text("cfgTimeout") + ": 20m") {
		t.Fatal("rule override details should start collapsed")
	}
	if err := vCard.Click(m.Text("ruleModelOptions")); err != nil {
		t.Fatal(err)
	}
	vCard.Frame()
	cardText := strings.Join(vCard.Texts(), " | ")
	if !strings.Contains(cardText, m.Text("runPreviewPlan")+": "+m.planValueLabel("groups")) || !strings.Contains(cardText, m.Text("cfgTimeout")+": 20m") {
		t.Fatalf("rule card missing plan/timeout badges: %s", cardText)
	}

	// Duplicate rule names still receive independent disclosure state by row.
	cfgPT.Routes = []store.RouteConfig{{Name: "same", Model: "p/a"}, {Name: "same", Model: "p/b"}}
	m.cfgForm = newConfigForm(cfgPT)
	m.SetExpanded("rule-card:overrides:0", true)
	vRules := ui.NewTester(func(c *ui.Context) {
		m.renderRuleConditionChips(c, lightPalette, cfgPT.Routes[0], 0)
		m.renderRuleConditionChips(c, lightPalette, cfgPT.Routes[1], 1)
	}, 800, 240)
	vRules.Frame()
	if !vRules.HasText("p/a") || vRules.HasText("p/b") {
		t.Fatalf("rule disclosure state leaked across rows: %q", vRules.Texts())
	}

	// 9. Settings PR preview distinguishes prRuleSkipped, prRoleExcluded, prAuthorExcluded, prNoRuleMatch.
	s := prPreviewSnapshot{
		version: "v1",
		config:  api.ConfigSnapshot{Revision: "r1"},
		discovery: discoveryRead{inventory: api.WatchInventory{
			State: "complete", InventoryVersion: "v1", ConfigRevision: "r1", Login: "me-user",
			Repos: []api.WatchRepo{{Name: "o/r", InScope: true, Sources: []string{"owner"}, ScopeReason: "owner", Scan: "success"}},
		}},
	}
	baseScopeCfg := store.DefaultConfig()
	baseScopeCfg.Watch.Owners = []string{"o"}
	s.config.Config = baseScopeCfg
	pr := engine.PRView{Key: state.NewPRKey("o", "r", 1), Author: "bob", AuthorAssociation: "CONTRIBUTOR"}

	skipCfg := baseScopeCfg
	skipCfg.Routes = []store.RouteConfig{{Name: "skip-all", Action: store.RouteActionSkip}}
	if got := s.scopeLabel(skipCfg, pr); got != "prRuleSkipped" {
		t.Fatalf("skip rule scopeLabel = %q, want prRuleSkipped", got)
	}
	roleCfg := baseScopeCfg
	roleCfg.Routes = []store.RouteConfig{{Name: "owners-only", Authors: []string{"OWNER"}, Action: store.RouteActionReview}}
	if got := s.scopeLabel(roleCfg, pr); got != "prRoleExcluded" {
		t.Fatalf("role filter scopeLabel = %q, want prRoleExcluded", got)
	}
	noneCfg := baseScopeCfg
	noneCfg.Routes = nil
	if got := s.scopeLabel(noneCfg, pr); got != "prNoRuleMatch" {
		t.Fatalf("no rules scopeLabel = %q, want prNoRuleMatch", got)
	}

	// 10. Settings PR comparison preview populates Me in exampleScope so who:me model rules resolve.
	meCfg := store.DefaultConfig()
	meCfg.Model = "p/global"
	meCfg.Providers = []store.ProviderConfig{{Name: "p", BaseURL: "https://example.com/v1"}}
	meCfg.Routes = []store.RouteConfig{{Name: "my-fast", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview, Model: "p/fast"}}
	meModel := NewModel(&fakeClient{status: api.Status{Language: "en"}, cfg: meCfg, hasCfg: true})
	meModel.cfgBase, meModel.cfgForm, meModel.cfgFormInit, meModel.cfgRevision = meCfg, newConfigForm(meCfg), true, "r1"
	sMe := s
	sMe.config = api.ConfigSnapshot{Revision: "r1", Config: meCfg}
	prMe := engine.PRView{Key: state.NewPRKey("o", "r", 2), Head: "abc", Author: "me-user", AuthorAssociation: "OWNER"}
	cmp := meModel.comparePR(sMe, prMe, false)
	if cmp.appliedErr != nil || cmp.applied.Model.Value != "p/fast" {
		t.Fatalf("comparePR did not resolve who:me model: %+v", cmp)
	}

	// 11. Owner-discovered repo switched to exclude/include can return to follow-discovery ("").
	cfgDisc := store.DefaultConfig()
	cfgDisc.Watch.Owners = []string{"klarkxy"}
	mDisc, _ := discoveryT10Fixture(t, cfgDisc, discoveryF58(false))
	row := repoRow{Name: "klarkxy/margo", Owner: "klarkxy", Inventory: true, Watched: true}
	vDisc := ui.NewTester(func(c *ui.Context) { mDisc.repoEditor(c, lightPalette, row) }, 960, 600)
	if err := vDisc.Click(mDisc.Text("repoWatchExclude")); err != nil {
		t.Fatal(err)
	}
	vDisc.Frame()
	if len(mDisc.cfgForm.Repos) != 1 || mDisc.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchExclude {
		t.Fatalf("expected exclude after clicking Do not poll: %+v", mDisc.cfgForm.Repos)
	}
	if err := vDisc.Click(mDisc.Text("repoFollowDiscovery")); err != nil {
		t.Fatal(err)
	}
	vDisc.Frame()
	if len(mDisc.cfgForm.Repos) != 0 {
		t.Fatalf("Follow auto-discovery did not restore unconfigured discovery state: %+v", mDisc.cfgForm.Repos)
	}
}

func TestZZShotsOrderedRules(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	save := func(name string, m *Model, w, h int) {
		t.Helper()
		_ = ui.Render(m.View, w, h, 1)
		img := ui.Render(m.View, w, h, 1)
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := png.Encode(file, img); err != nil {
			t.Fatal(err)
		}
	}

	on, off := true, false
	cfg := store.DefaultConfig()
	cfg.Model = "magpie/deepseek-v4.1-flash"
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Repos = []store.RepoConfig{
		{Name: "Fei-Craft/DS-Bot", WatchMode: store.RepoWatchInclude},
		{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude},
	}
	cfg.Routes = []store.RouteConfig{
		{Name: "机器人跳过", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip},
		{Name: "有人请我审", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview, AutoPost: &on},
		{Name: "DS-Bot 外部贡献", Repos: []string{"Fei-Craft/DS-Bot"}, Authors: []string{"CONTRIBUTOR", "NONE"}, Action: store.RouteActionReview, AutoPost: &off, Model: "@cheap"},
		{Name: "我的仓库", Repos: []string{"klarkxy/*"}, Authors: []string{"OWNER", "MEMBER", "COLLABORATOR"}, Action: store.RouteActionReview},
	}
	idx0, idx2 := 0, 2
	prs := []engine.PRView{
		{Key: state.NewPRKey("Fei-Craft", "DS-Bot", 42), Title: "chore(deps): bump vitest", Author: "dependabot[bot]", AuthorAssociation: "NONE", State: "open", Action: policy.ActionIdle, Reason: policy.ReasonRuleSkip, RuleReason: policy.ReasonRuleSkip, MatchedRuleIndex: &idx0, MatchedRuleName: "机器人跳过"},
		{Key: state.NewPRKey("Fei-Craft", "DS-Bot", 99), Title: "feat: support ordered rules", Author: "alice", AuthorAssociation: "CONTRIBUTOR", State: "open", Action: policy.ActionWait, Reason: policy.ReasonDebounce, RuleReason: policy.ReasonRuleReview, MatchedRuleIndex: &idx2, MatchedRuleName: "DS-Bot 外部贡献"},
		{Key: state.NewPRKey("klarkxy", "margo", 226), Title: "feat(watch): ordered review rules", Author: "stranger", AuthorAssociation: "NONE", State: "open", Action: policy.ActionIdle, Reason: policy.ReasonNoRuleMatched, RuleReason: policy.ReasonNoRuleMatched},
	}
	preview := api.WatchPreview{
		Revision:           "current",
		InventoryVersion:   "inv.1",
		Login:              "klarkxy",
		UnknownCountsKnown: true,
		RuleHits: []api.WatchRuleHit{
			{Index: 0, Name: "机器人跳过", Action: store.RouteActionSkip, OpenPRs: 12, Skip: 12},
			{Index: 1, Name: "有人请我审", Action: store.RouteActionReview, OpenPRs: 3, Review: 3},
			{Index: 2, Name: "DS-Bot 外部贡献", Action: store.RouteActionReview, OpenPRs: 18, Review: 18},
			{Index: 3, Name: "我的仓库", Action: store.RouteActionReview, OpenPRs: 5, Review: 5},
		},
		UnmatchedOpenPRs: 4,
		RepoHits: []api.WatchRepoPreview{
			{Name: "Fei-Craft/DS-Bot", OpenPRs: 34, ReviewPRs: 21, SkipPRs: 12, UnmatchedPRs: 1},
		},
	}

	makeModel := func() *Model {
		f := &fakeClient{
			status:    api.Status{Language: "zh", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion},
			cfg:       cfg,
			hasCfg:    true,
			inventory: discoveryF58(false),
			prs:       prs,
			preview:   preview,
		}
		m := NewModel(f)
		m.SetWindowVisible(true)
		_, _ = m.Refresh(t.Context())
		m.syncConfigFormUI()
		_, key, _ := m.rulePreviewCandidate(false)
		m.mu.Lock()
		m.rulePreview = preview
		m.rulePreviewKey = key
		m.rulePreviewValid = true
		m.mu.Unlock()
		return m
	}

	// 1. Rules list (wide & narrow)
	m := makeModel()
	m.SetActivePage(PageRepos)
	m.repoTab = reposRoutes
	save("rules-list-1164x751", m, 1164, 751)
	save("rules-list-480x750", m, 480, 750)

	// 2. Rule edit (expanded editor)
	m = makeModel()
	m.SetActivePage(PageRepos)
	m.repoTab = reposRoutes
	m.routeEditing["route-edit:2"] = true
	save("rules-edit-1164x751", m, 1164, 751)
	save("rules-edit-480x750", m, 480, 750)

	// 3. Post-add repo prompt on Repositories tab (wide & narrow)
	m = makeModel()
	m.SetActivePage(PageRepos)
	m.repoTab = reposList
	m.justAddedRepo = "Fei-Craft/DS-Bot"
	save("repos-post-add-1164x751", m, 1164, 751)
	save("repos-post-add-480x750", m, 480, 750)

	// 4. PR list showing matched rule & "Create rule from this PR"
	m = makeModel()
	m.SetActivePage(PageWorkbench)
	m.SetWBMode(wbModePRs)
	m.Select("klarkxy/margo", 226)
	save("pr-matched-rule-1164x751", m, 1164, 751)
	save("pr-matched-rule-480x750", m, 480, 750)
}

func TestRulePreviewCacheInvalidationNoHotLoopAndPerRuleBadges(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{
		{Name: "orgA/a", WatchMode: store.RepoWatchInclude},
		{Name: "orgB/b", WatchMode: store.RepoWatchInclude},
	}
	cfg.Routes = []store.RouteConfig{
		{Name: "req-a", Repos: []string{"orgA/*"}, Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview},
		{Name: "skip-b", Repos: []string{"orgB/*"}, Authors: []string{"@*bot*"}, Action: store.RouteActionSkip},
	}
	m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
	f.mu.Lock()
	f.status.SnapshotVersion = 1
	f.preview = api.WatchPreview{
		UnknownCountsKnown: true,
		UnknownOpenPRs:     1,
		RuleHits: []api.WatchRuleHit{
			{Index: 0, Name: "req-a", Action: store.RouteActionReview, OpenPRs: 0, UnknownPRs: 1},
			{Index: 1, Name: "skip-b", Action: store.RouteActionSkip, OpenPRs: 3, Skip: 3, UnknownPRs: 0},
		},
	}
	f.mu.Unlock()
	_, _ = m.Refresh(t.Context())
	m.syncConfigFormUI()
	m.repoTab = reposRoutes
	v := ui.NewTester(m.View, 1164, 900)
	v.Frame()
	waitPhaseB(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.rulePreviewValid && !m.rulePreviewBusy
	})
	v.Frame()

	// 1. Unaffected rule #2 still shows confirmed hit badge while rule #1 shows (+1 pending).
	texts := strings.Join(v.Texts(), " | ")
	wantPending := fmt.Sprintf(m.Text("ruleHitsOpenPRsPending"), 0, 1)
	wantExact := fmt.Sprintf(m.Text("ruleHitsOpenPRs"), 3)
	if !strings.Contains(texts, wantPending) || !strings.Contains(texts, wantExact) {
		t.Fatalf("expected %q and %q in %s", wantPending, wantExact, texts)
	}

	// 2. Toggling "+ New rule" invalidates preview key and triggers a new preview fetch.
	f.mu.Lock()
	beforeCalls := f.previewCalls
	f.mu.Unlock()
	if err := v.Click("+ " + m.Text("ruleAddToggleNew")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	waitPhaseB(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.previewCalls > beforeCalls
	})
	if !m.routeAddOpen {
		t.Fatal("expected routeAddOpen=true")
	}

	// 3. Advancing SnapshotVersion invalidates cached preview and refetches.
	f.mu.Lock()
	f.status.SnapshotVersion = 2
	beforeCalls = f.previewCalls
	f.mu.Unlock()
	_, _ = m.Refresh(t.Context())
	v.Frame()
	waitPhaseB(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.previewCalls > beforeCalls
	})

	// 4. Preview error does NOT hot-loop across frames and renders error + Retry button.
	f.mu.Lock()
	f.status.SnapshotVersion = 3
	f.previewErr = &api.Error{Status: 409, Message: "conflict"}
	beforeCalls = f.previewCalls
	f.mu.Unlock()
	_, _ = m.Refresh(t.Context())
	v.Frame()
	waitPhaseB(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.rulePreviewErr != nil && !m.rulePreviewBusy
	})
	for i := 0; i < 5; i++ {
		v.Frame()
	}
	f.mu.Lock()
	callsAfterErr := f.previewCalls
	f.mu.Unlock()
	if callsAfterErr != beforeCalls+1 {
		t.Fatalf("expected exactly 1 failed preview call without hot loop, got %d", callsAfterErr-beforeCalls)
	}
	errTexts := strings.Join(v.Texts(), " | ")
	if !strings.Contains(errTexts, m.Text("rulePreviewError")) || !strings.Contains(errTexts, m.Text("rulePreviewRetry")) {
		t.Fatalf("expected preview error and retry button in %s", errTexts)
	}
}

func TestInvalidRepoNameFollowDiscoveryDoesNotPanicOrDeleteBaseline(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"acme"}
	cfg.Repos = []store.RepoConfig{{Name: "acme/bad name", Watch: true, WatchMode: store.RepoWatchInclude}}
	m, _ := discoveryT10Fixture(t, cfg, discoveryF58(false))
	m.repoTab = reposList
	m.inventoryFilter = inventoryIssues
	m.SetExpanded("inventory:"+store.RepoKey("acme/bad name"), true)
	v := ui.NewTester(m.View, 1164, 900)
	v.Frame()

	// Invalid repo row must NOT show "Follow auto-discovery" button.
	if v.HasText(m.Text("repoFollowDiscovery")) {
		t.Fatalf("invalid repo name should hide repoFollowDiscovery button")
	}
	// Calling undoMode directly on a baseline invalid repo must NOT delete the baseline row.
	m.undoMode(repoRow{Name: "acme/bad name", Owner: "acme", Index: 0, Mode: store.RepoWatchInclude}, "")
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].Name != "acme/bad name" {
		t.Fatalf("undoMode deleted baseline invalid repo: %+v", m.cfgForm.Repos)
	}
	// Rendering next frame must not panic even with out-of-bounds guard in repoNameRepair.
	v.Frame()
}

func TestCaseCRound4TrayFixes(t *testing.T) {
	// 1. sameWatchConfirmationScope ignores volatile SnapshotVersion and RuleHits.
	a := api.WatchPreview{
		Revision: "r1", InventoryVersion: "inv.1", SnapshotVersion: 1, Login: "bot",
		Added: []string{"o/a"}, RequiresConfirmation: true,
		RuleHits: []api.WatchRuleHit{{Index: 0, OpenPRs: 1}},
	}
	b := a
	b.SnapshotVersion = 99
	b.RuleHits = []api.WatchRuleHit{{Index: 0, OpenPRs: 5}}
	if !sameWatchConfirmationScope(a, b) {
		t.Fatal("sameWatchConfirmationScope should ignore volatile SnapshotVersion/RuleHits")
	}
	b.Added = []string{"o/a", "o/b"}
	if sameWatchConfirmationScope(a, b) {
		t.Fatal("sameWatchConfirmationScope should detect Added repo change")
	}

	// 2. sampleScope wires ActiveGitHubUser fallback, runPreviewReqIdx, and runPreviewPosted.
	cfg := store.DefaultConfig()
	cfg.Routes = []store.RouteConfig{
		{Name: "req", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview, Model: "p/req"},
	}
	m, _ := discoveryT10Fixture(t, cfg, nil)
	m.mu.Lock()
	m.configSnap.ActiveGitHubUser = "active-bot"
	m.mu.Unlock()
	m.runPreviewRepo = "o/r"
	m.runPreviewAuthor = "alice"
	m.runPreviewReqIdx = 1 // requested
	sc := m.sampleScope()
	if sc.Me != "active-bot" || !sc.ReviewersKnown || !slices.Equal(sc.RequestedReviewers, []string{"active-bot"}) {
		t.Fatalf("sampleScope requested = %+v", sc)
	}
	m.runPreviewReqIdx = 2 // explicitly not requested
	m.runPreviewPosted = true
	sc = m.sampleScope()
	if !sc.ReviewersKnown || len(sc.RequestedReviewers) != 0 || !sc.HasPostedDraft {
		t.Fatalf("sampleScope not-requested+posted = %+v", sc)
	}

	// 3. NoticeLegacyInheritExcluded renders even when legacy path notices are empty.
	m.configNotices = []store.ConfigNotice{{Field: "repos", Code: store.NoticeLegacyInheritExcluded, Value: "ext/old"}}
	m.SetActivePage(PageRepos)
	m.repoTab = reposList
	v := ui.NewTester(m.View, 1164, 900)
	v.Frame()
	wantNotice := fmt.Sprintf(m.Text("noticeLegacyInheritExcluded"), "ext/old")
	if !v.HasText(wantNotice) {
		t.Fatalf("expected NoticeLegacyInheritExcluded %q to render without legacy path notices: %q", wantNotice, v.Texts())
	}

	// 4. Staged vs excluded post-add prompt + modeLabel("") wording.
	if got := m.modeLabel(""); got != m.Text("repoOwnerDiscoveredMode") || got == "自动发现轮询" {
		t.Fatalf("modeLabel(\"\") = %q", got)
	}
	m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: "new/staged", Watch: true, WatchMode: store.RepoWatchInclude})
	m.justAddedRepo = "new/staged"
	v.Frame()
	wantStaged := fmt.Sprintf(m.Text("repoPostAddPromptStaged"), "new/staged")
	if !v.HasText(wantStaged) {
		t.Fatalf("expected staged post-add copy %q, got %q", wantStaged, v.Texts())
	}
	m.cfgForm.Repos[len(m.cfgForm.Repos)-1].SetWatchMode(store.RepoWatchExclude)
	v.Frame()
	if m.justAddedRepo != "" {
		t.Fatalf("expected justAddedRepo cleared after switching to exclude, got %q", m.justAddedRepo)
	}

	// 5. Collapsing and re-expanding "+ New rule" preserves chosen Model-only ("") action.
	m.repoTab = reposRoutes
	m.routeAddOpen = true
	m.cfgForm.NewRouteAction = ""
	v.Frame()
	if err := v.Click("+ " + m.Text("ruleAddToggleNew")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click("+ " + m.Text("ruleAddToggleNew")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.cfgForm.NewRouteAction != "" {
		t.Fatalf("collapsing/re-expanding new rule reset model-only action to %q", m.cfgForm.NewRouteAction)
	}

	// 6. ruleRoleChipsEditor strips negated !CONTRIBUTOR when clicking CONTRIBUTOR.
	authors := []string{"!CONTRIBUTOR"}
	vRole := ui.NewTester(func(c *ui.Context) {
		m.ruleRoleChipsEditor(c, pal(c), &authors, false)
	}, 900, 300)
	vRole.Frame()
	if !vRole.HasText("!" + m.roleLabel("CONTRIBUTOR")) {
		t.Fatalf("expected negated role chip visible: %q", vRole.Texts())
	}
	if err := vRole.Click(m.roleLabel("CONTRIBUTOR")); err != nil {
		t.Fatal(err)
	}
	vRole.Frame()
	if !slices.Equal(authors, []string{"CONTRIBUTOR"}) {
		t.Fatalf("clicking positive role did not strip negated token: %v", authors)
	}
}
