package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ExplainScope struct {
	Repo               *RepoConfig
	RepoIndex          int
	Person             *PersonConfig
	PersonIndex        int
	RepoName           string
	RepoPath           string
	Author             string
	AuthorAssociation  string
	Me                 string
	ReviewersKnown     bool
	RequestedReviewers []string
	HasPostedDraft     bool
	Flags              RunFlags
}

type EffectiveSetting struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Source   string `json:"source"`
	Explicit string `json:"explicit,omitempty"`
	Note     string `json:"note,omitempty"`
}

type routeInputState uint8

const (
	routeInputNo routeInputState = iota
	routeInputYes
	routeInputUnknown
)

func matchRouteInputState(r RouteConfig, ctx RouteContext) (routeInputState, string, string) {
	if !matchRouteRepos(r.Repos, ctx.RepoName, ctx.RepoPath) {
		return routeInputNo, "", ""
	}
	authorEmpty := strings.TrimSpace(ctx.Author) == ""
	roleEmpty := strings.TrimSpace(ctx.AuthorAssociation) == ""
	authorsCode, authorsNote := "", ""
	if len(r.Authors) > 0 {
		hasPos, posMatched := false, false
		posMissingCode, posMissingNote := "", ""
		negMissingCode, negMissingNote := "", ""
		negMatched := false
		for _, raw := range r.Authors {
			pat, neg := strings.CutPrefix(strings.TrimSpace(raw), "!")
			matched := MatchAuthorPattern(pat, ctx.Author, ctx.AuthorAssociation)
			missingCode, missingNote := "", ""
			if !matched {
				if pat == "*" || pat == "@*" {
					if authorEmpty && roleEmpty {
						missingCode, missingNote = "author_unknown", "pass --author to evaluate author conditions"
					}
				} else if IsGitHubAuthorRole(pat) {
					if roleEmpty {
						missingCode, missingNote = "role_unknown", "pass --role to evaluate author role conditions"
					}
				} else if authorEmpty {
					missingCode, missingNote = "author_unknown", "pass --author to evaluate author conditions"
				}
			}
			if neg {
				if matched {
					negMatched = true
					break
				}
				if missingCode != "" && negMissingCode == "" {
					negMissingCode, negMissingNote = missingCode, missingNote
				}
				continue
			}
			hasPos = true
			if matched {
				posMatched = true
			} else if missingCode != "" && posMissingCode == "" {
				posMissingCode, posMissingNote = missingCode, missingNote
			}
		}
		if negMatched {
			return routeInputNo, "", ""
		}
		if hasPos && !posMatched {
			if posMissingCode == "" {
				return routeInputNo, "", ""
			}
			authorsCode, authorsNote = posMissingCode, posMissingNote
		} else if negMissingCode != "" {
			authorsCode, authorsNote = negMissingCode, negMissingNote
		}
	}
	whoCode, whoNote := "", ""
	if len(r.Who) > 0 {
		hasPos, posMatched := false, false
		posCode, posNote := "", ""
		negCode, negNote := "", ""
		negMatched := false
		record := func(dstCode, dstNote *string, code, note string) {
			if *dstCode == "" {
				*dstCode, *dstNote = code, note
			}
		}
		for _, raw := range r.Who {
			core, neg := strings.CutPrefix(strings.TrimSpace(raw), "!")
			st := evalWhoToken(core, ctx)
			missingCode, missingNote := "", ""
			if core == RouteWhoMe && authorEmpty && strings.TrimSpace(ctx.Me) != "" {
				if neg {
					missingCode, missingNote = "author_unknown", "pass --author to evaluate who: !me conditions"
				} else {
					missingCode, missingNote = "author_unknown", "pass --author to evaluate who: me conditions"
				}
			} else if st == whoIdentityUnknown {
				missingCode = "identity_unknown"
			} else if st == whoReviewersUnknown {
				missingCode = "reviewers_unknown"
			}
			if neg {
				if st == whoMatched {
					negMatched = true
					break
				}
				if missingCode != "" {
					record(&negCode, &negNote, missingCode, missingNote)
				}
				continue
			}
			hasPos = true
			if st == whoMatched {
				posMatched = true
			} else if missingCode != "" {
				record(&posCode, &posNote, missingCode, missingNote)
			}
		}
		if negMatched {
			return routeInputNo, "", ""
		}
		if hasPos && !posMatched {
			if posCode == "" {
				return routeInputNo, "", ""
			}
			whoCode, whoNote = posCode, posNote
		} else if negCode != "" {
			whoCode, whoNote = negCode, negNote
		}
	}
	if authorsCode != "" {
		return routeInputUnknown, authorsCode, authorsNote
	}
	if whoCode != "" {
		return routeInputUnknown, whoCode, whoNote
	}
	return routeInputYes, "", ""
}

