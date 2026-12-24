package tray

import (
	"context"
	"errors"
	"fmt"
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
	// The wide breakpoint no longer opens the preview on its own: enter first.
	if v.HasText(m.Text("prApplied")) {
		t.Fatal("preview opened without the header toggle")
	}
	if err := v.Click(m.Text("prPreviewToggle")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	check("org/app#1")
	check("aaaa1111")
	check(f.prs[0].At.Local().Format(time.DateTime))
	check(m.Text("reason_debounce"))
	if err := v.Click(m.Text("prShowAll")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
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
	m.cfgForm.Routes = []store.RouteConfig{
		{Name: "skip-non-owner", Authors: []string{"!OWNER"}, Action: store.RouteActionSkip},
		{Name: "owner", Authors: []string{"OWNER"}, Effort: "medium"},
	}
	m.stageConfigEdit()
	s = m.prPreviewSnapshot()
	r := m.comparePR(s, a, false)
	if r.appliedScope != "prScopeMatch" || r.draftScope != "prRuleSkipped" {
		t.Fatalf("skip rule filter: %+v", r)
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
	if err := v.Click(m.Text("prPreviewToggle")); err != nil {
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
		if v.HasText(m.Text("prCurrent")+":") || v.HasText(m.Text("prExplanation")) || v.HasText(m.Text("serviceUnknownVersion")) {
			t.Errorf("%s empty action: %q", lang, v.Texts())
		}
		if !v.HasText(m.Text("prFieldPR")) || !v.HasText("org/app#2 · Owner rule") || !v.HasText("bbbb3333") {
			t.Errorf("%s target header missing: %q", lang, v.Texts())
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
			if want == "" || !v.HasText(m.Text("prExplanation")+":") || !v.HasText(want) || strings.Contains(strings.Join(v.Texts(), " "), string(reason)) {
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

func jobTimeoutEditors(v *ui.Tester, label string) int {
	n := 0
	for _, a := range v.AccessAll() {
		if a.Role == ui.RoleTextField && a.Name == label {
			n++
		}
	}
	return n
}

func exactTextIndex(list []string, want string) int {
	for i, text := range list {
		if text == want {
			return i
		}
	}
	return -1
}

func TestUIDefaultsPreviewOptIn(t *testing.T) {
	t.Run("review defaults and single job timeout editor", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Effort, cfg.Intensity, cfg.Plan, cfg.Timeout = "high", "light", "survey", "20m"
		cfg.Watch.JobTimeout = "45m"
		m, f := phaseBFixture(t, cfg)
		m.SetConfigSubPage(ConfigSubReview)
		v := ui.NewTester(m.View, 1164, 900)
		v.Frame()
		for _, label := range []string{m.Text("cfgEffort"), m.Text("cfgTimeout"), fmt.Sprintf(m.Text("cfgTotalLimit"), "45m"), m.Text("cfgEditTotal")} {
			visibleLabel(t, v, label, 1164, 900)
		}
		if v.HasText(m.Text("cfgTotalWarning")) || m.cfgDirty || f.saveCalls != 0 {
			t.Fatal("unexpected initial review defaults or writes")
		}
		if n := jobTimeoutEditors(v, m.Text("qJobTimeout")); n != 0 {
			t.Fatalf("review page rendered %d job timeout editors", n)
		}
		if err := v.Click(m.Text("cfgExecution")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.executionOpen || !v.HasText(m.Text("cfgPlanDesc")) || !v.HasText(m.Text("cfgIntensityDesc")) {
			t.Fatal("execution details missing intensity or plan")
		}
		if err := v.Click(m.Text("cfgAdvancedLimits")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.advReviewOpen || !v.HasText(m.Text("qIdleTimeout")) || !v.HasText(m.Text("qIdleTimeoutDesc")) {
			t.Fatal("advanced limits missing stream idle protection")
		}
		editLimit(t, v, m.Text("cfgTimeout"), "45m")
		if m.cfgForm.Timeout != "45m" || !m.cfgDirty || !v.HasText(m.Text("cfgTotalWarning")) {
			t.Fatalf("budget warning missing when budget reaches total: timeout=%q texts=%v", m.cfgForm.Timeout, v.Texts())
		}
		if err := v.Click(m.Text("cfgEditTotal")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.ConfigSubPage() != ConfigSubPolling || !m.advPollingOpen || m.cfgForm.WatchTimeout != "45m" || m.cfgForm.Timeout != "45m" {
			t.Fatalf("unexpected job timeout navigation: sub=%d adv=%v watch=%q budget=%q", m.ConfigSubPage(), m.advPollingOpen, m.cfgForm.WatchTimeout, m.cfgForm.Timeout)
		}
		if n := jobTimeoutEditors(v, m.Text("qJobTimeout")); n != 1 {
			t.Fatalf("job timeout editors after jump = %d, want 1", n)
		}
		focused := false
		for _, a := range v.AccessAll() {
			if a.Role == ui.RoleTextField && a.Focused && a.Name == m.Text("qJobTimeout") {
				focused = true
				break
			}
		}
		if !focused {
			t.Fatal("job timeout editor did not receive focus")
		}
		if f.saveCalls != 0 {
			t.Fatal("navigation saved the draft")
		}
	})

	t.Run("scheduling order usage effective value and unit", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.Limits.PerHour = 20
		cfg.Watch.Limits.PerDay = 100
		cfg.Watch.Limits.TokensPerDay = 5_000_000
		cfg.Watch.JobTimeout = "45m"
		m, f := phaseBFixture(t, cfg)
		f.status.Watch.Hour, f.status.Watch.HourLimit = 5, 20
		f.status.Watch.Day, f.status.Watch.DayLimit = 32, 100
		f.status.Watch.DayTokens, f.status.Watch.DayTokenLimit = 2_500_000, 5_000_000
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.SetConfigSubPage(ConfigSubPolling)
		v := ui.NewTester(m.View, 1164, 2200)
		v.Frame()
		for _, key := range []string{"qInterval", "qJobTimeout", "cfgWorkerConcurrency"} {
			if v.HasText(m.Text(key)) {
				t.Fatalf("advanced scheduling field %s was shown before opening Advanced", key)
			}
		}
		if v.HasText(fmt.Sprintf(m.Text("limitCandidate"), 20)) || v.HasText(fmt.Sprintf(m.Text("tokenCandidate"), "5M")) {
			t.Fatal("unchanged quotas reported a pending value")
		}
		editLimit(t, v, m.Text("quotaHour"), "10")
		editLimit(t, v, m.Text("quotaDay"), "50")
		editLimit(t, v, m.Text("quotaTokensDay"), "2M")
		checkDraftFields(t, m, "watch.limits.per_day", "watch.limits.per_hour", "watch.limits.tokens_per_day")
		if f.saveCalls != 0 {
			t.Fatal("editing quotas saved the draft")
		}
		if err := v.Click(m.Text("advancedToggle")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		texts := v.Texts()
		order := []string{"cfgWaitForChecks", "cfgConcurrency", "qDebounce", "limitQuotaGroup", "quotaHour", "quotaDay", "quotaTokensDay", "qInterval", "qJobTimeout", "cfgWorkerConcurrency"}
		prev := -1
		for _, key := range order {
			idx := exactTextIndex(texts, m.Text(key))
			if idx < 0 {
				t.Fatalf("%s (%q) missing: %v", key, m.Text(key), texts)
			}
			if idx <= prev {
				t.Fatalf("%s out of scheduling order: idx=%d prev=%d", key, idx, prev)
			}
			prev = idx
		}
		for _, want := range []string{
			fmt.Sprintf(m.Text("limitUsage"), 5, "20"),
			fmt.Sprintf(m.Text("limitUsage"), 32, "100"),
			fmt.Sprintf(m.Text("limitCandidate"), 10),
			fmt.Sprintf(m.Text("limitCandidate"), 50),
			fmt.Sprintf(m.Text("tokenUsage"), "2.5M", "5M"),
			fmt.Sprintf(m.Text("tokenCandidate"), "2M"),
			m.Text("limitStarts"),
			m.Text("limitTokensUnit"),
			durationUnits,
		} {
			if exactTextIndex(texts, want) < 0 {
				t.Fatalf("missing %q in scheduling rows: %v", want, texts)
			}
		}
	})

	t.Run("preview opt-in across breakpoints", func(t *testing.T) {
		m, _ := prPreviewFixture(t, "en")
		for _, width := range []int{1079, 1080, 1163, 1164} {
			m.prPreview = prPreviewPicker{}
			v := ui.NewTester(m.View, width, 900)
			v.Frame()
			if m.prPreview.open || v.HasText(m.Text("prApplied")) || v.HasText(m.Text("prPreviewClose")) {
				t.Fatalf("width %d opened the preview before the toggle: %v", width, v.Texts())
			}
			visibleLabel(t, v, m.Text("prPreviewToggle"), float32(width), 900)
			if width >= settingsPreviewWideBreakpoint {
				if r, ok := v.Find(m.Text("cfgTimeout")); !ok || r.X <= float32(width)/2 {
					t.Fatalf("width %d closed editor did not fill the wide content area: %+v (found %t)", width, r, ok)
				}
			}
			if err := v.Click(m.Text("prPreviewToggle")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if !m.prPreview.open || !v.HasText(m.Text("prApplied")) || !v.HasText(m.Text("prDraft")) || !v.HasText(m.Text("prCaution")) {
				t.Fatalf("width %d toggle did not open the preview: %v", width, v.Texts())
			}
			visibleLabel(t, v, m.Text("prPreviewClose"), float32(width), 900)
			panel, pok := v.Find(m.Text("prCompare"))
			editor, eok := v.Find(m.Text("cfgEffort"))
			if !pok || !eok {
				t.Fatalf("width %d missing preview or editor bounds: panel=%t editor=%t texts=%v", width, pok, eok, v.Texts())
			}
			if width >= settingsPreviewWideBreakpoint {
				if panel.X <= editor.X {
					t.Fatalf("width %d preview did not sit beside the editor: panel=%+v editor=%+v", width, panel, editor)
				}
			} else if exactTextIndex(v.Texts(), m.Text("prApplied")) > exactTextIndex(v.Texts(), m.Text("cfgEffort")) || panel.Y >= editor.Y {
				t.Fatalf("width %d stacked preview did not follow the header: panel=%+v editor=%+v texts=%v", width, panel, editor, v.Texts())
			}
			if err := v.Click(m.Text("prPreviewClose")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.prPreview.open || v.HasText(m.Text("prApplied")) || !v.HasText(m.Text("prPreviewToggle")) {
				t.Fatalf("width %d close did not hide the preview: %v", width, v.Texts())
			}
		}
	})

	t.Run("cold start preview toggle waits for config readiness", func(t *testing.T) {
		m, _ := prPreviewFixture(t, "en")
		m.configReady = false
		m.prPreview = prPreviewPicker{open: true}
		v := ui.NewTester(m.View, 1164, 900)
		v.Frame()
		if v.HasText(m.Text("prPreviewClose")) || v.HasText(m.Text("prApplied")) {
			t.Fatalf("unready config mounted an open preview: %v", v.Texts())
		}
		toggle, ok := v.AccessByRole(ui.RoleDisclosure, m.Text("prPreviewToggle"))
		if !ok || !toggle.Disabled || toggle.Expanded {
			t.Fatalf("unready toggle should be disabled and collapsed: %+v found=%t", toggle, ok)
		}
		_ = v.Click(m.Text("prPreviewToggle"))
		v.Frame()
		if !m.prPreview.open || v.HasText(m.Text("prPreviewClose")) {
			t.Fatalf("disabled toggle changed the preview state: open=%v texts=%v", m.prPreview.open, v.Texts())
		}
		m.configReady = true
		v.Frame()
		if !v.HasText(m.Text("prPreviewClose")) || !v.HasText(m.Text("prApplied")) {
			t.Fatalf("ready config did not mount the retained open preview: %v", v.Texts())
		}
		toggle, ok = v.AccessByRole(ui.RoleDisclosure, m.Text("prPreviewClose"))
		if !ok || toggle.Disabled || !toggle.Expanded {
			t.Fatalf("ready toggle should be enabled and expanded: %+v found=%t", toggle, ok)
		}
	})

	t.Run("decision labels survive long explanations at compact width", func(t *testing.T) {
		for _, lang := range []string{"zh", "en", "ja"} {
			m, f := prPreviewFixture(t, lang)
			pr := f.prs[0]
			measure := func(reason policy.Reason) map[string]ui.Rect {
				pr.Reason = reason
				v := ui.NewTester(func(c *ui.Context) { m.prCurrentDecision(c, pr) }, 284, 500)
				out := map[string]ui.Rect{}
				for _, key := range []string{"prCurrent", "prExplanation"} {
					label := m.Text(key) + ":"
					r, ok := v.Find(label)
					if !ok {
						t.Fatalf("%s missing label %q: %v", lang, label, v.Texts())
					}
					out[key] = r
				}
				return out
			}
			short := measure(policy.ReasonClosed)
			long := measure(policy.ReasonHeld)
			for _, key := range []string{"prCurrent", "prExplanation"} {
				if long[key].H > short[key].H+0.5 || long[key].W < short[key].W-0.5 {
					t.Fatalf("%s %s label squeezed by long explanation: short=%+v long=%+v", lang, key, short[key], long[key])
				}
			}
		}
	})

	t.Run("preview selection and expanded state survive resize", func(t *testing.T) {
		m, _ := prPreviewFixture(t, "en")
		v := ui.NewTester(m.View, 1180, 760)
		v.Frame()
		if err := v.Click(m.Text("prPreviewToggle")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if err := v.Click(m.Text("prSwitch")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if err := v.Click("org/app#2"); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.prPreview.picked != "org/app#2" || !v.HasText("@bob") || !v.HasText("bbbb3333") {
			t.Fatalf("failed to select another PR: picked=%q texts=%v", m.prPreview.picked, v.Texts())
		}
		if err := v.Click(m.Text("prShowAll")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.prPreview.showAll || !v.HasText(m.Text("prShowLess")) || !v.HasText(m.Text("previewJob")) {
			t.Fatalf("show all did not expand unchanged values: showAll=%v texts=%v", m.prPreview.showAll, v.Texts())
		}
		if err := v.Click(m.Text("cfgExecution")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.executionOpen || !v.HasText(m.Text("cfgIntensityDesc")) {
			t.Fatal("execution details did not open on the same page")
		}
		if err := v.Click(m.Text("prSample")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.prPreview.sample || !v.HasText(m.Text("prSwitch")) || !v.HasText(m.Text("prPreviewClose")) {
			t.Fatalf("sample mode lost the switch entry: %v", v.Texts())
		}
		if err := v.Click(m.Text("prReturn")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.prPreview.sample || !v.HasText("@bob") {
			t.Fatalf("returning to the selected PR failed: %v", v.Texts())
		}
		for _, size := range [][2]int{{1079, 760}, {480, 750}, {360, 550}, {1080, 900}, {1163, 900}, {1164, 900}, {1180, 760}} {
			v.SetSize(size[0], size[1])
			v.Frame()
			if !m.prPreview.open || m.prPreview.picked != "org/app#2" || !m.prPreview.showAll || !m.executionOpen {
				t.Fatalf("%dx%d dropped state: open=%v picked=%q showAll=%v execution=%v",
					size[0], size[1], m.prPreview.open, m.prPreview.picked, m.prPreview.showAll, m.executionOpen)
			}
			if !v.HasText("@bob") || !v.HasText("bbbb3333") || !v.HasText(m.Text("prPreviewClose")) || !v.HasText(m.Text("prShowLess")) {
				t.Fatalf("%dx%d lost preview content: %v", size[0], size[1], v.Texts())
			}
			visibleLabel(t, v, m.Text("prPreviewClose"), float32(size[0]), float32(size[1]))
			panel, pok := v.Find(m.Text("prCompare"))
			editor, eok := v.Find(m.Text("cfgEffort"))
			if !pok || !eok {
				t.Fatalf("%dx%d missing preview or editor bounds: panel=%t editor=%t", size[0], size[1], pok, eok)
			}
			if size[0] >= settingsPreviewWideBreakpoint {
				if panel.X <= editor.X {
					t.Fatalf("%dx%d preview did not sit beside the editor: panel=%+v editor=%+v", size[0], size[1], panel, editor)
				}
			} else if exactTextIndex(v.Texts(), m.Text("prApplied")) > exactTextIndex(v.Texts(), m.Text("cfgEffort")) || panel.Y >= editor.Y {
				t.Fatalf("%dx%d preview did not stack above the editor: panel=%+v editor=%+v", size[0], size[1], panel, editor)
			}
		}
		if err := v.Click(m.Text("prPreviewClose")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.prPreview.open || v.HasText(m.Text("prApplied")) || !v.HasText(m.Text("prPreviewToggle")) {
			t.Fatalf("closing the preview failed: %v", v.Texts())
		}
		if m.prPreview.picked != "org/app#2" || !m.executionOpen {
			t.Fatal("closing the preview dropped the selection or page state")
		}
	})

	t.Run("comparison groups changed uncertain and show all", func(t *testing.T) {
		m, f := prPreviewFixture(t, "en")
		a := f.prs[0]
		a.AuthorAssociation = ""
		m.cfgForm.LangIdx = 2
		m.stageConfigEdit()
		result := m.comparePR(m.prPreviewSnapshot(), a, false)
		if result.appliedErr != nil || result.draftErr != nil {
			t.Fatalf("unexpected comparison error: %v / %v", result.appliedErr, result.draftErr)
		}
		m.prPreview.showAll = false
		v := ui.NewTester(func(c *ui.Context) { m.renderPRComparison(c, result) }, 540, 1400)
		texts := v.Texts()
		if !v.HasText(m.Text("prChangedGroup")) || !v.HasText(m.Text("prUncertainGroup")) {
			t.Fatalf("missing changed or uncertain group: %v", texts)
		}
		if exactTextIndex(texts, m.Text("previewJob")) >= 0 {
			t.Fatalf("unchanged row shown before show all: %v", texts)
		}
		if exactTextIndex(texts, m.Text("previewRole")) < 0 || exactTextIndex(texts, m.Text("prFilters")) < 0 {
			t.Fatalf("unknown values treated as equal and hidden: %v", texts)
		}
		if err := v.Click(m.Text("prShowAll")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		texts = v.Texts()
		if !m.prPreview.showAll || !v.HasText(m.Text("prUnchangedGroup")) || exactTextIndex(texts, m.Text("previewJob")) < 0 {
			t.Fatalf("show all did not reveal unchanged rows: %v", texts)
		}
		s := m.prPreviewSnapshot()
		s.config.Revision = "mismatch"
		m.prPreview.showAll = false
		m.stageConfigEdit()
		mismatch := m.comparePR(s, a, false)
		if mismatch.appliedErr == nil || mismatch.draftErr == nil {
			t.Fatal("version mismatch remained comparable")
		}
		mv := ui.NewTester(func(c *ui.Context) { m.renderPRComparison(c, mismatch) }, 540, 400)
		mt := mv.Texts()
		if !mv.HasText(m.Text("prConfigChanged")) || mv.HasText(m.Text("prShowAll")) || mv.HasText(m.Text("prChangedGroup")) {
			t.Fatalf("version mismatch rendered a comparison: %v", mt)
		}
	})
}
