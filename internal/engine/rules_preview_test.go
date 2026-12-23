package engine

import (
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func TestPreviewWatchRuleHitsAndRepoHits(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{
		{Name: "Fei-Craft/DS-Bot", WatchMode: store.RepoWatchInclude},
		{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude},
	}
	cfg.Routes = []store.RouteConfig{
		{Name: "cheap-model", Repos: []string{"Fei-Craft/*"}, Model: "@cheap"},
		{Name: "skip-bots", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip},
		{Name: "requested", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview},
		{Name: "ds-bot-ext", Repos: []string{"Fei-Craft/DS-Bot"}, Authors: []string{"CONTRIBUTOR", "NONE"}, Action: store.RouteActionReview},
	}
	snap := Snapshot{
		config: cfg,
		Me:     "klarkxy",
		Watch:  WatchInventory{ConfigRevision: "rev1", Login: "klarkxy"},
		openPRs: []previewPR{
			{Repo: "Fei-Craft/DS-Bot", Author: "dependabot[bot]", AuthorAssociation: "NONE", ReviewersKnown: true},
			{Repo: "Fei-Craft/DS-Bot", Author: "alice", AuthorAssociation: "CONTRIBUTOR", ReviewersKnown: true},
			{Repo: "Fei-Craft/DS-Bot", Author: "bob", AuthorAssociation: "NONE", ReviewersKnown: true, RequestedReviewers: []string{"klarkxy"}},
			{Repo: "klarkxy/margo", Author: "stranger", AuthorAssociation: "NONE", ReviewersKnown: true},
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
	if p.RepoHits[0].Name != "Fei-Craft/DS-Bot" || p.RepoHits[0].OpenPRs != 3 || p.RepoHits[0].ReviewPRs != 2 || p.RepoHits[0].SkipPRs != 1 {
		t.Fatalf("RepoHits[0] = %+v", p.RepoHits[0])
	}
	if p.RepoHits[1].Name != "klarkxy/margo" || p.RepoHits[1].OpenPRs != 1 || p.RepoHits[1].UnmatchedPRs != 1 {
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
	snap := Snapshot{
		Me:     "klarkxy",
		config: cfg,
		Watch: WatchInventory{
			InventoryVersion: "inv.1",
			ConfigRevision:   "rev.1",
			Login:            "klarkxy",
			State:            "complete",
			Repos:            []WatchRepo{{Name: "o/r", InScope: true, WatchMode: store.RepoWatchInclude, Scan: "success"}},
		},
		openPRs: []previewPR{
			{Repo: "o/r", Author: "alice", AuthorAssociation: "CONTRIBUTOR", ReviewersKnown: false},
			{Repo: "o/r", Author: "bob", AuthorAssociation: "CONTRIBUTOR", ReviewersKnown: true, RequestedReviewers: []string{"klarkxy"}},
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
}
