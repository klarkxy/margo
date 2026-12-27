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
	checkCheckpointFiles(t, false, record, atomicTemp)
	checkCheckpointFiles(t, true, payload)
	CleanupLogs(now.Add(5*time.Hour), LogSettings{KeepDays: 1})
	checkCheckpointFiles(t, false, payload)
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
	active, old, newest := add("a", 7*time.Hour), add("b", 6*time.Hour), add("c", 5*time.Hour)
	release, err := AcquireCheckpoint(dir, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cleanupCheckpoints(dir, now, int64(2*(len(body)+200)))
	checkCheckpointFiles(t, true, active...)
	checkCheckpointFiles(t, false, old[0])
	checkCheckpointFiles(t, true, old[1])
	// The deferred payload must not displace a second live record.
	cleanupCheckpoints(dir, now.Add(time.Minute), int64(2*(len(body)+200)))
	checkCheckpointFiles(t, true, newest...)
	cleanupCheckpoints(dir, now.Add(5*time.Hour), int64(2*(len(body)+200)))
	checkCheckpointFiles(t, false, old...)
	checkCheckpointFiles(t, true, newest...)
}

func TestCheckpointGraceSurvivesCapacityAndExpiry(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	aged := now.Add(-2 * CheckpointTTL)
	pending := putCheckpointFile(t, dir, strings.Repeat("a", 64)+".pending.tmp", "live", now.Add(-2*time.Hour))
	key := strings.Repeat("b", 64)
	record := putCheckpointFile(t, dir, key+".json", `{"outputs":{"old":{}}}`, aged)
	old := putCheckpointFile(t, dir, key+".old.tmp", "previous", aged)
	atomicFile := putCheckpointFile(t, dir, "."+key+".atomic.tmp", "partial", now.Add(-30*time.Minute))
	recentKey := strings.Repeat("c", 64)
	recent := putCheckpointFile(t, dir, recentKey+".json", `{"outputs":{"prior":{}}}`, now)
	prior := putCheckpointFile(t, dir, recentKey+".prior.tmp", "retained", now.Add(-8*time.Hour))
	idle := putCheckpointFile(t, dir, strings.Repeat("d", 64)+".json", "abandoned", now.Add(-12*time.Hour))
	cleanupCheckpoints(dir, now, 1)
	checkCheckpointFiles(t, true, pending, record, old, atomicFile, recent, prior)
	checkCheckpointFiles(t, false, idle)
	cleanupCheckpoints(dir, now.Add(5*time.Hour), 1)
	checkCheckpointFiles(t, false, pending, record, atomicFile, recent)
	checkCheckpointFiles(t, true, old, prior)
	cleanupCheckpoints(dir, now.Add(10*time.Hour), 1)
	checkCheckpointFiles(t, false, old, prior)
}

func TestCheckpointSweepKeepsOnlyPublishedMigrationCopy(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	key := strings.Repeat("a", 64)
	when := now.Add(-8 * time.Hour)
	putCheckpointFile(t, dir, key+".json", `{"outputs":{"handle":{"copy_id":"published"}}}`, when)
	published := putCheckpointFile(t, dir, key+".published.tmp", "complete", when)
	abandoned := putCheckpointFile(t, dir, key+".abandoned.tmp", "partial", when)
	cleanupCheckpoints(dir, now, checkpointCacheBytes)
	checkCheckpointFiles(t, true, published)
	checkCheckpointFiles(t, false, abandoned)
}

func TestCheckpointImportMarkerLifetime(t *testing.T) {
	dir, key, now := t.TempDir(), strings.Repeat("f", 64), time.Now()
	old := now.Add(-6 * time.Hour)
	record := putCheckpointFile(t, dir, key+".json", "{}", old)
	marker := putCheckpointFile(t, dir, CheckpointImportMarker(key), "", old)
	cleanupCheckpoints(dir, now, checkpointCacheBytes)
	checkCheckpointFiles(t, true, record, marker)
	cleanupCheckpoints(dir, now.Add(CheckpointTTL), checkpointCacheBytes)
	checkCheckpointFiles(t, false, record, marker)
	putCheckpointFile(t, dir, CheckpointImportMarker(key), "", old)
	cleanupCheckpoints(dir, now, checkpointCacheBytes)
	checkCheckpointFiles(t, false, marker)
}

