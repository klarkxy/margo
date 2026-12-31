package api

import (
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func TestRuleComparisonShowsOwnerDefaults(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "gateway/model"
	cfg.Owners = []store.OwnerConfig{{Name: "acme", IncludeForks: new(false), AutoReview: new(true), TokensPerDay: 4200}}
	rows, err := ruleEffect(cfg, RuleExample{Ref: "acme/app#1", Author: "contributor"}, &engine.Snapshot{Me: "reviewer"}, "")
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"owner.tokens_per_day": "4200", "owner.include_forks": "false", "repo.auto_review": "true", "review.decision": "review"} {
		if !slices.ContainsFunc(rows, func(r store.EffectiveSetting) bool { return r.Key == key && r.Value == value }) {
			t.Errorf("missing %s=%s in %+v", key, value, rows)
		}
	}
}

func TestCompareRuleExamplesMarksUnknownOverrideWhenReviewersMissing(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "gateway/model"
	cfg.Repos = []store.RepoConfig{{Name: "acme/app", Timeout: "20m"}}
	cfg.Routes = []store.RouteConfig{
		{Name: "Requested", Who: []string{store.RouteWhoRequested}, Timeout: "10m"},
		{Name: "All", Action: store.RouteActionReview},
	}
	snap := &engine.Snapshot{Me: "reviewer"}
	rows := CompareRuleExamples(RuleComparison{
		Examples: []RuleExample{{Ref: "acme/app#1", Author: "alice"}},
		Before:   cfg,
		After:    cfg,
	}, snap)
	if len(rows) != 1 || rows[0].Unavailable {
		t.Fatalf("unexpected rows %+v", rows)
	}
	idx := slices.IndexFunc(rows[0].After, func(st store.EffectiveSetting) bool { return st.Key == "timeout" })
	if idx < 0 {
		t.Fatalf("missing timeout setting: %+v", rows[0].After)
	}
	if got := rows[0].After[idx]; got.Value != "unknown" || got.Source != "reviewers_unknown" {
		t.Fatalf("timeout = %+v, want unknown/reviewers_unknown", got)
	}

	// Explicit one-off timeout still takes precedence over undecided rule overrides.
	rows = CompareRuleExamples(RuleComparison{
		Examples:    []RuleExample{{Ref: "acme/app#1", Author: "alice"}},
		Before:      cfg,
		After:       cfg,
		OnceTimeout: "15m",
	}, snap)
	idx = slices.IndexFunc(rows[0].After, func(st store.EffectiveSetting) bool { return st.Key == "timeout" })
	if got := rows[0].After[idx]; got.Value != "15m0s" || got.Source != "flag" {
		t.Fatalf("once timeout = %+v, want 15m0s/flag", got)
	}
}
