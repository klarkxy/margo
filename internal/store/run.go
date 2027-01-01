package store

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type RunFlags struct {
	Model     string
	Effort    string
	Timeout   string
	Plan      string
	Intensity string
}

type RunSettings struct {
	Model       string
	Effort      string
	ModelSource string
	IdleTimeout time.Duration
	Timeout     time.Duration
	Language    string
}

type RunScope struct {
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

type ResolvedModel struct {
	Selection      string
	SourceKind     string
	SourceLabel    string
	ExplainLabel   string
	RuleIndex      int
	RuleName       string
	PendingContext string
}

type ResolvedRun struct {
	RunSettings
	ModelSourceKind           string
	ModelRuleIndex            int
	ModelRuleName             string
	ModelPendingContext       string
	ModelExplain              string
	ModelExplicit             string
	EffortSource              string
	EffortExplicit            string
	Plan                      string
	PlanSource                string
	PlanExplicit              string
	Intensity                 string
	IntensitySource           string
	IntensityExplicit         string
	IdleSource                string
	IdleExplicit              string
	TimeoutSource             string
	TimeoutExplicit           string
	MaxLines                  int
	MaxLinesSource            string
	MaxLinesExplicit          string
	InlineMinSeverity         string
	InlineMinSeveritySource   string
	InlineMinSeverityExplicit string
	LanguageSource            string
	LanguageExplicit          string
}

func ResolveRun(cfg Config, repo *RepoConfig, person *PersonConfig, flags RunFlags) (RunSettings, error) {
	resolved, err := ResolveRunFor(cfg, RunScope{
		Repo:        repo,
		RepoIndex:   -1,
		Person:      person,
		PersonIndex: -1,
		Flags:       flags,
	})
	if err != nil {
		return RunSettings{}, err
	}
	return resolved.RunSettings, nil
}

// ResolveModelFor resolves only the model selection and provenance for scope,
// using the same precedence and route-matching semantics as ResolveRunFor.
// When an earlier route with a model override cannot be evaluated because
// identity or requested reviewers are unknown, PendingContext records why.
func ResolveModelFor(cfg Config, scope RunScope) (ResolvedModel, error) {
	resolved, _, _, _, _, _, _, _, _, err := resolveRunModelContext(cfg, scope)
	return resolved, err
}

func resolveRunModelContext(cfg Config, scope RunScope) (
	model ResolvedModel,
	repo *RepoConfig,
	owner *OwnerConfig,
	ownerLabel string,
	person *PersonConfig,
	repoRunLabel, repoExplainLabel string,
	personRunLabel, personExplainLabel string,
	err error,
) {
	repo = scope.Repo
	person = scope.Person
	flags := scope.Flags

	repoName := strings.TrimSpace(scope.RepoName)
	repoPath := strings.TrimSpace(scope.RepoPath)
	if repo != nil && repoName == "" {
		repoName = strings.TrimSpace(repo.Name)
	}
	repo = rawReviewRepo(cfg, repo, repoName)
	var ownerIndex int
	owner, ownerIndex = ownerForRepo(cfg, repoName)
	if owner != nil {
		ownerLabel = ownerSource(owner, ownerIndex)
		if repo == nil {
			repo = &RepoConfig{Name: repoName}
		}
	}
	if repo != nil && (scope.Repo == nil || scope.Repo.ownerMerged || scope.RepoIndex >= 0) {
		if ids := RepoIndices(cfg, repoName); len(ids) == 1 {
			scope.RepoIndex = ids[0]
		}
	}
	author := strings.TrimSpace(scope.Author)
	if author == "" && person != nil {
		author = strings.TrimSpace(person.Login)
	}

	if repo != nil {
		label := repo.Name
		repoRunLabel = "repo " + label
		if scope.RepoIndex >= 0 {
			repoExplainLabel = fmt.Sprintf("repos[%d] (%s)", scope.RepoIndex, label)
		} else {
			repoExplainLabel = repoRunLabel
		}
	}
	if person != nil {
		personRunLabel = "person " + person.Login
		if scope.PersonIndex >= 0 {
			personExplainLabel = fmt.Sprintf("people[%d] (%s)", scope.PersonIndex, person.Login)
		} else {
			personExplainLabel = personRunLabel
		}
	}

	routeCtx := RouteContext{
		RepoName:           repoName,
		RepoPath:           repoPath,
		Author:             author,
		AuthorAssociation:  scope.AuthorAssociation,
		Me:                 scope.Me,
		ReviewersKnown:     scope.ReviewersKnown,
		RequestedReviewers: scope.RequestedReviewers,
		HasPostedDraft:     scope.HasPostedDraft,
	}

	model = ResolvedModel{RuleIndex: -1}
	routes := EffectiveRoutesFor(cfg, repoName)
	var routeModel, routeModelRun, routeModelExplain, routeModelName string
	routeModelIdx := -1
	pendingContext := ""
	for i, r := range routes {
		if r.Model == "" {
			continue
		}
		switch MatchRouteConditionsState(r, routeCtx) {
		case RouteMatchYes:
			if routeModel == "" {
				routeModel = r.Model
				routeModelRun = RouteSourceLabel(i, r)
				routeModelExplain = RouteExplainLabel(i, r)
				routeModelIdx = i
				routeModelName = r.Name
			}
		case RouteMatchIdentityUnknown:
			if routeModel == "" && pendingContext == "" {
				pendingContext = "identity_unknown"
			}
		case RouteMatchReviewersUnknown:
			if routeModel == "" && pendingContext == "" {
				pendingContext = "reviewers_unknown"
			}
		}
		if routeModel != "" {
			break
		}
	}

	switch {
	case flags.Model != "":
		model.Selection = flags.Model
		model.SourceKind = "flag"
		model.SourceLabel = "flag"
		model.ExplainLabel = "flag"
	case routeModel != "":
		model.Selection = routeModel
		model.SourceKind = "route"
		model.SourceLabel = routeModelRun
		model.ExplainLabel = routeModelExplain
		model.RuleIndex = routeModelIdx
		model.RuleName = routeModelName
		model.PendingContext = pendingContext
	case repo != nil && repo.Model != "":
		model.Selection = repo.Model
		model.SourceKind = "repo"
		model.SourceLabel = repoRunLabel
		model.ExplainLabel = repoExplainLabel
		model.PendingContext = pendingContext
	case owner != nil && owner.Model != "":
		model.Selection = owner.Model
		model.SourceKind = "owner"
		model.SourceLabel = "owner " + owner.Name
		model.ExplainLabel = ownerLabel
		model.PendingContext = pendingContext
	case person != nil && person.Model != "":
		model.Selection = person.Model
		model.SourceKind = "person"
		model.SourceLabel = personRunLabel
		model.ExplainLabel = personExplainLabel
		model.PendingContext = pendingContext
	case cfg.Model != "":
		model.Selection = cfg.Model
		model.SourceKind = "config"
		model.SourceLabel = "config"
		model.ExplainLabel = "config"
		model.PendingContext = pendingContext
	default:
		model.SourceKind = "default"
		model.ExplainLabel = "default"
		model.PendingContext = pendingContext
		err = fmt.Errorf("no model configured; run margo models or pass --model")
	}
	return model, repo, owner, ownerLabel, person, repoRunLabel, repoExplainLabel, personRunLabel, personExplainLabel, err
}

func ResolveRunFor(cfg Config, scope RunScope) (ResolvedRun, error) {
	flags := scope.Flags
	model, repo, owner, ownerLabel, person, repoRunLabel, repoExplainLabel, _, personExplainLabel, modelErr := resolveRunModelContext(cfg, scope)

	repoName := strings.TrimSpace(scope.RepoName)
	repoPath := strings.TrimSpace(scope.RepoPath)
	if scope.Repo != nil && repoName == "" {
		repoName = strings.TrimSpace(scope.Repo.Name)
	}
	author := strings.TrimSpace(scope.Author)
	if author == "" && person != nil {
		author = strings.TrimSpace(person.Login)
	}

	matchedRoutes := MatchRoutes(cfg, RouteContext{
		RepoName:           repoName,
		RepoPath:           repoPath,
		Author:             author,
		AuthorAssociation:  scope.AuthorAssociation,
		Me:                 scope.Me,
		ReviewersKnown:     scope.ReviewersKnown,
		RequestedReviewers: scope.RequestedReviewers,
		HasPostedDraft:     scope.HasPostedDraft,
	})

	routeEffort, _, routeEffortExplain := firstRouteField(matchedRoutes, func(r RouteConfig) string { return r.Effort })
	routePlan, _, routePlanExplain := firstRouteField(matchedRoutes, func(r RouteConfig) string { return r.Plan })
	routeIntensity, _, routeIntensityExplain := firstRouteField(matchedRoutes, func(r RouteConfig) string { return r.Intensity })
	routeTimeout, routeTimeoutRun, routeTimeoutExplain := firstRouteField(matchedRoutes, func(r RouteConfig) string { return r.Timeout })

	settings := ResolvedRun{
		RunSettings: RunSettings{
			Model:       model.Selection,
			ModelSource: model.SourceLabel,
		},
		ModelSourceKind:     model.SourceKind,
		ModelRuleIndex:      model.RuleIndex,
		ModelRuleName:       model.RuleName,
		ModelPendingContext: model.PendingContext,
		ModelExplain:        model.ExplainLabel,
		ModelExplicit:       model.Selection,
	}
	if modelErr != nil {
		return settings, modelErr
	}

	var poolEffort, poolIdle, poolSource string
	if poolName, ok := ParsePoolRef(settings.Model); ok {
		if pool, key, found := LookupPool(cfg.Pools, poolName); found {
			poolEffort = pool.Effort
			poolIdle = pool.IdleTimeout
			poolSource = fmt.Sprintf("pools[%q]", key)
		}
	}
	modelSettings := ResolveModelSettings(cfg, settings.Model)

	switch {
	case flags.Effort != "":
		settings.Effort, settings.EffortSource, settings.EffortExplicit = flags.Effort, "flag", flags.Effort
	case routeEffort != "":
		settings.Effort, settings.EffortSource, settings.EffortExplicit = routeEffort, routeEffortExplain, routeEffort
	case repo != nil && repo.Effort != "":
		settings.Effort, settings.EffortSource, settings.EffortExplicit = repo.Effort, repoExplainLabel, repo.Effort
	case owner != nil && owner.Effort != "":
		settings.Effort, settings.EffortSource, settings.EffortExplicit = owner.Effort, ownerLabel, owner.Effort
	case person != nil && person.Effort != "":
		settings.Effort, settings.EffortSource, settings.EffortExplicit = person.Effort, personExplainLabel, person.Effort
	case poolEffort != "":
		settings.Effort, settings.EffortSource, settings.EffortExplicit = poolEffort, poolSource, poolEffort
	case modelSettings.Effort != "":
		src := fmt.Sprintf("models[%q]", modelSettings.effortKey)
		settings.Effort, settings.EffortSource, settings.EffortExplicit = modelSettings.Effort, src, modelSettings.Effort
	case cfg.Effort != "":
		settings.Effort, settings.EffortSource, settings.EffortExplicit = cfg.Effort, "config", cfg.Effort
	default:
		settings.Effort, settings.EffortSource, settings.EffortExplicit = "", "default", ""
	}

	switch {
	case flags.Plan != "":
		settings.Plan, settings.PlanSource, settings.PlanExplicit = flags.Plan, "flag", flags.Plan
	case routePlan != "":
		settings.Plan, settings.PlanSource, settings.PlanExplicit = routePlan, routePlanExplain, routePlan
	case repo != nil && repo.Plan != "":
		settings.Plan, settings.PlanSource, settings.PlanExplicit = repo.Plan, repoExplainLabel, repo.Plan
	case owner != nil && owner.Plan != "":
		settings.Plan, settings.PlanSource, settings.PlanExplicit = owner.Plan, ownerLabel, owner.Plan
	case cfg.Plan != "":
		settings.Plan, settings.PlanSource, settings.PlanExplicit = cfg.Plan, "config", cfg.Plan
	default:
		settings.Plan, settings.PlanSource, settings.PlanExplicit = "survey", "default", ""
	}

	switch {
	case flags.Intensity != "":
		settings.Intensity, settings.IntensitySource, settings.IntensityExplicit = flags.Intensity, "flag", flags.Intensity
	case routeIntensity != "":
		settings.Intensity, settings.IntensitySource, settings.IntensityExplicit = routeIntensity, routeIntensityExplain, routeIntensity
	case repo != nil && repo.Intensity != "":
		settings.Intensity, settings.IntensitySource, settings.IntensityExplicit = repo.Intensity, repoExplainLabel, repo.Intensity
	case owner != nil && owner.Intensity != "":
		settings.Intensity, settings.IntensitySource, settings.IntensityExplicit = owner.Intensity, ownerLabel, owner.Intensity
	case cfg.Intensity != "":
		settings.Intensity, settings.IntensitySource, settings.IntensityExplicit = cfg.Intensity, "config", cfg.Intensity
	default:
		settings.Intensity, settings.IntensitySource, settings.IntensityExplicit = IntensityLight, "default", ""
	}

	idleValue := cfg.IdleTimeout
	idleField := "idle_timeout"
	settings.IdleSource = "default"
	if cfg.IdleTimeout != "" {
		settings.IdleSource = "config"
		settings.IdleExplicit = cfg.IdleTimeout
	}
	if modelSettings.IdleTimeout != "" {
		idleValue = modelSettings.IdleTimeout
		settings.IdleSource = fmt.Sprintf("models[%q]", modelSettings.idleKey)
		idleField = settings.IdleSource + ".idle_timeout"
		settings.IdleExplicit = modelSettings.IdleTimeout
	}
	if poolIdle != "" {
		idleValue = poolIdle
		idleField = poolSource + ".idle_timeout"
		settings.IdleSource = poolSource
		settings.IdleExplicit = poolIdle
	}
	if owner != nil && owner.IdleTimeout != "" {
		idleValue = owner.IdleTimeout
		idleField = ownerLabel + ".idle_timeout"
		settings.IdleSource = ownerLabel
		settings.IdleExplicit = owner.IdleTimeout
	}
	if repo != nil && repo.IdleTimeout != "" {
		idleValue = repo.IdleTimeout
		idleField = repoRunLabel + ".idle_timeout"
		settings.IdleSource = repoExplainLabel
		settings.IdleExplicit = repo.IdleTimeout
	}
	idle, err := ResolveIdleTimeout(idleValue, idleField)
	if err != nil {
		return ResolvedRun{}, err
	}
	settings.IdleTimeout = idle

	timeoutValue := ""
	timeoutField := "timeout"
	settings.TimeoutSource = "default"
	switch {
	case flags.Timeout != "":
		timeoutValue = flags.Timeout
		settings.TimeoutSource = "flag"
		settings.TimeoutExplicit = flags.Timeout
	case routeTimeout != "":
		timeoutValue = routeTimeout
		timeoutField = routeTimeoutRun + ".timeout"
		settings.TimeoutSource = routeTimeoutExplain
		settings.TimeoutExplicit = routeTimeout
	case repo != nil && repo.Timeout != "":
		timeoutValue = repo.Timeout
		timeoutField = repoRunLabel + ".timeout"
		settings.TimeoutSource = repoExplainLabel
		settings.TimeoutExplicit = repo.Timeout
	case owner != nil && owner.Timeout != "":
		timeoutValue = owner.Timeout
		timeoutField = "owner " + owner.Name + ".timeout"
		settings.TimeoutSource = ownerLabel
		settings.TimeoutExplicit = owner.Timeout
	case cfg.Timeout != "":
		timeoutValue = cfg.Timeout
		settings.TimeoutSource = "config"
		settings.TimeoutExplicit = cfg.Timeout
	}
	timeout, err := parseRunDuration(timeoutValue, timeoutField)
	if err != nil {
		return ResolvedRun{}, err
	}
	settings.Timeout = timeout

	settings.MaxLines, settings.MaxLinesSource, settings.MaxLinesExplicit = resolveMaxLines(cfg, repo, repoExplainLabel)
	settings.InlineMinSeverity, settings.InlineMinSeveritySource, settings.InlineMinSeverityExplicit = resolveInlineMinSeverity(cfg, repo, repoExplainLabel)

	switch {
	case repo != nil && repo.Language != "":
		settings.Language, settings.LanguageSource, settings.LanguageExplicit = repo.Language, repoExplainLabel, repo.Language
	case owner != nil && owner.Language != "":
		settings.Language, settings.LanguageSource, settings.LanguageExplicit = owner.Language, ownerLabel, owner.Language
	case cfg.Language != "":
		settings.Language, settings.LanguageSource, settings.LanguageExplicit = cfg.Language, "config", cfg.Language
	default:
		settings.Language, settings.LanguageSource, settings.LanguageExplicit = "zh", "default", ""
	}
	return settings, nil
}

// maxLinesLayer is one candidate source for max_lines, in precedence order.
// A layer that does not set the field (zero) is skipped, so a repository can
// inherit the global value and the global value can stay unlimited.
type maxLinesLayer struct {
	value    int
	source   string
	explicit string
}

// maxLinesLayers lists the layers that can set max_lines, most specific first.
// The rule layer for #226 plugs in at the front: the first matched rule that
// sets max_lines wins, exactly like the other fields, and it stays independent
// of the first rule that carries an action.
func maxLinesLayers(cfg Config, repo *RepoConfig, repoExplainLabel string) []maxLinesLayer {
	var layers []maxLinesLayer
	if repo != nil && repo.MaxLines > 0 {
		layers = append(layers, maxLinesLayer{repo.MaxLines, repoExplainLabel, strconv.Itoa(repo.MaxLines)})
	}
	if repo != nil {
		if o, i := ownerForRepo(cfg, repo.Name); o != nil && o.MaxLines > 0 {
			layers = append(layers, maxLinesLayer{o.MaxLines, ownerSource(o, i), strconv.Itoa(o.MaxLines)})
		}
	}
	if cfg.MaxLines > 0 {
		layers = append(layers, maxLinesLayer{cfg.MaxLines, "config", strconv.Itoa(cfg.MaxLines)})
	}
	return layers
}

func resolveMaxLines(cfg Config, repo *RepoConfig, repoExplainLabel string) (int, string, string) {
	for _, layer := range maxLinesLayers(cfg, repo, repoExplainLabel) {
		return layer.value, layer.source, layer.explicit
	}
	return 0, "default", ""
}

// MaxLinesFor returns the effective review-scope line limit for a repository.
// Zero means no limit.
func MaxLinesFor(cfg Config, repo *RepoConfig) int {
	lines, _, _ := resolveMaxLines(cfg, repo, "")
	return lines
}

func firstRouteField(routes []MatchedRoute, pick func(RouteConfig) string) (value, runSource, explainSource string) {
	for _, m := range routes {
		if v := pick(m.Route); v != "" {
			return v, RouteSourceLabel(m.Index, m.Route), RouteExplainLabel(m.Index, m.Route)
		}
	}
	return "", "", ""
}

func parseRunDuration(value, field string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", field, value, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("invalid %s %q: duration must not be negative", field, value)
	}
	return d, nil
}

