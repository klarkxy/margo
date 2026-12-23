package store

import (
	"encoding/json"
	"fmt"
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

var (
	activeLogDirsMu sync.Mutex
	activeLogDirs   = map[string]int{}
)

func AcquireLogDir(dir string) func() {
	clean := filepath.Clean(dir)
	activeLogDirsMu.Lock()
	activeLogDirs[clean]++
	activeLogDirsMu.Unlock()

	lockPath := filepath.Join(clean, activeLogLockName)
	fl := flock.New(lockPath)
	locked, _ := fl.TryLock()

	var once sync.Once
	return func() {
		once.Do(func() {
			if locked {
				_ = fl.Unlock()
			}
			_ = os.Remove(lockPath)
			activeLogDirsMu.Lock()
			if activeLogDirs[clean] <= 1 {
				delete(activeLogDirs, clean)
			} else {
				activeLogDirs[clean]--
			}
			activeLogDirsMu.Unlock()
		})
	}
}

func isLogDirActive(dir string) bool {
	clean := filepath.Clean(dir)
	activeLogDirsMu.Lock()
	inUse := activeLogDirs[clean] > 0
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

const (
	orphanCheckpointTmpAge = time.Hour
	orphanOutputTmpAge     = 4 * time.Hour
)

func cleanupCheckpoints(cache string, now, cutoff time.Time) {
	cpRoot := filepath.Join(cache, "checkpoints")
	entries, err := os.ReadDir(cpRoot)
	if err != nil {
		return
	}
	dotTmpCutoff := now.Add(-orphanCheckpointTmpAge)
	outputTmpCutoff := now.Add(-orphanOutputTmpAge)
	type cpState struct {
		ids    map[string]struct{}
		active bool
	}
	live := make(map[string]cpState)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		isJSON := strings.HasSuffix(name, ".json")
		isTmp := strings.HasSuffix(name, ".tmp")
		if !isJSON && !isTmp {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if isJSON {
			if cutoff.IsZero() || !info.ModTime().Before(cutoff) {
				continue
			}
			_ = os.Remove(filepath.Join(cpRoot, name))
			continue
		}
		// Dot-prefixed files are short-lived atomic checkpoint write temps and
		// are safe to remove once older than orphanCheckpointTmpAge (1h).
		if strings.HasPrefix(name, ".") {
			if !info.ModTime().Before(dotTmpCutoff) {
				continue
			}
			_ = os.Remove(filepath.Join(cpRoot, name))
			continue
		}
		// Non-dot <64-char-key>.<id>.tmp files are read_result output payloads
		// that may be held in memory by a long-running review before its next
		// checkpoint save. Only prune them once older than orphanOutputTmpAge
		// (4h) AND neither referenced by a live checkpoint nor belonging to a
		// recently updated checkpoint.
		if !info.ModTime().Before(outputTmpCutoff) {
			continue
		}
		key, rest, ok := strings.Cut(name, ".")
		if ok && len(key) == 64 && strings.HasSuffix(rest, ".tmp") {
			st, seen := live[key]
			if !seen {
				ids, active, err := checkpointOutputs(filepath.Join(cpRoot, key+".json"), cutoff, outputTmpCutoff)
				if err != nil {
					continue
				}
				st = cpState{ids: ids, active: active}
				live[key] = st
			}
			if st.active {
				continue
			}
			if _, ok := st.ids[strings.TrimSuffix(rest, ".tmp")]; ok {
				continue
			}
		}
		_ = os.Remove(filepath.Join(cpRoot, name))
	}
}

// A saved result can predate the latest checkpoint that still refers to it.
func checkpointOutputs(path string, cutoff, activeCutoff time.Time) (map[string]struct{}, bool, error) {
	stamp, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !stamp.Mode().IsRegular() || (!cutoff.IsZero() && stamp.ModTime().Before(cutoff)) {
		return nil, false, nil
	}
	if !stamp.ModTime().Before(activeCutoff) {
		return nil, true, nil
	}
	var cp struct {
		Outputs map[string]struct{} `json:"outputs"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	if err := json.Unmarshal(data, &cp); err != nil {
		return nil, false, err
	}
	return cp.Outputs, false, nil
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
	cleanupCheckpoints(cache, now, cutoff)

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
