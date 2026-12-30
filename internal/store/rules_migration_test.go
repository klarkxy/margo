package store

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func TestEvaluateReviewRulesPrecedenceAndNegation(t *testing.T) {
	routes := []RouteConfig{
		{Name: "model-only", Repos: []string{"partner/*"}, Model: "@cheap"},
		{Name: "skip-bots", Authors: []string{"@*bot*"}, Action: RouteActionSkip},
		{Name: "requested", Who: []string{RouteWhoRequested}, Action: RouteActionReview},
		{Name: "service-ext", Repos: []string{"partner/service", "!partner/service-archive"}, Authors: []string{"CONTRIBUTOR", "NONE"}, Action: RouteActionReview, AutoPost: boolPtr(false), Model: "@cheap"},
		{Name: "my-repos", Repos: []string{"acme/*", "!acme/scratch"}, Authors: []string{"OWNER", "MEMBER", "COLLABORATOR"}, Action: RouteActionReview},
	}

	// Model-only rule does not decide action; bot hits skip-bots (#1).
	d := EvaluateReviewRules(routes, RouteContext{
		RepoName: "partner/service", Author: "dependabot[bot]", AuthorAssociation: "NONE", Me: "reviewer", ReviewersKnown: true,
	})
	if d.State != RuleEvalMatched || d.Index != 1 || d.Action != RouteActionSkip || d.Route.Name != "skip-bots" {
		t.Fatalf("bot decision = %+v, want #1 skip-bots skip", d)
	}

	// who: requested matches CONTRIBUTOR without being blocked by role.
	d = EvaluateReviewRules(routes, RouteContext{
		RepoName: "other/repo", Author: "stranger", AuthorAssociation: "CONTRIBUTOR", Me: "reviewer", ReviewersKnown: true, RequestedReviewers: []string{"reviewer"},
	})
	if d.State != RuleEvalMatched || d.Index != 2 || d.Action != RouteActionReview || d.Route.Name != "requested" {
		t.Fatalf("requested contributor = %+v, want #2 requested review", d)
	}

	// who: requested preserves match when HasPostedDraft is true even if reviewers unknown/empty.
	d = EvaluateReviewRules(routes, RouteContext{
		RepoName: "other/repo", Author: "stranger", AuthorAssociation: "NONE", Me: "reviewer", ReviewersKnown: false, HasPostedDraft: true,
	})
	if d.State != RuleEvalMatched || d.Index != 2 || d.Action != RouteActionReview {
		t.Fatalf("requested published draft = %+v, want #2 review", d)
	}

	// Negated repo exclusion works.
	d = EvaluateReviewRules(routes, RouteContext{
		RepoName: "acme/scratch", Author: "reviewer", AuthorAssociation: "OWNER", Me: "reviewer", ReviewersKnown: true,
	})
	if d.State != RuleEvalNoMatch {
		t.Fatalf("excluded repo = %+v, want no_match", d)
	}

	// Partner service external contributor hits rule #3 and inherits model-only #0 / rule #3.
	d = EvaluateReviewRules(routes, RouteContext{
		RepoName: "partner/service", Author: "alice", AuthorAssociation: "CONTRIBUTOR", Me: "reviewer", ReviewersKnown: true,
	})
	if d.State != RuleEvalMatched || d.Index != 3 || d.Action != RouteActionReview {
		t.Fatalf("partner service contributor = %+v, want #3 review", d)
	}

	// who: requested with explicit authors restriction DOES restrict by role.
	restricted := []RouteConfig{
		{Name: "req-team", Who: []string{RouteWhoRequested}, Authors: []string{"OWNER", "MEMBER"}, Action: RouteActionReview},
	}
	d = EvaluateReviewRules(restricted, RouteContext{
		RepoName: "o/r", Author: "alice", AuthorAssociation: "CONTRIBUTOR", Me: "reviewer", ReviewersKnown: true, RequestedReviewers: []string{"reviewer"},
	})
	if d.State != RuleEvalNoMatch {
		t.Fatalf("restricted requested = %+v, want no_match", d)
	}
}

