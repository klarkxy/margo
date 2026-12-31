package store

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

const legacyRepoWatchInherit = "inherit"

// migrateLegacyRules performs lossless read-time migration from legacy
// watch.who / watch.authors / repos[].watch_mode="inherit" to ordered routes[].
// Returns (migratedJSON, changed, err). When watch.authors contains invalid
// roles, migration leaves those fields untouched so ConfigIssues can surface
// them for repair without silently altering behavior.
func migrateLegacyRules(data []byte) ([]byte, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var file map[string]any
	if err := decoder.Decode(&file); err != nil {
		return nil, false, err
	}
	if file == nil {
		return nil, false, nil
	}
	if _, rawMigrated, ok := foldedMapKey(file, "rules_migrated"); ok {
		if migrated, ok := rawMigrated.(bool); ok && migrated {
			return nil, false, nil
		}
	}

	_, rawWatch, hasWatch := foldedMapKey(file, "watch")
	_, rawReposVal, hasRepos := foldedMapKey(file, "repos")
	_, rawRoutesVal, hasRoutes := foldedMapKey(file, "routes")
	hasLegacyScope := hasWatch || hasRepos || hasRoutes

	watchObj, _ := rawWatch.(map[string]any)
	owners := map[string]bool{}
	if watchObj != nil {
		if _, rawOwnersVal, ok := foldedMapKey(watchObj, "owners"); ok {
			if rawOwners, ok := rawOwnersVal.([]any); ok {
				for _, item := range rawOwners {
					if s, ok := item.(string); ok {
						trimmed := strings.TrimSpace(s)
						if trimmed != "" {
							owners[strings.ToLower(trimmed)] = true
						}
					}
				}
			}
		}
	}

	// Check legacy watch.authors validity before modifying watch fields.
	var legacyAuthors []string
	authorsPresent := false
	authorsInvalid := false
	if watchObj != nil {
		if _, rawAuthors, exists := foldedMapKey(watchObj, "authors"); exists && rawAuthors != nil {
			authorsPresent = true
			arr, ok := rawAuthors.([]any)
			if !ok {
				authorsInvalid = true
			} else {
				legacyAuthors = make([]string, 0, len(arr))
				for _, item := range arr {
					s, ok := item.(string)
					if !ok || s != strings.TrimSpace(s) || !IsGitHubAuthorRole(s) {
						authorsInvalid = true
						break
					}
					legacyAuthors = append(legacyAuthors, strings.ToUpper(s))
				}
			}
		}
	}

	legacyWho := ""
	whoInvalid := false
	if watchObj != nil {
		if _, rawWho, exists := foldedMapKey(watchObj, "who"); exists && rawWho != nil {
			if s, ok := rawWho.(string); ok {
				legacyWho = s
				if legacyWho != "" && legacyWho != "mine" && legacyWho != "requested" && legacyWho != "all" {
					whoInvalid = true
				}
			} else {
				whoInvalid = true
			}
		}
	}
	if whoInvalid {
		// Let validateConfig reject invalid watch.who rather than masking it.
		return nil, false, nil
	}

	// Migrate repos[]: remove inherit mode.
	// - inherit + owner NOT in watch.owners -> exclude + one-time notice.
	// - inherit + owner IN watch.owners -> include.
	var excludedRepos []string
	if rawRepos, ok := rawReposVal.([]any); ok {
		for _, item := range rawRepos {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			_, nameVal, _ := foldedMapKey(entry, "name")
			name, _ := nameVal.(string)
			trimmedName := strings.TrimSpace(name)
			_, modeVal, _ := foldedMapKey(entry, "watch_mode")
			rawMode, _ := modeVal.(string)
			mode := strings.ToLower(strings.TrimSpace(rawMode))
			_, watchVal, _ := foldedMapKey(entry, "watch")
			watchBool, _ := watchVal.(bool)

			if mode != "" && mode != legacyRepoWatchInherit && mode != RepoWatchInclude && mode != RepoWatchExclude {
				// Preserve invalid watch_mode so validateConfig rejects it.
				continue
			}
			if watchBool && (mode == legacyRepoWatchInherit || mode == RepoWatchExclude) {
				// Preserve conflicting watch=true + watch_mode=inherit/exclude so validateConfig rejects it.
				continue
			}

			isLegacyInherit := mode == legacyRepoWatchInherit
			if isLegacyInherit {
				owner, _, hasSlash := strings.Cut(trimmedName, "/")
				if hasSlash && ValidRepoName(trimmedName) {
					if owners[strings.ToLower(owner)] {
						deleteFoldedMapKey(entry, "watch_mode")
						setFoldedMapKey(entry, "watch", false)
					} else {
						setFoldedMapKey(entry, "watch_mode", RepoWatchExclude)
						setFoldedMapKey(entry, "watch", false)
						excludedRepos = append(excludedRepos, trimmedName)
					}
				} else {
					// Preserve invalid repo names as loadable repairable issues instead of failing validateConfig.
					deleteFoldedMapKey(entry, "watch_mode")
					setFoldedMapKey(entry, "watch", false)
				}
			} else if mode == RepoWatchInclude || watchBool {
				setFoldedMapKey(entry, "watch_mode", RepoWatchInclude)
				setFoldedMapKey(entry, "watch", true)
			} else if mode == RepoWatchExclude {
				setFoldedMapKey(entry, "watch_mode", RepoWatchExclude)
				setFoldedMapKey(entry, "watch", false)
			}
		}
	}

	if !authorsInvalid {
		var authorsArg []string
		if authorsPresent {
			authorsArg = legacyAuthors
		}
		if rule, ok := LegacyWatchRule(legacyWho, authorsArg); ok {
			ruleObj := map[string]any{
				"name":    rule.Name,
				"action":  rule.Action,
				"authors": rule.Authors,
			}
			if len(rule.Who) > 0 {
				ruleObj["who"] = rule.Who
			}
			var routes []any
			if existing, ok := rawRoutesVal.([]any); ok {
				routes = existing
			}
			routes = append(routes, ruleObj)
			setFoldedMapKey(file, "routes", routes)
		}
		if watchObj != nil {
			deleteFoldedMapKey(watchObj, "who")
			deleteFoldedMapKey(watchObj, "authors")
		}
		setFoldedMapKey(file, "rules_migrated", true)
		if len(excludedRepos) > 0 {
			setFoldedMapKey(file, "rules_migration_excluded_repos", excludedRepos)
		}
	}

	out, err := encodeConfigData(file)
	if err != nil {
		return nil, false, err
	}
	return out, !authorsInvalid && hasLegacyScope, nil
}

