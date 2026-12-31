package store

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	PoolStrategyFailover   = "failover"
	PoolStrategyRoundRobin = "round_robin"
)

type PoolConfig struct {
	Strategy    string   `json:"strategy,omitempty"`
	Models      []string `json:"models"`
	Effort      string   `json:"effort,omitempty"`
	IdleTimeout string   `json:"idle_timeout,omitempty"`
	Overflow    bool     `json:"overflow,omitempty"`
}

func (p PoolConfig) EffectiveStrategy() string {
	if strings.EqualFold(strings.TrimSpace(p.Strategy), PoolStrategyRoundRobin) {
		return PoolStrategyRoundRobin
	}
	return PoolStrategyFailover
}

const (
	RouteActionReview = "review"
	RouteActionSkip   = "skip"

	RouteWhoMe        = "me"
	RouteWhoRequested = "requested"
)

type RouteConfig struct {
	Name      string   `json:"name,omitempty"`
	Repos     []string `json:"repos,omitempty"`
	Authors   []string `json:"authors,omitempty"`
	Who       []string `json:"who,omitempty"`
	Action    string   `json:"action,omitempty"`
	AutoPost  *bool    `json:"auto_post,omitempty"`
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Intensity string   `json:"intensity,omitempty"`
	Plan      string   `json:"plan,omitempty"`
	Timeout   string   `json:"timeout,omitempty"`
}

func DefaultRoutes() []RouteConfig {
	return []RouteConfig{
		{
			Name:   "default",
			Who:    []string{RouteWhoMe},
			Action: RouteActionReview,
		},
	}
}

func CloneRouteConfig(r RouteConfig) RouteConfig {
	r.Repos = slices.Clone(r.Repos)
	r.Authors = slices.Clone(r.Authors)
	r.Who = slices.Clone(r.Who)
	if r.AutoPost != nil {
		v := *r.AutoPost
		r.AutoPost = &v
	}
	return r
}

func CloneRoutes(routes []RouteConfig) []RouteConfig {
	if routes == nil {
		return nil
	}
	out := make([]RouteConfig, len(routes))
	for i, r := range routes {
		out[i] = CloneRouteConfig(r)
	}
	return out
}

func EqualRouteConfig(a, b RouteConfig) bool {
	return a.Name == b.Name &&
		a.Action == b.Action &&
		a.Model == b.Model &&
		a.Effort == b.Effort &&
		a.Intensity == b.Intensity &&
		a.Plan == b.Plan &&
		a.Timeout == b.Timeout &&
		equalBoolPtr(a.AutoPost, b.AutoPost) &&
		slices.Equal(a.Repos, b.Repos) &&
		slices.Equal(a.Authors, b.Authors) &&
		slices.Equal(a.Who, b.Who)
}

type RouteContext struct {
	RepoName           string
	RepoPath           string
	Author             string
	AuthorAssociation  string
	Me                 string
	ReviewersKnown     bool
	RequestedReviewers []string
	HasPostedDraft     bool
}

type MatchedRoute struct {
	Index int
	Route RouteConfig
}

type RuleEvalState string

const (
	RuleEvalMatched          RuleEvalState = "matched"
	RuleEvalNoMatch          RuleEvalState = "no_match"
	RuleEvalIdentityUnknown  RuleEvalState = "identity_unknown"
	RuleEvalReviewersUnknown RuleEvalState = "reviewers_unknown"
)

type RuleDecision struct {
	State  RuleEvalState
	Index  int
	Route  RouteConfig
	Action string
}

func IsPoolSyntax(selection string) bool {
	return strings.HasPrefix(strings.TrimSpace(selection), "@")
}

