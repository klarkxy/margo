package store

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

func TestResolveLogsDefaultsAndEnvOverride(t *testing.T) {
	t.Setenv("MARGO_DEBUG_LOGS", "")
	got, err := ResolveLogs(Config{})
	if err != nil {
		t.Fatalf("ResolveLogs default: %v", err)
	}
	if got.KeepDays != DefaultLogKeepDays || got.Debug || got.MaxDebugRuns != DefaultMaxDebugLogRuns {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	t.Setenv("MARGO_DEBUG_LOGS", "1")
	got, err = ResolveLogs(Config{})
	if err != nil {
		t.Fatalf("ResolveLogs env debug: %v", err)
	}
	if !got.Debug {
		t.Fatal("expected MARGO_DEBUG_LOGS=1 to enable debug logs")
	}

	if _, err := ResolveLogs(Config{Logs: LogsConfig{KeepDays: -1}}); err == nil {
		t.Fatal("expected error for negative keep_days")
	}
	if _, err := ResolveLogs(Config{Logs: LogsConfig{MaxDebugRuns: -1}}); err == nil {
		t.Fatal("expected error for negative max_debug_runs")
	}
}

func TestCleanupLogsExpiresOldDirsAndBoundsDebugArtifactsPreservingUsage(t *testing.T) {
	cache := t.TempDir()
	restore := SetCacheDirForTest(cache)
	defer restore()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	logsRoot := filepath.Join(cache, "logs")
	if err := os.MkdirAll(logsRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	mkRun := func(name string, age time.Duration, withDebug bool) string {
		dir := filepath.Join(logsRoot, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "usage.json"), []byte(`{"total":{"uncached_input":10}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if withDebug {
			if err := os.WriteFile(filepath.Join(dir, "reviewer-g1.jsonl"), []byte("{\"type\":\"request\"}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "candidates.json"), []byte("[]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		ts := now.Add(-age)
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			_ = os.Chtimes(filepath.Join(dir, e.Name()), ts, ts)
		}
		if err := os.Chtimes(dir, ts, ts); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	expiredDir := mkRun("20261101-expired", 20*24*time.Hour, true)
	oldDebugDir := mkRun("20261204-debug-1", 3*time.Hour, true)
	midDebugDir := mkRun("20261205-debug-2", 2*time.Hour, true)
	newDebugDir := mkRun("20261206-debug-3", 1*time.Hour, true)
	minimalDir := mkRun("20261206-minimal", 30*time.Minute, false)

	CleanupLogs(now, LogSettings{KeepDays: 14, MaxDebugRuns: 2})

	if _, err := os.Stat(expiredDir); !os.IsNotExist(err) {
		t.Fatalf("expected expired dir to be removed, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldDebugDir, "usage.json")); err != nil {
		t.Fatalf("expected usage.json preserved in old debug dir: %v", err)
	}
	for _, removed := range []string{"reviewer-g1.jsonl", "candidates.json"} {
		if _, err := os.Stat(filepath.Join(oldDebugDir, removed)); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed from old debug dir, err = %v", removed, err)
		}
	}
	if info, err := os.Stat(oldDebugDir); err != nil {
		t.Fatal(err)
	} else if want := now.Add(-3 * time.Hour); !info.ModTime().Equal(want) {
		t.Fatalf("old debug dir mtime = %v, want restored %v", info.ModTime(), want)
	}
	for _, keptDir := range []string{midDebugDir, newDebugDir} {
		if _, err := os.Stat(filepath.Join(keptDir, "reviewer-g1.jsonl")); err != nil {
			t.Fatalf("expected reviewer-g1.jsonl retained in %s: %v", keptDir, err)
		}
	}
	if _, err := os.Stat(filepath.Join(minimalDir, "usage.json")); err != nil {
		t.Fatalf("expected minimal dir usage.json preserved: %v", err)
	}
}

func TestResolveLogsNegativeReturnsZeroDebug(t *testing.T) {
	t.Setenv("MARGO_DEBUG_LOGS", "1")
	got, err := ResolveLogs(Config{Logs: LogsConfig{KeepDays: -1, Debug: true}})
	if err == nil {
		t.Fatal("expected error for negative keep_days")
	}
	if got.Debug {
		t.Fatal("expected zero Debug=false on ResolveLogs error")
	}
}

func TestCleanupLogsSkipsActiveLogDir(t *testing.T) {
	cache := t.TempDir()
	restore := SetCacheDirForTest(cache)
	defer restore()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	logsRoot := filepath.Join(cache, "logs")
	activeDir := filepath.Join(logsRoot, "20261101-active")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(activeDir, "reviewer-g1.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-30 * 24 * time.Hour)
	_ = os.Chtimes(filepath.Join(activeDir, "reviewer-g1.jsonl"), old, old)
	_ = os.Chtimes(activeDir, old, old)

	release := AcquireLogDir(activeDir)
	CleanupLogs(now, LogSettings{KeepDays: 1, MaxDebugRuns: 1})
	if _, err := os.Stat(filepath.Join(activeDir, "reviewer-g1.jsonl")); err != nil {
		release()
		t.Fatalf("active log dir was cleaned while locked: %v", err)
	}
	release()
	_ = os.Chtimes(activeDir, old, old)
	CleanupLogs(now, LogSettings{KeepDays: 1, MaxDebugRuns: 1})
	if _, err := os.Stat(activeDir); !os.IsNotExist(err) {
		t.Fatalf("expected released expired dir to be removed, stat err = %v", err)
	}
}

func TestCleanupLogsExpiresOldCheckpoints(t *testing.T) {
	cache := t.TempDir()
	restore := SetCacheDirForTest(cache)
	defer restore()

	cpDir, err := CheckpointsDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	expired := filepath.Join(cpDir, "expired.json")
	fresh := filepath.Join(cpDir, "fresh.json")
	if err := os.WriteFile(expired, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fresh, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTS := now.Add(-15 * 24 * time.Hour)
	_ = os.Chtimes(expired, oldTS, oldTS)

	CleanupLogs(now, LogSettings{KeepDays: 14, MaxDebugRuns: 5})
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatalf("expected expired checkpoint removed, err=%v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("expected fresh checkpoint retained: %v", err)
	}
}

func TestCleanupLogsPreservesMetricsPastMaxDebugRuns(t *testing.T) {
	cache := t.TempDir()
	restore := SetCacheDirForTest(cache)
	defer restore()

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	logsRoot := filepath.Join(cache, "logs")
	if err := os.MkdirAll(logsRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	const totalRuns = DefaultMaxDebugLogRuns + 5
	dirs := make([]string, totalRuns)
	for i := 0; i < totalRuns; i++ {
		name := filepath.Join(logsRoot, time.Date(2026, 12, 24, 0, i, 0, 0, time.UTC).Format("20060102-150405")+"-run")
		if err := os.MkdirAll(name, 0o700); err != nil {
			t.Fatal(err)
		}
		for file, content := range map[string]string{
			"usage.json":        `{"total":{"uncached_input":10}}` + "\n",
			"manifest.json":     `{"mode":"survey"}` + "\n",
			"metrics.json":      `{"schema_version":"margo.metrics/v1"}` + "\n",
			"reviewer-d1.jsonl": `{"type":"request"}` + "\n",
			"agents.json":       `[]` + "\n",
		} {
			if err := os.WriteFile(filepath.Join(name, file), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		ts := now.Add(-time.Duration(totalRuns-i) * time.Minute)
		entries, _ := os.ReadDir(name)
		for _, e := range entries {
			_ = os.Chtimes(filepath.Join(name, e.Name()), ts, ts)
		}
		if err := os.Chtimes(name, ts, ts); err != nil {
			t.Fatal(err)
		}
		dirs[i] = name
	}

	CleanupLogs(now, LogSettings{KeepDays: DefaultLogKeepDays, MaxDebugRuns: DefaultMaxDebugLogRuns})

	// Oldest 5 runs have debug artifacts pruned, but compact summaries survive.
	for _, dir := range dirs[:5] {
		for _, kept := range []string{"usage.json", "manifest.json", "metrics.json"} {
			if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
				t.Fatalf("expected %s preserved in pruned run %s: %v", kept, dir, err)
			}
		}
		for _, pruned := range []string{"reviewer-d1.jsonl", "agents.json"} {
			if _, err := os.Stat(filepath.Join(dir, pruned)); !os.IsNotExist(err) {
				t.Fatalf("expected %s pruned from old run %s, stat err=%v", pruned, dir, err)
			}
		}
	}
	// Newest DefaultMaxDebugLogRuns runs retain both metrics.json and debug logs.
	for _, dir := range dirs[5:] {
		for _, kept := range []string{"metrics.json", "reviewer-d1.jsonl", "agents.json"} {
			if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
				t.Fatalf("expected %s retained in recent run %s: %v", kept, dir, err)
			}
		}
	}
}

func TestCleanupLogsRemovesOrphanCheckpointTmpFiles(t *testing.T) {
	cache := t.TempDir()
	restore := SetCacheDirForTest(cache)
	defer restore()

	cpDir, err := CheckpointsDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	liveCP := filepath.Join(cpDir, key+".json")
	if err := os.WriteFile(liveCP, []byte(`{"outputs":{"liveout":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	referencedTmp := filepath.Join(cpDir, key+".liveout.tmp")
	orphanOutputTmp := filepath.Join(cpDir, key+".deadout.tmp")
	inFlightOutputTmp := filepath.Join(cpDir, key+".inflight.tmp")
	orphanNoCPTmp := filepath.Join(cpDir, "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210.stale.tmp")
	dotAtomicTmp := filepath.Join(cpDir, "."+key+".abcdef123456.tmp")
	freshDotTmp := filepath.Join(cpDir, "."+key+".999999999999.tmp")

	for _, f := range []string{referencedTmp, orphanOutputTmp, inFlightOutputTmp, orphanNoCPTmp, dotAtomicTmp, freshDotTmp} {
		if err := os.WriteFile(f, []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fiveHoursAgo := now.Add(-5 * time.Hour)
	twoHoursAgo := now.Add(-2 * time.Hour)
	thirtyMinsAgo := now.Add(-30 * time.Minute)
	// Older than 4h output cutoff (well under 14-day KeepDays).
	for _, f := range []string{referencedTmp, orphanOutputTmp, orphanNoCPTmp} {
		if err := os.Chtimes(f, fiveHoursAgo, fiveHoursAgo); err != nil {
			t.Fatal(err)
		}
	}
	// 2h old: past 1h dot-temp cutoff, but still within 4h active-review output window.
	for _, f := range []string{dotAtomicTmp, inFlightOutputTmp} {
		if err := os.Chtimes(f, twoHoursAgo, twoHoursAgo); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{liveCP, freshDotTmp} {
		if err := os.Chtimes(f, thirtyMinsAgo, thirtyMinsAgo); err != nil {
			t.Fatal(err)
		}
	}

	// Test even with KeepDays=0 to verify orphan .tmp cleanup runs independently.
	CleanupLogs(now, LogSettings{KeepDays: 0, MaxDebugRuns: 5})

	for _, removed := range []string{orphanOutputTmp, orphanNoCPTmp, dotAtomicTmp} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected orphan temp %s removed, stat err = %v", filepath.Base(removed), err)
		}
	}
	for _, kept := range []string{liveCP, referencedTmp, inFlightOutputTmp, freshDotTmp} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s retained, err = %v", filepath.Base(kept), err)
		}
	}
}

func TestAcquireLogDirOverlappingRefCountKeepsLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, activeLogLockName)

	r1 := AcquireLogDir(dir)
	r2 := AcquireLogDir(dir)

	if !isLogDirActive(dir) {
		r2()
		r1()
		t.Fatal("expected log dir active while both references are held")
	}

	// Releasing r2 first (and even twice) must keep .active.lock present and locked.
	r2()
	r2()

	if _, err := os.Stat(lockPath); err != nil {
		r1()
		t.Fatalf("expected %s to remain present after releasing second ref: %v", activeLogLockName, err)
	}
	if !isLogDirActive(dir) {
		r1()
		t.Fatal("expected log dir to remain active while r1 is still held")
	}

	probe := flock.New(lockPath)
	locked, err := probe.TryLock()
	if err != nil {
		r1()
		t.Fatalf("probe TryLock error: %v", err)
	}
	if locked {
		_ = probe.Unlock()
		r1()
		t.Fatal("expected .active.lock to remain exclusively locked while r1 is held")
	}

	// Releasing r1 drops refs to 0 and unlocks the flock without unlinking .active.lock.
	r1()
	r1()

	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected %s to remain on disk after release: %v", activeLogLockName, err)
	}
	if isLogDirActive(dir) {
		t.Fatal("expected log dir inactive after all references are released")
	}

	locked, err = probe.TryLock()
	if err != nil {
		t.Fatalf("probe TryLock after release error: %v", err)
	}
	if !locked {
		t.Fatal("expected external TryLock to succeed after all references are released")
	}
	_ = probe.Unlock()
}

func TestAcquireLogDirConcurrentAcquireRelease(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, activeLogLockName)

	const workers = 16
	acquired := make(chan struct{}, workers)
	proceed := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)

	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			release := AcquireLogDir(dir)
			acquired <- struct{}{}
			<-proceed
			release()
			release() // idempotent double release
		}()
	}

	for i := 0; i < workers; i++ {
		<-acquired
	}

	if !isLogDirActive(dir) {
		close(proceed)
		wg.Wait()
		t.Fatal("expected log dir active while all workers hold references")
	}
	probe := flock.New(lockPath)
	locked, err := probe.TryLock()
	if err != nil {
		close(proceed)
		wg.Wait()
		t.Fatalf("probe TryLock error: %v", err)
	}
	if locked {
		_ = probe.Unlock()
		close(proceed)
		wg.Wait()
		t.Fatal("expected .active.lock held while workers are active")
	}

	close(proceed)
	wg.Wait()

	if isLogDirActive(dir) {
		t.Fatal("expected log dir inactive after all workers released")
	}
	locked, err = probe.TryLock()
	if err != nil {
		t.Fatalf("probe TryLock after workers released error: %v", err)
	}
	if !locked {
		t.Fatal("expected external TryLock to succeed after all workers released")
	}
	_ = probe.Unlock()
}

