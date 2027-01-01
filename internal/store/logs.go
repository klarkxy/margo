package store

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

const (
	DefaultLogKeepDays     = 14
	DefaultMaxDebugLogRuns = 20
	activeLogLockName      = ".active.lock"
)

type activeLogDir struct {
	refs   int
	fl     *flock.Flock
	locked bool
}

var (
	activeLogDirsMu sync.Mutex
	activeLogDirs   = map[string]*activeLogDir{}
)

func AcquireLogDir(dir string) func() {
	clean := filepath.Clean(dir)
	activeLogDirsMu.Lock()
	entry := activeLogDirs[clean]
	if entry == nil {
		fl := flock.New(filepath.Join(clean, activeLogLockName))
		locked, err := fl.TryLock()
		if err != nil {
			slog.Warn("failed to acquire log dir lock", "dir", clean, "error", err)
		}
		entry = &activeLogDir{
			refs:   1,
			fl:     fl,
			locked: locked,
		}
		activeLogDirs[clean] = entry
	} else {
		entry.refs++
		// If the initial acquisition did not obtain the cross-process flock
		// (e.g. an external holder had it locked), retry so overlapping callers
		// can upgrade to cross-process protection once the external lock clears.
		if !entry.locked && entry.fl != nil {
			locked, err := entry.fl.TryLock()
			if err != nil {
				slog.Warn("failed to acquire log dir lock", "dir", clean, "error", err)
			}
			entry.locked = locked
		}
	}
	activeLogDirsMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			activeLogDirsMu.Lock()
			defer activeLogDirsMu.Unlock()
			cur := activeLogDirs[clean]
			if cur == nil {
				return
			}
			cur.refs--
			if cur.refs <= 0 {
				if cur.locked && cur.fl != nil {
					if err := cur.fl.Unlock(); err != nil {
						slog.Warn("failed to release log dir lock", "dir", clean, "error", err)
					}
				}
				delete(activeLogDirs, clean)
			}
		})
	}
}

func isLogDirActive(dir string) bool {
	clean := filepath.Clean(dir)
	activeLogDirsMu.Lock()
	entry := activeLogDirs[clean]
	inUse := entry != nil && entry.refs > 0
	activeLogDirsMu.Unlock()
	if inUse {
		return true
	}
	lockPath := filepath.Join(clean, activeLogLockName)
	if _, err := os.Stat(lockPath); err != nil {
		return false
	}
	fl := flock.New(lockPath)
	locked, err := fl.TryLock()
	if err != nil {
		return true
	}
	if !locked {
		return true
	}
	_ = fl.Unlock()
	return false
}

type LogSettings struct {
	KeepDays     int
	Debug        bool
	MaxDebugRuns int
}

func ResolveLogs(cfg Config) (LogSettings, error) {
	if cfg.Logs.KeepDays < 0 {
		return LogSettings{}, fmt.Errorf("invalid logs.keep_days %d", cfg.Logs.KeepDays)
	}
	if cfg.Logs.MaxDebugRuns < 0 {
		return LogSettings{}, fmt.Errorf("invalid logs.max_debug_runs %d", cfg.Logs.MaxDebugRuns)
	}
	settings := LogSettings{
		KeepDays:     DefaultLogKeepDays,
		Debug:        cfg.Logs.Debug || envBool("MARGO_DEBUG_LOGS"),
		MaxDebugRuns: DefaultMaxDebugLogRuns,
	}
	if cfg.Logs.KeepDays != 0 {
		settings.KeepDays = cfg.Logs.KeepDays
	}
	if cfg.Logs.MaxDebugRuns != 0 {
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

func CheckpointsDir() (string, error) {
	cache, err := CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "checkpoints"), nil
}

func CleanupLogs(now time.Time, settings LogSettings) {
	cache, err := CacheDir()
	if err != nil {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	var cutoff time.Time
	if settings.KeepDays > 0 {
		cutoff = now.Add(-time.Duration(settings.KeepDays) * 24 * time.Hour)
	}
	cleanupCheckpoints(filepath.Join(cache, "checkpoints"), now, checkpointCacheBytes)

	logsRoot := filepath.Join(cache, "logs")
	entries, err := os.ReadDir(logsRoot)
	if err != nil || len(entries) == 0 {
		return
	}
	type debugDir struct {
		path    string
		name    string
		modTime time.Time
		files   []string
	}
	var debugDirs []debugDir
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirPath := filepath.Join(logsRoot, entry.Name())
		if isLogDirActive(dirPath) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		modTime := latestDirModTime(dirPath, info.ModTime())
		if settings.KeepDays > 0 && modTime.Before(cutoff) {
			_ = os.RemoveAll(dirPath)
			continue
		}
		if settings.MaxDebugRuns > 0 {
			files := findDebugArtifactFiles(dirPath)
			if len(files) > 0 {
				debugDirs = append(debugDirs, debugDir{
					path:    dirPath,
					name:    entry.Name(),
					modTime: modTime,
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
		_ = os.Chtimes(d.path, d.modTime, d.modTime)
	}
}

func latestDirModTime(dir string, fallback time.Time) time.Time {
	latest := fallback
	entries, err := os.ReadDir(dir)
	if err != nil {
		return latest
	}
	for _, entry := range entries {
		if entry.Name() == activeLogLockName {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest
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

// isDebugArtifactFile reports whether name is a verbose debug artifact pruned
// by MaxDebugRuns. Compact run summaries (usage.json, manifest.json,
// metrics.json) are intentionally excluded so they are retained until KeepDays.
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
