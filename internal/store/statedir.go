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

func StateDir() (string, error) {
	testStateDir.RLock()
	override := testStateDir.dir
	testStateDir.RUnlock()
	if override != "" {
		return override, nil
	}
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
	for _, name := range []string{"doctor.json", "serve.log", "tray.log", "tray.log.1"} {
		_ = moveStateFile(legacy, newDir, name)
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
