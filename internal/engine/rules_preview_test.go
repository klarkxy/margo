package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestScopedWatchPreview(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"acme"}
	cfg.Watch.AutoPost = true
	cfg.Watch.IncludeForks = false
	cfg.Repos = []store.RepoConfig{{Name: "acme/private", WatchMode: store.RepoWatchExclude}}
	cfg.Routes = []store.RouteConfig{{Name: "skip bots", Authors: []string{"@*bot"}, Action: store.RouteActionSkip}}
	s := Snapshot{config: cfg, Watch: WatchInventory{ConfigRevision: "v", Repos: []WatchRepo{
		{Name: "acme/app"}, {Name: "acme/private"},
	}}, openPRs: []previewPR{{Repo: "acme/app", Author: "contributor"}, {Repo: "acme/app", Author: "testbot"}}}
	for i := range s.Watch.Repos {
		s.Watch.Repos[i].facts.Listed = true
		s.Watch.Repos[i].facts.Fork = true
	}
	next := cfg
	next.Owners = []store.OwnerConfig{{Name: "ACME", IncludeForks: new(true), AutoReview: new(true)}}
	if !watchScopeChanged(cfg, next) {
		t.Fatal("owner fork policy did not trigger rediscovery")
	}
	p, err := s.PreviewWatch(next, "v")
	if err != nil || !p.RequiresConfirmation || len(p.Added) != 1 || p.Added[0] != "acme/app" ||
		len(p.RepoHits) != 1 || p.RepoHits[0].ReviewPRs != 1 || p.RepoHits[0].SkipPRs != 1 ||
		len(p.RuleHits) != 1 || p.RuleHits[0].Skip != 1 || p.RuleHits[0].Review != 0 {
		t.Fatalf("unexpected scope preview %+v, %v", p, err)
	}
}

func TestPreviewWatchRuleHitsAndRepoHits(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{
		{Name: "acme/bot", WatchMode: store.RepoWatchInclude},
		{Name: "reviewer/app", WatchMode: store.RepoWatchInclude},
	}
	cfg.Routes = []store.RouteConfig{
		{Name: "cheap-model", Repos: []string{"acme/*"}, Model: "@cheap"},
		{Name: "skip-bots", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip},
		{Name: "requested", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview},
		{Name: "bot-ext", Repos: []string{"acme/bot"}, Authors: []string{"CONTRIBUTOR", "NONE"}, Action: store.RouteActionReview},
	}
	snap := Snapshot{
		config: cfg,
		Me:     "reviewer",
		Watch:  WatchInventory{ConfigRevision: "rev1", Login: "reviewer"},
		openPRs: []previewPR{
			{Repo: "acme/bot", Author: "dependabot[bot]", AuthorAssociation: "NONE", ReviewersKnown: true},
			{Repo: "acme/bot", Author: "alice", AuthorAssociation: "CONTRIBUTOR", ReviewersKnown: true},
			{Repo: "acme/bot", Author: "bob", AuthorAssociation: "NONE", ReviewersKnown: true, RequestedReviewers: []string{"reviewer"}},
			{Repo: "reviewer/app", Author: "stranger", AuthorAssociation: "NONE", ReviewersKnown: true},
		},
	}

	p, err := snap.PreviewWatch(cfg, "rev1")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.RuleHits) != 4 {
		t.Fatalf("RuleHits len = %d, want 4", len(p.RuleHits))
	}
	if p.RuleHits[0].OpenPRs != 3 || p.RuleHits[0].Review != 0 || p.RuleHits[0].Skip != 0 {
		t.Fatalf("RuleHits[0] = %+v, want OpenPRs=3 Review=0 Skip=0", p.RuleHits[0])
	}
	if p.RuleHits[1].OpenPRs != 1 || p.RuleHits[1].Skip != 1 {
		t.Fatalf("RuleHits[1] = %+v, want OpenPRs=1 Skip=1", p.RuleHits[1])
	}
	if p.RuleHits[2].OpenPRs != 1 || p.RuleHits[2].Review != 1 {
		t.Fatalf("RuleHits[2] = %+v, want OpenPRs=1 Review=1", p.RuleHits[2])
	}
	if p.RuleHits[3].OpenPRs != 1 || p.RuleHits[3].Review != 1 {
		t.Fatalf("RuleHits[3] = %+v, want OpenPRs=1 Review=1", p.RuleHits[3])
	}
	if p.UnmatchedOpenPRs != 1 {
		t.Fatalf("UnmatchedOpenPRs = %d, want 1", p.UnmatchedOpenPRs)
	}
	if len(p.RepoHits) != 2 {
		t.Fatalf("RepoHits = %+v, want 2 repos", p.RepoHits)
	}
	if p.RepoHits[0].Name != "acme/bot" || p.RepoHits[0].OpenPRs != 3 || p.RepoHits[0].ReviewPRs != 2 || p.RepoHits[0].SkipPRs != 1 {
		t.Fatalf("RepoHits[0] = %+v", p.RepoHits[0])
	}
	if p.RepoHits[1].Name != "reviewer/app" || p.RepoHits[1].OpenPRs != 1 || p.RepoHits[1].UnmatchedPRs != 1 {
		t.Fatalf("RepoHits[1] = %+v", p.RepoHits[1])
	}
}