type WatchSettings struct {
	Interval      time.Duration
	Who           string
	Authors       []string
	Routes        []RouteConfig
	Debounce      time.Duration
	MaxJobs       int
	JobTimeout    time.Duration
	MaxRetries    int
	MaxRetriesSet bool
	WaitForChecks bool
	FollowUp      bool
	PerHour       int
	PerDay        int
	TokensPerDay  int64
	KeepDays      int
	Logs          LogSettings
}

const DefaultWatchMaxRetries = 3

func DefaultWatchAuthors() []string { return []string{"OWNER", "MEMBER", "COLLABORATOR"} }

func ResolveWatch(cfg Config) (WatchSettings, error) {
	defaultMaxJobs := cfg.Concurrency
	if defaultMaxJobs <= 0 {
		defaultMaxJobs = 2
	}
	settings := WatchSettings{
		Interval:      2 * time.Minute,
		Who:           "mine",
		Authors:       DefaultWatchAuthors(),
		Routes:        EffectiveRoutes(cfg),
		Debounce:      5 * time.Minute,
		MaxJobs:       defaultMaxJobs,
		JobTimeout:    45 * time.Minute,
		MaxRetries:    DefaultWatchMaxRetries,
		WaitForChecks: true,
		FollowUp:      true,
		PerHour:       3,
		PerDay:        20,
		KeepDays:      14,
	}
	var err error
	if cfg.Watch.Interval != "" {
		if settings.Interval, err = parseRunDuration(cfg.Watch.Interval, "watch.interval"); err != nil || settings.Interval <= 0 {
			return settings, fmt.Errorf("invalid watch.interval %q", cfg.Watch.Interval)
		}
	}
	if cfg.Watch.Who != "" {
		settings.Who = cfg.Watch.Who
	}
	if settings.Who != "mine" && settings.Who != "requested" && settings.Who != "all" {
		return settings, fmt.Errorf("invalid watch.who %q", settings.Who)
	}
	if cfg.Watch.Authors != nil {
		settings.Authors = make([]string, 0, len(cfg.Watch.Authors))
		for _, a := range cfg.Watch.Authors {
			if a != strings.TrimSpace(a) || !IsGitHubAuthorRole(a) {
				// Treat a malformed list as deny-all, not the default allow list.
				settings.Authors = settings.Authors[:0]
				break
			}
			settings.Authors = append(settings.Authors, strings.ToUpper(a))
		}
	}
	if cfg.Watch.Debounce != "" {
		if settings.Debounce, err = parseRunDuration(cfg.Watch.Debounce, "watch.debounce"); err != nil {
			return settings, err
		}
	}
	if cfg.Watch.MaxJobs != 0 {
		if cfg.Watch.MaxJobs < 0 {
			return settings, fmt.Errorf("invalid watch.max_jobs %d", cfg.Watch.MaxJobs)
		}
		settings.MaxJobs = cfg.Watch.MaxJobs
	}
	if cfg.Watch.WaitForChecks != nil {
		settings.WaitForChecks = *cfg.Watch.WaitForChecks
	}
	if cfg.Watch.FollowUp != nil {
		settings.FollowUp = *cfg.Watch.FollowUp
	}
	if cfg.Watch.JobTimeout != "" {
		if settings.JobTimeout, err = parseRunDuration(cfg.Watch.JobTimeout, "watch.job_timeout"); err != nil || settings.JobTimeout <= 0 {
			return settings, fmt.Errorf("invalid watch.job_timeout %q", cfg.Watch.JobTimeout)
		}
	}
	if cfg.Watch.MaxRetries != nil {
		if *cfg.Watch.MaxRetries < 0 {
			return settings, fmt.Errorf("invalid watch.max_retries %d", *cfg.Watch.MaxRetries)
		}
		settings.MaxRetries = *cfg.Watch.MaxRetries
		settings.MaxRetriesSet = true
	}
	if cfg.Watch.Limits.PerHour != 0 {
		if cfg.Watch.Limits.PerHour < 0 {
			return settings, fmt.Errorf("invalid watch.limits.per_hour %d", cfg.Watch.Limits.PerHour)
		}
		settings.PerHour = cfg.Watch.Limits.PerHour
	}
	if cfg.Watch.Limits.PerDay != 0 {
		if cfg.Watch.Limits.PerDay < 0 {
			return settings, fmt.Errorf("invalid watch.limits.per_day %d", cfg.Watch.Limits.PerDay)
		}
		settings.PerDay = cfg.Watch.Limits.PerDay
	}
	if cfg.Watch.Limits.TokensPerDay != 0 {
		if cfg.Watch.Limits.TokensPerDay < 0 {
			return settings, fmt.Errorf("invalid watch.limits.tokens_per_day %d", cfg.Watch.Limits.TokensPerDay)
		}
		settings.TokensPerDay = cfg.Watch.Limits.TokensPerDay
	}
	logs, err := ResolveLogs(cfg)
	if err != nil {
		return settings, err
	}
	settings.KeepDays = logs.KeepDays
	settings.Logs = logs
	return settings, nil
}