func ValidPoolName(name string) bool {
	if name == "" || strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func ParsePoolRef(selection string) (string, bool) {
	trimmed := strings.TrimSpace(selection)
	if trimmed != selection || !strings.HasPrefix(selection, "@") {
		return "", false
	}
	name := selection[1:]
	if !ValidPoolName(name) {
		return "", false
	}
	return name, true
}

func LookupPool(pools map[string]PoolConfig, name string) (PoolConfig, string, bool) {
	if len(pools) == 0 || name == "" {
		return PoolConfig{}, "", false
	}
	if pool, ok := pools[name]; ok {
		return pool, name, true
	}
	for k, pool := range pools {
		if strings.EqualFold(k, name) {
			return pool, k, true
		}
	}
	return PoolConfig{}, "", false
}

func ExpandModelCandidates(cfg Config, selection string) ([]string, *PoolConfig, string, error) {
	if !IsPoolSyntax(selection) {
		if strings.TrimSpace(selection) == "" {
			return nil, nil, "", fmt.Errorf("empty model selection")
		}
		return []string{selection}, nil, "", nil
	}
	name, ok := ParsePoolRef(selection)
	if !ok {
		return nil, nil, "", fmt.Errorf("invalid model pool reference %q (use @<pool-name>)", selection)
	}
	pool, key, found := LookupPool(cfg.Pools, name)
	if !found {
		return nil, nil, "", fmt.Errorf("unknown model pool %q", "@"+name)
	}
	if len(pool.Models) == 0 {
		return nil, nil, "", fmt.Errorf("model pool %q has no models", "@"+key)
	}
	return slices.Clone(pool.Models), &pool, key, nil
}

func ValidatePools(pools map[string]PoolConfig) error {
	if len(pools) == 0 {
		return nil
	}
	seenLower := make(map[string]string, len(pools))
	keys := make([]string, 0, len(pools))
	for name := range pools {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	for _, name := range keys {
		if !ValidPoolName(name) {
			return fmt.Errorf("invalid pool name %q (use letters, digits, '.', '_', or '-')", name)
		}
		lower := strings.ToLower(name)
		if prev, dup := seenLower[lower]; dup {
			return fmt.Errorf("duplicate pool name %q (conflicts with %q)", name, prev)
		}
		seenLower[lower] = name
		pool := pools[name]
		switch pool.Strategy {
		case "", PoolStrategyFailover, PoolStrategyRoundRobin:
		default:
			return fmt.Errorf("pools[%q]: unsupported strategy %q (use %s or %s)", name, pool.Strategy, PoolStrategyFailover, PoolStrategyRoundRobin)
		}
		if len(pool.Models) == 0 {
			return fmt.Errorf("pools[%q]: models must not be empty", name)
		}
		for i, member := range pool.Models {
			if strings.TrimSpace(member) == "" || strings.TrimSpace(member) != member {
				return fmt.Errorf("pools[%q].models[%d]: model selection must not be empty or padded", name, i)
			}
			if IsPoolSyntax(member) {
				return fmt.Errorf("pools[%q].models[%d]: nested pool reference %q is not supported", name, i, member)
			}
		}
		if pool.Effort != "" && pool.Effort != "low" && pool.Effort != "medium" && pool.Effort != "high" {
			return fmt.Errorf("pools[%q]: invalid effort %q (must be low, medium, or high)", name, pool.Effort)
		}
		if _, err := parseRunDuration(pool.IdleTimeout, fmt.Sprintf("pools[%q].idle_timeout", name)); err != nil {
			return err
		}
	}
	return nil
}

func ValidateRoutes(routes []RouteConfig, pools map[string]PoolConfig) error {
	for i, route := range routes {
		for j, pat := range route.Repos {
			trimmed := strings.TrimPrefix(strings.TrimSpace(pat), "!")
			if strings.TrimSpace(pat) != pat || trimmed == "" {
				return fmt.Errorf("routes[%d].repos[%d]: pattern must not be empty or padded", i, j)
			}
		}
		for j, pat := range route.Authors {
			trimmed := strings.TrimPrefix(strings.TrimSpace(pat), "!")
			trimmed = strings.TrimPrefix(trimmed, "@")
			if strings.TrimSpace(pat) != pat || trimmed == "" {
				return fmt.Errorf("routes[%d].authors[%d]: pattern must not be empty or padded", i, j)
			}
		}
		for j, pat := range route.Who {
			if strings.TrimSpace(pat) != pat || pat == "" {
				return fmt.Errorf("routes[%d].who[%d]: must not be empty or padded", i, j)
			}
			core := strings.TrimPrefix(pat, "!")
			if core != RouteWhoMe && core != RouteWhoRequested {
				return fmt.Errorf("routes[%d].who[%d]: invalid value %q (must be me, requested, !me, or !requested)", i, j, pat)
			}
		}
		switch route.Action {
		case "", RouteActionReview, RouteActionSkip:
		default:
			return fmt.Errorf("routes[%d].action: invalid action %q (must be review or skip)", i, route.Action)
		}
		if route.Model != "" && strings.TrimSpace(route.Model) != route.Model {
			return fmt.Errorf("routes[%d].model: must not have surrounding whitespace", i)
		}
		if IsPoolSyntax(route.Model) {
			name, ok := ParsePoolRef(route.Model)
			if !ok {
				return fmt.Errorf("routes[%d].model: invalid pool reference %q", i, route.Model)
			}
			if _, _, found := LookupPool(pools, name); !found {
				return fmt.Errorf("routes[%d].model: unknown model pool %q", i, route.Model)
			}
		}
		if route.Effort != "" && route.Effort != "low" && route.Effort != "medium" && route.Effort != "high" {
			return fmt.Errorf("routes[%d]: invalid effort %q (must be low, medium, or high)", i, route.Effort)
		}
		if !ValidIntensity(route.Intensity) {
			return fmt.Errorf("routes[%d]: invalid intensity %q (must be light, medium, or heavy)", i, route.Intensity)
		}
		if route.Plan != "" && route.Plan != "survey" && route.Plan != "groups" {
			return fmt.Errorf("routes[%d]: invalid plan %q (must be survey or groups)", i, route.Plan)
		}
		if _, err := parseRunDuration(route.Timeout, fmt.Sprintf("routes[%d].timeout", i)); err != nil {
			return err
		}
	}
	return nil
}

func RouteSourceLabel(index int, route RouteConfig) string {
	if name := strings.TrimSpace(route.Name); name != "" {
		return "route " + name
	}
	return fmt.Sprintf("routes[%d]", index)
}

func RouteExplainLabel(index int, route RouteConfig) string {
	if name := strings.TrimSpace(route.Name); name != "" {
		return fmt.Sprintf("routes[%d] (%s)", index, name)
	}
	return fmt.Sprintf("routes[%d]", index)
}

func MatchRoutes(cfg Config, ctx RouteContext) []MatchedRoute {
	routes := EffectiveRoutesFor(cfg, ctx.RepoName)
	if len(routes) == 0 {
		return nil
	}
	var out []MatchedRoute
	for i, route := range routes {
		if matchRouteRepos(route.Repos, ctx.RepoName, ctx.RepoPath) &&
			matchRouteAuthors(route.Authors, ctx.Author, ctx.AuthorAssociation) &&
			matchRouteWhoState(route.Who, ctx) == whoMatched {
			out = append(out, MatchedRoute{Index: i, Route: route})
		}
	}
	return out
}

// MatchRouteConditions reports whether a single route's conditions match ctx.
func MatchRouteConditions(route RouteConfig, ctx RouteContext) bool {
	return MatchRouteConditionsState(route, ctx) == RouteMatchYes
}

// RouteMatchState represents the tri-state result of evaluating a route's conditions.
type RouteMatchState uint8

const (
	RouteMatchNo RouteMatchState = iota
	RouteMatchYes
	RouteMatchIdentityUnknown
	RouteMatchReviewersUnknown
)

// MatchRouteConditionsState evaluates repo, author, and who conditions with
// tri-state semantics so callers can distinguish definitive non-match from
// unknown identity or reviewers.
func MatchRouteConditionsState(route RouteConfig, ctx RouteContext) RouteMatchState {
	if !matchRouteRepos(route.Repos, ctx.RepoName, ctx.RepoPath) {
		return RouteMatchNo
	}
	if !matchRouteAuthors(route.Authors, ctx.Author, ctx.AuthorAssociation) {
		return RouteMatchNo
	}
	switch matchRouteWhoState(route.Who, ctx) {
	case whoMatched:
		return RouteMatchYes
	case whoIdentityUnknown:
		return RouteMatchIdentityUnknown
	case whoReviewersUnknown:
		return RouteMatchReviewersUnknown
	default:
		return RouteMatchNo
	}
}

type whoMatchState uint8

const (
	whoNotMatched whoMatchState = iota
	whoMatched
	whoIdentityUnknown
	whoReviewersUnknown
)

func evalWhoToken(token string, ctx RouteContext) whoMatchState {
	switch token {
	case RouteWhoMe:
		if strings.TrimSpace(ctx.Me) == "" {
			return whoIdentityUnknown
		}
		if strings.EqualFold(strings.TrimSpace(ctx.Author), strings.TrimSpace(ctx.Me)) {
			return whoMatched
		}
		return whoNotMatched
	case RouteWhoRequested:
		if strings.TrimSpace(ctx.Me) == "" {
			return whoIdentityUnknown
		}
		if ctx.HasPostedDraft {
			// GitHub drops the review request once our review is submitted.
			return whoMatched
		}
		if !ctx.ReviewersKnown {
			return whoReviewersUnknown
		}
		for _, reviewer := range ctx.RequestedReviewers {
			if strings.EqualFold(strings.TrimSpace(reviewer), strings.TrimSpace(ctx.Me)) {
				return whoMatched
			}
		}
		return whoNotMatched
	default:
		return whoNotMatched
	}
}

func combineIndeterminate(cur, next whoMatchState) whoMatchState {
	if cur == whoIdentityUnknown || next == whoIdentityUnknown {
		return whoIdentityUnknown
	}
	if cur == whoReviewersUnknown || next == whoReviewersUnknown {
		return whoReviewersUnknown
	}
	return cur
}

func matchRouteWhoState(patterns []string, ctx RouteContext) whoMatchState {
	if len(patterns) == 0 {
		return whoMatched
	}
	hasPositive := false
	positiveMatched := false
	negIndeterminate := whoNotMatched
	posIndeterminate := whoNotMatched
	for _, raw := range patterns {
		neg := strings.HasPrefix(raw, "!")
		core := strings.TrimPrefix(raw, "!")
		st := evalWhoToken(core, ctx)
		if neg {
			if st == whoMatched {
				return whoNotMatched
			}
			if st == whoIdentityUnknown || st == whoReviewersUnknown {
				negIndeterminate = combineIndeterminate(negIndeterminate, st)
			}
			continue
		}
		hasPositive = true
		if st == whoMatched {
			positiveMatched = true
		} else if st == whoIdentityUnknown || st == whoReviewersUnknown {
			posIndeterminate = combineIndeterminate(posIndeterminate, st)
		}
	}
	if !hasPositive {
		if negIndeterminate != whoNotMatched {
			return negIndeterminate
		}
		return whoMatched
	}
	if positiveMatched {
		if negIndeterminate != whoNotMatched {
			return negIndeterminate
		}
		return whoMatched
	}
	if posIndeterminate != whoNotMatched {
		return posIndeterminate
	}
	return whoNotMatched
}

// EvaluateReviewRules evaluates ordered review rules from top to bottom.
// Rules without an Action do not decide review vs skip.
func EvaluateReviewRules(routes []RouteConfig, ctx RouteContext) RuleDecision {
	for i, route := range routes {
		if route.Action == "" {
			continue
		}
		if !matchRouteRepos(route.Repos, ctx.RepoName, ctx.RepoPath) {
			continue
		}
		if !matchRouteAuthors(route.Authors, ctx.Author, ctx.AuthorAssociation) {
			continue
		}
		switch matchRouteWhoState(route.Who, ctx) {
		case whoMatched:
			return RuleDecision{
				State:  RuleEvalMatched,
				Index:  i,
				Route:  route,
				Action: route.Action,
			}
		case whoIdentityUnknown:
			return RuleDecision{State: RuleEvalIdentityUnknown, Index: -1}
		case whoReviewersUnknown:
			return RuleDecision{State: RuleEvalReviewersUnknown, Index: -1}
		}
	}
	return RuleDecision{State: RuleEvalNoMatch, Index: -1}
}

// RoutesUseRequested reports whether any action-deciding rule references requested.
func RoutesUseRequested(routes []RouteConfig) bool {
	for _, r := range routes {
		if r.Action == "" {
			continue
		}
		for _, w := range r.Who {
			if strings.TrimPrefix(w, "!") == RouteWhoRequested {
				return true
			}
		}
	}
	return false
}

// RoutesUseWho reports whether any route (action or model-only) has a who condition.
func RoutesUseWho(routes []RouteConfig) bool {
	for _, r := range routes {
		if len(r.Who) > 0 {
			return true
		}
	}
	return false
}

// LegacyWatchRule converts legacy watch.who and watch.authors into the
// equivalent trailing review rule. Returns (rule, false) for deny-all or
// malformed author lists.
func LegacyWatchRule(who string, authors []string) (RouteConfig, bool) {
	if who == "" {
		who = "mine"
	}
	roles := authors
	if roles == nil {
		roles = DefaultWatchAuthors()
	} else {
		canonical := make([]string, 0, len(roles))
		for _, a := range roles {
			if a != strings.TrimSpace(a) || !IsGitHubAuthorRole(a) {
				return RouteConfig{}, false
			}
			canonical = append(canonical, strings.ToUpper(a))
		}
		roles = canonical
	}
	if len(roles) == 0 {
		return RouteConfig{}, false
	}
	rule := RouteConfig{
		Name:    "default",
		Authors: roles,
		Action:  RouteActionReview,
	}
	switch who {
	case "mine":
		rule.Who = []string{RouteWhoMe}
	case "requested":
		rule.Who = []string{RouteWhoRequested}
	case "all":
	default:
		return RouteConfig{}, false
	}
	return rule, true
}

// IsMigratedLegacyFallbackRule reports whether r matches the shape of the
// trailing fallback rule synthesized by migrating legacy watch.who/watch.authors.
func IsMigratedLegacyFallbackRule(r RouteConfig) bool {
	if strings.TrimSpace(r.Name) != "default" ||
		r.Action != RouteActionReview ||
		len(r.Repos) != 0 ||
		len(r.Authors) == 0 ||
		r.Model != "" ||
		r.Effort != "" ||
		r.Intensity != "" ||
		r.Plan != "" ||
		r.Timeout != "" ||
		r.AutoPost != nil {
		return false
	}
	for _, a := range r.Authors {
		if !IsGitHubAuthorRole(a) {
			return false
		}
	}
	return true
}

// EffectiveRoutes returns cfg.Routes, replacing any trailing migrated legacy
// fallback rule with the synthesized legacy rule when legacy watch.who or
// watch.authors fields are present.
func EffectiveRoutes(cfg Config) []RouteConfig {
	out := CloneRoutes(cfg.Routes)
	if out == nil {
		out = []RouteConfig{}
	}
	if cfg.Watch.Who != "" || cfg.Watch.Authors != nil {
		if len(out) > 0 && IsMigratedLegacyFallbackRule(out[len(out)-1]) {
			out = out[:len(out)-1]
		}
		if rule, ok := LegacyWatchRule(cfg.Watch.Who, cfg.Watch.Authors); ok {
			out = append(out, rule)
		}
	}
	return out
}

func matchRouteRepos(patterns []string, repoName, repoPath string) bool {
	if len(patterns) == 0 {
		return true
	}
	hasPositive := false
	positiveMatched := false
	for _, raw := range patterns {
		neg := strings.HasPrefix(raw, "!")
		pat := strings.TrimPrefix(raw, "!")
		matched := MatchRepoPattern(pat, repoName, repoPath)
		if neg {
			if matched {
				return false
			}
			continue
		}
		hasPositive = true
		if matched {
			positiveMatched = true
		}
	}
	if !hasPositive {
		return repoName != "" || repoPath != ""
	}
	return positiveMatched
}

// LooksLikeLocalPath reports explicit filesystem literals. Wildcards are not
// paths. Recognize Windows drives and UNC names even when matching on another OS.
func LooksLikeLocalPath(pat string) bool {
	if pat == "" || strings.ContainsAny(pat, "*?") {
		return false
	}
	return strings.Contains(pat, "\\") || strings.HasPrefix(pat, "/") ||
		strings.HasPrefix(pat, "./") || strings.HasPrefix(pat, "../") ||
		strings.HasPrefix(pat, "~") || len(pat) > 1 && pat[1] == ':'
}

func MatchRepoPattern(pattern, repoName, repoPath string) bool {
	if pattern == "*" {
		return repoName != "" || repoPath != ""
	}
	if repoName != "" && wildcardMatchFold(pattern, repoName) {
		return true
	}
	if repoPath != "" && !strings.ContainsAny(pattern, "*?") {
		cleanPat := filepath.Clean(pattern)
		cleanRepo := filepath.Clean(repoPath)
		if runtime.GOOS == "windows" {
			if strings.EqualFold(cleanPat, cleanRepo) {
				return true
			}
		} else if cleanPat == cleanRepo {
			return true
		}
	}
	return false
}

var githubAuthorRoles = map[string]bool{
	"OWNER":                  true,
	"MEMBER":                 true,
	"COLLABORATOR":           true,
	"CONTRIBUTOR":            true,
	"FIRST_TIME_CONTRIBUTOR": true,
	"FIRST_TIMER":            true,
	"MANNEQUIN":              true,
	"NONE":                   true,
}

func IsGitHubAuthorRole(token string) bool {
	if strings.HasPrefix(token, "@") {
		return false
	}
	return githubAuthorRoles[strings.ToUpper(strings.TrimSpace(token))]
}

func matchRouteAuthors(patterns []string, author, association string) bool {
	if len(patterns) == 0 {
		return true
	}
	author = strings.TrimPrefix(strings.TrimSpace(author), "@")
	association = strings.TrimSpace(association)
	if author == "" && association == "" {
		return false
	}
	hasPositive := false
	positiveMatched := false
	for _, raw := range patterns {
		neg := strings.HasPrefix(raw, "!")
		pat := strings.TrimPrefix(raw, "!")
		matched := MatchAuthorPattern(pat, author, association)
		if neg {
			if matched {
				return false
			}
			continue
		}
		hasPositive = true
		if matched {
			positiveMatched = true
		}
	}
	if !hasPositive {
		return true
	}
	return positiveMatched
}

func MatchAuthorPattern(pattern, author, association string) bool {
	if pattern == "*" || pattern == "@*" {
		return author != "" || association != ""
	}
	if IsGitHubAuthorRole(pattern) {
		return association != "" && strings.EqualFold(pattern, association)
	}
	loginPat := strings.TrimPrefix(pattern, "@")
	return author != "" && wildcardMatchFold(loginPat, author)
}

func wildcardMatchFold(pattern, value string) bool {
	p := strings.ToLower(pattern)
	s := strings.ToLower(value)
	px, sx := 0, 0
	starIdx, matchIdx := -1, 0
	for sx < len(s) {
		if px < len(p) && (p[px] == '?' || p[px] == s[sx]) {
			px++
			sx++
		} else if px < len(p) && p[px] == '*' {
			starIdx = px
			matchIdx = sx
			px++
		} else if starIdx != -1 {
			px = starIdx + 1
			matchIdx++
			sx = matchIdx
		} else {
			return false
		}
	}
	for px < len(p) && p[px] == '*' {
		px++
	}
	return px == len(p)
}

func validatePoolMemberUniqueness(cfg Config) error {
	if len(cfg.Pools) == 0 {
		return nil
	}
	keys := make([]string, 0, len(cfg.Pools))
	for name := range cfg.Pools {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	for _, name := range keys {
		seen := make(map[string]string, len(cfg.Pools[name].Models))
		for _, member := range cfg.Pools[name].Models {
			canon := CanonicalModelEndpoint(cfg, member)
			if prev, dup := seen[canon]; dup {
				return fmt.Errorf("pools[%q]: duplicate model member %q (resolves to same endpoint as %q)", name, member, prev)
			}
			seen[canon] = member
		}
	}
	return nil
}