func TestAutoPostPrecedenceAndEmergencyDisable(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Watch.AutoPost = true
	cfg.Repos = []RepoConfig{
		{Name: "org/repo-off", WatchMode: RepoWatchInclude, AutoPost: boolPtr(false)},
		{Name: "org/repo-on", WatchMode: RepoWatchInclude, AutoPost: boolPtr(true)},
	}
	cfg.Routes = []RouteConfig{
		{Name: "rule-off", Repos: []string{"org/repo-on"}, Authors: []string{"CONTRIBUTOR"}, Action: RouteActionReview, AutoPost: boolPtr(false)},
		{Name: "rule-on", Repos: []string{"org/repo-off"}, Authors: []string{"OWNER"}, Action: RouteActionReview, AutoPost: boolPtr(true)},
		{Name: "rule-inherit", Repos: []string{"org/repo-off"}, Authors: []string{"MEMBER"}, Action: RouteActionReview},
		{Name: "fallback-on", Repos: []string{"org/*"}, Action: RouteActionReview, AutoPost: boolPtr(true)},
	}

	// Rule auto_post=false overrides repo auto_post=true.
	if on, src := cfg.EffectiveAutoPostFor(RouteContext{RepoName: "org/repo-on", Author: "a", AuthorAssociation: "CONTRIBUTOR"}); on || !strings.Contains(src, "routes[0]") {
		t.Fatalf("rule-off: on=%v src=%q", on, src)
	}
	// Rule auto_post=true overrides repo auto_post=false.
	if on, src := cfg.EffectiveAutoPostFor(RouteContext{RepoName: "org/repo-off", Author: "a", AuthorAssociation: "OWNER"}); !on || !strings.Contains(src, "routes[1]") {
		t.Fatalf("rule-on: on=%v src=%q", on, src)
	}
	// Earlier action rule with auto_post=nil does NOT inherit auto_post=true from later fallback rule!
	if on, src := cfg.EffectiveAutoPostFor(RouteContext{RepoName: "org/repo-off", Author: "a", AuthorAssociation: "MEMBER"}); on || !strings.Contains(src, "repos[0]") {
		t.Fatalf("rule-inherit should use repo false, not later rule: on=%v src=%q", on, src)
	}
	// Global fallback when neither rule nor repo overrides.
	cfg2 := DefaultConfig()
	cfg2.Watch.AutoPost = true
	cfg2.Routes = []RouteConfig{{Name: "all", Action: RouteActionReview}}
	if on, src := cfg2.EffectiveAutoPostFor(RouteContext{RepoName: "org/other", Author: "a", AuthorAssociation: "OWNER"}); !on || src != "watch.auto_post" {
		t.Fatalf("global fallback: on=%v src=%q", on, src)
	}

	// AnyAutoPostEnabled & DisableAllAutoPost MUST cover routes[].auto_post.
	routeOnly := DefaultConfig()
	routeOnly.Watch.AutoPost = false
	routeOnly.Routes = []RouteConfig{
		{Name: "r1", Action: RouteActionReview, AutoPost: boolPtr(true)},
		{Name: "r2", Action: RouteActionReview, AutoPost: boolPtr(false)},
	}
	if !routeOnly.AnyAutoPostEnabled() {
		t.Fatal("AnyAutoPostEnabled() = false when route has auto_post=true")
	}
	if !routeOnly.DisableAllAutoPost() {
		t.Fatal("DisableAllAutoPost() = false, want true")
	}
	if routeOnly.AnyAutoPostEnabled() {
		t.Fatal("AnyAutoPostEnabled() still true after DisableAllAutoPost()")
	}
	if routeOnly.Routes[0].AutoPost != nil {
		t.Fatalf("route[0].AutoPost = %v, want nil", *routeOnly.Routes[0].AutoPost)
	}
	if routeOnly.Routes[1].AutoPost == nil || *routeOnly.Routes[1].AutoPost {
		t.Fatalf("route[1].AutoPost explicit false should be preserved, got %v", routeOnly.Routes[1].AutoPost)
	}
}