func TestAcquireLogDirDoesNotUnlinkExternalLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, activeLogLockName)

	external := flock.New(lockPath)
	locked, err := external.TryLock()
	if err != nil || !locked {
		t.Fatalf("external TryLock failed: locked=%v err=%v", locked, err)
	}
	defer func() { _ = external.Unlock() }()

	release := AcquireLogDir(dir)
	release()

	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected external %s to remain present: %v", activeLogLockName, err)
	}
	if !isLogDirActive(dir) {
		t.Fatal("expected log dir to remain active while external process holds flock")
	}
}

func TestAcquireLogDirMissingDirHandledGracefully(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	release := AcquireLogDir(missingDir)
	if !isLogDirActive(missingDir) {
		release()
		t.Fatal("expected missing dir to be tracked as active in-process until released")
	}
	release()
	if isLogDirActive(missingDir) {
		t.Fatal("expected missing dir to be inactive after release")
	}
}

func TestAcquireLogDirRetriesLockOnOverlappingAcquireAfterExternalRelease(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, activeLogLockName)

	external := flock.New(lockPath)
	locked, err := external.TryLock()
	if err != nil || !locked {
		t.Fatalf("external TryLock failed: locked=%v err=%v", locked, err)
	}

	// First acquisition observes external lock and tracks in-process ref with locked=false.
	r1 := AcquireLogDir(dir)

	// External holder releases before a second overlapping caller acquires.
	if err := external.Unlock(); err != nil {
		r1()
		t.Fatalf("external Unlock failed: %v", err)
	}

	r2 := AcquireLogDir(dir)

	// Release r1; r2 must still hold the upgraded cross-process flock.
	r1()

	probe := flock.New(lockPath)
	locked, err = probe.TryLock()
	if err != nil {
		r2()
		t.Fatalf("probe TryLock error: %v", err)
	}
	if locked {
		_ = probe.Unlock()
		r2()
		t.Fatal("expected overlapping AcquireLogDir to acquire cross-process lock after external release")
	}

	r2()

	locked, err = probe.TryLock()
	if err != nil {
		t.Fatalf("probe TryLock after release error: %v", err)
	}
	if !locked {
		t.Fatal("expected external TryLock to succeed after all references released")
	}
	_ = probe.Unlock()
}