func TestPRViewExposesMatchedRuleMetadata(t *testing.T) {
	h := newHarness(t)
	noChecks := false
	h.cfg = store.DefaultConfig()
	h.cfg.Watch.WaitForChecks = &noChecks
	h.cfg.Repos = []store.RepoConfig{{Name: "o/r", WatchMode: store.RepoWatchInclude}}
	h.cfg.Routes = []store.RouteConfig{
		{Name: "skip-bots", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip},
		{Name: "my-prs", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview},
	}
	h.watcher.scopes["o/r"] = policy.RepoScope{Watched: true, WriteReview: true}
	h.watcher.results = append(h.watcher.results, pullResult("o/r", "o", "r",
		gh.Pull{State: "open", Number: 1, Author: "dependabot[bot]", AuthorAssociation: "NONE", HeadSHA: "h1", Title: "bot PR", ReviewersKnown: true},
		gh.Pull{State: "open", Number: 2, Author: "stranger", AuthorAssociation: "CONTRIBUTOR", HeadSHA: "h2", Title: "ext PR", ReviewersKnown: true},
	))
	h.start()
	defer h.stop()

	h.releasePoll()
	snap := h.engine.Snapshot()
	byNum := map[int]*PRView{}
	for _, pv := range snap.PRs {
		byNum[pv.Key.Number] = pv
	}
	if pr1 := byNum[1]; pr1 == nil || pr1.Reason != policy.ReasonRuleSkip || pr1.RuleReason != policy.ReasonRuleSkip || pr1.MatchedRuleIndex == nil || *pr1.MatchedRuleIndex != 0 || pr1.MatchedRuleName != "skip-bots" {
		t.Fatalf("PR #1 view = %+v", pr1)
	}
	if pr2 := byNum[2]; pr2 == nil || pr2.Reason != policy.ReasonNoRuleMatched || pr2.RuleReason != policy.ReasonNoRuleMatched || pr2.MatchedRuleIndex != nil {
		t.Fatalf("PR #2 view = %+v", pr2)
	}
}

func TestPreviewWatchCountsUnknownReviewersSeparately(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "o/r", WatchMode: store.RepoWatchInclude}}
	cfg.Routes = []store.RouteConfig{
		{Name: "requested", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview},
	}
	open2 := 2
	snap := Snapshot{
		Me:     "reviewer",
		config: cfg,
		Watch: WatchInventory{
			InventoryVersion: "inv.1",
			ConfigRevision:   "rev.1",
			Login:            "reviewer",
			State:            "complete",
			Repos:            []WatchRepo{{Name: "o/r", InScope: true, WatchMode: store.RepoWatchInclude, Scan: "success", OpenCount: &open2}},
		},
		openPRs: []previewPR{
			{Repo: "o/r", Author: "alice", AuthorAssociation: "CONTRIBUTOR", ReviewersKnown: false},
			{Repo: "o/r", Author: "bob", AuthorAssociation: "CONTRIBUTOR", ReviewersKnown: true, RequestedReviewers: []string{"reviewer"}},
		},
	}
	p, err := snap.PreviewWatch(cfg, "rev.1")
	if err != nil {
		t.Fatal(err)
	}
	if p.UnknownOpenPRs != 1 || p.UnmatchedOpenPRs != 0 || p.RuleHits[0].Review != 1 {
		t.Fatalf("unexpected unknown counts: %+v", p)
	}
	if len(p.RepoHits) != 1 || p.RepoHits[0].OpenPRs != 2 || p.RepoHits[0].ReviewPRs != 1 || p.RepoHits[0].UnknownPRs != 1 {
		t.Fatalf("unexpected repo hits: %+v", p.RepoHits)
	}
	if !p.UnknownCountsKnown || p.RuleHits[0].UnknownPRs != 1 {
		t.Fatalf("expected UnknownCountsKnown=true and RuleHits[0].UnknownPRs=1, got %+v", p)
	}
}