func explainMissingRuleInput(routes []RouteConfig, ctx RouteContext) (string, string) {
	for _, r := range routes {
		if r.Action == "" {
			continue
		}
		switch st, code, note := matchRouteInputState(r, ctx); st {
		case routeInputYes:
			return "", ""
		case routeInputUnknown:
			if code == "author_unknown" || code == "role_unknown" {
				return code, note
			}
			return "", ""
		}
	}
	return "", ""
}

func explainMissingAutoPostInput(routes []RouteConfig, ctx RouteContext) string {
	for _, r := range routes {
		if r.Action == "" && r.AutoPost == nil {
			continue
		}
		switch st, code, _ := matchRouteInputState(r, ctx); st {
		case routeInputYes:
			if r.AutoPost != nil || r.Action != "" {
				return ""
			}
		case routeInputUnknown:
			return code
		}
	}
	return ""
}

// AutoPostRulesKnown reports whether the effective review action and auto-post
// override for ctx can be determined without falling through any indeterminate
// rule condition (missing identity, reviewers, author, or author role).
func AutoPostRulesKnown(routes []RouteConfig, ctx RouteContext) bool {
	autoPostDecided := false
	for _, r := range routes {
		if r.Action == "" && r.AutoPost == nil {
			continue
		}
		if r.Action == "" && autoPostDecided {
			continue
		}
		switch st, _, _ := matchRouteInputState(r, ctx); st {
		case routeInputYes:
			if r.AutoPost != nil {
				autoPostDecided = true
			}
			if r.Action != "" {
				return true
			}
		case routeInputUnknown:
			return false
		}
	}
	return true
}