// AutoPostMayExpand conservatively reports whether transitioning from base to
// next could widen the set of pull requests that auto-post reviews.
// Turning all auto-post off never expands.
func AutoPostMayExpand(base, next Config) bool {
	if !next.AnyAutoPostEnabled() {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(base.GitHub.User), strings.TrimSpace(next.GitHub.User)) {
		return true
	}
	if next.Watch.IncludeForks && !base.Watch.IncludeForks {
		return true
	}
	if next.Watch.AutoPost && !base.Watch.AutoPost {
		return true
	}
	for _, r := range next.Repos {
		if r.AutoPost != nil && *r.AutoPost && !base.EffectiveAutoPost(r.Name) {
			return true
		}
	}
	if scopedPostingMayExpand(base, next) {
		return true
	}
	if anyRepoOrGlobalAutoPostTrue(next) {
		for _, r := range base.Repos {
			if r.AutoPost != nil && !*r.AutoPost && next.EffectiveAutoPost(r.Name) {
				return true
			}
		}
	}

	repoModes := func(repos []RepoConfig) map[string]string {
		out := make(map[string]string, len(repos))
		for _, r := range repos {
			key := RepoKey(r.Name)
			if key == "" {
				continue
			}
			if _, dup := out[key]; dup {
				return nil
			}
			out[key] = r.EffectiveWatchMode()
		}
		return out
	}
	wasModes, nowModes := repoModes(base.Repos), repoModes(next.Repos)
	if wasModes == nil || nowModes == nil {
		return true
	}

	nextRoutes := EffectiveRoutes(next)
	hasRouteAutoPostTrue := next.HasAnyRouteAutoPostEnabled()
	repoCouldAutoPost := func(repoName string) bool {
		if next.EffectiveAutoPost(repoName) {
			return true
		}
		if !hasRouteAutoPostTrue {
			return false
		}
		for _, r := range nextRoutes {
			if r.AutoPost != nil && *r.AutoPost && matchRouteRepos(r.Repos, repoName, "") {
				return true
			}
		}
		return false
	}

	// New watch owner can bring in newly discovered repos.
	for _, owner := range next.Watch.Owners {
		if !base.Watch.HasOwner(owner) {
			o := FindOwner(next, owner)
			if next.Watch.AutoPost || hasRouteAutoPostTrue || o != nil && o.AutoPost != nil && *o.AutoPost {
				return true
			}
			for _, r := range next.Repos {
				if r.AutoPost == nil || !*r.AutoPost {
					continue
				}
				if rOwner, _, ok := strings.Cut(strings.TrimSpace(r.Name), "/"); ok && strings.EqualFold(rOwner, strings.TrimSpace(owner)) {
					return true
				}
			}
		}
	}

	// Un-excluding or adding a polled repo can expand auto-post if that repo can auto-post.
	for key, mode := range wasModes {
		if mode == RepoWatchExclude && nowModes[key] != RepoWatchExclude {
			if repoCouldAutoPost(key) {
				return true
			}
		}
	}
	for key, mode := range nowModes {
		if mode == RepoWatchInclude && wasModes[key] != RepoWatchInclude {
			if repoCouldAutoPost(key) {
				return true
			}
		}
	}

	// Compare ordered review/auto_post rule semantics.
	// A scoped review fallback can expose publication after deleting a
	// draft-only rule, even if no global action rule follows it.
	if slices.ContainsFunc(next.Owners, func(o OwnerConfig) bool { return o.AutoReview != nil && *o.AutoReview }) ||
		slices.ContainsFunc(next.Repos, func(r RepoConfig) bool { return r.AutoReview != nil && *r.AutoReview }) {
		if rulesAutoPostMayExpand(withReviewDefault(EffectiveRoutes(base), true, ""), withReviewDefault(EffectiveRoutes(next), true, ""), next) {
			return true
		}
	}
	return rulesAutoPostMayExpand(EffectiveRoutes(base), nextRoutes, next)
}

