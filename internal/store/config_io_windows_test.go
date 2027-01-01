//go:build windows

package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"
)

func windowsConfigFixture(t *testing.T) (string, Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	cfg := DefaultConfig()
	cfg.Model = "before"
	rev, err := SaveConfigAtRevision(cfg, MissingConfigRevision)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "config.json"), cfg, rev
}

// A rename handle requests DELETE while allowing other callers to read.
// A byte-range lock instead lets the open succeed and blocks the read.
func holdConfigForReadTest(t *testing.T, path string, lockBytes bool) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	access := uint32(windows.DELETE)
	if lockBytes {
		access = windows.GENERIC_READ | windows.GENERIC_WRITE
	}
	h, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), path)
	t.Cleanup(func() { _ = f.Close() })
	if lockBytes {
		if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestWindowsCheckpointReadContention(t *testing.T) {
	for _, lockBytes := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "checkpoint.json")
			const snapshot = `{"version":8}`
			if err := os.WriteFile(path, []byte(snapshot), 0600); err != nil {
				t.Fatal(err)
			}
			held := holdConfigForReadTest(t, path, lockBytes)
			done := make(chan struct{})
			go func() {
				defer close(done)
				got, err := ReadSnapshotFile(path)
				if err != nil || string(got) != snapshot {
					t.Errorf("snapshot %q, %v", got, err)
				}
			}()
			synctest.Wait()
			if err := held.Close(); err != nil {
				t.Fatal(err)
			}
			<-done
			holdConfigForReadTest(t, path, lockBytes)
			start := time.Now()
			if data, err := ReadSnapshotFile(path); len(data) != 0 || (!errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_LOCK_VIOLATION)) || time.Since(start) > time.Second {
				t.Fatalf("persistent contention: %q %v, elapsed=%v", data, err, time.Since(start))
			}
		})
	}
}

func TestWindowsConfigReadContention(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lockBytes bool
		want      error
	}{
		{"sharing", false, windows.ERROR_SHARING_VIOLATION},
		{"range-lock", true, windows.ERROR_LOCK_VIOLATION},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path, want, rev := windowsConfigFixture(t)
				held := holdConfigForReadTest(t, path, tc.lockBytes)
				if _, err := os.ReadFile(path); !errors.Is(err, tc.want) {
					t.Fatalf("fixture: %v, want %v", err, tc.want)
				}
				// Let the first read hit the real Windows error before releasing
				// the handle. No wall-clock scheduling assumptions are needed.
				done := make(chan struct{})
				go func() {
					defer close(done)
					cfg, got, err := LoadConfigRevision()
					if err != nil || got != rev || cfg.Model != want.Model {
						t.Errorf("read after release: model=%q revision=%q err=%v", cfg.Model, got, err)
					}
				}()
				synctest.Wait()
				if err := held.Close(); err != nil {
					t.Fatal(err)
				}
				<-done
				// A persistent lock must never look like a missing or valid file.
				holdConfigForReadTest(t, path, tc.lockBytes)
				if data, err := ReadConfigFile(); data != nil || !errors.Is(err, tc.want) {
					t.Fatalf("raw read on locked config: %d bytes, %v", len(data), err)
				}
				start := time.Now()
				_, got, err := LoadConfigRevisionWithFallback(want)
				var pe *os.PathError
				if !errors.Is(err, tc.want) || !errors.As(err, &pe) || pe.Path != path || got != "" || time.Since(start) > time.Second {
					t.Fatalf("persistent lock: revision=%q err=%v elapsed=%v", got, err, time.Since(start))
				}
			})
		})
	}
}

func TestWindowsConfigReadDoesNotRetryOtherErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, cause := range []error{
			windows.ERROR_ACCESS_DENIED, windows.ERROR_FILE_NOT_FOUND, windows.ERROR_INVALID_NAME,
			errors.New(windows.ERROR_SHARING_VIOLATION.Error()),
		} {
			err := &os.PathError{Op: "open", Path: "config.json", Err: cause}
			if retryConfigIO(err, 0, false) {
				t.Fatalf("retried %T: %v", cause, cause)
			}
		}
	})
}

