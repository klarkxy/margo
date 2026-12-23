package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

// Unknown is a localization key. Never pair an uncertain value with a guessed
// source. Model is the selection (possibly @pool), not a chosen endpoint.
type previewField struct {
	Value, Source, Unknown string
}

type runPreview struct {
	Model, Effort, Plan, Intensity, Language previewField
	Timeout, IdleTimeout, JobTimeout         previewField
}

// resolveRunPreview is read-only. Use the same config for lookups and
// resolution, whether applied or staged. One-off overrides live in scope.Flags.
// This explains parameters, not eligibility, scheduling or publication.
func resolveRunPreview(cfg store.Config, scope store.RunScope) (runPreview, error) {
	if err := validateConfigDraft(cfg); err != nil {
		return runPreview{}, err
	}
	if err := store.ValidatePools(cfg.Pools); err != nil {
		return runPreview{}, fieldConfigError("pools", err)
	}
	if err := store.ValidateRoutes(cfg.Routes, cfg.Pools); err != nil {
		return runPreview{}, fieldConfigError("routes", err)
	}
	watch, err := store.ResolveWatch(cfg)
	if err != nil {
		return runPreview{}, fieldConfigError("watch", err)
	}
	p, err := resolveReviewFields(cfg, scope, false)
	if err != nil {
		return runPreview{}, err
	}
	jobSource := "default"
	if cfg.Watch.JobTimeout != "" {
		jobSource = "config"
	}
	p.JobTimeout = previewField{Value: watch.JobTimeout.String(), Source: jobSource}
	return p, nil
}

func resolveReviewFields(cfg store.Config, scope store.RunScope, allowMissingModel bool) (runPreview, error) {
	scope = previewScope(cfg, scope)
	run, err := store.ResolveRunFor(cfg, scope)
	if err != nil && run.ModelExplain == "default" {
		// A role/path-dependent route can be the only model source. As in
		// store.ExplainConfig, resolve unrelated fields without any model defaults.
		var probe runPreview
		probe.maskMissingContext(cfg, scope)
		if !allowMissingModel && probe.Model.Unknown == "" {
			return runPreview{}, fieldConfigError("model", err)
		}
		fallback := cfg
		fallback.Model, fallback.Models = "_unconfigured_", nil
		run, err = store.ResolveRunFor(fallback, scope)
		run.Model, run.ModelExplain = "", ""
	}
	if err != nil {
		return runPreview{}, err
	}
	if run.Model != "" {
		if err := store.ValidateModelSelection(cfg, run.Model); err != nil {
			return runPreview{}, fieldConfigError("model", fmt.Errorf("model: %w", err))
		}
	}
	if !store.ValidIntensity(run.Intensity) {
		return runPreview{}, fieldConfigError("intensity", fmt.Errorf("invalid intensity %q", run.Intensity))
	}
	p := runPreview{
		Model:       previewField{Value: run.Model, Source: run.ModelExplain},
		Effort:      previewField{Value: run.Effort, Source: run.EffortSource},
		Plan:        previewField{Value: run.Plan, Source: run.PlanSource},
		Intensity:   previewField{Value: run.Intensity, Source: run.IntensitySource},
		Language:    previewField{Value: run.Language, Source: run.LanguageSource},
		Timeout:     previewField{Value: run.Timeout.String(), Source: run.TimeoutSource},
		IdleTimeout: previewField{Value: run.IdleTimeout.String(), Source: run.IdleSource},
	}
	p.maskMissingContext(cfg, scope)
	if p.Model.Unknown != "" {
		// A different selection can change the pool or per-model defaults,
		// but cannot override an explicit route, repo, person or flag effort.
		mask := func(effort, idle string) {
			if effort != "" && p.Effort.Unknown == "" && !explicitPreviewSetting(p.Effort.Source) {
				p.Effort = previewField{Unknown: p.Model.Unknown}
			}
			if idle != "" && p.IdleTimeout.Unknown == "" && !strings.HasPrefix(p.IdleTimeout.Source, "repos[") {
				p.IdleTimeout = previewField{Unknown: p.Model.Unknown}
			}
		}
		for _, ms := range cfg.Models {
			mask(ms.Effort, ms.IdleTimeout)
		}
		for _, pool := range cfg.Pools {
			mask(pool.Effort, pool.IdleTimeout)
		}
	} else if poolName, ok := store.ParsePoolRef(p.Model.Value); ok {
		pool, _, _ := store.LookupPool(cfg.Pools, poolName)
		p.maskMemberDefaults(cfg, pool)
	}
	return p, nil
}