type ruleDecisionSig struct {
	Repos    []string
	Authors  []string
	Who      []string
	Action   string
	AutoPost *bool
}

func extractRuleDecisionSigs(routes []RouteConfig) []ruleDecisionSig {
	var out []ruleDecisionSig
	for _, r := range routes {
		if r.Action == "" && r.AutoPost == nil {
			continue
		}
		out = append(out, ruleDecisionSig{
			Repos:    r.Repos,
			Authors:  r.Authors,
			Who:      r.Who,
			Action:   r.Action,
			AutoPost: r.AutoPost,
		})
	}
	return out
}

func equalRuleDecisionSig(a, b ruleDecisionSig) bool {
	return a.Action == b.Action &&
		equalBoolPtr(a.AutoPost, b.AutoPost) &&
		slices.Equal(a.Repos, b.Repos) &&
		slices.Equal(a.Authors, b.Authors) &&
		slices.Equal(a.Who, b.Who)
}

func equalRuleConditions(a, b ruleDecisionSig) bool {
	return slices.Equal(a.Repos, b.Repos) &&
		slices.Equal(a.Authors, b.Authors) &&
		slices.Equal(a.Who, b.Who)
}

func reviewRuleConditionsNarrowedOrEqual(old, next ruleDecisionSig) bool {
	if equalRuleConditions(old, next) {
		return true
	}
	// Never narrow an auto_post:false rule (fallthrough could reach a later auto_post:true rule).
	if old.AutoPost != nil && !*old.AutoPost {
		return false
	}
	if !slices.Equal(old.Repos, next.Repos) {
		return false
	}
	whoOK := slices.Equal(old.Who, next.Who)
	if !whoOK && len(old.Who) == 0 && len(next.Who) > 0 {
		whoOK = !slices.ContainsFunc(next.Who, func(w string) bool { return strings.HasPrefix(strings.TrimSpace(w), "!") })
	}
	if !whoOK {
		return false
	}
	authorsOK := slices.Equal(old.Authors, next.Authors)
	if !authorsOK && len(next.Authors) > 0 {
		if len(old.Authors) == 0 {
			authorsOK = !slices.ContainsFunc(next.Authors, func(a string) bool { return strings.HasPrefix(strings.TrimSpace(a), "!") })
		} else {
			oldAllRoles := !slices.ContainsFunc(old.Authors, func(a string) bool { return !IsGitHubAuthorRole(a) })
			nextAllRoles := !slices.ContainsFunc(next.Authors, func(a string) bool { return !IsGitHubAuthorRole(a) })
			if oldAllRoles && nextAllRoles {
				authorsOK = true
				for _, r := range next.Authors {
					if !slices.ContainsFunc(old.Authors, func(o string) bool { return strings.EqualFold(o, r) }) {
						authorsOK = false
						break
					}
				}
			}
		}
	}
	return authorsOK
}

