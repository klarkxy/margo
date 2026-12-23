package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ExplainScope struct {
	Repo              *RepoConfig
	RepoIndex         int
	Person            *PersonConfig
	PersonIndex       int
	RepoName          string
	RepoPath          string
	Author            string
	AuthorAssociation string
	Flags             RunFlags
}

type EffectiveSetting struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Source   string `json:"source"`
	Explicit string `json:"explicit,omitempty"`
	Note     string `json:"note,omitempty"`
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

	runScope := RunScope{
		Repo:              scope.Repo,
		RepoIndex:         scope.RepoIndex,
		Person:            scope.Person,
		PersonIndex:       scope.PersonIndex,
		RepoName:          scope.RepoName,
		RepoPath:          scope.RepoPath,
		Author:            scope.Author,
		AuthorAssociation: scope.AuthorAssociation,
		Flags:             scope.Flags,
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

	priority, prioSource, prioExplicit := "low", "default", ""
	if cfg.ProcessPriority != "" {
		priority, prioSource, prioExplicit = cfg.ProcessPriority, "config", cfg.ProcessPriority
	}
	add("process_priority", priority, prioSource, prioExplicit)
	for _, setting := range []struct{ key, value, fallback string }{
		{"snapshot_backend", cfg.SnapshotBackend, "worktree"},
		{"layerfs.command", cfg.LayerFS.Command, "layerfs"},
		{"layerfs.wsl_distro", cfg.LayerFS.WSLDistro, "(default)"},
		{"layerfs.sync_timeout", cfg.LayerFS.SyncTimeout, "60s"},
		{"layerfs.call_timeout", cfg.LayerFS.CallTimeout, "15s"},
	} {
		if setting.value == "" {
			add(setting.key, setting.fallback, "default", "")
		} else {
			add(setting.key, setting.value, "config", setting.value)
		}
	}

	add("timeout", duration(run.Timeout, "no limit"), run.TimeoutSource, run.TimeoutExplicit)
	add("idle_timeout", duration(run.IdleTimeout, "no limit"), run.IdleSource, run.IdleExplicit)

	maxLines := "unlimited"
	if run.MaxLines > 0 {
		maxLines = strconv.Itoa(run.MaxLines)
	}
	add("max_lines", maxLines, run.MaxLinesSource, run.MaxLinesExplicit)
	add("inline_min_severity", run.InlineMinSeverity, run.InlineMinSeveritySource, run.InlineMinSeverityExplicit)

	globs := GeneratedGlobsFor(cfg, scope.Repo)
	globsVal := "(none)"
	globsSrc := "default"
	globsExplicit := ""
	if len(globs) > 0 {
		globsVal = strings.Join(globs, ", ")
		globsExplicit = globsVal
		hasGlobal := len(GeneratedGlobsFor(cfg, nil)) > 0
		hasRepo := scope.Repo != nil && len(GeneratedGlobsFor(Config{}, scope.Repo)) > 0
		switch {
		case hasGlobal && hasRepo:
			globsSrc = "config+repo"
		case hasRepo:
			globsSrc = "repo"
		default:
			globsSrc = "config"
		}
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
	if scope.RepoName != "" {
		ids := RepoIndices(cfg, scope.RepoName)
		add("repo.indices", fmt.Sprint(ids), "repos", "")
		mode, source := RepoWatchInherit, "default"
		switch len(ids) {
		case 0:
		case 1:
			repo := cfg.Repos[ids[0]]
			mode = repo.EffectiveWatchMode()
			field := "watch_mode"
			if strings.TrimSpace(repo.WatchMode) == "" {
				field = "watch (legacy)"
			}
			source = fmt.Sprintf("repos[%d].%s", ids[0], field)
		default:
			mode = "config_conflict"
			source = "repos"
		}
		add("repo.watch_mode", mode, source, "")
		if mode == RepoWatchInherit {
			add("repo.discovery", "须由服务确认发现结果", "offline", "")
		}
		if len(ids) == 1 && cfg.Repos[ids[0]].TokensPerDay > 0 {
			limit := strconv.FormatInt(cfg.Repos[ids[0]].TokensPerDay, 10)
			add("repo.tokens_per_day", limit, fmt.Sprintf("repos[%d].tokens_per_day", ids[0]), limit)
		} else {
			add("repo.tokens_per_day", "unlimited", "default", "")
		}
		if len(ids) == 1 && cfg.Repos[ids[0]].AutoPost != nil {
			v := strconv.FormatBool(*cfg.Repos[ids[0]].AutoPost)
			add("repo.auto_post", v, fmt.Sprintf("repos[%d].auto_post", ids[0]), v)
		} else {
			src := "default"
			if cfg.Watch.AutoPost {
				src = "watch.auto_post"
			}
			add("repo.auto_post", strconv.FormatBool(cfg.Watch.AutoPost), src, "")
		}
	}
	wadd("watch.who", watch.Who, cfg.Watch.Who != "", cfg.Watch.Who)
	wadd("watch.authors", strings.Join(watch.Authors, ","), cfg.Watch.Authors != nil, strings.Join(cfg.Watch.Authors, ","))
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
	waitExplicit := ""
	if cfg.Watch.WaitForChecks != nil {
		waitExplicit = fmt.Sprintf("%t", *cfg.Watch.WaitForChecks)
	}
	wadd("watch.wait_for_checks", fmt.Sprintf("%t", watch.WaitForChecks), cfg.Watch.WaitForChecks != nil, waitExplicit)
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
	NoticeLegacyPathOnlyRepo = "legacy_path_only_repo"
	NoticeRoutePathPattern   = "route_path_pattern"
	NoticeInvalidRepoPattern = "invalid_repo_pattern"
)

func LegacyConfigNotices(data []byte) ([]ConfigNotice, error) {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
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
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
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