func TestLatestDirModTimeIgnoresActiveLock(t *testing.T) {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	fallback := base.Add(-48 * time.Hour)
	artifactTS := base.Add(-24 * time.Hour)
	lockTS := base

	t.Run("ignores newer active lock when log artifacts exist", func(t *testing.T) {
		dir := t.TempDir()
		artifact := filepath.Join(dir, "usage.json")
		lockFile := filepath.Join(dir, activeLogLockName)
		if err := os.WriteFile(artifact, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lockFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(artifact, artifactTS, artifactTS); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(lockFile, lockTS, lockTS); err != nil {
			t.Fatal(err)
		}

		got := latestDirModTime(dir, fallback)
		if !got.Equal(artifactTS) {
			t.Fatalf("latestDirModTime = %v, want artifact mtime %v (ignoring %s at %v)", got, artifactTS, activeLogLockName, lockTS)
		}
	})

	t.Run("returns fallback when only active lock exists", func(t *testing.T) {
		dir := t.TempDir()
		lockFile := filepath.Join(dir, activeLogLockName)
		if err := os.WriteFile(lockFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(lockFile, lockTS, lockTS); err != nil {
			t.Fatal(err)
		}

		got := latestDirModTime(dir, fallback)
		if !got.Equal(fallback) {
			t.Fatalf("latestDirModTime = %v, want fallback %v (ignoring %s at %v)", got, fallback, activeLogLockName, lockTS)
		}
	})

	t.Run("CleanupLogs expires old dir despite fresh active lock mtime", func(t *testing.T) {
		cache := t.TempDir()
		restore := SetCacheDirForTest(cache)
		defer restore()

		logsRoot := filepath.Join(cache, "logs")
		dir := filepath.Join(logsRoot, "20261101-expired-with-lock")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		artifact := filepath.Join(dir, "usage.json")
		lockFile := filepath.Join(dir, activeLogLockName)
		if err := os.WriteFile(artifact, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lockFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		oldTS := base.Add(-20 * 24 * time.Hour)
		if err := os.Chtimes(artifact, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(lockFile, base, base); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}

		CleanupLogs(base, LogSettings{KeepDays: 14, MaxDebugRuns: 5})
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected expired dir with fresh %s to be removed, stat err = %v", activeLogLockName, err)
		}
	})
}
