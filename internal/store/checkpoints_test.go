package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func putCheckpointFile(t *testing.T, dir, name, body string, stamp time.Time) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkCheckpointFiles(t *testing.T, want bool, paths ...string) {
	t.Helper()
	for _, path := range paths {
		_, err := os.Lstat(path)
		if want && err != nil || !want && !os.IsNotExist(err) {
			t.Errorf("%s present=%v, stat: %v", filepath.Base(path), want, err)
		}
	}
}

func TestCheckpointLifetimeIgnoresLogRetentionAndProtectsActiveOutputs(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(SetCacheDirForTest(cache))
	dir := filepath.Join(cache, "checkpoints")
	key := strings.Repeat("a", 64)
	release, err := AcquireCheckpoint(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-CheckpointTTL - time.Minute)
	record := putCheckpointFile(t, dir, key+".json", "legacy", old)
	payload := putCheckpointFile(t, dir, key+".file.tmp", "retained", old)
	atomicTemp := putCheckpointFile(t, dir, "."+key+".atomic.tmp", "pending", old)
	other := putCheckpointFile(t, dir, "legacy.json", "{}", old)
	fresh := putCheckpointFile(t, dir, strings.Repeat("b", 64)+".json", "{}", now.Add(-36*time.Hour))
	CleanupLogs(now, LogSettings{KeepDays: 0})
	checkCheckpointFiles(t, false, other)
	checkCheckpointFiles(t, true, record, payload, atomicTemp, fresh)
	release()
	CleanupLogs(now, LogSettings{KeepDays: 30})
	checkCheckpointFiles(t, false, record, payload, atomicTemp)
	CleanupLogs(now, LogSettings{KeepDays: 1})
	checkCheckpointFiles(t, true, fresh)
}

func TestCheckpointCapacityCountsPayloadsAndSkipsLeasedKeys(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	const body = `{"outputs":{"payload":{}}}`
	add := func(ch string, age time.Duration) []string {
		key := strings.Repeat(ch, 64)
		return []string{putCheckpointFile(t, dir, key+".json", body, now.Add(-age)),
			putCheckpointFile(t, dir, key+".payload.tmp", strings.Repeat(ch, 200), now.Add(-12*time.Hour))}
	}
	active, old, newest := add("a", 3*time.Hour), add("b", 2*time.Hour), add("c", time.Hour)
	release, err := AcquireCheckpoint(dir, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cleanupCheckpoints(dir, now, int64(2*(len(body)+200)))
	checkCheckpointFiles(t, true, active...)
	checkCheckpointFiles(t, false, old...)
	checkCheckpointFiles(t, true, newest...)
}

func TestCheckpointScanCannotDeleteReplacedOrNewlyAdoptedFiles(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("c", 64)
	now := time.Now()
	payload := putCheckpointFile(t, dir, key+".saved.tmp", "output", now.Add(-7*time.Hour))
	orphan, err := checkpointInventory(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := putCheckpointFile(t, dir, key+".json", `{"outputs":{"saved":{}}}`, now)
	if release := orphan[key].acquire(dir); release != nil {
		release()
		t.Fatal("new record appeared while scanning")
	}
	stale, err := checkpointInventory(dir)
	if err != nil {
		t.Fatal(err)
	}
	putCheckpointFile(t, dir, key+".json", "replacement", now.Add(time.Minute))
	if release := stale[key].acquire(dir); release != nil {
		release()
		t.Fatal("record changed after inventory")
	}
	checkCheckpointFiles(t, true, payload, record)
}

func TestCheckpointReviewWaitsForLocalMaintenance(t *testing.T) {
	dir, key := t.TempDir(), strings.Repeat("c", 64)
	sweep, err := acquireCheckpoint(dir, key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer sweep()
	ready := make(chan error, 1)
	go func() {
		release, err := AcquireCheckpoint(dir, key)
		if err == nil {
			release()
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		t.Fatalf("review bypassed local sweep: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	sweep()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("review did not acquire lease after sweep")
	}
}

func TestCheckpointFileLockProtectsFromOtherOwners(t *testing.T) {
	dir, key := t.TempDir(), strings.Repeat("e", 64)
	path := filepath.Join(dir, "."+key+".lock")
	// Independently opened handles exercise the OS lock without using
	// the same-process registry.
	unlock, err := lockCheckpointFile(path)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	defer release()
	old := time.Now().Add(-3 * CheckpointTTL)
	file := putCheckpointFile(t, dir, key+".json", "{}", old)
	output := putCheckpointFile(t, dir, key+".id.tmp", "payload", old)
	cleanupCheckpoints(dir, time.Now(), 1)
	checkCheckpointFiles(t, true, file, output)
	release()
	cleanupCheckpoints(dir, time.Now(), 1)
	checkCheckpointFiles(t, false, file, output)
}

func TestCheckpointLeaseExcludesConcurrentOwners(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("a", 64)
	var active, acquired atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 25 {
				release, err := AcquireCheckpoint(dir, key)
				if errors.Is(err, ErrCheckpointBusy) {
					continue
				}
				if err != nil {
					t.Errorf("acquire: %v", err)
					return
				}
				if active.Add(1) != 1 {
					t.Error("overlapping lease owners")
				}
				acquired.Add(1)
				active.Add(-1)
				release()
			}
		})
	}
	wg.Wait()
	if acquired.Load() == 0 {
		t.Fatal("no owner")
	}
}