func TestRulesMigrationEquivalenceAndOneTimeNotice(t *testing.T) {
	// Legacy decision oracle matching pre-#226 policy + watch.ScopeResolver semantics.
	legacyDecide := func(owners []string, repoMode string, repoOwner string, who string, authors []string,
		me, author, assoc string, reviewersKnown bool, requested []string, hasPostedDraft, draft, locked, writeReview bool) (repoWatched, prEligible bool) {
		hasOwner := slices.ContainsFunc(owners, func(o string) bool { return strings.EqualFold(o, repoOwner) })
		switch repoMode {
		case "include":
			repoWatched = true
		case "exclude":
			repoWatched = false
		default: // inherit
			repoWatched = hasOwner
		}
		if !repoWatched {
			return false, false
		}
		if who == "" {
			who = "mine"
		}
		roles := authors
		if roles == nil {
			roles = DefaultWatchAuthors()
		}
		whoMatch := false
		switch who {
		case "mine":
			whoMatch = me != "" && strings.EqualFold(author, me)
		case "requested":
			if me != "" && reviewersKnown {
				for _, r := range requested {
					if strings.EqualFold(r, me) {
						whoMatch = true
						break
					}
				}
			}
			if !whoMatch && hasPostedDraft {
				whoMatch = true
			}
		case "all":
			whoMatch = true
		}
		authorOK := slices.ContainsFunc(roles, func(r string) bool { return strings.EqualFold(r, assoc) })
		prEligible = whoMatch && authorOK && !draft && (!locked || writeReview)
		return repoWatched, prEligible
	}

	whoCases := []string{"", "mine", "requested", "all"}
	authorCases := [][]string{
		nil,
		{},
		{"OWNER"},
		{"OWNER", "MEMBER", "COLLABORATOR"},
		{"CONTRIBUTOR", "NONE"},
	}
	repoCases := []struct {
		owners []string
		mode   string
	}{
		{[]string{"acme"}, "inherit"},
		{nil, "inherit"},
		{nil, "include"},
		{[]string{"acme"}, "exclude"},
	}

	prs := []struct {
		author         string
		assoc          string
		reviewersKnown bool
		requested      []string
		hasPostedDraft bool
		draft          bool
		locked         bool
		writeReview    bool
	}{
		{"me-user", "OWNER", true, nil, false, false, false, true},
		{"me-user", "CONTRIBUTOR", true, nil, false, false, false, true},
		{"alice", "MEMBER", true, []string{"me-user"}, false, false, false, true},
		{"alice", "CONTRIBUTOR", true, []string{"me-user"}, false, false, false, true},
		{"bob", "OWNER", true, nil, true, false, false, true},
		{"bob", "OWNER", false, nil, true, false, false, true},
		{"carol", "NONE", true, nil, false, false, false, true},
		{"me-user", "OWNER", true, nil, false, true, false, true},
		{"me-user", "OWNER", true, nil, false, false, true, false},
		{"me-user", "OWNER", true, nil, false, false, true, true},
	}

	for _, who := range whoCases {
		for _, authors := range authorCases {
			for _, rc := range repoCases {
				dir := t.TempDir()
				restore := SetConfigDirForTest(dir)
				rawWatch := map[string]any{}
				if len(rc.owners) > 0 {
					rawWatch["owners"] = rc.owners
				}
				if who != "" {
					rawWatch["who"] = who
				}
				if authors != nil {
					rawWatch["authors"] = authors
				}
				rawRepo := map[string]any{"name": "acme/app"}
				switch rc.mode {
				case "include":
					rawRepo["watch"] = true
					rawRepo["watch_mode"] = "include"
				case "exclude":
					rawRepo["watch"] = false
					rawRepo["watch_mode"] = "exclude"
				case "inherit":
					rawRepo["watch"] = false
					rawRepo["watch_mode"] = "inherit"
				}
				rawCfg := map[string]any{
					"model": "gpt-5",
					"watch": rawWatch,
					"repos": []any{rawRepo},
					"routes": []any{
						map[string]any{"name": "model-only", "repos": []any{"acme/*"}, "model": "fast"},
						map[string]any{"name": "local-path", "repos": []any{"/tmp/local-repo"}, "model": "local"},
					},
				}
				data, err := json.Marshal(rawCfg)
				if err != nil {
					restore()
					t.Fatal(err)
				}
				path, _ := ConfigPath()
				if err := os.WriteFile(path, data, 0o600); err != nil {
					restore()
					t.Fatal(err)
				}

				migrated, err := LoadConfig()
				if err != nil {
					restore()
					t.Fatalf("LoadConfig who=%q authors=%v rc=%+v: %v", who, authors, rc, err)
				}
				if migrated.Watch.Who != "" || migrated.Watch.Authors != nil {
					restore()
					t.Fatalf("legacy watch fields survived migration: %+v", migrated.Watch)
				}
				diskData, err := os.ReadFile(path)
				if err != nil {
					restore()
					t.Fatal(err)
				}
				notices, err := LegacyConfigNotices(diskData)
				if err != nil {
					restore()
					t.Fatal(err)
				}
				hasPathNotice := slices.ContainsFunc(notices, func(n ConfigNotice) bool { return n.Code == NoticeRoutePathPattern })
				if !hasPathNotice {
					restore()
					t.Fatalf("lost NoticeRoutePathPattern after migration: %+v", notices)
				}
				wantInheritNotice := rc.mode == "inherit" && len(rc.owners) == 0
				hasInheritNotice := slices.ContainsFunc(notices, func(n ConfigNotice) bool {
					return n.Code == NoticeLegacyInheritExcluded && n.Value == "acme/app"
				})
				if hasInheritNotice != wantInheritNotice {
					restore()
					t.Fatalf("rc=%+v inherit notice=%v, want %v (notices=%+v)", rc, hasInheritNotice, wantInheritNotice, notices)
				}
				// Local path route must NOT become an action:review rule.
				if migrated.Routes[1].Action != "" {
					restore()
					t.Fatalf("local path route got action %q", migrated.Routes[1].Action)
				}

				gotWatched := migrated.Repos[0].EffectivelyWatched(migrated.Watch)
				for _, pr := range prs {
					wantWatched, wantEligible := legacyDecide(rc.owners, rc.mode, "acme", who, authors,
						"me-user", pr.author, pr.assoc, pr.reviewersKnown, pr.requested, pr.hasPostedDraft, pr.draft, pr.locked, pr.writeReview)
					if gotWatched != wantWatched {
						restore()
						t.Fatalf("repo watched mismatch who=%q authors=%v rc=%+v: got %v want %v", who, authors, rc, gotWatched, wantWatched)
					}
					eval := EvaluateReviewRules(EffectiveRoutes(migrated), RouteContext{
						RepoName:           "acme/app",
						Author:             pr.author,
						AuthorAssociation:  pr.assoc,
						Me:                 "me-user",
						ReviewersKnown:     pr.reviewersKnown,
						RequestedReviewers: pr.requested,
						HasPostedDraft:     pr.hasPostedDraft,
					})
					gotEligible := gotWatched && eval.State == RuleEvalMatched && eval.Action == RouteActionReview && !pr.draft && (!pr.locked || pr.writeReview)
					if gotEligible != wantEligible {
						restore()
						t.Fatalf("PR decision mismatch who=%q authors=%v rc=%+v pr=%+v: got %v (eval=%+v) want %v",
							who, authors, rc, pr, gotEligible, eval, wantEligible)
					}
				}
				// Verify one-time notice clears on next SaveConfig.
				if wantInheritNotice {
					if err := SaveConfig(migrated); err != nil {
						restore()
						t.Fatal(err)
					}
					afterSave, _ := os.ReadFile(path)
					afterNotices, _ := LegacyConfigNotices(afterSave)
					if slices.ContainsFunc(afterNotices, func(n ConfigNotice) bool { return n.Code == NoticeLegacyInheritExcluded }) {
						restore()
						t.Fatalf("one-time inherit notice persisted after SaveConfig: %+v", afterNotices)
					}
				}
				restore()
			}
		}
	}
}

