package store

import (
	"fmt"
	"time"
)

type RunFlags struct {
	Model   string
	Effort  string
	Timeout string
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

	var modelSettings ModelSettings
	if cfg.Models != nil {
		modelSettings = cfg.Models[settings.Model]
	}
	settings.Effort = firstRunString(flags.Effort, repoEffort(repo), personEffort(person), modelSettings.Effort, cfg.Effort)

	idleValue := cfg.IdleTimeout
	idleField := "idle_timeout"
	if modelSettings.IdleTimeout != "" {
		idleValue = modelSettings.IdleTimeout
		idleField = fmt.Sprintf("models[%q].idle_timeout", settings.Model)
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
