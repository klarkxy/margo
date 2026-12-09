package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/gofrs/flock"
)

var testStateDir struct {
	sync.RWMutex
	dir string
}

func SetStateDirForTest(dir string) func() {
	testStateDir.Lock()
	previous := testStateDir.dir
	testStateDir.dir = dir
	testStateDir.Unlock()
	resetStateResolution()
	return func() {
		testStateDir.Lock()
		testStateDir.dir = previous
		testStateDir.Unlock()
		resetStateResolution()
	}
}

// stateDirRename is replaceable in tests to simulate cross-device moves.
var stateDirRename = os.Rename

var stateResolution struct {
	sync.Mutex
	cacheKey string
	resolved bool
	dir      string
	err      error
}

func resetStateResolution() {
	stateResolution.Lock()
	stateResolution.resolved = false
	stateResolution.cacheKey = ""
	stateResolution.dir = ""
	stateResolution.err = nil
	stateResolution.Unlock()
}

// StateDir returns the persistent state directory holding margo.db,
// serve.json and doctor.json. Unlike the cache dir it must survive cache
// cleanups: on Windows it stays inside the cache dir (the user cache dir
// already is the non-roaming local app data dir), on macOS it lives in the
// application support dir and elsewhere in the XDG data dir.
func StateDir() (string, error) {
	testStateDir.RLock()
	override := testStateDir.dir
	testStateDir.RUnlock()
	if override != "" {
		return override, nil
	}
	// A test that isolates the cache dir keeps its state beside it, so tests
	// sharing a process-wide temporary HOME do not share one database.
	testCacheDir.RLock()
	cacheOverride := testCacheDir.dir
	testCacheDir.RUnlock()
	if cacheOverride != "" {
		return filepath.Join(cacheOverride, "state"), nil
	}
	cache, cacheErr := CacheDir()
	key := cache
	if cacheErr != nil {
		key = "err:" + cacheErr.Error()
	}
	stateResolution.Lock()
	defer stateResolution.Unlock()
	if stateResolution.resolved && stateResolution.cacheKey == key {
		return stateResolution.dir, stateResolution.err
	}
	dir, err := resolveStateDir()
	if err == nil {
		dir, err = migrateLegacyStateDir(dir)
	}
	stateResolution.resolved = true
	stateResolution.cacheKey = key
	stateResolution.dir = dir
	stateResolution.err = err
	return dir, err
}

func resolveStateDir() (string, error) {
	cache, err := CacheDir()
	if err != nil {
		return "", err
	}
	legacy := filepath.Join(cache, "state")
	if runtime.GOOS == "windows" {
		testUserDirGuard("state", legacy)
		return legacy, nil
	}
	var dir string
	if runtime.GOOS == "darwin" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "margo", "state")
	} else {
		base := os.Getenv("XDG_DATA_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, ".local", "share")
		}
		dir = filepath.Join(base, "margo", "state")
	}
	testUserDirGuard("state", dir)
	return dir, nil
}

// migrateLegacyStateDir moves the persistent files from the legacy
// cache-dir state location into the new state dir exactly once. When a
// service still running from the legacy location holds serve.lock the
// legacy dir is used for this process instead, so the two never split.
func migrateLegacyStateDir(newDir string) (string, error) {
	cache, err := CacheDir()
	if err != nil {
		return "", err
	}
	legacy := filepath.Join(cache, "state")
	if samePath(legacy, newDir) {
		return newDir, nil
	}
	if hasStateDirData(newDir) {
		return newDir, nil
	}
	if _, err := os.Stat(filepath.Join(legacy, "margo.db")); errors.Is(err, os.ErrNotExist) {
		return newDir, nil
	}
	// Serialize concurrent new processes on a migration lock in the new
	// dir so a process racing an in-progress migration waits for it
	// instead of falling back to the legacy dir and recreating an empty
	// database there.
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		return "", err
	}
	migrationLock := flock.New(filepath.Join(newDir, "migrate.lock"))
	if err := migrationLock.Lock(); err != nil {
		return "", err
	}
	defer func() { _ = migrationLock.Unlock() }()
	if hasStateDirData(newDir) {
		return newDir, nil
	}
	lock := flock.New(filepath.Join(legacy, "serve.lock"))
	held, err := lock.TryLock()
	if err != nil || !held {
		if _, statErr := os.Stat(filepath.Join(legacy, "MOVED.txt")); statErr == nil {
			return "", fmt.Errorf("margo state moved to %s but the legacy service lock in %s is still held; stop the old service", newDir, legacy)
		}
		fmt.Fprintf(os.Stderr, "margo: state migration skipped; a service is still running from %s, using it for this process\n", legacy)
		return legacy, nil
	}
	defer func() { _ = lock.Unlock() }()
	if err := moveStateDBSet(legacy, newDir); err != nil {
		return "", fmt.Errorf("migrate state dir: %w", err)
	}
	for _, name := range []string{"doctor.json", "serve.log"} {
		moveStateFile(legacy, newDir, name)
	}
	_ = os.WriteFile(filepath.Join(legacy, "MOVED.txt"), []byte("margo state moved to "+newDir+"\n"), 0o600)
	return newDir, nil
}

func hasStateDirData(dir string) bool {
	for _, name := range []string{"format.json", "margo.db", "margo.db.migrated"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

func samePath(a, b string) bool {
	aa, erra := filepath.Abs(a)
	bb, errb := filepath.Abs(b)
	if erra != nil || errb != nil {
		return a == b
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(aa, bb)
	}
	return aa == bb
}

// moveStateDBSet moves margo.db together with its WAL and SHM companions;
// if any piece fails the pieces already moved are moved back so a half
// moved set never survives.
func moveStateDBSet(legacy, newDir string) error {
	names := []string{"margo.db", "margo.db-wal", "margo.db-shm"}
	moved := []string{}
	for _, name := range names {
		src := filepath.Join(legacy, name)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := moveStateFile(legacy, newDir, name); err != nil {
			for _, rollback := range moved {
				_ = moveStateFile(newDir, legacy, rollback)
			}
			return err
		}
		moved = append(moved, name)
	}
	return nil
}

func moveStateFile(fromDir, toDir, name string) error {
	src := filepath.Join(fromDir, name)
	dst := filepath.Join(toDir, name)
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := stateDirRename(src, dst); err == nil {
		return nil
	}
	if err := copyFileSync(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

func copyFileSync(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func swapStateDirRename(fn func(string, string) error) func() {
	previous := stateDirRename
	stateDirRename = fn
	return func() { stateDirRename = previous }
}