func previewScope(cfg store.Config, s store.RunScope) store.RunScope {
	// A caller can hold pointers into an older snapshot. Use those only
	// for identity; the candidate supplies overrides and indices.
	login := func(raw string) string { return strings.TrimPrefix(strings.TrimSpace(raw), "@") }
	s.RepoName = strings.TrimSpace(s.RepoName)
	s.RepoPath = strings.TrimSpace(s.RepoPath)
	s.Author = login(s.Author)
	s.AuthorAssociation = strings.TrimSpace(s.AuthorAssociation)
	if s.RepoName == "" && s.Repo != nil {
		s.RepoName = strings.TrimSpace(s.Repo.Name)
	}
	if s.Author == "" && s.Person != nil {
		s.Author = login(s.Person.Login)
	}
	s.Repo, s.RepoIndex = nil, -1
	s.Person, s.PersonIndex = nil, -1
	if s.RepoName != "" {
		if ids := store.RepoIndices(cfg, s.RepoName); len(ids) == 1 {
			s.Repo, s.RepoIndex = &cfg.Repos[ids[0]], ids[0]
		}
	}
	if s.Author != "" {
		for i := range cfg.People {
			if strings.EqualFold(login(cfg.People[i].Login), s.Author) {
				s.Person, s.PersonIndex = &cfg.People[i], i
				break
			}
		}
	}
	return s
}

// runner.resolveMemberDefaults can replace only config/default effort and idle
// values. Don't pick a pool member or assume that the first one will run.
func (p *runPreview) maskMemberDefaults(cfg store.Config, pool store.PoolConfig) {
	for _, member := range pool.Models {
		_, bare, _ := store.ParseModelSelection(member)
		ms, _ := store.LookupModelSettings(cfg.Models, member, bare)
		if ms.Effort != "" && (p.Effort.Source == "config" || p.Effort.Source == "default") {
			p.Effort = previewField{Unknown: "previewMember"}
		}
		if d, err := time.ParseDuration(ms.IdleTimeout); err == nil && d > 0 && (p.IdleTimeout.Source == "config" || p.IdleTimeout.Source == "default") {
			p.IdleTimeout = previewField{Unknown: "previewMember"}
		}
	}
}

func explicitPreviewSetting(source string) bool {
	return source == "flag" || strings.HasPrefix(source, "routes[") || strings.HasPrefix(source, "repos[") || strings.HasPrefix(source, "people[")
}

