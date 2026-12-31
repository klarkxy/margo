package store

import (
	"fmt"
	"slices"
	"strings"
)

// OwnerConfig applies to repositories owned by a login, independently of discovery.
// TokensPerDay is shared across the owner, never copied into a repository limit.
type OwnerConfig struct {
	Name              string   `json:"name"`
	IncludeForks      *bool    `json:"include_forks,omitempty"`
	Model             string   `json:"model,omitempty"`
	Effort            string   `json:"effort,omitempty"`
	Intensity         string   `json:"intensity,omitempty"`
	Plan              string   `json:"plan,omitempty"`
	Timeout           string   `json:"timeout,omitempty"`
	IdleTimeout       string   `json:"idle_timeout,omitempty"`
	MaxLines          int      `json:"max_lines,omitempty"`
	InlineMinSeverity string   `json:"inline_min_severity,omitempty"`
	Language          string   `json:"language,omitempty"`
	TokensPerDay      int64    `json:"tokens_per_day,omitempty"`
	AutoReview        *bool    `json:"auto_review,omitempty"`
	AutoPost          *bool    `json:"auto_post,omitempty"`
	GeneratedGlobs    []string `json:"generated_globs,omitempty"`
}

func cloneScopeBool(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

func CloneOwnerConfig(o OwnerConfig) OwnerConfig {
	o.AutoPost = cloneScopeBool(o.AutoPost)
	o.AutoReview = cloneScopeBool(o.AutoReview)
	o.IncludeForks = cloneScopeBool(o.IncludeForks)
	o.GeneratedGlobs = slices.Clone(o.GeneratedGlobs)
	return o
}

func CloneOwners(owners []OwnerConfig) []OwnerConfig {
	out := slices.Clone(owners)
	for i := range out {
		out[i] = CloneOwnerConfig(out[i])
	}
	return out
}

func (o OwnerConfig) review() RepoConfig {
	return RepoConfig{
		Name: o.Name, Model: o.Model, Effort: o.Effort, Intensity: o.Intensity,
		Plan: o.Plan, Timeout: o.Timeout, IdleTimeout: o.IdleTimeout, MaxLines: o.MaxLines,
		InlineMinSeverity: o.InlineMinSeverity, Language: o.Language, AutoReview: o.AutoReview,
		AutoPost: o.AutoPost, TokensPerDay: o.TokensPerDay, GeneratedGlobs: o.GeneratedGlobs,
	}
}

func (o OwnerConfig) HasReviewOverrides() bool { return o.review().HasReviewOverrides() }

func EqualOwnerConfig(a, b OwnerConfig) bool {
	return equalBoolPtr(a.IncludeForks, b.IncludeForks) && EqualRepoConfig(a.review(), b.review())
}

// FindOwner accepts a login or a full repository name. Ambiguity fails closed.
func FindOwner(cfg Config, name string) *OwnerConfig {
	o, _ := findOwner(cfg, name)
	return o
}

func findOwner(cfg Config, name string) (*OwnerConfig, int) {
	name = strings.TrimSpace(name)
	login, _, full := strings.Cut(name, "/")
	if !ValidOwner(login) || (full && !ValidRepoName(name)) {
		return nil, -1
	}
	idx := -1
	for i := range cfg.Owners {
		if strings.EqualFold(login, cfg.Owners[i].Name) {
			if idx >= 0 {
				return nil, -1
			}
			idx = i
		}
	}
	if idx < 0 {
		return nil, -1
	}
	return &cfg.Owners[idx], idx
}

func ownerForRepo(cfg Config, name string) (*OwnerConfig, int) {
	if len(cfg.Owners) == 0 || !ValidRepoName(name) {
		return nil, -1
	}
	return findOwner(cfg, name)
}

func ownerSource(o *OwnerConfig, i int) string {
	return fmt.Sprintf("owners[%d] (%s)", i, o.Name)
}

// EffectiveRepo returns an isolated review snapshot. Use FindRepo for editing.
func EffectiveRepo(cfg Config, name string) *RepoConfig {
	r := FindRepo(cfg, name)
	o, _ := ownerForRepo(cfg, name)
	if o == nil && r == nil {
		return nil
	}
	out := RepoConfig{Name: strings.TrimSpace(name)}
	if r != nil {
		out = *r
	}
	if o != nil {
		if r == nil && len(RepoIndices(cfg, name)) > 1 {
			return nil
		}
		if out.Model == "" {
			out.Model = o.Model
		}
		if out.Effort == "" {
			out.Effort = o.Effort
		}
		if out.Intensity == "" {
			out.Intensity = o.Intensity
		}
		if out.Plan == "" {
			out.Plan = o.Plan
		}
		if out.Timeout == "" {
			out.Timeout = o.Timeout
		}
		if out.IdleTimeout == "" {
			out.IdleTimeout = o.IdleTimeout
		}
		if out.MaxLines == 0 {
			out.MaxLines = o.MaxLines
		}
		if out.InlineMinSeverity == "" {
			out.InlineMinSeverity = o.InlineMinSeverity
		}
		if out.Language == "" {
			out.Language = o.Language
		}
		if out.AutoReview == nil {
			out.AutoReview = o.AutoReview
		}
		if out.AutoPost == nil {
			out.AutoPost = o.AutoPost
		}
		out.GeneratedGlobs = slices.Concat(o.GeneratedGlobs, out.GeneratedGlobs)
		out.ownerMerged = true
	}
	out = CloneRepoConfig(out)
	return &out
}

// Resolve source labels against the raw overrides, even for an EffectiveRepo snapshot.
func rawReviewRepo(cfg Config, r *RepoConfig, name string) *RepoConfig {
	if r == nil || r.ownerMerged {
		return FindRepo(cfg, name)
	}
	return r
}

func scopedAutoReview(cfg Config, name string) (*bool, string) {
	if r := FindRepo(cfg, name); r != nil && r.AutoReview != nil {
		return r.AutoReview, fmt.Sprintf("repos[%d].auto_review", RepoIndices(cfg, name)[0])
	}
	if o, i := ownerForRepo(cfg, name); o != nil && o.AutoReview != nil {
		return o.AutoReview, fmt.Sprintf("owners[%d].auto_review", i)
	}
	return nil, ""
}

// EffectiveRoutesFor preserves explicitly ordered rules ahead of the local
// default. Only the built-in or migrated trailing fallback is replaced.
func EffectiveRoutesFor(cfg Config, name string) []RouteConfig {
	routes := EffectiveRoutes(cfg)
	enabled, source := scopedAutoReview(cfg, name)
	if enabled == nil {
		return routes
	}
	return withReviewDefault(routes, *enabled, source)
}

// IsReviewDefault recognizes the simple trailing preset edited by the tray.
// Customized conditions or field overrides always remain explicit rules.
func IsReviewDefault(r RouteConfig) bool {
	if len(r.Who) > 1 || len(r.Who) == 1 && r.Who[0] != RouteWhoRequested && r.Who[0] != RouteWhoMe {
		return false
	}
	r.Who = nil
	return EqualRouteConfig(r, RouteConfig{Name: "default", Action: RouteActionReview})
}

func withReviewDefault(routes []RouteConfig, enabled bool, source string) []RouteConfig {
	if n := len(routes); n > 0 {
		last := routes[n-1]
		legacyWho := len(last.Who) == 0 || len(last.Who) == 1 && (last.Who[0] == RouteWhoMe || last.Who[0] == RouteWhoRequested)
		if IsReviewDefault(last) || legacyWho && IsMigratedLegacyFallbackRule(last) {
			routes = routes[:n-1]
		}
	}
	action := RouteActionSkip
	if enabled {
		action = RouteActionReview
	}
	return append(routes, RouteConfig{Name: source, Action: action})
}

func EvaluateReviewRulesFor(cfg Config, ctx RouteContext) RuleDecision {
	return EvaluateReviewRules(EffectiveRoutesFor(cfg, ctx.RepoName), ctx)
}

func validateReviewFields(repo RepoConfig, slot string) error {
	if strings.TrimSpace(repo.Model) != repo.Model {
		return fmt.Errorf("%s.model: must not have surrounding whitespace", slot)
	}
	if repo.Effort != "" && repo.Effort != "low" && repo.Effort != "medium" && repo.Effort != "high" {
		return fmt.Errorf("%s: invalid effort %q (must be low, medium, or high)", slot, repo.Effort)
	}
	if !ValidIntensity(repo.Intensity) {
		return fmt.Errorf("%s: invalid intensity %q (must be light, medium, or heavy)", slot, repo.Intensity)
	}
	if repo.Plan != "" && repo.Plan != "survey" && repo.Plan != "groups" {
		return fmt.Errorf("%s: invalid plan %q (must be survey or groups)", slot, repo.Plan)
	}
	if _, err := parseRunDuration(repo.Timeout, fmt.Sprintf("%s.timeout", slot)); err != nil {
		return err
	}
	if _, err := parseRunDuration(repo.IdleTimeout, fmt.Sprintf("%s.idle_timeout", slot)); err != nil {
		return err
	}
	if repo.MaxLines < 0 {
		return fmt.Errorf("%s: invalid max_lines %d", slot, repo.MaxLines)
	}
	if err := validateInlineMinSeverity(repo.InlineMinSeverity, slot); err != nil {
		return err
	}
	if repo.Language != "" && repo.Language != "zh" && repo.Language != "en" && repo.Language != "ja" {
		return fmt.Errorf("%s: invalid language %q (must be zh, ja, or en)", slot, repo.Language)
	}
	if repo.TokensPerDay < 0 {
		return fmt.Errorf("%s: invalid tokens_per_day %d", slot, repo.TokensPerDay)
	}

	if err := validateGeneratedGlobs(repo.GeneratedGlobs, fmt.Sprintf("%s.generated_globs", slot)); err != nil {
		return err
	}
	return nil
}
