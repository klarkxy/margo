package assistant

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

func cloneConfig(cfg store.Config) store.Config {
	data, err := json.Marshal(cfg)
	if err != nil {
		return cfg
	}
	var out store.Config
	if err := json.Unmarshal(data, &out); err != nil {
		return cfg
	}
	return out
}

func affectsScope(base, next store.Config) bool {
	return !slices.Equal(base.Watch.Owners, next.Watch.Owners) ||
		base.Watch.IncludeForks != next.Watch.IncludeForks ||
		base.Watch.AutoPost != next.Watch.AutoPost ||
		!reflect.DeepEqual(base.Repos, next.Repos) ||
		!reflect.DeepEqual(store.EffectiveRoutes(base), store.EffectiveRoutes(next)) ||
		store.AutoPostMayExpand(base, next)
}

func fmtStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func fmtInt(v int, def string) string {
	if v == 0 {
		return def
	}
	return strconv.Itoa(v)
}

func fmtInt64(v int64, def string) string {
	if v == 0 {
		return def
	}
	return strconv.FormatInt(v, 10)
}

func fmtIntPtr(v *int, def string) string {
	if v == nil {
		return def
	}
	return strconv.Itoa(*v)
}

func fmtBool(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func fmtBoolPtr(v *bool, def string) string {
	if v == nil {
		return def
	}
	return fmtBool(*v)
}

func fmtSlice(v []string) string {
	if len(v) == 0 {
		return "(none)"
	}
	return strings.Join(v, ", ")
}

// diffConfigs produces concise human-readable field diffs between two configs.
func diffConfigs(a, b store.Config) []FieldChange {
	var out []FieldChange
	add := func(field, before, after string) {
		if before != after {
			out = append(out, FieldChange{Field: field, Before: before, After: after})
		}
	}

	add("model", fmtStr(a.Model, "(unset)"), fmtStr(b.Model, "(unset)"))
	add("effort", fmtStr(a.Effort, "(default)"), fmtStr(b.Effort, "(default)"))
	add("intensity", fmtStr(a.Intensity, "light"), fmtStr(b.Intensity, "light"))
	add("plan", fmtStr(a.Plan, "survey"), fmtStr(b.Plan, "survey"))
	add("language", fmtStr(a.Language, "zh"), fmtStr(b.Language, "zh"))
	add("concurrency", fmtInt(a.Concurrency, "2"), fmtInt(b.Concurrency, "2"))
	add("worker_concurrency", fmtInt(a.WorkerConcurrency, "auto"), fmtInt(b.WorkerConcurrency, "auto"))
	add("process_priority", fmtStr(a.ProcessPriority, "low"), fmtStr(b.ProcessPriority, "low"))
	add("max_lines", fmtInt(a.MaxLines, "unlimited"), fmtInt(b.MaxLines, "unlimited"))
	add("timeout", fmtStr(a.Timeout, "unlimited"), fmtStr(b.Timeout, "unlimited"))
	add("idle_timeout", fmtStr(a.IdleTimeout, "2m"), fmtStr(b.IdleTimeout, "2m"))
	add("inline_min_severity", fmtStr(a.InlineMinSeverity, store.DefaultInlineMinSeverity), fmtStr(b.InlineMinSeverity, store.DefaultInlineMinSeverity))
	add("conservative_filter", fmtBoolPtr(a.ConservativeFilter, "true"), fmtBoolPtr(b.ConservativeFilter, "true"))
	if !slices.Equal(a.GeneratedGlobs, b.GeneratedGlobs) {
		add("generated_globs", fmtSlice(a.GeneratedGlobs), fmtSlice(b.GeneratedGlobs))
	}
	add("allow_local_magpie", fmtBool(a.AllowLocalMagpie), fmtBool(b.AllowLocalMagpie))

	// Watch
	add("watch.interval", fmtStr(a.Watch.Interval, "2m"), fmtStr(b.Watch.Interval, "2m"))
	add("watch.debounce", fmtStr(a.Watch.Debounce, "5m"), fmtStr(b.Watch.Debounce, "5m"))
	add("watch.job_timeout", fmtStr(a.Watch.JobTimeout, "45m"), fmtStr(b.Watch.JobTimeout, "45m"))
	add("watch.max_retries", fmtIntPtr(a.Watch.MaxRetries, strconv.Itoa(store.DefaultWatchMaxRetries)), fmtIntPtr(b.Watch.MaxRetries, strconv.Itoa(store.DefaultWatchMaxRetries)))
	add("watch.wait_for_checks", fmtBoolPtr(a.Watch.WaitForChecks, "true"), fmtBoolPtr(b.Watch.WaitForChecks, "true"))
	add("watch.followup", fmtBoolPtr(a.Watch.FollowUp, "true"), fmtBoolPtr(b.Watch.FollowUp, "true"))
	add("watch.auto_post", fmtBool(a.Watch.AutoPost), fmtBool(b.Watch.AutoPost))
	add("watch.include_forks", fmtBool(a.Watch.IncludeForks), fmtBool(b.Watch.IncludeForks))
	if !slices.Equal(a.Watch.Owners, b.Watch.Owners) {
		add("watch.owners", fmtSlice(a.Watch.Owners), fmtSlice(b.Watch.Owners))
	}
	add("watch.limits.per_hour", fmtInt(a.Watch.Limits.PerHour, "3"), fmtInt(b.Watch.Limits.PerHour, "3"))
	add("watch.limits.per_day", fmtInt(a.Watch.Limits.PerDay, "20"), fmtInt(b.Watch.Limits.PerDay, "20"))
	add("watch.limits.tokens_per_day", fmtInt64(a.Watch.Limits.TokensPerDay, "unlimited"), fmtInt64(b.Watch.Limits.TokensPerDay, "unlimited"))

	// Labels
	add("labels.approved", fmtStr(a.Labels.Approved, "(none)"), fmtStr(b.Labels.Approved, "(none)"))
	add("labels.changes_requested", fmtStr(a.Labels.ChangesRequested, "(none)"), fmtStr(b.Labels.ChangesRequested, "(none)"))
	add("labels.needs_decision", fmtStr(a.Labels.NeedsDecision, "(none)"), fmtStr(b.Labels.NeedsDecision, "(none)"))
	add("labels.re_review", fmtStr(a.Labels.ReReview, "(none)"), fmtStr(b.Labels.ReReview, "(none)"))
	add("labels.reviewer", fmtStr(a.Labels.Reviewer, "(none)"), fmtStr(b.Labels.Reviewer, "(none)"))

	// Logs & FS
	add("logs.keep_days", fmtInt(a.Logs.KeepDays, strconv.Itoa(store.DefaultLogKeepDays)), fmtInt(b.Logs.KeepDays, strconv.Itoa(store.DefaultLogKeepDays)))
	add("logs.debug", fmtBool(a.Logs.Debug), fmtBool(b.Logs.Debug))
	add("logs.max_debug_runs", fmtInt(a.Logs.MaxDebugRuns, strconv.Itoa(store.DefaultMaxDebugLogRuns)), fmtInt(b.Logs.MaxDebugRuns, strconv.Itoa(store.DefaultMaxDebugLogRuns)))
	add("fs.backend", fmtStr(a.FS.Backend, "(default)"), fmtStr(b.FS.Backend, "(default)"))

	// Repos
	beforeRepos := map[string]store.RepoConfig{}
	afterRepos := map[string]store.RepoConfig{}
	repoKeys := map[string]bool{}
	for _, r := range a.Repos {
		k := store.RepoKey(r.Name)
		beforeRepos[k] = r
		repoKeys[k] = true
	}
	for _, r := range b.Repos {
		k := store.RepoKey(r.Name)
		afterRepos[k] = r
		repoKeys[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(repoKeys)) {
		ra, okA := beforeRepos[k]
		rb, okB := afterRepos[k]
		if okA && okB && store.EqualRepoConfig(ra, rb) {
			continue
		}
		name := k
		if okB && rb.Name != "" {
			name = rb.Name
		} else if okA && ra.Name != "" {
			name = ra.Name
		}
		add("repo:"+name, summarizeRepo(ra, okA), summarizeRepo(rb, okB))
	}

	// Routes
	if !reflect.DeepEqual(a.Routes, b.Routes) {
		add("routes", fmt.Sprintf("%d rule(s)", len(a.Routes)), fmt.Sprintf("%d rule(s)", len(b.Routes)))
	}

	// People
	if !reflect.DeepEqual(a.People, b.People) {
		add("people", fmt.Sprintf("%d person(s)", len(a.People)), fmt.Sprintf("%d person(s)", len(b.People)))
	}

	// Pools
	poolKeys := map[string]bool{}
	for k := range a.Pools {
		poolKeys[k] = true
	}
	for k := range b.Pools {
		poolKeys[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(poolKeys)) {
		pa, okA := a.Pools[k]
		pb, okB := b.Pools[k]
		if okA && okB && reflect.DeepEqual(pa, pb) {
			continue
		}
		add("pool:@"+k, summarizePool(pa, okA), summarizePool(pb, okB))
	}

	// Models
	modelKeys := map[string]bool{}
	for k := range a.Models {
		modelKeys[k] = true
	}
	for k := range b.Models {
		modelKeys[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(modelKeys)) {
		ma, okA := a.Models[k]
		mb, okB := b.Models[k]
		if okA && okB && ma == mb {
			continue
		}
		add("model:"+k, summarizeModelSettings(ma, okA), summarizeModelSettings(mb, okB))
	}

	return out
}

func summarizeRepo(r store.RepoConfig, exists bool) string {
	if !exists {
		return "(none)"
	}
	parts := []string{}
	if m := r.EffectiveWatchMode(); m != "" {
		parts = append(parts, "watch="+m)
	} else {
		parts = append(parts, "watch=follow")
	}
	if r.Model != "" {
		parts = append(parts, "model="+r.Model)
	}
	if r.Effort != "" {
		parts = append(parts, "effort="+r.Effort)
	}
	if r.Intensity != "" {
		parts = append(parts, "intensity="+r.Intensity)
	}
	if r.Plan != "" {
		parts = append(parts, "plan="+r.Plan)
	}
	if r.Timeout != "" {
		parts = append(parts, "timeout="+r.Timeout)
	}
	if r.IdleTimeout != "" {
		parts = append(parts, "idle="+r.IdleTimeout)
	}
	if r.MaxLines > 0 {
		parts = append(parts, fmt.Sprintf("max_lines=%d", r.MaxLines))
	}
	if r.InlineMinSeverity != "" {
		parts = append(parts, "severity="+r.InlineMinSeverity)
	}
	if r.Language != "" {
		parts = append(parts, "lang="+r.Language)
	}
	if r.TokensPerDay > 0 {
		parts = append(parts, fmt.Sprintf("tokens_per_day=%d", r.TokensPerDay))
	}
	if r.AutoPost != nil {
		parts = append(parts, "auto_post="+fmtBool(*r.AutoPost))
	}
	if len(r.GeneratedGlobs) > 0 {
		parts = append(parts, fmt.Sprintf("globs=%d", len(r.GeneratedGlobs)))
	}
	return strings.Join(parts, ", ")
}

func summarizePool(p store.PoolConfig, exists bool) string {
	if !exists {
		return "(removed)"
	}
	strat := p.Strategy
	if strat == "" {
		strat = store.PoolStrategyFailover
	}
	return fmt.Sprintf("%s [%s]", strat, strings.Join(p.Models, ", "))
}

func summarizeModelSettings(m store.ModelSettings, exists bool) string {
	if !exists {
		return "(default)"
	}
	parts := []string{}
	if m.MaxConcurrency > 0 {
		parts = append(parts, fmt.Sprintf("concurrency=%d", m.MaxConcurrency))
	}
	if m.Effort != "" {
		parts = append(parts, "effort="+m.Effort)
	}
	if m.IdleTimeout != "" {
		parts = append(parts, "idle="+m.IdleTimeout)
	}
	if m.Protocol != "" {
		parts = append(parts, "protocol="+m.Protocol)
	}
	if m.ContextWindow > 0 {
		parts = append(parts, fmt.Sprintf("context=%d", m.ContextWindow))
	}
	if m.MaxOutput > 0 {
		parts = append(parts, fmt.Sprintf("max_output=%d", m.MaxOutput))
	}
	if len(parts) == 0 {
		return "(default)"
	}
	return strings.Join(parts, ", ")
}
