package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// ConfigVersion describes the on-disk format, independently of the revision
// used for optimistic locking and the service API version.
const ConfigVersion = 1

// ConfigFileVersion returns zero only for an unversioned document. Explicit
// null, zero, unsupported values, or duplicate config_version keys are rejected.
func ConfigFileVersion(data []byte) (int, error) {
	if !json.Valid(data) {
		var sink any
		return 0, json.Unmarshal(data, &sink)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	if tok == nil {
		return 0, nil
	}
	if tok != json.Delim('{') {
		var obj map[string]json.RawMessage
		return 0, json.Unmarshal(data, &obj)
	}
	seen := false
	var versionRaw []byte
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return 0, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return 0, fmt.Errorf("%w: invalid config object key", ErrInvalidConfig)
		}
		var rawVal json.RawMessage
		if err := dec.Decode(&rawVal); err != nil {
			return 0, err
		}
		if strings.EqualFold(key, "config_version") {
			if seen {
				return 0, fmt.Errorf("%w: duplicate config_version field", ErrInvalidConfig)
			}
			seen = true
			versionRaw = bytes.TrimSpace(rawVal)
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, err
	}
	if !seen {
		return 0, nil
	}
	if string(versionRaw) != strconv.Itoa(ConfigVersion) {
		return 0, fmt.Errorf("%w: unsupported config_version (expected %d)", ErrInvalidConfig, ConfigVersion)
	}
	return ConfigVersion, nil
}

// Keep the API's full Config representation intact. On disk only omit
// fields with known defaults. Empty model entries, explicit false overrides,
// max_retries: 0 and durations such as "0s" all carry distinct meanings.
func encodeConfigFile(cfg Config) ([]byte, error) {
	if cfg.Watch.Who != "" || cfg.Watch.Authors != nil {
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

var testAfterLegacyBackup func()

func sameFilePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	if aerr == nil && berr == nil && os.SameFile(ai, bi) {
		return true
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil && errB == nil {
		if runtime.GOOS == "windows" {
			return strings.EqualFold(filepath.Clean(absA), filepath.Clean(absB))
		}
		return filepath.Clean(absA) == filepath.Clean(absB)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func backupLegacyConfig(path, target string, raw []byte, revision string) error {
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
	if sameFilePath(name, target) {
		return fmt.Errorf("%w: refusing to overwrite legacy backup %s through %s; copy the backup before saving", ErrInvalidConfig, name, path)
	}
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		if info, statErr := os.Lstat(name); statErr == nil && info.Mode().IsRegular() {
			if prev, readErr := os.ReadFile(name); readErr == nil && bytes.Equal(prev, raw) {
				if testAfterLegacyBackup != nil {
					testAfterLegacyBackup()
				}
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
	if testAfterLegacyBackup != nil {
		testAfterLegacyBackup()
	}
	return nil
}
