package store

import (
	"fmt"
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
}

func ResolveRun(cfg Config, repo *RepoConfig, person *PersonConfig, flags RunFlags) (RunSettings, error) {
	settings := RunSettings{}
	switch {
	case flags.Model != "":
		settings.Model = flags.Model
		settings.ModelSource = "flag"
	case repo != nil && repo.Model != "":
		settings.Model = repo.Model
		label := repo.Name
		if label == "" {
			label = repo.Path
		}
		settings.ModelSource = "repo " + label
	case person != nil && person.Model != "":
		settings.Model = person.Model
		settings.ModelSource = "person " + person.Login
	case cfg.Model != "":
		settings.Model = cfg.Model
		settings.ModelSource = "config"
	default:
		return RunSettings{}, fmt.Errorf("no model configured; run margo models or pass --model")
	}

	modelSettings, modelKey := LookupModelSettings(cfg.Models, settings.Model, bareModelIDForSettings(settings.Model, cfg.Providers))
	settings.Effort = firstRunString(flags.Effort, repoEffort(repo), personEffort(person), modelSettings.Effort, cfg.Effort)

	idleValue := cfg.IdleTimeout
	idleField := "idle_timeout"
	if modelSettings.IdleTimeout != "" {
		idleValue = modelSettings.IdleTimeout
		idleField = fmt.Sprintf("models[%q].idle_timeout", modelKey)
	}
	idle, err := parseRunDuration(idleValue, idleField)
	if err != nil {
		return RunSettings{}, err
	}
	if idle == 0 {
		idle = 2 * time.Minute
	}
	settings.IdleTimeout = idle

	timeoutValue := flags.Timeout
	if timeoutValue == "" {
		timeoutValue = cfg.Timeout
	}
	timeout, err := parseRunDuration(timeoutValue, "timeout")
	if err != nil {
		return RunSettings{}, err
	}
	settings.Timeout = timeout
	return settings, nil
}

func repoEffort(repo *RepoConfig) string {
	if repo == nil {
		return ""
	}
	return repo.Effort
}

func personEffort(person *PersonConfig) string {
	if person == nil {
		return ""
	}
	return person.Effort
}

func firstRunString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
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
	Debounce      time.Duration
	MaxJobs       int
	JobTimeout    time.Duration
	WaitForChecks bool
	PerHour       int
	PerDay        int
	KeepDays      int
	Logs          LogSettings
}

func ResolveWatch(cfg Config) (WatchSettings, error) {
	defaultMaxJobs := cfg.Concurrency
	if defaultMaxJobs <= 0 {
		defaultMaxJobs = 2
	}
	settings := WatchSettings{
		Interval:      2 * time.Minute,
		Who:           "mine",
		Authors:       []string{"OWNER", "MEMBER", "COLLABORATOR"},
		Debounce:      5 * time.Minute,
		MaxJobs:       defaultMaxJobs,
		JobTimeout:    45 * time.Minute,
		WaitForChecks: true,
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
		settings.Authors = append([]string(nil), cfg.Watch.Authors...)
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
	if cfg.Watch.JobTimeout != "" {
		if settings.JobTimeout, err = parseRunDuration(cfg.Watch.JobTimeout, "watch.job_timeout"); err != nil || settings.JobTimeout <= 0 {
			return settings, fmt.Errorf("invalid watch.job_timeout %q", cfg.Watch.JobTimeout)
		}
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
	logs, err := ResolveLogs(cfg)
	if err != nil {
		return settings, err
	}
	settings.KeepDays = logs.KeepDays
	settings.Logs = logs
	return settings, nil
}

func bareModelIDForSettings(selection string, providers []ProviderConfig) string {
	if trimmed, ok := strings.CutPrefix(selection, "//"); ok {
		return trimmed
	}
	prefix, rest, ok := strings.Cut(selection, "/")
	if !ok || prefix == "" || rest == "" {
		return selection
	}
	if prefix == LocalMagpieProviderName && len(providers) == 0 {
		return rest
	}
	for _, p := range providers {
		if p.Name == prefix {
			return rest
		}
	}
	return selection
}