func TestWindowsConfigRechecksRevisionAfterWaitingForReaders(t *testing.T) {
	path, cfg, rev := windowsConfigFixture(t)
	cfg.Model = "replacement"
	configReplaceMu.RLock()
	held := true
	defer func() {
		if held {
			configReplaceMu.RUnlock()
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := SaveConfigAtRevision(cfg, rev)
		done <- err
	}()
	// A queued writer excludes new readers. Hold the first reader until
	// the writer demonstrably reached the final replacement lock.
	deadline := time.Now().Add(10 * time.Second)
	for configReplaceMu.TryRLock() {
		configReplaceMu.RUnlock()
		select {
		case err := <-done:
			t.Fatalf("writer bypassed the reader: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("writer never reached the replacement lock")
		}
		time.Sleep(time.Millisecond)
	}
	const edit = `{"model":"external"}`
	err := os.WriteFile(path, []byte(edit), 0600)
	configReplaceMu.RUnlock()
	held = false
	writeErr := <-done
	if err != nil || !errors.Is(writeErr, ErrConfigConflict) {
		t.Fatalf("edit=%v replacement=%v", err, writeErr)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != edit {
		t.Fatalf("external edit lost: %v", err)
	}
}

func TestWindowsConfigDetectsSymlinkRetargetOnRetry(t *testing.T) {
	path, cfg, rev := windowsConfigFixture(t)
	old := filepath.Join(filepath.Dir(path), "old.json")
	next := filepath.Join(filepath.Dir(path), "new.json")
	if err := os.Rename(path, old); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(old, path); err != nil {
		if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
			t.Skip("creating a symlink requires Windows developer mode or privilege")
		}
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		reader, err := os.Open(old)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		cfg.Model = "replacement"
		result := make(chan error, 1)
		go func() {
			_, err := SaveConfigAtRevision(cfg, rev)
			result <- err
		}()
		synctest.Wait()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(next, path); err != nil {
			t.Fatal(err)
		}
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-result; !errors.Is(err, ErrConfigConflict) {
			t.Fatalf("save after retarget = %v", err)
		}
		for _, target := range []string{old, next} {
			if got, err := os.ReadFile(target); err != nil || string(got) != string(raw) {
				t.Errorf("retargeted config modified: %s, %v", target, err)
			}
		}
	})
}

func TestWindowsConfigReplacementWithOpenReader(t *testing.T) {
	for _, action := range []string{"release", "edit", "held"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path, cfg, rev := windowsConfigFixture(t)
				reader, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				cfg.Model = "after"
				result := make(chan error, 1)
				go func() {
					_, err := SaveConfigAtRevision(cfg, rev)
					result <- err
				}()
				synctest.Wait()
				want := "after"
				if action == "edit" {
					if err := os.WriteFile(path, []byte(`{"model":"external","rules_migrated":true,"model_selections_migrated":true}`), 0600); err != nil {
						t.Fatal(err)
					}
					want = "external"
				}
				if action != "held" {
					if err := reader.Close(); err != nil {
						t.Fatal(err)
					}
				} else {
					want = "before"
				}
				err = <-result
				if action == "release" && err != nil ||
					action == "edit" && !errors.Is(err, ErrConfigConflict) ||
					action == "held" && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
					t.Fatalf("save while %s: %v", action, err)
				}
				if got, err := LoadConfig(); err != nil || got.Model != want {
					t.Fatalf("disk model=%q want %q err=%v", got.Model, want, err)
				}
				if files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "config-*.tmp")); err != nil || len(files) != 0 {
					t.Fatalf("temporary files: %v %v", files, err)
				}
			})
		})
	}
}