func ExplainConfig(cfg Config, scope ExplainScope) ([]EffectiveSetting, error) {
	var out []EffectiveSetting
	add := func(key, value, source, explicit string) {
		out = append(out, EffectiveSetting{Key: key, Value: value, Source: source, Explicit: explicit})
	}

	duration := func(d time.Duration, zero string) string {
		if d == 0 {
			return zero
		}
		return d.String()
	}

	me := strings.TrimSpace(scope.Me)
	if me == "" {
		me = strings.TrimSpace(cfg.GitHub.User)
	}
	repoName := scope.RepoName
	if repoName == "" && scope.Repo != nil {
		repoName = scope.Repo.Name
	}
	author := scope.Author
	if author == "" && scope.Person != nil {
		author = scope.Person.Login
	}
	runScope := RunScope{
		Repo:               scope.Repo,
		RepoIndex:          scope.RepoIndex,
		Person:             scope.Person,
		PersonIndex:        scope.PersonIndex,
		RepoName:           repoName,
		RepoPath:           scope.RepoPath,
		Author:             author,
		AuthorAssociation:  scope.AuthorAssociation,
		Me:                 me,
		ReviewersKnown:     scope.ReviewersKnown,
		RequestedReviewers: scope.RequestedReviewers,
		HasPostedDraft:     scope.HasPostedDraft,
		Flags:              scope.Flags,
	}
	run, runErr := ResolveRunFor(cfg, runScope)

	if runErr != nil && run.Model == "" {
		// Re-run with a synthetic fallback model so non-model settings still explain cleanly.
		fallbackCfg := cfg
		fallbackCfg.Model = "_unconfigured_"
		fallbackRun, _ := ResolveRunFor(fallbackCfg, runScope)
		add("model", "(unconfigured)", "default", "")
		// Reset effort/idle if they only existed via fallback.
		run = fallbackRun
		run.Model = ""
	} else {
		modelNote := ""
		if poolName, ok := ParsePoolRef(run.Model); ok {
			if pool, _, found := LookupPool(cfg.Pools, poolName); found {
				modelNote = fmt.Sprintf("pool strategy=%s: %s", pool.EffectiveStrategy(), strings.Join(pool.Models, " -> "))
			}
		}
		out = append(out, EffectiveSetting{
			Key:      "model",
			Value:    run.Model,
			Source:   run.ModelExplain,
			Explicit: run.ModelExplicit,
			Note:     modelNote,
		})
	}

	add("effort", run.Effort, run.EffortSource, run.EffortExplicit)
	add("plan", run.Plan, run.PlanSource, run.PlanExplicit)
	add("intensity", run.Intensity, run.IntensitySource, run.IntensityExplicit)

	concurrency, concSource, concExplicit := 2, "default", ""
	if cfg.Concurrency > 0 {
		concurrency, concSource, concExplicit = cfg.Concurrency, "config", fmt.Sprintf("%d", cfg.Concurrency)
	}
	add("concurrency", fmt.Sprintf("%d", concurrency), concSource, concExplicit)

	workerConc, workerSource, workerExplicit := DefaultWorkerConcurrency, "default", ""
	if cfg.WorkerConcurrency > 0 {
		workerConc, workerSource, workerExplicit = cfg.WorkerConcurrency, "config", fmt.Sprintf("%d", cfg.WorkerConcurrency)
	}
	add("worker_concurrency", fmt.Sprintf("%d", workerConc), workerSource, workerExplicit)

	if run.Model != "" && !IsPoolSyntax(run.Model) {
		ms := ResolveModelSettings(cfg, run.Model)
		if ms.MaxPRConcurrency > 0 {
			val := strconv.Itoa(ms.MaxPRConcurrency)
			note := ""
			if ms.MaxPRConcurrency > concurrency {
				val = strconv.Itoa(concurrency)
				note = fmt.Sprintf("configured %d, capped by concurrency %d", ms.MaxPRConcurrency, concurrency)
			}
			out = append(out, EffectiveSetting{
				Key:      "model.max_pr_concurrency",
				Value:    val,
				Source:   fmt.Sprintf("models[%q]", ms.PRConcurrencyKey),
				Explicit: strconv.Itoa(ms.MaxPRConcurrency),
				Note:     note,
			})
		}
		if ms.MaxConcurrency > 0 {
			val := strconv.Itoa(ms.MaxConcurrency)
			note := ""
			if ms.MaxConcurrency > workerConc {
				val = strconv.Itoa(workerConc)
				note = fmt.Sprintf("configured %d, capped by worker_concurrency %d", ms.MaxConcurrency, workerConc)
			}
			out = append(out, EffectiveSetting{
				Key:      "model.max_concurrency",
				Value:    val,
				Source:   fmt.Sprintf("models[%q]", ms.ConcurrencyKey),
				Explicit: strconv.Itoa(ms.MaxConcurrency),
				Note:     note,
			})
		}
	}

	priority, prioSource, prioExplicit := "low", "default", ""
	if cfg.ProcessPriority != "" {
		priority, prioSource, prioExplicit = cfg.ProcessPriority, "config", cfg.ProcessPriority
	}
	add("process_priority", priority, prioSource, prioExplicit)
	addFS := func(key, value, fallback string) {
		if value == "" {
			add(key, fallback, "default", "")
		} else {
			add(key, value, "config", value)
		}
	}
	addFS("fs.backend", cfg.FS.Backend, DefaultFSBackend)
	addFS("fs.layerfs.command", cfg.FS.LayerFS.Command, "layerfs")
	if len(cfg.FS.LayerFS.Args) == 0 {
		add("fs.layerfs.args", "(none)", "default", "")
	} else {
		formatted := formatExplainArgs(cfg.FS.LayerFS.Args)
		add("fs.layerfs.args", formatted, "config", formatted)
	}
	addFS("fs.layerfs.root", cfg.FS.LayerFS.Root, "(default)")
	addFS("fs.layerfs.wsl_distro", cfg.FS.LayerFS.WSLDistro, "(default)")
	addFS("fs.layerfs.sync_timeout", cfg.FS.LayerFS.SyncTimeout, "60s")
	addFS("fs.layerfs.call_timeout", cfg.FS.LayerFS.CallTimeout, "15s")

	add("timeout", duration(run.Timeout, "no limit"), run.TimeoutSource, run.TimeoutExplicit)
	add("idle_timeout", duration(run.IdleTimeout, "no limit"), run.IdleSource, run.IdleExplicit)

	maxLines := "unlimited"
	if run.MaxLines > 0 {
		maxLines = strconv.Itoa(run.MaxLines)
	}
	add("max_lines", maxLines, run.MaxLinesSource, run.MaxLinesExplicit)
	add("inline_min_severity", run.InlineMinSeverity, run.InlineMinSeveritySource, run.InlineMinSeverityExplicit)
	cfVal := strconv.FormatBool(cfg.ConservativeFilterEnabled())
	cfSrc, cfExplicit := "default", ""
	if cfg.ConservativeFilter != nil {
		cfSrc = "config"
		cfExplicit = strconv.FormatBool(*cfg.ConservativeFilter)
	}
	add("conservative_filter", cfVal, cfSrc, cfExplicit)

	rawRepo := rawReviewRepo(cfg, scope.Repo, repoName)
	globRepo := rawRepo
	if globRepo == nil && repoName != "" {
		globRepo = &RepoConfig{Name: repoName}
	}
	globs := GeneratedGlobsFor(cfg, globRepo)
	globsVal := "(none)"
	globsSrc := "default"
	globsExplicit := ""
	if len(globs) > 0 {
		globsVal = strings.Join(globs, ", ")
		globsExplicit = globsVal
		var sources []string
		if len(GeneratedGlobsFor(cfg, nil)) > 0 {
			sources = append(sources, "config")
		}
		if o, _ := ownerForRepo(cfg, repoName); o != nil && len(o.GeneratedGlobs) > 0 {
			sources = append(sources, "owner")
		}
		if len(GeneratedGlobsFor(Config{}, rawRepo)) > 0 {
			sources = append(sources, "repo")
		}
		globsSrc = strings.Join(sources, "+")
	}
	add("generated_globs", globsVal, globsSrc, globsExplicit)

	add("language", run.Language, run.LanguageSource, run.LanguageExplicit)

	watch, err := ResolveWatch(cfg)
	if err != nil {
		return out, err
	}
	wadd := func(key, value string, configured bool, explicit string) {
		source := "default"
		if configured {
			source = "config"
		} else {
			explicit = ""
		}
		add(key, value, source, explicit)
	}
	wadd("watch.interval", watch.Interval.String(), cfg.Watch.Interval != "", cfg.Watch.Interval)
	wadd("watch.owners", strings.Join(cfg.Watch.Owners, ","), cfg.Watch.Owners != nil, strings.Join(cfg.Watch.Owners, ","))
	if repoName != "" || scope.RepoPath != "" || author != "" || scope.AuthorAssociation != "" || scope.ReviewersKnown || scope.HasPostedDraft || me != "" {
		routeCtx := RouteContext{
			RepoName:           repoName,
			RepoPath:           scope.RepoPath,
			Author:             author,
			AuthorAssociation:  scope.AuthorAssociation,
			Me:                 me,
			ReviewersKnown:     scope.ReviewersKnown,
			RequestedReviewers: scope.RequestedReviewers,
			HasPostedDraft:     scope.HasPostedDraft,
		}
		routes := EffectiveRoutesFor(cfg, repoName)
		hasRuleAutoPost := slices.ContainsFunc(routes, func(r RouteConfig) bool { return r.AutoPost != nil })
		unknownCode, unknownNote := explainMissingRuleInput(routes, routeCtx)
		if unknownCode != "" {
			out = append(out,
				EffectiveSetting{Key: "review.decision", Value: "unknown", Source: unknownCode, Note: unknownNote},
				EffectiveSetting{Key: "review.rule", Value: "(unknown)", Source: unknownCode},
			)
			if hasRuleAutoPost {
				add("review.auto_post", "unknown", unknownCode, "")
			} else {
				autoPostVal, autoPostSrc := cfg.EffectiveAutoPostFor(routeCtx)
				add("review.auto_post", strconv.FormatBool(autoPostVal), autoPostSrc, "")
			}
		} else {
			decision := EvaluateReviewRules(routes, routeCtx)
			undecidedSource := ""
			switch decision.State {
			case RuleEvalMatched:
				if enabled, src := scopedAutoReview(cfg, repoName); enabled != nil && decision.Index == len(routes)-1 {
					add("review.decision", decision.Action, src, strconv.FormatBool(*enabled))
					add("review.rule", "(none)", src, "")
					break
				}
				reason := "rule_review"
				if decision.Action == RouteActionSkip {
					reason = "rule_skip"
				}
				ruleLabel := fmt.Sprintf("#%d", decision.Index+1)
				if name := strings.TrimSpace(decision.Route.Name); name != "" {
					ruleLabel += " " + name
				}
				out = append(out,
					EffectiveSetting{Key: "review.decision", Value: decision.Action, Source: RouteExplainLabel(decision.Index, decision.Route), Note: reason},
					EffectiveSetting{Key: "review.rule", Value: ruleLabel, Source: RouteExplainLabel(decision.Index, decision.Route), Note: reason},
				)
			case RuleEvalIdentityUnknown:
				undecidedSource = "identity_unknown"
				out = append(out,
					EffectiveSetting{Key: "review.decision", Value: "unknown", Source: undecidedSource, Note: "pass --me or configure github.user to evaluate who conditions"},
					EffectiveSetting{Key: "review.rule", Value: "(unknown)", Source: undecidedSource},
				)
			case RuleEvalReviewersUnknown:
				undecidedSource = "reviewers_unknown"
				out = append(out,
					EffectiveSetting{Key: "review.decision", Value: "unknown", Source: undecidedSource, Note: "pass --requested to evaluate who: requested conditions"},
					EffectiveSetting{Key: "review.rule", Value: "(unknown)", Source: undecidedSource},
				)
			default:
				out = append(out,
					EffectiveSetting{Key: "review.decision", Value: RouteActionSkip, Source: "no_rule_matched", Note: "no_rule_matched"},
					EffectiveSetting{Key: "review.rule", Value: "(none)", Source: "no_rule_matched", Note: "no_rule_matched"},
				)
			}
			if undecidedSource != "" && hasRuleAutoPost {
				add("review.auto_post", "unknown", undecidedSource, "")
			} else if autoPostUnknown := explainMissingAutoPostInput(routes, routeCtx); autoPostUnknown != "" {
				add("review.auto_post", "unknown", autoPostUnknown, "")
			} else {
				autoPostVal, autoPostSrc := cfg.EffectiveAutoPostFor(routeCtx)
				add("review.auto_post", strconv.FormatBool(autoPostVal), autoPostSrc, "")
			}
		}
	}
	if repoName != "" {
		ids := RepoIndices(cfg, repoName)
		add("repo.indices", fmt.Sprint(ids), "repos", "")
		mode, source := "owner", "default"
		switch len(ids) {
		case 0:
			owner, _, _ := strings.Cut(repoName, "/")
			if cfg.Watch.HasOwner(owner) {
				mode = "owner"
				source = "watch.owners"
			} else {
				mode = "unconfigured"
				source = "default"
			}
		case 1:
			repo := cfg.Repos[ids[0]]
			mode = repo.EffectiveWatchMode()
			if mode == "" {
				owner, _, _ := strings.Cut(repoName, "/")
				if cfg.Watch.HasOwner(owner) {
					mode = "owner"
					source = "watch.owners"
				} else {
					mode = "unconfigured"
					source = "default"
				}
			} else {
				field := "watch_mode"
				if strings.TrimSpace(repo.WatchMode) == "" {
					field = "watch"
				}
				source = fmt.Sprintf("repos[%d].%s", ids[0], field)
			}
		default:
			mode = "config_conflict"
			source = "repos"
		}
		add("repo.watch_mode", mode, source, "")
		if mode == "owner" {
			add("repo.discovery", "须由服务确认发现结果", "offline", "")
		}
		if len(ids) == 1 && cfg.Repos[ids[0]].TokensPerDay > 0 {
			limit := strconv.FormatInt(cfg.Repos[ids[0]].TokensPerDay, 10)
			add("repo.tokens_per_day", limit, fmt.Sprintf("repos[%d].tokens_per_day", ids[0]), limit)
		} else {
			add("repo.tokens_per_day", "unlimited", "default", "")
		}
		o, oi := ownerForRepo(cfg, repoName)
		if o != nil && o.TokensPerDay > 0 {
			v := strconv.FormatInt(o.TokensPerDay, 10)
			add("owner.tokens_per_day", v, fmt.Sprintf("owners[%d].tokens_per_day", oi), v)
		}
		if o != nil && o.IncludeForks != nil {
			v := strconv.FormatBool(*o.IncludeForks)
			add("owner.include_forks", v, fmt.Sprintf("owners[%d].include_forks", oi), v)
		}
		if enabled, src := scopedAutoReview(cfg, repoName); enabled != nil {
			v := strconv.FormatBool(*enabled)
			add("repo.auto_review", v, src, v)
		}
		post, src := cfg.repoAutoPost(repoName)
		explicit := ""
		if src != "watch.auto_post" && src != "default" {
			explicit = strconv.FormatBool(post)
		}
		add("repo.auto_post", strconv.FormatBool(post), src, explicit)
	}
	if cfg.Watch.Who != "" {
		wadd("watch.who", watch.Who, true, cfg.Watch.Who)
	}
	if cfg.Watch.Authors != nil {
		wadd("watch.authors", strings.Join(watch.Authors, ","), true, strings.Join(cfg.Watch.Authors, ","))
	}
	wadd("watch.debounce", watch.Debounce.String(), cfg.Watch.Debounce != "", cfg.Watch.Debounce)
	maxJobsExplicit := ""
	if cfg.Watch.MaxJobs != 0 {
		maxJobsExplicit = fmt.Sprintf("%d", cfg.Watch.MaxJobs)
	}
	out = append(out, EffectiveSetting{
		Key: "watch.max_jobs", Value: fmt.Sprintf("%d", watch.MaxJobs),
		Source: "deprecated", Explicit: maxJobsExplicit,
		Note: "watch.max_jobs is deprecated and ignored; concurrency now bounds concurrent reviews",
	})
	wadd("watch.job_timeout", watch.JobTimeout.String(), cfg.Watch.JobTimeout != "", cfg.Watch.JobTimeout)
	maxRetriesExplicit := ""
	if cfg.Watch.MaxRetries != nil {
		maxRetriesExplicit = strconv.Itoa(*cfg.Watch.MaxRetries)
	}
	wadd("watch.max_retries", strconv.Itoa(watch.MaxRetries), cfg.Watch.MaxRetries != nil, maxRetriesExplicit)
	waitExplicit := ""
	if cfg.Watch.WaitForChecks != nil {
		waitExplicit = fmt.Sprintf("%t", *cfg.Watch.WaitForChecks)
	}
	wadd("watch.wait_for_checks", fmt.Sprintf("%t", watch.WaitForChecks), cfg.Watch.WaitForChecks != nil, waitExplicit)
	wadd("watch.include_forks", fmt.Sprint(cfg.Watch.IncludeForks), cfg.Watch.IncludeForks, fmt.Sprint(cfg.Watch.IncludeForks))
	followupExplicit := ""
	if cfg.Watch.FollowUp != nil {
		followupExplicit = fmt.Sprintf("%t", *cfg.Watch.FollowUp)
	}
	wadd("watch.followup", fmt.Sprintf("%t", watch.FollowUp), cfg.Watch.FollowUp != nil, followupExplicit)
	wadd("watch.auto_post", fmt.Sprintf("%t", cfg.Watch.AutoPost), cfg.Watch.AutoPost, fmt.Sprintf("%t", cfg.Watch.AutoPost))
	wadd("watch.limits.per_hour", fmt.Sprintf("%d", watch.PerHour), cfg.Watch.Limits.PerHour != 0, fmt.Sprintf("%d", cfg.Watch.Limits.PerHour))
	wadd("watch.limits.per_day", fmt.Sprintf("%d", watch.PerDay), cfg.Watch.Limits.PerDay != 0, fmt.Sprintf("%d", cfg.Watch.Limits.PerDay))
	tokensPerDayValue := "unlimited"
	tokensPerDayExplicit := ""
	if watch.TokensPerDay > 0 {
		tokensPerDayValue = strconv.FormatInt(watch.TokensPerDay, 10)
		tokensPerDayExplicit = tokensPerDayValue
	}
	wadd("watch.limits.tokens_per_day", tokensPerDayValue, cfg.Watch.Limits.TokensPerDay != 0, tokensPerDayExplicit)
	wadd("logs.keep_days", fmt.Sprintf("%d", watch.KeepDays), cfg.Logs.KeepDays != 0, fmt.Sprintf("%d", cfg.Logs.KeepDays))
	return out, nil
}

