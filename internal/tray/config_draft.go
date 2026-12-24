package tray

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

// An unset option can have the same selected segment as an explicit value.
// Returning to the initial segment also restores the original provenance.
func draftChoice(original string, choices []string, selected int) string {
	if selected == indexOfStr(choices, original) {
		return original
	}
	return choices[max(0, min(selected, len(choices)-1))]
}

// Returning to the highlighted preset restores an inherited value or the
// original spelling of an equivalent duration, rather than pinning the label.
func (m *Model) stagePresetEdit(input *string, original, fallback string) {
	selected := original
	if strings.TrimSpace(selected) == "" {
		selected = fallback
	}
	if choiceValuesEqual(*input, selected) {
		*input = original
	}
	m.stageConfigEdit()
}

func (f *configForm) swapRoutes(i, j int) {
	f.Routes[i], f.Routes[j] = f.Routes[j], f.Routes[i]
	f.routeOriginalNames[i], f.routeOriginalNames[j] = f.routeOriginalNames[j], f.routeOriginalNames[i]
}

func draftText(original, input string) string {
	if input == original {
		return original
	}
	return strings.TrimSpace(input)
}

func equalBoolPtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func draftRepos(base, edited []store.RepoConfig) []store.RepoConfig {
	out := store.CloneRepos(edited)
	if slices.EqualFunc(base, edited, store.EqualRepoConfig) {
		return out
	}
	// Repair may combine fields from several rows or rename a repository.
	// Preserve selected literals rather than choosing an arbitrary source row
	// by name, and trim new input.
	names := make(map[string]bool, len(base))
	timeouts, idleTimeouts := make(map[string]bool, len(base)), make(map[string]bool, len(base))
	for _, repo := range base {
		names[repo.Name] = true
		timeouts[repo.Timeout] = true
		idleTimeouts[repo.IdleTimeout] = true
	}
	for i, repo := range out {
		if !names[repo.Name] {
			out[i].Name = strings.TrimSpace(repo.Name)
		}
		if !timeouts[repo.Timeout] {
			out[i].Timeout = strings.TrimSpace(repo.Timeout)
		}
		if !idleTimeouts[repo.IdleTimeout] {
			out[i].IdleTimeout = strings.TrimSpace(repo.IdleTimeout)
		}
	}
	return out
}

// Omitted and empty matchers both mean "all". Compare copies so a draft
// can return to its saved state without normalizing the original config.
func equalDraftRoute(a, b store.RouteConfig) bool {
	return store.EqualRouteConfig(a, b)
}

// Compute the change set from the same candidate that Apply will send. Do not
// journal UI events: a later edit can undo just one of several staged changes.
// Order-sensitive lists such as routes are one setting; repositories have
// stable names, so moving a row does not attribute edits to another repository.
func (f configForm) changedFields(base store.Config) ([]string, error) {
	next, err := f.toConfig(base)
	if err != nil {
		return nil, err
	}
	var fields []string
	add := func(key string, changed bool) {
		if changed {
			fields = append(fields, key)
		}
	}
	add("model", base.Model != next.Model)
	add("effort", base.Effort != next.Effort)
	add("language", base.Language != next.Language)
	add("plan", base.Plan != next.Plan)
	add("intensity", base.Intensity != next.Intensity)
	add("concurrency", base.Concurrency != next.Concurrency)
	add("worker_concurrency", base.WorkerConcurrency != next.WorkerConcurrency)
	add("idle_timeout", base.IdleTimeout != next.IdleTimeout)
	add("timeout", base.Timeout != next.Timeout)
	add("max_lines", base.MaxLines != next.MaxLines)
	add("inline_min_severity", base.InlineMinSeverity != next.InlineMinSeverity)
	add("models", !maps.Equal(base.Models, next.Models))
	add("pools", !maps.EqualFunc(base.Pools, next.Pools, func(a, b store.PoolConfig) bool { return reflect.DeepEqual(a, b) }))
	add("routes", !slices.EqualFunc(base.Routes, next.Routes, equalDraftRoute))
	add("providers", !slices.Equal(base.Providers, next.Providers))
	add("people", !slices.Equal(base.People, next.People))
	if !slices.EqualFunc(base.Repos, next.Repos, store.EqualRepoConfig) {
		fields = append(fields, changedRepoFields(base.Repos, next.Repos)...)
	}
	a, b := base.Watch, next.Watch
	add("watch.interval", a.Interval != b.Interval)
	add("watch.who", a.Who != b.Who)
	add("watch.authors", !reflect.DeepEqual(a.Authors, b.Authors))
	add("watch.owners", !slices.Equal(a.Owners, b.Owners))
	add("watch.debounce", a.Debounce != b.Debounce)
	add("watch.job_timeout", a.JobTimeout != b.JobTimeout)
	add("watch.max_retries", !reflect.DeepEqual(a.MaxRetries, b.MaxRetries))
	add("watch.auto_post", a.AutoPost != b.AutoPost)
	add("watch.wait_for_checks", !reflect.DeepEqual(a.WaitForChecks, b.WaitForChecks))
	add("watch.limits.per_hour", a.Limits.PerHour != b.Limits.PerHour)
	add("watch.limits.per_day", a.Limits.PerDay != b.Limits.PerDay)
	add("watch.limits.tokens_per_day", a.Limits.TokensPerDay != b.Limits.TokensPerDay)
	add("logs.keep_days", base.Logs.KeepDays != next.Logs.KeepDays)
	add("labels.approved", base.Labels.Approved != next.Labels.Approved)
	add("labels.changes_requested", base.Labels.ChangesRequested != next.Labels.ChangesRequested)
	add("labels.needs_decision", base.Labels.NeedsDecision != next.Labels.NeedsDecision)
	add("labels.re_review", base.Labels.ReReview != next.Labels.ReReview)
	add("labels.reviewer", base.Labels.Reviewer != next.Labels.Reviewer)
	slices.Sort(fields)
	return slices.Compact(fields), nil
}