func TestCheckpointFinishMarkerExpiresWithCache(t *testing.T) {
	dir := t.TempDir()
	aged := time.Now().Add(-2 * CheckpointTTL)
	key := strings.Repeat("a", 64)
	expired := putCheckpointFile(t, dir, CheckpointFinishMarker(key), "old", aged)
	recent := putCheckpointFile(t, dir, CheckpointFinishMarker(strings.Repeat("b", 64)), "new", time.Now())
	release, err := AcquireCheckpoint(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cleanupCheckpoints(dir, time.Now(), 0)
	checkCheckpointFiles(t, true, expired, recent)
	release()
	cleanupCheckpoints(dir, time.Now(), 0)
	checkCheckpointFiles(t, false, expired)
	checkCheckpointFiles(t, true, recent)
}

func TestCheckpointEvictionExcludesOtherProcesses(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	older := putCheckpointFile(t, dir, strings.Repeat("a", 64)+".json", "12345678", now.Add(-12*time.Hour))
	newer := putCheckpointFile(t, dir, strings.Repeat("b", 64)+".json", "12345678", now.Add(-8*time.Hour))
	// Hold an independent OS handle, outside the in-process key registry.
	release, err := lockCheckpointFile(filepath.Join(dir, checkpointEvictionLock))
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	defer release()
	cleanupCheckpoints(dir, now, 8)
	checkCheckpointFiles(t, true, older, newer)
	release()
	cleanupCheckpoints(dir, now, 8)
	checkCheckpointFiles(t, false, older)
	checkCheckpointFiles(t, true, newer)
}

func TestCheckpointLegacyReplacementAfterLeaseSurvivesRemoval(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	key := strings.Repeat("e", 64)
	old := now.Add(-2 * CheckpointTTL)
	record := putCheckpointFile(t, dir, key+".json", "old", old)
	output := putCheckpointFile(t, dir, key+".output.tmp", "evidence", old)
	groups, err := checkpointInventory(dir)
	if err != nil {
		t.Fatal(err)
	}
	group := groups[key]
	release := group.acquire(dir)
	if release == nil {
		t.Fatal("missing maintenance lease")
	}
	defer release()
	// Legacy writers can replace the record after the lease check, even
	// with identical size and a coarse filesystem timestamp.
	replacement := putCheckpointFile(t, dir, "replacement", "{}\n", old)
	if err := os.Rename(replacement, record); err != nil {
		t.Fatal(err)
	}
	if err := group.remove(dir); !errors.Is(err, ErrCheckpointBusy) {
		t.Fatalf("stale group removal: %v", err)
	}
	group.pruneOrphans(dir, now)
	checkCheckpointFiles(t, true, record, output)
	if b, err := os.ReadFile(record); err != nil || string(b) != "{}\n" {
		t.Fatal("lost replacement")
	}
}

func TestCheckpointEvictionAccountsForOverlappingCleanup(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	old := putCheckpointFile(t, dir, strings.Repeat("a", 64)+".json", "12345678", now.Add(-12*time.Hour))
	newer := putCheckpointFile(t, dir, strings.Repeat("b", 64)+".json", "12345678", now.Add(-8*time.Hour))
	groups, err := checkpointInventory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	evictCheckpoints(dir, groups, now, 8)
	checkCheckpointFiles(t, true, newer)

	// The disappearing group may sort after the first eviction candidate.
	putCheckpointFile(t, dir, filepath.Base(old), "12345678", now.Add(-12*time.Hour))
	groups, err = checkpointInventory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(newer); err != nil {
		t.Fatal(err)
	}
	evictCheckpoints(dir, groups, now, 8)
	checkCheckpointFiles(t, true, old)
}

func TestCheckpointPruneUsesWriterTimeAndRechecksUnderLease(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("b", 64)
	now := time.Now().UTC().Truncate(time.Second)
	cutoff := now.Add(200 * time.Millisecond)
	record := func(stamp time.Time) string {
		return putCheckpointFile(t, dir, key+".json", `{"pr":"o/r#9","head":"a","key":"`+key+`","updated_at":"`+stamp.Format(time.RFC3339Nano)+`"}`, now)
	}
	for _, when := range []time.Time{time.Time{}, cutoff, now.Add(600 * time.Millisecond)} {
		path := record(when)
		if err := PruneCheckpoints(dir, func(pr, head string, written time.Time) bool { return written.Before(cutoff) }); err != nil {
			t.Fatal(err)
		}
		checkCheckpointFiles(t, true, path)
	}
	path := record(now.Add(100 * time.Millisecond))
	if err := PruneCheckpoints(dir, func(pr, head string, written time.Time) bool {
		record(now.Add(600 * time.Millisecond))
		return true
	}); err != nil {
		t.Fatal(err)
	}
	checkCheckpointFiles(t, true, path)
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
	checkCheckpointFiles(t, false, file)
	checkCheckpointFiles(t, true, output)
	cleanupCheckpoints(dir, time.Now().Add(5*time.Hour), 1)
	checkCheckpointFiles(t, false, output)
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

func TestCheckpointReclaimsLegacyPayloadOnlyAfterReadoptionGrace(t *testing.T) {
	for _, name := range []string{"capacity", "expiry", "abandoned"} {
		t.Run(name, func(t *testing.T) {
			dir, now := t.TempDir(), time.Now()
			key := strings.Repeat("b", 64)
			old := now.Add(-6 * time.Hour)
			limit := int64(0)
			if name == "expiry" {
				old = now.Add(-2 * CheckpointTTL)
				limit = checkpointCacheBytes
			}
			const body = `{"outputs":{"saved":{}}}`
			record := putCheckpointFile(t, dir, key+".json", body, old)
			payload := putCheckpointFile(t, dir, key+".saved.tmp", "original", old)
			before, err := os.Stat(payload)
			if err != nil {
				t.Fatal(err)
			}
			cleanupCheckpoints(dir, now, limit)
			checkCheckpointFiles(t, false, record)
			checkCheckpointFiles(t, true, payload)
			// Another capacity sweep may run before a v7 writer publishes
			// its next JSON. The original result can be many hours old.
			cleanupCheckpoints(dir, now.Add(time.Minute), 0)
			checkCheckpointFiles(t, true, payload)
			if name != "abandoned" {
				putCheckpointFile(t, dir, key+".json", body, now.Add(2*time.Minute))
			}
			cleanupCheckpoints(dir, now.Add(orphanOutputTmpAge+time.Minute), checkpointCacheBytes)
			if name == "abandoned" {
				checkCheckpointFiles(t, false, payload)
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Fatalf("orphan metadata left: %v %v", entries, err)
				}
				return
			}
			checkCheckpointFiles(t, true, record, payload)
			after, err := os.Stat(payload)
			if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
				t.Fatal("rewrote an adopted or hard-linked payload", err)
			}
		})
	}
}