// Don't change the resolver's precedence. Only withhold a field if an
// uncertain route could precede (or be) its first matching non-empty source.
func (p *runPreview) maskMissingContext(cfg store.Config, s store.RunScope) {
	for i, r := range cfg.Routes {
		reason := uncertainRoute(r, s)
		if reason == "" {
			continue
		}
		mask := func(f *previewField, value string) {
			if value == "" || f.Source == "flag" || f.Unknown != "" {
				return
			}
			if winner, _, ok := parseIndexedResolutionSource(f.Source, "routes"); ok && winner < i {
				return
			}
			*f = previewField{Unknown: reason}
		}
		mask(&p.Model, r.Model)
		mask(&p.Effort, r.Effort)
		mask(&p.Plan, r.Plan)
		mask(&p.Intensity, r.Intensity)
		mask(&p.Timeout, r.Timeout)
	}
	// Legacy repo/person defaults can also apply when identity is missing.
	mask := func(f *previewField, value, reason string) {
		if value == "" || f.Unknown != "" || f.Source == "flag" || strings.HasPrefix(f.Source, "routes[") || strings.HasPrefix(f.Source, "repos[") {
			return
		}
		*f = previewField{Unknown: reason}
	}
	if s.RepoName == "" && s.Repo == nil {
		for _, repo := range cfg.Repos {
			mask(&p.Model, repo.Model, "previewRepo")
			mask(&p.Effort, repo.Effort, "previewRepo")
			mask(&p.Intensity, repo.Intensity, "previewRepo")
			mask(&p.Plan, repo.Plan, "previewRepo")
			mask(&p.Timeout, repo.Timeout, "previewRepo")
			mask(&p.IdleTimeout, repo.IdleTimeout, "previewRepo")
			mask(&p.Language, repo.Language, "previewRepo")
		}
	}
	if s.Author == "" && s.Person == nil {
		for _, person := range cfg.People {
			mask(&p.Model, person.Model, "previewAuthor")
			mask(&p.Effort, person.Effort, "previewAuthor")
		}
	}
}

func previewLocalPath(pat string) bool {
	return store.LooksLikeLocalPath(pat)
}

func uncertainRoute(r store.RouteConfig, s store.RunScope) string {
	possible, repo := previewPatterns(r.Repos, func(pat string) (bool, string) {
		if store.MatchRepoPattern(pat, s.RepoName, s.RepoPath) {
			return true, ""
		}
		if s.RepoName == "" {
			return false, "previewRepo"
		}
		// A different owner/repo is a definite miss, even in an exclusion.
		if s.RepoPath == "" && previewLocalPath(pat) {
			return false, "previewPath"
		}
		return false, ""
	})
	if !possible {
		return ""
	}
	possible, author := previewPatterns(r.Authors, func(pat string) (bool, string) {
		if store.MatchAuthorPattern(pat, s.Author, s.AuthorAssociation) {
			return true, ""
		}
		if store.IsGitHubAuthorRole(pat) {
			if s.AuthorAssociation == "" {
				return false, "previewRole"
			}
		} else if s.Author == "" {
			return false, "previewAuthor"
		}
		return false, ""
	})
	if !possible {
		return ""
	}
	possible, who := previewPatterns(r.Who, func(pat string) (bool, string) {
		switch pat {
		case store.RouteWhoMe:
			if strings.TrimSpace(s.Me) == "" {
				return false, "previewIdentity"
			}
			if strings.TrimSpace(s.Author) == "" {
				return false, "previewAuthor"
			}
			return strings.EqualFold(strings.TrimSpace(s.Author), strings.TrimSpace(s.Me)), ""
		case store.RouteWhoRequested:
			if strings.TrimSpace(s.Me) == "" {
				return false, "previewIdentity"
			}
			if s.HasPostedDraft {
				return true, ""
			}
			if !s.ReviewersKnown {
				return false, "previewRequested"
			}
			for _, reviewer := range s.RequestedReviewers {
				if strings.EqualFold(strings.TrimSpace(reviewer), strings.TrimSpace(s.Me)) {
					return true, ""
				}
			}
			return false, ""
		default:
			return false, ""
		}
	})
	if !possible {
		return ""
	}
	if repo != "" {
		return repo
	}
	if author != "" {
		return author
	}
	return who
}

// A known positive makes other positives irrelevant. A known exclusion
// rules the route out; a possible exclusion still makes its match uncertain.
func previewPatterns(patterns []string, match func(string) (bool, string)) (bool, string) {
	var positive, matched bool
	var maybe, except string
	for _, raw := range patterns {
		pat, negative := strings.CutPrefix(raw, "!")
		ok, reason := match(pat)
		if negative {
			if ok {
				return false, ""
			}
			if reason != "" {
				except = reason
			}
		} else {
			positive = true
			matched = matched || ok
			if reason != "" {
				maybe = reason
			}
		}
	}
	if positive && !matched {
		return maybe != "", maybe
	}
	return true, except
}