func anyRepoOrGlobalAutoPostTrue(cfg Config) bool {
	for _, o := range cfg.Owners {
		if o.AutoPost != nil && *o.AutoPost {
			return true
		}
	}
	if cfg.Watch.AutoPost {
		return true
	}
	for _, r := range cfg.Repos {
		if r.AutoPost != nil && *r.AutoPost {
			return true
		}
	}
	return false
}

// Compare both sides to catch removed denials and newly enabled scopes.
func scopedPostingMayExpand(base, next Config) bool {
	for _, cfg := range []Config{base, next} {
		for _, owner := range cfg.Owners {
			before, after := FindOwner(base, owner.Name), FindOwner(next, owner.Name)
			if before == nil {
				before = &OwnerConfig{}
			}
			if after == nil {
				after = &OwnerConfig{}
			}
			if scopeEnabled(after.AutoPost, next.Watch.AutoPost) && !scopeEnabled(before.AutoPost, base.Watch.AutoPost) ||
				scopeEnabled(after.IncludeForks, next.Watch.IncludeForks) && !scopeEnabled(before.IncludeForks, base.Watch.IncludeForks) ||
				reviewMayExpand(before.AutoReview, after.AutoReview) {
				return true
			}
		}
		for _, repo := range cfg.Repos {
			before, _ := scopedAutoReview(base, repo.Name)
			after, _ := scopedAutoReview(next, repo.Name)
			if reviewMayExpand(before, after) {
				return true
			}
		}
	}
	return false
}

func scopeEnabled(v *bool, fallback bool) bool {
	if v != nil {
		return *v
	}
	return fallback
}

func reviewMayExpand(before, after *bool) bool {
	if after == nil {
		return before != nil && !*before
	}
	return *after && (before == nil || !*before)
}

func canFallthroughSafely(oldRule ruleDecisionSig, nextRules []ruleDecisionSig, fallthroughStart int, nextCfg Config) bool {
	// Find the last later review rule reachable by fallthrough. If none exists,
	// released PRs can only match skip or no rule at all.
	lastReviewIdx := -1
	for k := fallthroughStart; k < len(nextRules); k++ {
		if nextRules[k].Action == RouteActionReview {
			lastReviewIdx = k
		}
	}
	if lastReviewIdx < 0 {
		return true
	}
	// Only treat an explicit auto_post:true rule as already covering released PRs
	// when it has no who condition. Rules with who can previously block PRs via
	// identity/reviewers unknown (ShouldAutoPost=false), so releasing them can
	// expand auto-posting.
	if oldRule.AutoPost != nil && *oldRule.AutoPost && len(oldRule.Who) == 0 {
		return true
	}
	// Check every rule that can supply auto_post:true to a PR reaching a later
	// review rule, including model-only (Action=="") rules. When oldRule had a
	// who condition, it could also have blocked PRs before earlier model-only
	// auto_post:true rules took effect, so scan from index 0.
	scanStart := fallthroughStart
	if len(oldRule.Who) > 0 {
		scanStart = 0
	}
	repoOrGlobalOn := anyRepoOrGlobalAutoPostTrue(nextCfg)
	for k := scanStart; k <= lastReviewIdx; k++ {
		r := nextRules[k]
		if r.AutoPost != nil && *r.AutoPost {
			return false
		}
		if k >= fallthroughStart && r.Action == RouteActionReview && r.AutoPost == nil && repoOrGlobalOn {
			return false
		}
	}
	return true
}