type ConfigNotice struct {
	Field string `json:"field"`
	Code  string `json:"code"`
	Value string `json:"value"`
}

const (
	NoticeLegacyPathOnlyRepo    = "legacy_path_only_repo"
	NoticeRoutePathPattern      = "route_path_pattern"
	NoticeInvalidRepoPattern    = "invalid_repo_pattern"
	NoticeLegacyInheritExcluded = "legacy_inherit_excluded"
)

func LegacyConfigNotices(data []byte) ([]ConfigNotice, error) {
	if err := validateConfigKeys(data); err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	// Show the same exclusions before the first save as after a legacy
	// migration, without relying on a preceding write from LoadConfig.
	version, versionErr := ConfigFileVersion(data)
	if versionErr == nil && version == 0 && raw["rules_migrated"] != true && raw["repos"] != nil {
		if converted, _, err := migrateLegacyRules(data); err == nil && converted != nil {
			var preview map[string]any
			if err := json.Unmarshal(converted, &preview); err == nil {
				raw = preview
			}
		}
	}
	out := []ConfigNotice{}
	for i, item := range configRawArray(raw["repos"]) {
		entry := configRawObject(item)
		if entry == nil {
			continue
		}
		name, _ := entry["name"].(string)
		path, _ := entry["path"].(string)
		if strings.TrimSpace(name) == "" && strings.TrimSpace(path) != "" {
			out = append(out, ConfigNotice{Field: fmt.Sprintf("repos[%d]", i), Code: NoticeLegacyPathOnlyRepo, Value: path})
		}
	}
	for i, item := range configRawArray(raw["routes"]) {
		route := configRawObject(item)
		if route == nil {
			continue
		}
		for j, patternItem := range configRawArray(route["repos"]) {
			pattern, ok := patternItem.(string)
			if !ok {
				continue
			}
			trimmed := strings.TrimSpace(pattern)
			trimmed = strings.TrimPrefix(trimmed, "!")
			if trimmed == "" || trimmed == "*" || strings.ContainsAny(trimmed, "*?") || ValidRepoName(trimmed) {
				continue
			}
			code := NoticeInvalidRepoPattern
			if LooksLikeLocalPath(trimmed) {
				code = NoticeRoutePathPattern
			}
			out = append(out, ConfigNotice{Field: fmt.Sprintf("routes[%d].repos[%d]", i, j), Code: code, Value: pattern})
		}
	}
	for _, item := range configRawArray(raw["rules_migration_excluded_repos"]) {
		if repo, ok := item.(string); ok && strings.TrimSpace(repo) != "" {
			out = append(out, ConfigNotice{Field: "repos", Code: NoticeLegacyInheritExcluded, Value: strings.TrimSpace(repo)})
		}
	}
	return out, nil
}

