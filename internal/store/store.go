package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type ProviderConfig struct {
	Name      string `json:"name"`
	Protocol  string `json:"protocol"`
	BaseURL   string `json:"base_url"`
	APIKeyEnv string `json:"api_key_env"`
}

type RepoConfig struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Watch  bool   `json:"watch"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type PersonConfig struct {
	Login  string `json:"login"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

func FindPerson(cfg Config, login string) *PersonConfig {
	for i := range cfg.People {
		if strings.EqualFold(cfg.People[i].Login, login) {
			return &cfg.People[i]
		}
	}
	return nil
}

type WatchConfig struct {
	Interval   string   `json:"interval"`
	Who        string   `json:"who"`
	Authors    []string `json:"authors"`
	Debounce   string   `json:"debounce"`
	MaxJobs    int      `json:"max_jobs"`
	JobTimeout string   `json:"job_timeout"`
	AutoPost   bool     `json:"auto_post"`
	Owners     []string `json:"owners,omitempty"`
	Limits     struct {
		PerHour int `json:"per_hour"`
		PerDay  int `json:"per_day"`
	} `json:"limits"`
}

type LogsConfig struct {
	KeepDays     int  `json:"keep_days"`
	Debug        bool `json:"debug,omitempty"`
	MaxDebugRuns int  `json:"max_debug_runs,omitempty"`
}

type GitHubConfig struct {
	User string `json:"user,omitempty"`
}

type LabelsConfig struct {
	Approved         string `json:"approved,omitempty"`
	ChangesRequested string `json:"changes_requested,omitempty"`
	NeedsDecision    string `json:"needs_decision,omitempty"`
	ReReview         string `json:"re_review,omitempty"`
	Reviewer         string `json:"reviewer,omitempty"`
}

type ModelSettings struct {
	Effort      string `json:"effort,omitempty"`
	IdleTimeout string `json:"idle_timeout,omitempty"`
}

type Config struct {
	Model            string                   `json:"model"`
	Effort           string                   `json:"effort"`
	Language         string                   `json:"language"`
	Concurrency      int                      `json:"concurrency"`
	Plan             string                   `json:"plan"`
	IdleTimeout      string                   `json:"idle_timeout,omitempty"`
	Timeout          string                   `json:"timeout,omitempty"`
	Models           map[string]ModelSettings `json:"models,omitempty"`
	Providers        []ProviderConfig         `json:"providers,omitempty"`
	AllowLocalMagpie bool                     `json:"allow_local_magpie,omitempty"`
	Repos            []RepoConfig             `json:"repos,omitempty"`
	People           []PersonConfig           `json:"people,omitempty"`
	Watch            WatchConfig              `json:"watch,omitempty"`
	Logs             LogsConfig               `json:"logs,omitempty"`
	Labels           LabelsConfig             `json:"labels,omitempty"`
	GitHub           GitHubConfig             `json:"github,omitempty"`
}

func ConfigDir() (string, error) {
	testConfigDir.RLock()
	override := testConfigDir.dir
	testConfigDir.RUnlock()
	if override != "" {
		return override, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "margo"), nil
}

var testConfigDir struct {
	sync.RWMutex
	dir string
}

func SetConfigDirForTest(dir string) func() {
	testConfigDir.Lock()
	previous := testConfigDir.dir
	testConfigDir.dir = dir
	testConfigDir.Unlock()
	return func() {
		testConfigDir.Lock()
		testConfigDir.dir = previous
		testConfigDir.Unlock()
	}
}

var testCacheDir struct {
	sync.RWMutex
	dir string
}

func SetCacheDirForTest(dir string) func() {
	testCacheDir.Lock()
	previous := testCacheDir.dir
	testCacheDir.dir = dir
	testCacheDir.Unlock()
	return func() {
		testCacheDir.Lock()
		testCacheDir.dir = previous
		testCacheDir.Unlock()
	}
}

func CacheDir() (string, error) {
	testCacheDir.RLock()
	override := testCacheDir.dir
	testCacheDir.RUnlock()
	if override != "" {
		return override, nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "margo"), nil
}

func ConfigPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

func DefaultConfig() Config {
	return Config{Effort: "", Language: "zh", Concurrency: 3, Plan: "survey"}
}

func LoadConfig() (Config, error) {
	cfg := DefaultConfig()
	path, err := ConfigPath()
	if err != nil {
		return cfg, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Language == "" {
		cfg.Language = "zh"
	}
	if cfg.Concurrency == 0 {
		cfg.Concurrency = 3
	}
	if cfg.Plan == "" {
		cfg.Plan = "survey"
	}
	return cfg, nil
}

func SaveConfig(cfg Config) error {
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

type DoctorResult struct {
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	Protocol  string    `json:"protocol"`
	SystemOK  bool      `json:"system_ok"`
	ToolsOK   bool      `json:"tools_ok"`
	CacheOK   bool      `json:"cache_ok"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

type DoctorState struct {
	Results []DoctorResult `json:"results"`
}

func doctorPath() (string, error) {
	cache, err := CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "state", "doctor.json"), nil
}

func LoadDoctorState() (DoctorState, error) {
	var st DoctorState
	path, err := doctorPath()
	if err != nil {
		return st, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return DoctorState{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return st, nil
}

func SaveDoctorState(st DoctorState) error {
	path, err := doctorPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

func FindDoctorResult(st DoctorState, provider, model, protocol string, maxAge time.Duration) (DoctorResult, bool) {
	for i := len(st.Results) - 1; i >= 0; i-- {
		r := st.Results[i]
		if r.Provider == provider && r.Model == model && r.Protocol == protocol && time.Since(r.CheckedAt) <= maxAge {
			return r, true
		}
	}
	return DoctorResult{}, false
}

func UpsertDoctorResult(st *DoctorState, r DoctorResult) {
	for i := range st.Results {
		if st.Results[i].Provider == r.Provider && st.Results[i].Model == r.Model && st.Results[i].Protocol == r.Protocol {
			st.Results[i] = r
			return
		}
	}
	st.Results = append(st.Results, r)
}