func autoPostNarrowedOrSame(oldAP, newAP *bool, nextCfg Config) bool {
	if equalBoolPtr(oldAP, newAP) {
		return true
	}
	// Turning auto_post explicitly off is always a narrowing.
	if newAP != nil && !*newAP {
		return true
	}
	// Turning auto_post explicitly on from nil/false is an expansion.
	if newAP != nil && *newAP {
		return false
	}
	// From true -> nil can never exceed true.
	if oldAP != nil && *oldAP {
		return true
	}
	// From false -> nil can expand if global or any repo has auto_post on.
	return !anyRepoOrGlobalAutoPostTrue(nextCfg)
}

// rulesAutoPostMayExpand returns false only when the change from base to next
// is provably unchanged or strictly narrowing (deleting review rules, changing
// review -> skip, inserting skip rules, or narrowing rule auto_post) without
// letting previously shadowed PRs fall through to a later auto_post: true rule.
func rulesAutoPostMayExpand(base, next []RouteConfig, nextCfg Config) bool {
	a := extractRuleDecisionSigs(base)
	b := extractRuleDecisionSigs(next)
	if slices.EqualFunc(a, b, equalRuleDecisionSig) {
		return false
	}

	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if equalRuleConditions(a[i], b[j]) {
			actionOK := a[i].Action == b[j].Action ||
				(a[i].Action == RouteActionReview && b[j].Action == RouteActionSkip) ||
				(a[i].Action == "" && b[j].Action == RouteActionSkip) ||
				(a[i].Action == RouteActionReview && b[j].Action == "" && canFallthroughSafely(a[i], b, j+1, nextCfg))
			apOK := autoPostNarrowedOrSame(a[i].AutoPost, b[j].AutoPost, nextCfg)
			if actionOK && apOK {
				i++
				j++
				continue
			}
		} else if a[i].Action == RouteActionReview && b[j].Action == RouteActionReview &&
			reviewRuleConditionsNarrowedOrEqual(a[i], b[j]) &&
			canFallthroughSafely(a[i], b, j+1, nextCfg) &&
			autoPostNarrowedOrSame(a[i].AutoPost, b[j].AutoPost, nextCfg) {
			i++
			j++
			continue
		}
		// Can we treat b[j] as a newly inserted skip rule?
		if b[j].Action == RouteActionSkip && (b[j].AutoPost == nil || !*b[j].AutoPost) {
			j++
			continue
		}
		// Can we treat a[i] as a deleted review-only rule whose fallthrough cannot widen auto_post?
		if a[i].Action == RouteActionReview && canFallthroughSafely(a[i], b, j, nextCfg) {
			i++
			continue
		}
		return true
	}
	for ; j < len(b); j++ {
		// Remaining new rules in b: only pure skip rules are safe narrowings.
		if b[j].Action != RouteActionSkip || (b[j].AutoPost != nil && *b[j].AutoPost) {
			return true
		}
	}
	for ; i < len(a); i++ {
		// Remaining deleted rules in a: deleting a skip rule or an auto_post=false rule can expand.
		if a[i].Action == RouteActionSkip || !canFallthroughSafely(a[i], b, j, nextCfg) {
			return true
		}
	}
	return false
}