func TestAutoPostMayExpandByRules(t *testing.T) {
	base := DefaultConfig()
	base.Watch.AutoPost = true
	base.Routes = []RouteConfig{
		{Name: "bots", Authors: []string{"@*bot*"}, Action: RouteActionSkip},
		{Name: "mine", Who: []string{RouteWhoMe}, Action: RouteActionReview},
	}

	// Changing model/name only does not expand.
	same := base
	same.Routes = CloneRoutes(base.Routes)
	same.Routes[1].Model = "@cheap"
	same.Routes[1].Name = "renamed"
	if AutoPostMayExpand(base, same) {
		t.Fatal("model-only route change should not expand")
	}

	// Turning auto-post completely off never expands.
	off := base
	off.Watch.AutoPost = false
	if AutoPostMayExpand(base, off) {
		t.Fatal("disabling auto-post should not expand")
	}

	// Adding a new review rule expands.
	addReview := base
	addReview.Routes = append(CloneRoutes(base.Routes), RouteConfig{Name: "req", Who: []string{RouteWhoRequested}, Action: RouteActionReview})
	if !AutoPostMayExpand(base, addReview) {
		t.Fatal("adding review rule must require confirmation")
	}

	// Removing a skip rule expands.
	dropSkip := base
	dropSkip.Routes = CloneRoutes(base.Routes[1:])
	if !AutoPostMayExpand(base, dropSkip) {
		t.Fatal("removing skip rule must require confirmation")
	}

	// Adding a skip rule narrows (does not expand).
	addSkip := base
	addSkip.Routes = append([]RouteConfig{{Name: "skip-wip", Repos: []string{"o/wip"}, Action: RouteActionSkip}}, CloneRoutes(base.Routes)...)
	if AutoPostMayExpand(base, addSkip) {
		t.Fatal("adding skip rule should not expand")
	}

	// Enabling rule-level auto_post when global is off expands.
	baseOff := DefaultConfig()
	baseOff.Watch.AutoPost = false
	baseOff.Routes = []RouteConfig{{Name: "mine", Who: []string{RouteWhoMe}, Action: RouteActionReview}}
	ruleOn := baseOff
	ruleOn.Routes = CloneRoutes(baseOff.Routes)
	ruleOn.Routes[0].AutoPost = boolPtr(true)
	if !AutoPostMayExpand(baseOff, ruleOn) {
		t.Fatal("enabling route.auto_post must require confirmation")
	}

	// Narrowing or removing an earlier review rule with auto_post=nil when a
	// later rule has auto_post=true allows fallthrough to auto-post -> expands!
	shadowBase := DefaultConfig()
	shadowBase.Watch.AutoPost = false
	shadowBase.Routes = []RouteConfig{
		{Name: "team-draft", Authors: []string{"OWNER", "MEMBER"}, Action: RouteActionReview},
		{Name: "fallback-post", Action: RouteActionReview, AutoPost: boolPtr(true)},
	}
	shadowNarrow := shadowBase
	shadowNarrow.Routes = CloneRoutes(shadowBase.Routes)
	shadowNarrow.Routes[0].Authors = []string{"OWNER"}
	if !AutoPostMayExpand(shadowBase, shadowNarrow) {
		t.Fatal("narrowing earlier review rule above auto_post=true rule must require confirmation")
	}
	shadowDrop := shadowBase
	shadowDrop.Routes = CloneRoutes(shadowBase.Routes[1:])
	if !AutoPostMayExpand(shadowBase, shadowDrop) {
		t.Fatal("deleting earlier review rule above auto_post=true rule must require confirmation")
	}
	shadowModelOnly := shadowBase
	shadowModelOnly.Routes = CloneRoutes(shadowBase.Routes)
	shadowModelOnly.Routes[0].Action = ""
	if !AutoPostMayExpand(shadowBase, shadowModelOnly) {
		t.Fatal("demoting earlier review rule to model-only above auto_post=true rule must require confirmation")
	}

	// Narrowing or deleting an earlier review rule with auto_post=nil above
	// another review rule with auto_post=nil while global watch.auto_post=true
	// must also require confirmation.
	globalBase := DefaultConfig()
	globalBase.Watch.AutoPost = true
	globalBase.Routes = []RouteConfig{
		{Name: "team", Authors: []string{"OWNER", "MEMBER"}, Action: RouteActionReview},
		{Name: "fallback", Action: RouteActionReview},
	}
	globalNarrow := globalBase
	globalNarrow.Routes = CloneRoutes(globalBase.Routes)
	globalNarrow.Routes[0].Authors = []string{"OWNER"}
	if !AutoPostMayExpand(globalBase, globalNarrow) {
		t.Fatal("narrowing earlier nil auto_post rule above fallback nil rule with global auto_post=true must require confirmation")
	}
	globalDrop := globalBase
	globalDrop.Routes = CloneRoutes(globalBase.Routes[1:])
	if !AutoPostMayExpand(globalBase, globalDrop) {
		t.Fatal("deleting earlier nil auto_post rule above fallback nil rule with global auto_post=true must require confirmation")
	}
}

