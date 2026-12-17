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

type RouteConfig struct {
	Name      string   `json:"name,omitempty"`
	Repos     []string `json:"repos,omitempty"`
	Authors   []string `json:"authors,omitempty"`
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Intensity string   `json:"intensity,omitempty"`
	Plan      string   `json:"plan,omitempty"`
	Timeout   string   `json:"timeout,omitempty"`
}

type RouteContext struct {
	RepoName          string
	RepoPath          string
	Author            string
	AuthorAssociation string
}

type MatchedRoute struct {
	Index int
	Route RouteConfig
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
	if len(cfg.Routes) == 0 {
		return nil
	}
	var out []MatchedRoute
	for i, route := range cfg.Routes {
		if matchRouteRepos(route.Repos, ctx.RepoName, ctx.RepoPath) &&
			matchRouteAuthors(route.Authors, ctx.Author, ctx.AuthorAssociation) {
			out = append(out, MatchedRoute{Index: i, Route: route})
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
