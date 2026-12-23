package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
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
		Revision:         m.cfgRevision,
		InventoryVersion: "inv.1",
		Login:            "reviewer[bot]",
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
		return m.rulePreviewValid && m.rulePreviewRev == m.cfgRevision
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
		Revision:         "current",
		InventoryVersion: "inv.1",
		Login:            "klarkxy",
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
		m.mu.Lock()
		m.rulePreview = preview
		m.rulePreviewRev = m.cfgRevision
		m.rulePreviewEdit = m.cfgEditRev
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
