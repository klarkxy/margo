package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofrs/flock"
)

func setupStateMigrationDirs(t *testing.T) (legacy, newDir string) {
	t.Helper()
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	legacy = filepath.Join(cache, "state")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	newDir = filepath.Join(base, "data", "margo", "state")
	undoCache := SetCacheDirForTest(cache)
	t.Cleanup(undoCache)
	return legacy, newDir
}

func writeStateFiles(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"margo.db", "margo.db-wal", "margo.db-shm", "doctor.json", "serve.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateLegacyStateDirMovesFiles(t *testing.T) {
	legacy, newDir := setupStateMigrationDirs(t)
	writeStateFiles(t, legacy)
	got, err := migrateLegacyStateDir(newDir)
	if err != nil {
		t.Fatal(err)
	}
	if got != newDir {
		t.Fatalf("dir = %q, want %q", got, newDir)
	}
	for _, name := range []string{"margo.db", "margo.db-wal", "margo.db-shm", "doctor.json", "serve.log"} {
		if _, err := os.Stat(filepath.Join(newDir, name)); err != nil {
			t.Errorf("missing migrated %s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(legacy, name)); !os.IsNotExist(err) {
			t.Errorf("legacy %s still present", name)
		}
	}
	moved, err := os.ReadFile(filepath.Join(legacy, "MOVED.txt"))
	if err != nil || !strings.Contains(string(moved), newDir) {
		t.Errorf("MOVED.txt = %q, %v", moved, err)
	}
}

func TestMigrateLegacyStateDirSkipsWhenLockHeld(t *testing.T) {
	legacy, newDir := setupStateMigrationDirs(t)
	writeStateFiles(t, legacy)
	lock := flock.New(filepath.Join(legacy, "serve.lock"))
	held, err := lock.TryLock()
	if err != nil || !held {
		t.Fatalf("test lock: %v held=%v", err, held)
	}
	defer func() { _ = lock.Unlock() }()
	got, err := migrateLegacyStateDir(newDir)
	if err != nil {
		t.Fatal(err)
	}
	if got != legacy {
		t.Fatalf("dir = %q, want legacy %q", got, legacy)
	}
	if _, err := os.Stat(filepath.Join(legacy, "margo.db")); err != nil {
		t.Error("legacy db should stay in place")
	}
}

func TestMigrateLegacyStateDirNoLegacyDB(t *testing.T) {
	_, newDir := setupStateMigrationDirs(t)
	got, err := migrateLegacyStateDir(newDir)
	if err != nil || got != newDir {
		t.Fatalf("dir = %q err %v", got, err)
	}
}

func TestMigrateLegacyStateDirKeepsNewWhenPresent(t *testing.T) {
	legacy, newDir := setupStateMigrationDirs(t)
	writeStateFiles(t, legacy)
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "margo.db"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := migrateLegacyStateDir(newDir)
	if err != nil || got != newDir {
		t.Fatalf("dir = %q err %v", got, err)
	}
	data, _ := os.ReadFile(filepath.Join(newDir, "margo.db"))
	if string(data) != "new" {
		t.Error("new db overwritten")
	}
	if _, err := os.Stat(filepath.Join(legacy, "margo.db")); err != nil {
		t.Error("legacy db should be untouched when new exists")
	}
}

func TestMigrateLegacyStateDirKeepsNewWhenV2Present(t *testing.T) {
	for _, marker := range []string{"format.json", "margo.db.migrated"} {
		t.Run(marker, func(t *testing.T) {
			legacy, newDir := setupStateMigrationDirs(t)
			writeStateFiles(t, legacy)
			if err := os.MkdirAll(newDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(newDir, marker), []byte(`{"format":1}`), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := migrateLegacyStateDir(newDir)
			if err != nil || got != newDir {
				t.Fatalf("dir = %q err %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(newDir, "margo.db")); !os.IsNotExist(err) {
				t.Errorf("legacy margo.db moved into v2 dir with %s", marker)
			}
			if _, err := os.Stat(filepath.Join(legacy, "margo.db")); err != nil {
				t.Errorf("legacy db should stay untouched when %s exists", marker)
			}
		})
	}
}

func TestMoveStateFileCrossDeviceFallback(t *testing.T) {
	from := t.TempDir()
	to := t.TempDir()
	src := filepath.Join(from, "margo.db")
	if err := os.WriteFile(src, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	undo := swapStateDirRename(func(a, b string) error {
		return &os.LinkError{Op: "rename", Old: a, New: b, Err: os.ErrInvalid}
	})
	if err := moveStateFile(from, to, "margo.db"); err != nil {
		t.Fatal(err)
	}
	undo()
	data, err := os.ReadFile(filepath.Join(to, "margo.db"))
	if err != nil || string(data) != "payload" {
		t.Errorf("copied payload = %q, %v", data, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("source not removed after copy fallback")
	}
}

func TestMoveStateDBSetRollsBackOnFailure(t *testing.T) {
	legacy, newDir := setupStateMigrationDirs(t)
	writeStateFiles(t, legacy)
	undo := swapStateDirRename(func(a, b string) error {
		if strings.HasSuffix(a, "margo.db-wal") && strings.Contains(b, "data") {
			// Force the WAL copy fallback to fail by removing write permission target.
			return &os.LinkError{Op: "rename", Old: a, New: b, Err: os.ErrInvalid}
		}
		return os.Rename(a, b)
	})
	defer undo()
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Make the copy fallback fail for the WAL by pre-creating a directory at the destination.
	if err := os.MkdirAll(filepath.Join(newDir, "margo.db-wal"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := moveStateDBSet(legacy, newDir)
	if err == nil {
		t.Fatal("expected failure")
	}
	if _, err := os.Stat(filepath.Join(legacy, "margo.db")); err != nil {
		t.Error("margo.db not rolled back to legacy")
	}
}

func TestMigrateLegacyStateDirConcurrentResolvers(t *testing.T) {
	legacy, newDir := setupStateMigrationDirs(t)
	writeStateFiles(t, legacy)
	const workers = 4
	results := make([]string, workers)
	errs := make([]error, workers)
	done := make(chan int, workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			dir, err := migrateLegacyStateDir(newDir)
			results[idx] = dir
			errs[idx] = err
			done <- idx
		}(i)
	}
	for i := 0; i < workers; i++ {
		<-done
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if results[i] != newDir {
			t.Fatalf("worker %d resolved to %q, want %q", i, results[i], newDir)
		}
	}
	data, err := os.ReadFile(filepath.Join(newDir, "margo.db"))
	if err != nil || string(data) != "margo.db" {
		t.Fatalf("migrated db content = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(legacy, "margo.db")); !os.IsNotExist(err) {
		t.Error("legacy db should be gone after migration")
	}
}

func TestMigrateLegacyStateDirErrorsWhenMovedButLockHeld(t *testing.T) {
	legacy, newDir := setupStateMigrationDirs(t)
	writeStateFiles(t, legacy)
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Simulate a completed migration whose legacy db vanished while an old
	// service process still holds the legacy lock.
	if err := os.WriteFile(filepath.Join(legacy, "MOVED.txt"), []byte("margo state moved to "+newDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock := flock.New(filepath.Join(legacy, "serve.lock"))
	held, err := lock.TryLock()
	if err != nil || !held {
		t.Fatalf("test lock: %v held=%v", err, held)
	}
	defer func() { _ = lock.Unlock() }()
	// Remove the legacy db so the fallback would recreate an empty one.
	for _, name := range []string{"margo.db", "margo.db-wal", "margo.db-shm"} {
		_ = os.Remove(filepath.Join(legacy, name))
	}
	// Without a legacy db present migration is a no-op; place one back to
	// reach the lock-held path and verify the MOVED.txt guard errors instead.
	if err := os.WriteFile(filepath.Join(legacy, "margo.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := migrateLegacyStateDir(newDir); err == nil {
		t.Fatal("expected error when state moved but legacy lock is held")
	}
}