func TestPreviewWatchPerRuleUnknownIsolationAndModelOnlyUnknown(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{
		{Name: "orgA/a", WatchMode: store.RepoWatchInclude},
		{Name: "orgB/b", WatchMode: store.RepoWatchInclude},
	}
	cfg.Routes = []store.RouteConfig{
		{Name: "model-req", Repos: []string{"orgB/*"}, Who: []string{store.RouteWhoRequested}, Model: "@fast"},
		{Name: "req-a", Repos: []string{"orgA/*"}, Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview},
		{Name: "skip-bots-b", Repos: []string{"orgB/*"}, Authors: []string{"@*bot*"}, Action: store.RouteActionSkip},
	}
	open1, open3 := 1, 3
	snap := Snapshot{
		Version: 42,
		Me:      "reviewer",
		config:  cfg,
		Watch: WatchInventory{
			ConfigRevision:   "rev.1",
			InventoryVersion: "inv.1",
			Login:            "reviewer",
			Repos: []WatchRepo{
				{Name: "orgA/a", InScope: true, WatchMode: store.RepoWatchInclude, Scan: "success", OpenCount: &open1},
				{Name: "orgB/b", InScope: true, WatchMode: store.RepoWatchInclude, Scan: "success", OpenCount: &open3},
			},
		},
		openPRs: []previewPR{
			{Repo: "orgA/a", Author: "alice", AuthorAssociation: "CONTRIBUTOR", ReviewersKnown: false},
			{Repo: "orgB/b", Author: "ci-bot", AuthorAssociation: "NONE", ReviewersKnown: false},
			{Repo: "orgB/b", Author: "ci-bot", AuthorAssociation: "NONE", ReviewersKnown: false},
			{Repo: "orgB/b", Author: "ci-bot", AuthorAssociation: "NONE", ReviewersKnown: false},
		},
	}
	p, err := snap.PreviewWatch(cfg, "rev.1")
	if err != nil {
		t.Fatal(err)
	}
	if p.SnapshotVersion != 42 || !p.UnknownCountsKnown {
		t.Fatalf("SnapshotVersion=%d UnknownCountsKnown=%v", p.SnapshotVersion, p.UnknownCountsKnown)
	}
	// Rule #0 (model-only who:requested on orgB/*): 0 confirmed, 3 pending.
	if p.RuleHits[0].OpenPRs != 0 || p.RuleHits[0].UnknownPRs != 3 {
		t.Fatalf("RuleHits[0] = %+v, want OpenPRs=0 UnknownPRs=3", p.RuleHits[0])
	}
	// Rule #1 (action who:requested on orgA/*): 0 confirmed, 1 pending.
	if p.RuleHits[1].OpenPRs != 0 || p.RuleHits[1].UnknownPRs != 1 {
		t.Fatalf("RuleHits[1] = %+v, want OpenPRs=0 UnknownPRs=1", p.RuleHits[1])
	}
	// Rule #2 (skip bots on orgB/*): unaffected by orgA/a unknown PR! Exact 3 confirmed, 0 pending.
	if p.RuleHits[2].OpenPRs != 3 || p.RuleHits[2].Skip != 3 || p.RuleHits[2].UnknownPRs != 0 {
		t.Fatalf("RuleHits[2] = %+v, want OpenPRs=3 Skip=3 UnknownPRs=0", p.RuleHits[2])
	}
	// JSON serialization always emits unknown_open_prs and unknown_prs even when 0.
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"unknown_counts_known":true`) || !strings.Contains(string(data), `"unknown_prs":0`) {
		t.Fatalf("expected explicit unknown fields in JSON: %s", data)
	}
}

func TestPreviewWatchUnknownCountsFalseWhenUnscannedAndZeroValueDecisionHidesRuleIndex(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{
		{Name: "orgA/scanned-empty", WatchMode: store.RepoWatchInclude},
		{Name: "orgA/pending", WatchMode: store.RepoWatchInclude},
	}
	cfg.Routes = []store.RouteConfig{{Name: "all", Action: store.RouteActionReview}}
	zero := 0
	snap := Snapshot{
		Me:     "reviewer",
		config: cfg,
		Watch: WatchInventory{
			ConfigRevision:   "rev.1",
			InventoryVersion: "inv.1",
			Login:            "reviewer",
			Repos: []WatchRepo{
				{Name: "orgA/scanned-empty", InScope: true, WatchMode: store.RepoWatchInclude, Scan: "success", OpenCount: &zero},
				{Name: "orgA/pending", InScope: true, WatchMode: store.RepoWatchInclude, Scan: "pending"},
			},
		},
	}
	p, err := snap.PreviewWatch(cfg, "rev.1")
	if err != nil {
		t.Fatal(err)
	}
	if p.UnknownCountsKnown {
		t.Fatalf("expected UnknownCountsKnown=false while orgA/pending is unscanned, got %+v", p)
	}
	if len(p.RepoHits) != 1 || p.RepoHits[0].Name != "orgA/scanned-empty" || !p.RepoHits[0].Complete || p.RepoHits[0].OpenPRs != 0 {
		t.Fatalf("expected scanned-empty RepoHit with Complete=true, got %+v", p.RepoHits)
	}

	// Zero-value policy.Decision must NOT expose MatchedRuleIndex=0 as rule #1.
	h := newHarness(t)
	h.start()
	defer h.stop()
	pr := &prState{
		key:      state.NewPRKey("o", "r", 9),
		decision: policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonClosed},
	}
	view := h.engine.buildPRView(pr)
	if view.MatchedRuleIndex != nil || view.MatchedRuleName != "" {
		t.Fatalf("zero-value decision leaked MatchedRuleIndex: %+v", view)
	}
}