// A trailing empty field separates a dotted repository name such as org/app.model
// from the model field of org/app in the draft summary.
func repoRowChangeKey(name string) string {
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 && (dot == len(name)-1 || isRepoField(name[dot+1:])) {
		return "repos." + name + "."
	}
	return "repos." + name
}

func isRepoField(part string) bool {
	switch part {
	case "name", "watch", "model", "effort", "intensity", "plan", "timeout", "idle_timeout", "max_lines", "inline_min_severity", "language", "tokens_per_day", "auto_post", "generated_globs":
		return true
	}
	return false
}

func changedRepoFields(before, after []store.RepoConfig) []string {
	index := make(map[string]int, len(before))
	for i, repo := range before {
		key := store.RepoKey(repo.Name)
		if _, duplicate := index[key]; duplicate || key == "" {
			return []string{"repos"} // do not hide an invalid or ambiguous edit
		}
		index[key] = i
	}
	var fields []string
	last := -1
	for _, repo := range after {
		key := store.RepoKey(repo.Name)
		prefix := "repos." + key
		i, exists := index[key]
		if !exists {
			fields = append(fields, repoRowChangeKey(key))
			continue
		}
		delete(index, key)
		if i < last {
			fields = append(fields, "repos.order")
		}
		last = i
		old := before[i]
		if old.Name != repo.Name {
			fields = append(fields, prefix+".name")
		}
		if old.Watch != repo.Watch || old.WatchMode != repo.WatchMode {
			fields = append(fields, prefix+".watch")
		}
		if old.Model != repo.Model {
			fields = append(fields, prefix+".model")
		}
		if old.Effort != repo.Effort {
			fields = append(fields, prefix+".effort")
		}
		if old.Intensity != repo.Intensity {
			fields = append(fields, prefix+".intensity")
		}
		if old.Plan != repo.Plan {
			fields = append(fields, prefix+".plan")
		}
		if old.Timeout != repo.Timeout {
			fields = append(fields, prefix+".timeout")
		}
		if old.IdleTimeout != repo.IdleTimeout {
			fields = append(fields, prefix+".idle_timeout")
		}
		if old.MaxLines != repo.MaxLines {
			fields = append(fields, prefix+".max_lines")
		}
		if old.InlineMinSeverity != repo.InlineMinSeverity {
			fields = append(fields, prefix+".inline_min_severity")
		}
		if old.Language != repo.Language {
			fields = append(fields, prefix+".language")
		}
		if old.TokensPerDay != repo.TokensPerDay {
			fields = append(fields, prefix+".tokens_per_day")
		}
		if !equalBoolPtr(old.AutoPost, repo.AutoPost) {
			fields = append(fields, prefix+".auto_post")
		}
		if !slices.Equal(old.GeneratedGlobs, repo.GeneratedGlobs) {
			fields = append(fields, prefix+".generated_globs")
		}
	}
	for key := range index {
		fields = append(fields, repoRowChangeKey(key))
	}
	return fields
}

func (f *configForm) adoptAddedProviders(before, saved []store.ProviderConfig) {
	if len(saved) <= len(before) {
		return
	}
	seen := make(map[string]bool, len(before)+len(f.Providers))
	for _, providers := range [][]store.ProviderConfig{before, f.Providers} {
		for _, provider := range providers {
			seen[provider.Name] = true
		}
	}
	for _, provider := range saved {
		if !seen[provider.Name] {
			f.Providers = append(f.Providers, provider)
		}
	}
}
