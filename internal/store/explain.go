package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

type ExplainScope struct {
	Repo        *RepoConfig
	RepoIndex   int
	Person      *PersonConfig
	PersonIndex int
	Flags       RunFlags
}

type EffectiveSetting struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Source   string `json:"source"`
	Explicit string `json:"explicit,omitempty"`
	Note     string `json:"note,omitempty"`
}

func ExplainConfig(cfg Config, scope ExplainScope) ([]EffectiveSetting, error) {
	repo := scope.Repo
	person := scope.Person
	flags := scope.Flags
	repoSource := ""
	if repo != nil {
		label := repo.Name
		if label == "" {
			label = repo.Path
		}
		repoSource = fmt.Sprintf("repos[%d] (%s)", scope.RepoIndex, label)
	}
	personSource := ""
	if person != nil {
		personSource = fmt.Sprintf("people[%d] (%s)", scope.PersonIndex, person.Login)
	}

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

	// model, following ResolveRun precedence.
	run, runErr := ResolveRun(cfg, repo, person, flags)
	model := run.Model
	modelSource := "config"
	modelExplicit := cfg.Model
	switch {
	case flags.Model != "":
		modelSource, modelExplicit = "flag", flags.Model
	case repo != nil && repo.Model != "":
		modelSource, modelExplicit = repoSource, repo.Model
	case person != nil && person.Model != "":
		modelSource, modelExplicit = personSource, person.Model
	case cfg.Model == "":
		model, modelSource, modelExplicit = "", "default", ""
	}
	add("model", model, modelSource, modelExplicit)
	if runErr != nil && model == "" {
		out[len(out)-1].Value = "(unconfigured)"
	}

	var modelSettings ModelSettings
	if cfg.Models != nil && model != "" {
		modelSettings = cfg.Models[model]
	}

	// effort: flag > repo > person > models[id] > config.
	effort, effortSource, effortExplicit := "", "default", ""
	switch {
	case flags.Effort != "":
		effort, effortSource, effortExplicit = flags.Effort, "flag", flags.Effort
	case repo != nil && repo.Effort != "":
		effort, effortSource, effortExplicit = repo.Effort, repoSource, repo.Effort
	case person != nil && person.Effort != "":
		effort, effortSource, effortExplicit = person.Effort, personSource, person.Effort
	case modelSettings.Effort != "":
		effort, effortSource, effortExplicit = modelSettings.Effort, fmt.Sprintf("models[%q]", model), modelSettings.Effort
	case cfg.Effort != "":
		effort, effortSource, effortExplicit = cfg.Effort, "config", cfg.Effort
	}
	add("effort", effort, effortSource, effortExplicit)

	// plan: flag > config > survey.
	plan, planSource, planExplicit := "survey", "default", ""
	switch {
	case flags.Plan != "":
		plan, planSource, planExplicit = flags.Plan, "flag", flags.Plan
	case cfg.Plan != "":
		plan, planSource, planExplicit = cfg.Plan, "config", cfg.Plan
	}
	add("plan", plan, planSource, planExplicit)

	// intensity: flag > config > light.
	intensity, intensitySource, intensityExplicit := IntensityLight, "default", ""
	switch {
	case flags.Intensity != "":
		intensity, intensitySource, intensityExplicit = flags.Intensity, "flag", flags.Intensity
	case cfg.Intensity != "":
		intensity, intensitySource, intensityExplicit = cfg.Intensity, "config", cfg.Intensity
	}
	add("intensity", intensity, intensitySource, intensityExplicit)

	// concurrency: config > 2.
	concurrency, concSource, concExplicit := 2, "default", ""
	if cfg.Concurrency > 0 {
		concurrency, concSource, concExplicit = cfg.Concurrency, "config", fmt.Sprintf("%d", cfg.Concurrency)
	}
	add("concurrency", fmt.Sprintf("%d", concurrency), concSource, concExplicit)

	// process_priority: config > low.
	priority, prioSource, prioExplicit := "low", "default", ""
	if cfg.ProcessPriority != "" {
		priority, prioSource, prioExplicit = cfg.ProcessPriority, "config", cfg.ProcessPriority
	}
	add("process_priority", priority, prioSource, prioExplicit)

	// timeout: flag > config > 0 (no limit).
	timeout, timeoutSource, timeoutExplicit := time.Duration(0), "default", ""
	if flags.Timeout != "" {
		timeout, timeoutSource, timeoutExplicit = run.Timeout, "flag", flags.Timeout
	} else if cfg.Timeout != "" {
		timeout, timeoutSource, timeoutExplicit = run.Timeout, "config", cfg.Timeout
	}
	add("timeout", duration(timeout, "no limit"), timeoutSource, timeoutExplicit)

	// idle_timeout: models[id] > config > 2m.
	idle, idleSource, idleExplicit := 2*time.Minute, "default", ""
	switch {
	case modelSettings.IdleTimeout != "":
		idle, idleSource, idleExplicit = run.IdleTimeout, fmt.Sprintf("models[%q]", model), modelSettings.IdleTimeout
	case cfg.IdleTimeout != "":
		idle, idleSource, idleExplicit = run.IdleTimeout, "config", cfg.IdleTimeout
	}
	add("idle_timeout", duration(idle, "no limit"), idleSource, idleExplicit)

	// language: config > zh.
	language, langSource, langExplicit := "zh", "default", ""
	if cfg.Language != "" {
		language, langSource, langExplicit = cfg.Language, "config", cfg.Language
	}
	add("language", language, langSource, langExplicit)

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
	wadd("watch.auto_post", fmt.Sprintf("%t", cfg.Watch.AutoPost), cfg.Watch.AutoPost, fmt.Sprintf("%t", cfg.Watch.AutoPost))
	wadd("watch.limits.per_hour", fmt.Sprintf("%d", watch.PerHour), cfg.Watch.Limits.PerHour != 0, fmt.Sprintf("%d", cfg.Watch.Limits.PerHour))
	wadd("watch.limits.per_day", fmt.Sprintf("%d", watch.PerDay), cfg.Watch.Limits.PerDay != 0, fmt.Sprintf("%d", cfg.Watch.Limits.PerDay))
	wadd("logs.keep_days", fmt.Sprintf("%d", watch.KeepDays), cfg.Logs.KeepDays != 0, fmt.Sprintf("%d", cfg.Logs.KeepDays))
	return out, nil
}

type UnknownKey struct {
	Path       string `json:"path"`
	Suggestion string `json:"suggestion,omitempty"`
}

var configType = reflect.TypeOf(configOnDisk{})

// UnknownConfigKeys walks raw config JSON against the json tags of Config and
// reports keys that decoding would silently ignore. Suggestions name the
// closest known key at the same level within edit distance 2.
func UnknownConfigKeys(data []byte) ([]UnknownKey, error) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	var out []UnknownKey
	walkUnknownKeys(raw, configType, "", &out)
	return out, nil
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
