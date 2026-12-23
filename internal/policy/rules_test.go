package policy

import (
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestDecideOrderedReviewRules(t *testing.T) {
	rules := []store.RouteConfig{
		{Name: "cheap-model", Repos: []string{"org/app"}, Model: "@cheap"},
		{Name: "skip-bots", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip},
		{Name: "requested", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview},
		{Name: "org-team", Repos: []string{"org/*"}, Authors: []string{"OWNER", "MEMBER"}, Action: store.RouteActionReview},
	}

	// Bot matches #1 skip-bots (model-only #0 ignored for action).
	in := baseInput()
	in.RepoName = "org/app"
	in.Routes = rules
	in.Pull.Author = "dependabot[bot]"
	in.Pull.AuthorAssociation = "NONE"
	in.Pull.ReviewersKnown = true
	d := Decide(in)
	if d.Action != ActionIdle || d.Reason != ReasonRuleSkip || d.RuleReason != ReasonRuleSkip || d.MatchedRuleIndex != 1 || d.MatchedRuleName != "skip-bots" || d.Eligible {
		t.Fatalf("bot skip decision = %+v", d)
	}

	// Requested contributor matches #2 requested without author role block.
	in = baseInput()
	in.RepoName = "external/repo"
	in.Routes = rules
	in.Pull.Author = "stranger"
	in.Pull.AuthorAssociation = "CONTRIBUTOR"
	in.Pull.ReviewersKnown = true
	in.Pull.RequestedReviewers = []string{"bot"}
	d = Decide(in)
	if d.Action != ActionRun || d.Reason != ReasonReady || d.RuleReason != ReasonRuleReview || d.MatchedRuleIndex != 2 || d.MatchedRuleName != "requested" || !d.Eligible {
		t.Fatalf("requested contributor decision = %+v", d)
	}

	// Requested with published draft stays matched even after GitHub drops reviewer.
	in.Pull.ReviewersKnown = false
	in.Pull.RequestedReviewers = nil
	in.Doc.Tracked = true
	in.Doc.HasPostedDraft = true
	d = Decide(in)
	if d.Action != ActionRun || d.RuleReason != ReasonRuleReview || d.MatchedRuleIndex != 2 || !d.Eligible {
		t.Fatalf("requested published draft decision = %+v", d)
	}

	// Unknown reviewers waits at #2 instead of falling through to #3.
	in.Doc.HasPostedDraft = false
	in.RepoName = "org/app"
	in.Pull.Author = "alice"
	in.Pull.AuthorAssociation = "OWNER"
	d = Decide(in)
	if d.Action != ActionWait || d.Reason != ReasonReviewersUnknown || d.Stop != StopWatch {
		t.Fatalf("reviewers unknown must wait before falling through: %+v", d)
	}

	// No rule matched skips with no_rule_matched.
	in.Pull.ReviewersKnown = true
	in.RepoName = "other/repo"
	in.Pull.AuthorAssociation = "NONE"
	d = Decide(in)
	if d.Action != ActionIdle || d.Reason != ReasonNoRuleMatched || d.RuleReason != ReasonNoRuleMatched || d.MatchedRuleIndex != -1 || d.Eligible {
		t.Fatalf("unmatched decision = %+v", d)
	}

	// Global hard limit (draft) still carries matched rule metadata.
	in.RepoName = "org/app"
	in.Pull.AuthorAssociation = "OWNER"
	in.Pull.Draft = true
	d = Decide(in)
	if d.Action != ActionIdle || d.Reason != ReasonDraftPR || d.RuleReason != ReasonRuleReview || d.MatchedRuleIndex != 3 || d.MatchedRuleName != "org-team" || d.Eligible {
		t.Fatalf("draft with matched rule = %+v", d)
	}
}