func TestSaveAndLoadPreservesEmptyWatchAuthorsDenyAll(t *testing.T) {
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	cfg := DefaultConfig()
	cfg.Routes = nil
	cfg.Watch.Authors = []string{}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	loaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	d := EvaluateReviewRules(EffectiveRoutes(loaded), RouteContext{
		RepoName: "o/r", Author: "alice", AuthorAssociation: "OWNER", Me: "alice", ReviewersKnown: true,
	})
	if d.State != RuleEvalNoMatch {
		t.Fatalf("empty watch.authors deny-all reopened on reload: %+v (routes=%+v)", d, loaded.Routes)
	}
}

func TestMatchRouteWhoPositivesFailedDoesNotStallOnUnknownNegation(t *testing.T) {
	routes := []RouteConfig{
		{Name: "mine-not-req", Who: []string{RouteWhoMe, "!" + RouteWhoRequested}, Action: RouteActionSkip},
		{Name: "fallback", Action: RouteActionReview},
	}
	// Author != Me so positive "me" definitively fails; unknown "!requested" must NOT stall fallthrough.
	d := EvaluateReviewRules(routes, RouteContext{
		RepoName: "o/r", Author: "other", AuthorAssociation: "OWNER", Me: "me-user", ReviewersKnown: false,
	})
	if d.State != RuleEvalMatched || d.Index != 1 || d.Action != RouteActionReview {
		t.Fatalf("expected fallthrough to fallback rule, got %+v", d)
	}
}

