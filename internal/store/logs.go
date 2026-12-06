package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultLogKeepDays     = 14
	DefaultMaxDebugLogRuns = 20
)

type LogSettings struct {
	KeepDays     int
	Debug        bool
	MaxDebugRuns int
}

// ResolveLogs resolves log retention and debug-artifact settings from config
// and the MARGO_DEBUG_LOGS environment variable.
func ResolveLogs(cfg Config) (LogSettings, error) {
	settings := LogSettings{
		KeepDays:     DefaultLogKeepDays,
		Debug:        cfg.Logs.Debug || envBool("MARGO_DEBUG_LOGS"),
		MaxDebugRuns: DefaultMaxDebugLogRuns,
	}
	if cfg.Logs.KeepDays != 0 {
		if cfg.Logs.KeepDays < 0 {
			return settings, fmt.Errorf("invalid logs.keep_days %d", cfg.Logs.KeepDays)
		}
		settings.KeepDays = cfg.Logs.KeepDays
	}
	if cfg.Logs.MaxDebugRuns != 0 {
		if cfg.Logs.MaxDebugRuns < 0 {
			return settings, fmt.Errorf("invalid logs.max_debug_runs %d", cfg.Logs.MaxDebugRuns)
		}
		settings.MaxDebugRuns = cfg.Logs.MaxDebugRuns
	}
	return settings, nil
}

func envBool(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

// CleanupLogs removes expired review log directories older than KeepDays and
// bounds retained raw debug artifacts to at most MaxDebugRuns newest runs while
// preserving usage.json for metrics.
func CleanupLogs(now time.Time, settings LogSettings) {
	cache, err := CacheDir()
	if err != nil {
		return
	}
	logsRoot := filepath.Join(cache, "logs")
	entries, err := os.ReadDir(logsRoot)
	if err != nil || len(entries) == 0 {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	type debugDir struct {
		path    string
		name    string
		modTime time.Time
		files   []string
	}
	var debugDirs []debugDir
	var cutoff time.Time
	if settings.KeepDays > 0 {
		cutoff = now.Add(-time.Duration(settings.KeepDays) * 24 * time.Hour)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirPath := filepath.Join(logsRoot, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if settings.KeepDays > 0 && info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(dirPath)
			continue
		}
		if settings.MaxDebugRuns > 0 {
			files := findDebugArtifactFiles(dirPath)
			if len(files) > 0 {
				debugDirs = append(debugDirs, debugDir{
					path:    dirPath,
					name:    entry.Name(),
					modTime: info.ModTime(),
					files:   files,
				})
			}
		}
	}
	if settings.MaxDebugRuns <= 0 || len(debugDirs) <= settings.MaxDebugRuns {
		return
	}
	sort.Slice(debugDirs, func(i, j int) bool {
		if !debugDirs[i].modTime.Equal(debugDirs[j].modTime) {
			return debugDirs[i].modTime.After(debugDirs[j].modTime)
		}
		return debugDirs[i].name > debugDirs[j].name
	})
	for _, d := range debugDirs[settings.MaxDebugRuns:] {
		for _, f := range d.files {
			_ = os.Remove(filepath.Join(d.path, f))
		}
	}
}

func findDebugArtifactFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if isDebugArtifactFile(entry.Name()) {
			files = append(files, entry.Name())
		}
	}
	return files
}

func isDebugArtifactFile(name string) bool {
	if strings.HasSuffix(name, ".jsonl") {
		return true
	}
	switch name {
	case "candidates.json", "findings.json", "rechecks.json", "agents.json":
		return true
	default:
		return false
	}
}
