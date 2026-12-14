package tray

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

type prPreviewClient struct {
	*fakeClient
	version       string
	wait, release chan struct{}
}

func (f *prPreviewClient) PRsWithInventory(ctx context.Context) ([]engine.PRView, string, error) {
	prs, err := f.PRs(ctx)
	if f.wait != nil {
		close(f.wait)
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	return prs, f.version, err
}

func prPreviewFixture(t *testing.T, lang string) (*Model, *prPreviewClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Model, cfg.Effort, cfg.Watch.Who = "global", "low", "all"
	cfg.Watch.Owners = []string{"org"}
	cfg.Routes = []store.RouteConfig{{Name: "owner", Authors: []string{"OWNER"}, Effort: "medium"}}
	a, b := testPRView("org/app", 1), testPRView("org/app", 2)
	a.Author, a.AuthorAssociation, a.Head, a.Title = "alice", "MEMBER", "aaaa11112222", "Plain change"
	b.Author, b.AuthorAssociation, b.Head, b.Title = "bob", "OWNER", "bbbb33334444", "Owner rule"
	a.Action, a.Reason, a.At = policy.ActionWait, policy.ReasonDebounce, time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)
	f := &prPreviewClient{fakeClient: &fakeClient{cfg: cfg, hasCfg: true, status: api.Status{Language: lang, APIVersion: api.APIVersion, InventoryVersion: "v1"},
		prs: []engine.PRView{a, b},
		inventory: &api.WatchInventory{InventoryVersion: "v1", ConfigRevision: "current", Login: "alice", State: "complete", Repos: []api.WatchRepo{
			{Name: "org/app", InScope: true, ScopeReason: "owner", Sources: []string{"owner"}, Scan: "success"},
		}}}, version: "v1"}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.Select("org/app", 1)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubReview)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	return m, f
}