func TestLegacyInheritMigrationOnInvalidRepoNameRemainsLoadable(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	raw := []byte(`{"watch":{"owners":["acme"]},"repos":[{"name":"bad-repo","watch_mode":"inherit","model":"m"}]}`)
	path, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("invalid repo name with legacy inherit failed LoadConfig: %v", err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Name != "bad-repo" || cfg.Repos[0].WatchMode != "" {
		t.Fatalf("migrated invalid repo = %+v", cfg.Repos)
	}
	if issues := ConfigIssues(cfg); len(issues) == 0 {
		t.Fatalf("expected repairable ConfigIssues for invalid repo name")
	}
}

func TestExplainConfigUnknownWhenAuthorOrRoleOmitted(t *testing.T) {
	cfg := DefaultConfig()
	cfg.GitHub.User = "reviewer"
	cfg.Routes = []RouteConfig{
		{Name: "mine", Who: []string{RouteWhoMe}, Action: RouteActionReview, AutoPost: boolPtr(true)},
	}
	rows, err := ExplainConfig(cfg, ExplainScope{RepoName: "acme/app", Me: "reviewer", ReviewersKnown: true})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]EffectiveSetting{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	if byKey["review.decision"].Value != "unknown" || byKey["review.decision"].Source != "author_unknown" {
		t.Fatalf("missing author should report unknown, got %+v", byKey["review.decision"])
	}
	if byKey["review.auto_post"].Value != "unknown" {
		t.Fatalf("missing author with rule auto_post should report unknown, got %+v", byKey["review.auto_post"])
	}

	cfgRole := DefaultConfig()
	cfgRole.Routes = []RouteConfig{
		{Name: "contrib", Authors: []string{"CONTRIBUTOR"}, Action: RouteActionReview},
	}
	rows, err = ExplainConfig(cfgRole, ExplainScope{RepoName: "acme/app", Author: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	byKey = map[string]EffectiveSetting{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	if byKey["review.decision"].Value != "unknown" || byKey["review.decision"].Source != "role_unknown" {
		t.Fatalf("missing role should report unknown, got %+v", byKey["review.decision"])
	}

	// Action is decided (rule 0 definitively fails who: me, rule 2 matches),
	// while rule 1 is an actionless auto_post override with missing role.
	cfgOverride := DefaultConfig()
	cfgOverride.GitHub.User = "reviewer"
	cfgOverride.Watch.AutoPost = true
	cfgOverride.Routes = []RouteConfig{
		{Authors: []string{"MEMBER"}, Who: []string{RouteWhoMe}, Action: RouteActionSkip},
		{Authors: []string{"MEMBER"}, AutoPost: boolPtr(false)},
		{Action: RouteActionReview},
	}
	rows, err = ExplainConfig(cfgOverride, ExplainScope{RepoName: "acme/app", Author: "contributor", Me: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	byKey = map[string]EffectiveSetting{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	if byKey["review.decision"].Value != RouteActionReview {
		t.Fatalf("review.decision = %+v, want review", byKey["review.decision"])
	}
	if byKey["review.auto_post"].Value != "unknown" || byKey["review.auto_post"].Source != "role_unknown" {
		t.Fatalf("uncertain actionless auto_post override should report unknown (role_unknown), got %+v", byKey["review.auto_post"])
	}
}

func TestAutoPostMayExpandModelOnlyRuleAndWhoUnknownFallthrough(t *testing.T) {
	// 1. Model-only rule with auto_post:true between narrowed/deleted review rule
	// and later review rule MUST require confirmation.
	modelAPBase := DefaultConfig()
	modelAPBase.Watch.AutoPost = false
	modelAPBase.Repos = []RepoConfig{{Name: "o/r", WatchMode: RepoWatchInclude}}
	modelAPBase.Routes = []RouteConfig{
		{Name: "team", Authors: []string{"OWNER", "MEMBER"}, Action: RouteActionReview},
		{Name: "member-ap", Authors: []string{"MEMBER"}, AutoPost: boolPtr(true)},
		{Name: "all", Action: RouteActionReview},
	}
	modelAPNarrow := modelAPBase
	modelAPNarrow.Routes = CloneRoutes(modelAPBase.Routes)
	modelAPNarrow.Routes[0].Authors = []string{"OWNER"}
	if !AutoPostMayExpand(modelAPBase, modelAPNarrow) {
		t.Fatal("narrowing review rule above model-only auto_post:true rule must require confirmation")
	}
	modelAPDelete := modelAPBase
	modelAPDelete.Routes = CloneRoutes(modelAPBase.Routes[1:])
	if !AutoPostMayExpand(modelAPBase, modelAPDelete) {
		t.Fatal("deleting review rule above model-only auto_post:true rule must require confirmation")
	}
	modelAPDemote := modelAPBase
	modelAPDemote.Routes = CloneRoutes(modelAPBase.Routes)
	modelAPDemote.Routes[0].Action = ""
	if !AutoPostMayExpand(modelAPBase, modelAPDemote) {
		t.Fatal("demoting review rule above model-only auto_post:true rule must require confirmation")
	}

	// 2. Deleting or demoting a who-conditioned auto_post:true rule above another
	// review rule MUST require confirmation because unknown reviewers/identity
	// previously blocked auto-post.
	whoBase := DefaultConfig()
	whoBase.Watch.AutoPost = false
	whoBase.Repos = []RepoConfig{{Name: "o/r", WatchMode: RepoWatchInclude}}
	whoBase.Routes = []RouteConfig{
		{Name: "req", Who: []string{RouteWhoRequested}, Action: RouteActionReview, AutoPost: boolPtr(true)},
		{Name: "all", Action: RouteActionReview, AutoPost: boolPtr(true)},
	}
	whoDelete := whoBase
	whoDelete.Routes = CloneRoutes(whoBase.Routes[1:])
	if !AutoPostMayExpand(whoBase, whoDelete) {
		t.Fatal("deleting who:requested auto_post:true rule above review rule must require confirmation")
	}
	whoDemote := whoBase
	whoDemote.Routes = CloneRoutes(whoBase.Routes)
	whoDemote.Routes[0].Action = ""
	if !AutoPostMayExpand(whoBase, whoDemote) {
		t.Fatal("demoting who:requested auto_post:true rule to model-only must require confirmation")
	}

	// 3. Earlier model-only auto_post:true before a deleted who rule must also confirm.
	earlierAPBase := DefaultConfig()
	earlierAPBase.Watch.AutoPost = false
	earlierAPBase.Repos = []RepoConfig{{Name: "o/r", WatchMode: RepoWatchInclude}}
	earlierAPBase.Routes = []RouteConfig{
		{Name: "ap-all", AutoPost: boolPtr(true)},
		{Name: "req", Who: []string{RouteWhoRequested}, Action: RouteActionReview},
		{Name: "all", Action: RouteActionReview},
	}
	earlierAPDel := earlierAPBase
	earlierAPDel.Routes = []RouteConfig{CloneRouteConfig(earlierAPBase.Routes[0]), CloneRouteConfig(earlierAPBase.Routes[2])}
	if !AutoPostMayExpand(earlierAPBase, earlierAPDel) {
		t.Fatal("deleting who rule below earlier model-only auto_post:true must require confirmation")
	}
}

func TestAutoPostMayExpandBoundedMonotonicity(t *testing.T) {
	// Exhaustive monotonicity check over representative small rule sets:
	// whenever ANY PR context transitions from shouldAutoPost=false in base to
	// shouldAutoPost=true in next, AutoPostMayExpand(base, next) MUST return true.
	shouldAutoPost := func(cfg Config, ctx RouteContext) bool {
		d := EvaluateReviewRules(EffectiveRoutes(cfg), ctx)
		if d.State != RuleEvalMatched || d.Action != RouteActionReview {
			return false
		}
		on, _ := cfg.EffectiveAutoPostFor(ctx)
		return on
	}
	contexts := []RouteContext{
		{RepoName: "o/r", Author: "me-user", AuthorAssociation: "OWNER", Me: "me-user", ReviewersKnown: true},
		{RepoName: "o/r", Author: "alice", AuthorAssociation: "MEMBER", Me: "me-user", ReviewersKnown: true},
		{RepoName: "o/r", Author: "alice", AuthorAssociation: "MEMBER", Me: "me-user", ReviewersKnown: false},
		{RepoName: "o/r", Author: "alice", AuthorAssociation: "MEMBER", Me: "me-user", ReviewersKnown: true, RequestedReviewers: []string{"me-user"}},
		{RepoName: "o/r", Author: "bob", AuthorAssociation: "CONTRIBUTOR", Me: "", ReviewersKnown: false},
	}
	candidates := []RouteConfig{
		{Name: "team-rev", Authors: []string{"OWNER", "MEMBER"}, Action: RouteActionReview},
		{Name: "owner-rev", Authors: []string{"OWNER"}, Action: RouteActionReview},
		{Name: "req-ap", Who: []string{RouteWhoRequested}, Action: RouteActionReview, AutoPost: boolPtr(true)},
		{Name: "req-model-ap", Who: []string{RouteWhoRequested}, AutoPost: boolPtr(true)},
		{Name: "model-ap", Authors: []string{"MEMBER"}, AutoPost: boolPtr(true)},
		{Name: "model-noap", Authors: []string{"MEMBER"}, AutoPost: boolPtr(false)},
		{Name: "all-rev", Action: RouteActionReview},
		{Name: "all-rev-ap", Action: RouteActionReview, AutoPost: boolPtr(true)},
		{Name: "all-rev-noap", Action: RouteActionReview, AutoPost: boolPtr(false)},
		{Name: "skip-member", Authors: []string{"MEMBER"}, Action: RouteActionSkip},
	}
	ruleSets := [][]RouteConfig{{}}
	for _, r1 := range candidates {
		ruleSets = append(ruleSets, []RouteConfig{r1})
		for _, r2 := range candidates {
			ruleSets = append(ruleSets, []RouteConfig{r1, r2})
		}
	}
	for _, globalAP := range []bool{false, true} {
		for _, baseRoutes := range ruleSets {
			base := DefaultConfig()
			base.Watch.AutoPost = globalAP
			base.Repos = []RepoConfig{{Name: "o/r", WatchMode: RepoWatchInclude}}
			base.Routes = baseRoutes
			for _, nextRoutes := range ruleSets {
				next := base
				next.Routes = nextRoutes
				if AutoPostMayExpand(base, next) {
					continue
				}
				for _, ctx := range contexts {
					if !shouldAutoPost(base, ctx) && shouldAutoPost(next, ctx) {
						t.Fatalf("AutoPostMayExpand=false missed expansion!\nglobalAP=%v\nbase=%+v\nnext=%+v\nctx=%+v",
							globalAP, baseRoutes, nextRoutes, ctx)
					}
				}
			}
		}
	}
}

func TestLegacyModelOnlyWatchFalseOutsideOwnersStaysUnwatched(t *testing.T) {
	// Matches pre-#226 origin/master behavior where watch_mode="" + watch=false
	// inherited watch.owners and was NOT polled when owner was outside watch.owners.
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	raw := []byte(`{"watch":{"owners":["acme"]},"repos":[{"name":"other/app","watch":false,"model":"m"}]}`)
	path, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].EffectivelyWatched(cfg.Watch) {
		t.Fatalf("other/app should remain unwatched outside watch.owners, got %+v", cfg.Repos)
	}
}

func TestExplainConfigOutputsReviewDecisionWhenOnlyMeSet(t *testing.T) {
	cfg := DefaultConfig()
	cfg.GitHub.User = "bot"
	cfg.Routes = []RouteConfig{{Name: "all", Action: RouteActionReview}}

	rows, err := ExplainConfig(cfg, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]EffectiveSetting{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	if byKey["review.decision"].Value != RouteActionReview || byKey["review.rule"].Value != "#1 all" {
		t.Fatalf("expected review.decision/rule with github.user only, got %+v / %+v", byKey["review.decision"], byKey["review.rule"])
	}

	cfgWho := DefaultConfig()
	cfgWho.Routes = []RouteConfig{{Name: "mine", Who: []string{RouteWhoMe}, Action: RouteActionReview}}
	rows, err = ExplainConfig(cfgWho, ExplainScope{RepoIndex: -1, PersonIndex: -1, Me: "bot"})
	if err != nil {
		t.Fatal(err)
	}
	byKey = map[string]EffectiveSetting{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	if byKey["review.decision"].Value != "unknown" || byKey["review.decision"].Source != "author_unknown" {
		t.Fatalf("expected author_unknown for --me only, got %+v", byKey["review.decision"])
	}
}

func TestEffectiveRoutesReplacesMigratedFallbackWhenLegacyWatchSet(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Routes = []RouteConfig{
		{Name: "model-only", Repos: []string{"acme/*"}, Model: "fast"},
		{Name: "default", Who: []string{RouteWhoMe}, Authors: []string{"OWNER", "MEMBER", "COLLABORATOR"}, Action: RouteActionReview},
	}
	// Editing legacy watch.who to "requested" must replace the old migrated default
	// fallback rule instead of being shadowed by it.
	cfg.Watch.Who = "requested"
	eff := EffectiveRoutes(cfg)
	if len(eff) != 2 || len(eff[1].Who) != 1 || eff[1].Who[0] != RouteWhoRequested {
		t.Fatalf("EffectiveRoutes shadowed legacy edit: %+v", eff)
	}
	// Legacy deny-all watch.authors=[] must remove the old migrated default rule too.
	cfg.Watch.Who = ""
	cfg.Watch.Authors = []string{}
	eff = EffectiveRoutes(cfg)
	if len(eff) != 1 || eff[0].Name != "model-only" {
		t.Fatalf("EffectiveRoutes kept old default under legacy deny-all: %+v", eff)
	}
}

func TestExplainConfigRepoPersonFallbackAndUnknownAutoPost(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Repos = []RepoConfig{{Name: "acme/app", WatchMode: RepoWatchInclude}}
	cfg.People = []PersonConfig{{Login: "alice"}}
	cfg.Routes = []RouteConfig{
		{Name: "req-ap", Repos: []string{"acme/app"}, Who: []string{RouteWhoRequested}, Action: RouteActionReview, AutoPost: boolPtr(true)},
		{Name: "alice-rule", Repos: []string{"acme/app"}, Authors: []string{"@alice"}, Action: RouteActionReview, AutoPost: boolPtr(false)},
	}

	// Passing only Scope.Repo and Scope.Person (empty RepoName/Author) must still
	// evaluate routes using Repo.Name and Person.Login, and report auto_post=unknown
	// under reviewers_unknown when a rule sets AutoPost!=nil.
	rows, err := ExplainConfig(cfg, ExplainScope{
		Repo:        &cfg.Repos[0],
		RepoIndex:   0,
		Person:      &cfg.People[0],
		PersonIndex: 0,
		Me:          "bot",
	})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]EffectiveSetting{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	if byKey["review.decision"].Value != "unknown" || byKey["review.decision"].Source != "reviewers_unknown" {
		t.Fatalf("expected reviewers_unknown via Repo/Person fallback, got %+v", byKey["review.decision"])
	}
	if byKey["review.auto_post"].Value != "unknown" || byKey["review.auto_post"].Source != "reviewers_unknown" {
		t.Fatalf("expected review.auto_post=unknown under reviewers_unknown, got %+v", byKey["review.auto_post"])
	}
}
