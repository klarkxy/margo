package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
)

// ConfigVersion describes the on-disk format, independently of the revision
// used for optimistic locking and the service API version.
const ConfigVersion = 1

// ConfigFileVersion returns zero only for an unversioned document. In
// particular an explicit null or zero must never select legacy defaults.
func ConfigFileVersion(data []byte) (int, error) {
	var h struct {
		Version json.RawMessage `json:"config_version"`
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return 0, err
	}
	if h.Version == nil {
		return 0, nil
	}
	if string(h.Version) != strconv.Itoa(ConfigVersion) {
		return 0, fmt.Errorf("%w: unsupported config_version (expected %d)", ErrInvalidConfig, ConfigVersion)
	}
	return ConfigVersion, nil
}

// Keep the API's full Config representation intact. On disk only omit
// fields with known defaults. Empty model entries, explicit false overrides,
// max_retries: 0 and durations such as "0s" all carry distinct meanings.
func encodeConfigFile(cfg Config) ([]byte, error) {
	if cfg.Watch.Who != "" || cfg.Watch.Authors != nil {
		// A stop-only write can preserve malformed legacy selectors for
		// repair. Never turn them into valid rules as a side effect.
		if len(ConfigIssues(cfg)) != 0 {
			return encodeConfigData(configOnDisk{Config: &cfg, ModelSelectionsMigrated: true})
		}
		cfg.Routes = EffectiveRoutes(cfg)
		cfg.Watch.Who, cfg.Watch.Authors = "", nil
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	doc["config_version"] = ConfigVersion
	defaults := DefaultConfig()
	if cfg.Model == "" {
		delete(doc, "model")
	}
	if cfg.Effort == "" {
		delete(doc, "effort")
	}
	if cfg.Language == "" || cfg.Language == defaults.Language {
		delete(doc, "language")
	}
	if cfg.Concurrency == 0 || cfg.Concurrency == defaults.Concurrency {
		delete(doc, "concurrency")
	}
	if cfg.Plan == "" || cfg.Plan == defaults.Plan {
		delete(doc, "plan")
	}
	if len(cfg.Routes) == 0 {
		doc["routes"] = []RouteConfig{}
	}
	for i, row := range configRawArray(doc["repos"]) {
		repo := configRawObject(row)
		delete(repo, "watch")
		if mode := cfg.Repos[i].EffectiveWatchMode(); mode != "" {
			repo["watch_mode"] = mode
		}
	}
	for _, row := range configRawArray(doc["providers"]) {
		p := configRawObject(row)
		for _, field := range []string{"api_key_env", "protocol"} {
			if p[field] == "" {
				delete(p, field)
			}
		}
	}
	watch := configRawObject(doc["watch"])
	delete(watch, "max_jobs")
	for _, field := range []string{"interval", "debounce", "job_timeout"} {
		if watch[field] == "" {
			delete(watch, field)
		}
	}
	if !cfg.Watch.AutoPost {
		delete(watch, "auto_post")
	}
	limits := configRawObject(watch["limits"])
	for _, field := range []string{"per_hour", "per_day"} {
		if limits[field] == json.Number("0") {
			delete(limits, field)
		}
	}
	if len(limits) == 0 {
		delete(watch, "limits")
	}
	if cfg.Logs.KeepDays == 0 {
		delete(configRawObject(doc["logs"]), "keep_days")
	}
	for _, field := range []string{"watch", "logs", "labels", "github"} {
		if len(configRawObject(doc[field])) == 0 {
			delete(doc, field)
		}
	}
	return encodeConfigData(doc)
}

// ConfigBackupPath is deterministic for the same bytes. Retrying a failed
// replacement never overwrites an existing backup.
func ConfigBackupPath(path, revision string) string {
	return path + ".pre-v" + strconv.Itoa(ConfigVersion) + "." + revision + ".bak"
}

func backupLegacyConfig(path string, raw []byte, revision string) error {
	version, err := ConfigFileVersion(raw)
	if errors.Is(err, ErrInvalidConfig) {
		return err
	}
	// Existing repair paths can replace malformed JSON at its exact
	// revision. Preserve those bytes too, even when the header is unreadable.
	if version == ConfigVersion {
		return nil
	}
	name := ConfigBackupPath(path, revision)
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		if info, statErr := os.Lstat(name); statErr == nil && info.Mode().IsRegular() {
			if prev, readErr := os.ReadFile(name); readErr == nil && bytes.Equal(prev, raw) {
				return nil
			}
		}
		return fmt.Errorf("existing configuration backup does not match %s", name)
	}
	if err != nil {
		return fmt.Errorf("back up configuration: %w", err)
	}
	if _, err = file.Write(raw); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("back up configuration: %w", err)
	}
	return nil
}