func TestPRPreviewLiveSelectionAndLateRefresh(t *testing.T) {
	m, f := prPreviewFixture(t, "en")
	v := ui.NewTester(m.View, 1164, 940)
	check := func(want string) {
		t.Helper()
		if !strings.Contains(strings.Join(v.Texts(), " "), want) {
			t.Fatalf("%q missing: %v", want, v.Texts())
		}
	}
	check("org/app#1")
	check("aaaa1111")
	check(f.prs[0].At.Local().Format(time.DateTime))
	check(m.Text("reason_debounce"))
	check(m.Text("prScopeMatch"))
	s := m.prPreviewSnapshot()
	applied := m.comparePR(s, f.prs[0], false)
	if err := v.Click(m.Text("effortHigh")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	before := m.prPreviewSnapshot()
	plain := m.comparePR(before, f.prs[0], false)
	if applied.key == plain.key || plain.applied.Effort.Value != "low" || plain.draft.Effort.Value != "high" {
		t.Fatalf("global change: %+v", plain)
	}

	if err := v.Click(m.Text("prSwitch")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	clickTestFieldPlaceholder(t, v, m.Text("prPickSearch"))
	v.Type("@bob")
	v.Frame()
	// Keep the service read pending across selection, not across typing:
	// the latter can consume the full refresh deadline under -race.
	f.wait, f.release = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := m.Refresh(t.Context()); done <- err }()
	<-f.wait
	clickErr := v.Click("org/app#2")
	close(f.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if clickErr != nil {
		t.Fatal(clickErr)
	}
	f.wait = nil
	v.Frame()
	check("@bob")
	s = m.prPreviewSnapshot()
	selected, ok := m.prPreview.current(s)
	override := m.comparePR(s, selected, false)
	if !ok || selected.Key.Number != 2 || override.draft.Effort.Value != "medium" || override.applied.Effort != override.draft.Effort || override.key == plain.key {
		t.Fatalf("late refresh replaced selection: %+v", override)
	}
	if _, n := m.Selection(); n != 1 {
		t.Fatal("preview navigated the workbench")
	}

	f.prs[1].Head, f.prs[1].AuthorAssociation = "cccc55556666", "MEMBER"
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	check("cccc5555")
	s = m.prPreviewSnapshot()
	selected, _ = m.prPreview.current(s)
	after := m.comparePR(s, selected, false)
	if after.key == override.key || after.draft.Effort.Value != "high" || strings.Contains(strings.Join(v.Texts(), " "), "bbbb3333") {
		t.Fatalf("stale head: %+v", after)
	}
	if f.saveCalls+f.postCalls+len(f.reviewRequests)+len(f.probeCalls)+len(f.cancelRequests) != 0 {
		t.Fatal("read-only preview triggered side effects")
	}
}

func TestPRPreviewScopeAndVersions(t *testing.T) {
	m, f := prPreviewFixture(t, "zh")
	s := m.prPreviewSnapshot()
	a := f.prs[0]
	base := m.comparePR(s, a, false)
	m.cfgForm.UseDefaultAuthors = false
	m.cfgForm.WatchAuthors = "OWNER"
	m.stageConfigEdit()
	s = m.prPreviewSnapshot()
	r := m.comparePR(s, a, false)
	if r.appliedScope != "prScopeMatch" || r.draftScope != "prRoleExcluded" {
		t.Fatalf("author filters: %+v", r)
	}
	for name, edit := range map[string]func(*prPreviewSnapshot){
		"inventory changed":   func(x *prPreviewSnapshot) { x.discovery.inventory.InventoryVersion = "other" },
		"unversioned PR list": func(x *prPreviewSnapshot) { x.version = "" },
		"unknown login":       func(x *prPreviewSnapshot) { x.discovery.inventory.Login = "" },
		"account changed":     func(x *prPreviewSnapshot) { x.config.ActiveGitHubUser = "other" },
		"older service":       func(x *prPreviewSnapshot) { x.discovery.err = errors.New("no inventory") },
		"old config":          func(x *prPreviewSnapshot) { x.discovery.inventory.ConfigRevision = "old" },
	} {
		t.Run(name, func(t *testing.T) {
			x := s
			edit(&x)
			got := m.comparePR(x, a, false)
			if got.appliedScope != "prUncertain" || got.draftScope != "prUncertain" || got.applied.Effort != base.applied.Effort {
				t.Fatalf("incorrect scope: %+v", got)
			}
		})
	}
	a.AuthorAssociation = ""
	if got := m.comparePR(s, a, false); got.applied.Effort.Unknown != "previewRole" || got.draftScope != "prUncertain" {
		t.Fatalf("guessed role: %+v", got)
	}
	m.cfgForm.WatchInterval = "0"
	if got := m.comparePR(s, a, false); got.draftErr == nil || got.draft != (runPreview{}) {
		t.Fatalf("invalid draft reused a result: %+v", got)
	}
	s.config.Revision = "external"
	if got := m.comparePR(s, a, false); got.key == r.key || got.appliedErr == nil || got.draftErr == nil {
		t.Fatal("compared stale draft")
	}
}

func TestPRPreviewLegacyManualAndHistory(t *testing.T) {
	m, f := prPreviewFixture(t, "ja")
	f.prs[0].State = "closed"
	f.prs[1].VerificationPending = true
	f.inventory = nil
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	v := ui.NewTester(m.View, 480, 1660)
	if err := v.Click(m.Text("prCompare")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(m.Text("prEmpty")) || len(recentExamples(f.prs, "")) != 0 {
		t.Fatalf("history promoted to active example: %v", v.Texts())
	}
	clickTestFieldPlaceholder(t, v, "owner/repo")
	v.Type("org/demo")
	v.Frame()
	if m.sampleScope().RepoName != "org/demo" || m.cfgDirty || f.saveCalls != 0 {
		t.Fatal("manual simulation should remain available and read-only")
	}
}

func TestPRPreviewDoesNotPromiseAutomaticReview(t *testing.T) {
	m, f := prPreviewFixture(t, "en")
	s := m.prPreviewSnapshot()
	a := f.prs[0]
	cfg := f.cfg
	cfg.Watch.Who = "requested"
	if got := s.scopeLabel(cfg, a); got != "prUncertain" {
		t.Fatalf("requested reviewers unavailable, got %q", got)
	}
	cfg.Watch.Who = "mine"
	cfg.Watch.AutoPost = true
	if got := s.scopeLabel(cfg, f.prs[1]); got != "prAuthorExcluded" {
		t.Fatalf("incorrect mine filter: %q", got)
	}
	cfg.Repos = []store.RepoConfig{{Name: "org/app", WatchMode: store.RepoWatchExclude}}
	if got := s.scopeLabel(cfg, a); got != "prRepoExcluded" {
		t.Fatalf("ignored repository exclusion: %q", got)
	}
	cfg.Repos = nil
	cfg.Watch.Owners = nil
	if got := s.scopeLabel(cfg, a); got != "prRepoExcluded" {
		t.Fatalf("removed owner still matched: %q", got)
	}
	s.discovery.inventory.Repos = []api.WatchRepo{{Name: "org/app", InScope: false, Sources: []string{"owner"}, Flags: []string{"fork"}}}
	cfg.Watch.Owners = []string{"org"}
	if got := s.scopeLabel(cfg, a); got != "prRepoExcluded" {
		t.Fatalf("fork included: %q", got)
	}
	s.discovery.inventory.Repos[0].Stale = true
	if got := s.scopeLabel(cfg, a); got != "prUncertain" {
		t.Fatalf("stale row: %q", got)
	}
	m.stageConfigEdit()
	if got := m.comparePR(s, a, false); got.draftErr == nil || got.draft != (runPreview{}) {
		t.Fatal("stale draft reused")
	}
}

func TestPRPreviewDecisionUsesPolicyAndDiscoveryLabels(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		m, f := prPreviewFixture(t, lang)
		pr := f.prs[1]
		v := ui.NewTester(func(c *ui.Context) { m.prCurrentDecision(c, pr) }, 480, 320)
		if v.HasText(m.Text("prCurrent")+":") || v.HasText(m.Text("serviceUnknownVersion")) {
			t.Errorf("%s empty action: %q", lang, v.Texts())
		}
		// Policy explanations take precedence over inventory labels. Codes
		// unknown to both layers must remain localized, never shown raw.
		for reason, key := range map[policy.Reason]string{
			policy.ReasonScanUnverified:    "reason_scan_unverified",
			policy.ReasonPartialDiscovery:  "reason_partial_discovery",
			policy.ReasonPersistenceFailed: "reason_persistence_failed",
			"config_conflict":              "discovery_config_conflict",
			"future_hold":                  "serviceUnknownVersion",
		} {
			pr.Reason = reason
			v.Frame()
			want := m.Text(key)
			if want == "" || !v.HasText(m.Text("prCurrent")+": "+want) || strings.Contains(strings.Join(v.Texts(), " "), string(reason)) {
				t.Errorf("%s %s: %q", lang, reason, v.Texts())
			}
		}
	}
}

func TestPRPreviewHighlightsOnlyComparableValues(t *testing.T) {
	m, f := prPreviewFixture(t, "en")
	result := m.comparePR(m.prPreviewSnapshot(), f.prs[0], false)
	// Render just the comparison. Only changed cells may use the accent,
	// regardless of whether a header or one-sided error is visible.
	check := func(wantAccent bool) {
		t.Helper()
		var accent ui.Color
		v := ui.NewTester(func(c *ui.Context) {
			accent = pal(c).Accent
			m.renderPRComparison(c, result)
		}, 540, 680)
		img := v.Image()
		hasAccent := false
		for i := 0; i < len(img.Pix); i += 4 {
			if img.Pix[i] == accent.R && img.Pix[i+1] == accent.G && img.Pix[i+2] == accent.B && img.Pix[i+3] == accent.A {
				hasAccent = true
				break
			}
		}
		if hasAccent != wantAccent {
			t.Errorf("accent present = %v, want %v: %q", hasAccent, wantAccent, v.Texts())
		}
	}
	check(false)
	result.draft.Model.Value = "modified-model"
	check(true)
	result.applied, result.appliedErr = runPreview{}, errors.New("bad config")
	check(false)
}