func configRawArray(value any) []any {
	items, _ := value.([]any)
	return items
}

func configRawObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

type UnknownKey struct {
	Path       string `json:"path"`
	Suggestion string `json:"suggestion,omitempty"`
}

var configType = reflect.TypeOf(configOnDisk{})

func UnknownConfigKeys(data []byte) ([]UnknownKey, error) {
	if err := validateConfigKeys(data); err != nil {
		return nil, err
	}
	if !json.Valid(data) {
		var raw any
		return nil, json.Unmarshal(data, &raw)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	var out []UnknownKey
	walkUnknownKeys(raw, configType, "", &out)
	kept := out[:0]
	for _, key := range out {
		if legacyIgnoredConfigKey(key.Path) {
			continue
		}
		kept = append(kept, key)
	}
	return kept, nil
}

func legacyIgnoredConfigKey(path string) bool {
	if path == "ptc" {
		return true
	}
	if !strings.HasPrefix(path, "repos[") || !strings.HasSuffix(path, "].path") {
		return false
	}
	index := strings.TrimSuffix(strings.TrimPrefix(path, "repos["), "].path")
	if index == "" {
		return false
	}
	for _, c := range index {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func jsonKeys(t reflect.Type) map[string]reflect.Type {
	keys := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.PkgPath != "" && !field.Anonymous {
			continue
		}
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if field.Anonymous && name == "" {
			embedded := field.Type
			for embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct {
				for key, value := range jsonKeys(embedded) {
					keys[key] = value
				}
			}
			continue
		}
		if name == "" || name == "-" {
			continue
		}
		keys[name] = field.Type
	}
	return keys
}

func walkUnknownKeys(node any, t reflect.Type, path string, out *[]UnknownKey) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		object, ok := node.(map[string]any)
		if !ok {
			return
		}
		keys := jsonKeys(t)
		known := make([]string, 0, len(keys))
		for name := range keys {
			known = append(known, name)
		}
		sort.Strings(known)
		names := make([]string, 0, len(object))
		for name := range object {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			value := object[name]
			child := path + "." + name
			if path == "" {
				child = name
			}
			fieldType, ok := keys[name]
			if !ok {
				*out = append(*out, UnknownKey{Path: child, Suggestion: closestKey(name, known)})
				continue
			}
			walkUnknownKeys(value, fieldType, child, out)
		}
	case reflect.Slice:
		items, ok := node.([]any)
		if !ok {
			return
		}
		for i, item := range items {
			walkUnknownKeys(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i), out)
		}
	case reflect.Map:
		object, ok := node.(map[string]any)
		if !ok || t.Key().Kind() != reflect.String {
			return
		}
		names := make([]string, 0, len(object))
		for name := range object {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			walkUnknownKeys(object[name], t.Elem(), fmt.Sprintf("%s[%q]", path, name), out)
		}
	}
}

func closestKey(name string, known []string) string {
	best := ""
	bestDistance := 3
	for _, candidate := range known {
		if d := editDistance(strings.ToLower(name), strings.ToLower(candidate)); d < bestDistance {
			best, bestDistance = candidate, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	if a == b {
		return 0
	}
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur := make([]int, lb+1)
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min3(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[lb]
}

func formatExplainArgs(args []string) string {
	parts := make([]string, len(args))
	for i, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\"'\\") {
			parts[i] = strconv.Quote(arg)
		} else {
			parts[i] = arg
		}
	}
	return strings.Join(parts, " ")
}

func min3(a, b, c int) int {
	if a < b {
		if a < c {
			return a
		}
		return c
	}
	if b < c {
		return b
	}
	return c
}