func TestCheckpointLeaseAwareEvictionReclaimsOutputsImmediately(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	key := strings.Repeat("e", 64)
	old := now.Add(-6 * time.Hour)
	record := putCheckpointFile(t, dir, key+".json", `{"pr":"o/r#9","head":"rev","key":"`+key+`","updated_at":"`+old.UTC().Format(time.RFC3339Nano)+`","outputs":{"id":{}}}`, old)
	payload := putCheckpointFile(t, dir, key+".id.tmp", "saved", old)
	cleanupCheckpoints(dir, now, 0)
	checkCheckpointFiles(t, false, record, payload)
}

func TestCheckpointStaleOrphanScanCannotBypassRetirement(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	key := strings.Repeat("a", 64)
	old := now.Add(-8 * time.Hour)
	payload := putCheckpointFile(t, dir, key+".id.tmp", "retained", old)
	stale, err := checkpointInventory(dir)
	if err != nil {
		t.Fatal(err)
	}
	putCheckpointFile(t, dir, key+".json", `{"outputs":{"id":{}}}`, old)
	cleanupCheckpoints(dir, now, 0)
	if release := stale[key].acquire(dir); release != nil {
		release()
		t.Fatal("stale orphan scan ignored new retirement")
	}
	checkCheckpointFiles(t, true, payload, filepath.Join(dir, retirementMarker(key)))
}
