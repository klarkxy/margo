package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

// RuleExample describes a PR already known to the service, or a repository
// and author to evaluate offline. No GitHub fetch is performed.
type RuleExample struct {
	Ref    string `json:"ref"`
	Author string `json:"author,omitempty"`
}

type RuleComparison struct {
	Examples []RuleExample `json:"examples"`
	Before   store.Config  `json:"before"`
	After    store.Config  `json:"after"`
	// Override only the first example, just like a targeted manual retry.
	OnceTimeout string `json:"once_timeout,omitempty"`
}

type RuleEffect struct {
	Ref         string                   `json:"ref"`
	Before      []store.EffectiveSetting `json:"before,omitempty"`
	After       []store.EffectiveSetting `json:"after,omitempty"`
	Unavailable bool                     `json:"unavailable,omitempty"`
}

func (c *Client) CompareRules(ctx context.Context, req RuleComparison) ([]RuleEffect, error) {
	var out []RuleEffect
	return out, c.do(ctx, http.MethodPost, "/api/rules/compare", req, &out)
}

func (h *Handler) compareRules(w http.ResponseWriter, r *http.Request) {
	in := decodeWatch[RuleComparison](w, r)
	if in == nil {
		return
	}
	if len(in.Examples) == 0 || len(in.Examples) > 8 {
		invalidWatchInput(w, "examples", "invalid_examples", "provide one to eight examples")
		return
	}
	if in.OnceTimeout != "" {
		if d, err := time.ParseDuration(in.OnceTimeout); err != nil || d <= 0 {
			invalidWatchInput(w, "once_timeout", "invalid_timeout", "provide a positive duration")
			return
		}
	}
	for _, cfg := range []store.Config{in.Before, in.After} {
		if issues := store.ValidateConfigDraft(cfg); len(issues) > 0 {
			writeConfigIssues(w, issues)
			return
		}
	}
	// Resolve both sides against the very same inventory and identity.
	writeJSON(w, http.StatusOK, CompareRuleExamples(*in, h.engine.Snapshot()))
}

// CompareRuleExamples runs the same resolver used by the rule editor. A
// missing author or expired historical context invalidates just its own row.
func CompareRuleExamples(in RuleComparison, snap *engine.Snapshot) []RuleEffect {
	out := make([]RuleEffect, 0, len(in.Examples))
	for i, sample := range in.Examples {
		row := RuleEffect{Ref: sample.Ref}
		before, err := ruleEffect(in.Before, sample, snap, "")
		override := ""
		if i == 0 {
			override = in.OnceTimeout
		}
		after, afterErr := ruleEffect(in.After, sample, snap, override)
		if err != nil || afterErr != nil {
			row.Unavailable = true
		} else {
			row.Before, row.After = before, after
		}
		out = append(out, row)
	}
	return out
}

func ruleEffect(cfg store.Config, sample RuleExample, snap *engine.Snapshot, override string) ([]store.EffectiveSetting, error) {
	scope, err := ruleScope(RuleTest{Config: cfg, Ref: sample.Ref, Author: sample.Author}, snap)
	if err != nil {
		return nil, err
	}
	scope.Flags.Timeout = override
	eff, err := store.ExplainConfig(cfg, scope)
	if err != nil {
		return nil, err
	}
	markUnknownOverrides(cfg, scope, override != "", eff)
	// Keep only review and watch results. Never send unrelated local paths,
	// log or provider settings to this panel.
	eff = slices.DeleteFunc(eff, func(st store.EffectiveSetting) bool {
		switch st.Key {
		case "model", "effort", "plan", "timeout", "idle_timeout", "max_lines", "language", "intensity", "inline_min_severity", "watch.job_timeout", "repo.watch_mode", "repo.tokens_per_day",
			"owner.tokens_per_day", "owner.include_forks", "repo.auto_review":
			return false
		}
		return !strings.HasPrefix(st.Key, "review.")
	})
	return eff, nil
}

// markUnknownOverrides flags override fields whose effective value depends on a
// preceding rule whose conditions cannot be resolved from the available PR facts.
func markUnknownOverrides(cfg store.Config, scope store.ExplainScope, hasTimeoutOverride bool, eff []store.EffectiveSetting) {
	me := strings.TrimSpace(scope.Me)
	if me == "" {
		me = strings.TrimSpace(cfg.GitHub.User)
	}
	routeCtx := store.RouteContext{
		RepoName:           scope.RepoName,
		RepoPath:           scope.RepoPath,
		Author:             scope.Author,
		AuthorAssociation:  scope.AuthorAssociation,
		Me:                 me,
		ReviewersKnown:     scope.ReviewersKnown,
		RequestedReviewers: scope.RequestedReviewers,
		HasPostedDraft:     scope.HasPostedDraft,
	}
	routes := store.EffectiveRoutesFor(cfg, scope.RepoName)
	type fieldCheck struct {
		key      string
		stopAtOp bool
		skip     bool
		hasValue func(store.RouteConfig) bool
	}
	checks := []fieldCheck{
		{key: "model", hasValue: func(r store.RouteConfig) bool { return strings.TrimSpace(r.Model) != "" }},
		{key: "effort", hasValue: func(r store.RouteConfig) bool { return strings.TrimSpace(r.Effort) != "" }},
		{key: "plan", hasValue: func(r store.RouteConfig) bool { return strings.TrimSpace(r.Plan) != "" }},
		{key: "intensity", hasValue: func(r store.RouteConfig) bool { return strings.TrimSpace(r.Intensity) != "" }},
		{key: "timeout", skip: hasTimeoutOverride, hasValue: func(r store.RouteConfig) bool { return strings.TrimSpace(r.Timeout) != "" }},
		{key: "review.auto_post", stopAtOp: true, hasValue: func(r store.RouteConfig) bool { return r.AutoPost != nil }},
	}
	for _, check := range checks {
		if check.skip {
			continue
		}
		for _, r := range routes {
			st := store.MatchRouteConditionsState(r, routeCtx)
			if st == store.RouteMatchNo {
				continue
			}
			if st == store.RouteMatchIdentityUnknown || st == store.RouteMatchReviewersUnknown {
				if check.hasValue(r) {
					src := "identity_unknown"
					if st == store.RouteMatchReviewersUnknown {
						src = "reviewers_unknown"
					}
					for i := range eff {
						if eff[i].Key == check.key {
							eff[i].Value = "unknown"
							eff[i].Source = src
							eff[i].Explicit = ""
							break
						}
					}
					break
				}
				continue
			}
			if check.hasValue(r) {
				break
			}
			if check.stopAtOp && r.Action != "" {
				break
			}
		}
	}
}
