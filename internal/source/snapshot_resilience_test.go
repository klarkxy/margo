package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

func TestSnapshotNonStrictLockCapAndStrictUnchanged(t *testing.T) {
	f := fakeSnapshots(t)
	opts := snapshotRange(t)
	opts.FSBackend = "layerfs"
	opts.LayerFS.SyncTimeout = "5s"

	// Prime the cache once so we know the exact repo_*.json.lock path.
	warmInput, warmCleanup, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	warmCleanup()

	cacheDir, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	matches, err := filepath.Glob(filepath.Join(cacheDir, "layerfs-index", "repo_*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 snapshot index file, got %v (err=%v)", matches, err)
	}
	lockPath := matches[0] + ".lock"

	origLockTimeout := nonStrictLockTimeout
	nonStrictLockTimeout = 80 * time.Millisecond
	t.Cleanup(func() { nonStrictLockTimeout = origLockTimeout })

	holder := flock.New(lockPath)
	if err := holder.Lock(); err != nil {
		t.Fatal(err)
	}
	var unlockOnce sync.Once
	unlockHolder := func() {
		unlockOnce.Do(func() {
			_ = holder.Unlock()
		})
	}
	t.Cleanup(unlockHolder)

	// Non-strict syncSnapshot must cap lock wait at nonStrictLockTimeout (80ms)
	// instead of burning the 5s SyncTimeout.
	start := time.Now()
	_, _, err = syncSnapshot(t.Context(), warmInput, PROptions{
		FSBackend: "layerfs",
		LayerFS:   layerfs.Config{SyncTimeout: "5s"},
	})
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("non-strict syncSnapshot waited %v, expected ~80ms cap", elapsed)
	}
	var opErr *layerfs.OpError
	if !errors.As(err, &opErr) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected *layerfs.OpError wrapping DeadlineExceeded, got %v", err)
	}
	if opErr.Op != "writer_lock" || opErr.Source != layerfs.TimeoutLockWait || opErr.Limit != 80*time.Millisecond {
		t.Fatalf("unexpected lock-wait OpError: %+v", opErr)
	}
	if !strings.Contains(err.Error(), "writer_lock") || !strings.Contains(err.Error(), "lock_wait") {
		t.Fatalf("lock-wait error missing attribution: %q", err.Error())
	}

	// Non-strict Prepare falls back promptly to git-tree with lock_wait warning.
	origLog := logf
	var warnings []string
	logf = func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() {
		waitWorktreeTrims()
		logf = origLog
	})

	fbStart := time.Now()
	fbInput, fbCleanup, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatalf("non-strict Prepare fallback failed: %v", err)
	}
	fbCleanup()
	if time.Since(fbStart) > 2*time.Second {
		t.Fatalf("non-strict Prepare waited too long on held lock: %v", time.Since(fbStart))
	}
	if fbInput.FS == nil || fbInput.FS.Name() != "git-tree" {
		t.Fatalf("expected git-tree fallback on lock contention, got %v", fbInput.FS)
	}
	if len(warnings) == 0 || !strings.Contains(warnings[0], "writer_lock") || !strings.Contains(warnings[0], "lock_wait") {
		t.Fatalf("expected lock_wait attribution in warning, got %v", warnings)
	}

	// Strict mode must NOT apply the 80ms non-strict lock cap: releasing the lock
	// after 220ms (> 80ms, < 5s sync_timeout) must allow strict sync to succeed.
	doneUnlock := make(chan struct{})
	go func() {
		defer close(doneUnlock)
		time.Sleep(220 * time.Millisecond)
		unlockHolder()
	}()
	t.Cleanup(func() { <-doneUnlock })
	strictStart := time.Now()
	snap, release, err := syncSnapshot(t.Context(), warmInput, PROptions{
		FSBackend: "layerfs-strict",
		LayerFS:   layerfs.Config{SyncTimeout: "5s"},
	})
	if err != nil {
		t.Fatalf("strict syncSnapshot should wait past non-strict cap and succeed: %v", err)
	}
	release()
	if snap == nil || snap.Head == "" || time.Since(strictStart) < 150*time.Millisecond {
		t.Fatalf("strict syncSnapshot did not wait for held lock: elapsed=%v snap=%+v", time.Since(strictStart), snap)
	}
	if f.strictProbes == 0 {
		t.Fatal("expected strict syncSnapshot to invoke ProbeStrict")
	}
}

func TestCommittedLayerFSFallbackChain(t *testing.T) {
	t.Run("reuses committedInput and falls back to verified git-tree", func(t *testing.T) {
		f := fakeSnapshots(t)
		opts := snapshotRange(t)
		opts.FSBackend = "layerfs"
		f.probeErr = &layerfs.OpError{
			Op:      "probe",
			Source:  layerfs.TimeoutCall,
			Limit:   15 * time.Second,
			Elapsed: 15 * time.Second,
			Err:     context.DeadlineExceeded,
		}

		origGitRun := gitRun
		diffCalls := 0
		gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "diff" {
				diffCalls++
			}
			return origGitRun(ctx, dir, args...)
		}
		t.Cleanup(func() {
			waitWorktreeTrims()
			gitRun = origGitRun
		})

		origVerify := verifyGitTree
		verifyCalls := 0
		var verifiedBase, verifiedHead string
		verifyGitTree = func(ctx context.Context, dir, baseSHA, headSHA string) error {
			verifyCalls++
			verifiedBase, verifiedHead = baseSHA, headSHA
			return origVerify(ctx, dir, baseSHA, headSHA)
		}
		t.Cleanup(func() { verifyGitTree = origVerify })

		origLog := logf
		var warnings []string
		logf = func(format string, args ...any) {
			warnings = append(warnings, fmt.Sprintf(format, args...))
		}
		t.Cleanup(func() {
			waitWorktreeTrims()
			logf = origLog
		})

		headSHA := gitOutput(t, opts.RepoDir, "rev-parse", "HEAD")
		baseSHA := gitOutput(t, opts.RepoDir, "rev-parse", "HEAD^")

		input, cleanup, err := Prepare(t.Context(), opts)
		if err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		defer cleanup()

		if input.FS == nil || input.FS.Name() != "git-tree" || !input.IsFrozen() || input.RepoDir != opts.RepoDir {
			t.Fatalf("expected zero-disk git-tree fallback: repo=%q fs=%v frozen=%v", input.RepoDir, input.FS, input.IsFrozen())
		}
		if diffCalls != 1 {
			t.Fatalf("expected committedInput reuse (1 git diff call), got %d", diffCalls)
		}
		if verifyCalls != 1 || verifiedBase != baseSHA || verifiedHead != headSHA {
			t.Fatalf("verifyGitTree called %d times with (%s, %s), want 1 time with (%s, %s)", verifyCalls, verifiedBase, verifiedHead, baseSHA, headSHA)
		}
		if len(warnings) == 0 || !strings.Contains(warnings[0], "LayerFS unavailable, using git-tree") || !strings.Contains(warnings[0], "call_timeout") {
			t.Fatalf("unexpected fallback warning: %v", warnings)
		}

		// Mutate disk after Prepare; git-tree fallback must remain pinned to commits.
		writeFile(t, opts.RepoDir, "after", "dirty")
		headBlob, err := input.FS.ReadHead(t.Context(), "after")
		if err != nil || headBlob.Content != "new" {
			t.Fatalf("git-tree ReadHead = %+v, %v", headBlob, err)
		}
		baseBlob, err := input.FS.ReadBase(t.Context(), "before")
		if err != nil || baseBlob.Content != "old" {
			t.Fatalf("git-tree ReadBase = %+v, %v", baseBlob, err)
		}
	})

	t.Run("falls back to worktree when both LayerFS and git-tree fail", func(t *testing.T) {
		f := fakeSnapshots(t)
		opts := snapshotRange(t)
		opts.FSBackend = "layerfs"
		f.probeErr = &layerfs.Error{Code: "Unavailable", Message: "offline"}

		origVerify := verifyGitTree
		verifyGitTree = func(context.Context, string, string, string) error {
			return errors.New("missing git tree object")
		}
		t.Cleanup(func() { verifyGitTree = origVerify })

		origLog := logf
		var warnings []string
		logf = func(format string, args ...any) {
			warnings = append(warnings, fmt.Sprintf(format, args...))
		}
		t.Cleanup(func() {
			waitWorktreeTrims()
			logf = origLog
		})

		input, cleanup, err := Prepare(t.Context(), opts)
		if err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		defer cleanup()

		if input.FS == nil || input.FS.Name() != "local" || !input.IsFrozen() || input.RepoDir == opts.RepoDir {
			t.Fatalf("expected local worktree fallback: repo=%q fs=%v frozen=%v", input.RepoDir, input.FS, input.IsFrozen())
		}
		if len(warnings) == 0 || !strings.Contains(warnings[0], "LayerFS unavailable") || !strings.Contains(warnings[0], "git-tree unavailable") {
			t.Fatalf("expected combined LayerFS + git-tree warning, got %v", warnings)
		}
	})

	t.Run("incremental PR fallback verifies input.Base (since)", func(t *testing.T) {
		clone, base, since := prFixture(t)
		f := fakeSnapshots(t)
		f.probeErr = &layerfs.Error{Code: "Unavailable", Message: "offline"}

		origin := strings.TrimSpace(gitOutput(t, clone, "config", "--get", "remote.origin.url"))
		runGit(t, origin, "checkout", since)
		writeFile(t, origin, "next", "added")
		runGit(t, origin, "add", ".")
		runGit(t, origin, "commit", "-m", "next")
		head := gitOutput(t, origin, "rev-parse", "HEAD")
		runGit(t, origin, "update-ref", "refs/pull/1/head", head)

		origVerify := verifyGitTree
		var verifiedBase, verifiedHead string
		verifyGitTree = func(ctx context.Context, dir, baseSHA, headSHA string) error {
			verifiedBase, verifiedHead = baseSHA, headSHA
			return origVerify(ctx, dir, baseSHA, headSHA)
		}
		t.Cleanup(func() { verifyGitTree = origVerify })

		input, release, err := PreparePR(t.Context(), PROptions{
			RepoDir:   clone,
			PR:        &PRRef{Number: 1},
			BaseSHA:   base,
			HeadSHA:   head,
			Since:     since,
			FSBackend: "layerfs",
		})
		if err != nil {
			t.Fatalf("PreparePR failed: %v", err)
		}
		defer release()

		if input.FS == nil || input.FS.Name() != "git-tree" {
			t.Fatalf("expected git-tree fallback for incremental PR, got %v", input.FS)
		}
		if verifiedBase != since || verifiedHead != head {
			t.Fatalf("verifyGitTree received (%s, %s), want (%s, %s)", verifiedBase, verifiedHead, since, head)
		}
		id := input.FS.Identity()
		if id.Base != since || id.Head != head {
			t.Fatalf("unexpected git-tree identity: %+v", id)
		}
	})

	t.Run("layerfs-strict fails without falling back", func(t *testing.T) {
		f := fakeSnapshots(t)
		opts := snapshotRange(t)
		opts.FSBackend = "layerfs-strict"
		f.probeErr = &layerfs.Error{Code: "Unavailable", Message: "offline"}

		origVerify := verifyGitTree
		verifyCalled := false
		verifyGitTree = func(ctx context.Context, dir, baseSHA, headSHA string) error {
			verifyCalled = true
			return origVerify(ctx, dir, baseSHA, headSHA)
		}
		t.Cleanup(func() { verifyGitTree = origVerify })

		if _, _, err := Prepare(t.Context(), opts); !layerfs.IsCode(err, "Unavailable") {
			t.Fatalf("expected Unavailable error in strict mode, got %v", err)
		}
		if verifyCalled {
			t.Fatal("layerfs-strict must not attempt git-tree fallback")
		}
	})
}

func TestSnapshotSyncTimeoutAttribution(t *testing.T) {
	f := fakeSnapshots(t)
	opts := snapshotRange(t)
	opts.FSBackend = "layerfs-strict"
	opts.LayerFS.SyncTimeout = "30ms"
	f.timeout = true

	_, _, err := Prepare(t.Context(), opts)
	var opErr *layerfs.OpError
	if !errors.As(err, &opErr) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected *layerfs.OpError wrapping DeadlineExceeded, got %v", err)
	}
	if opErr.Op != "probe" || opErr.Source != layerfs.TimeoutSync || opErr.Limit != 30*time.Millisecond {
		t.Fatalf("unexpected sync_timeout OpError: %+v", opErr)
	}
}

func TestSnapshotNonStrictWriterLockOSErrorNotMisclassifiedAsLockWait(t *testing.T) {
	fakeSnapshots(t)
	opts := snapshotRange(t)
	opts.FSBackend = "layerfs"
	opts.LayerFS.SyncTimeout = "5s"

	// Prime cache to get the exact index path, then replace the .lock path with
	// a directory so flock.TryLockContext fails immediately with an OS error.
	warmInput, warmCleanup, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	warmCleanup()

	cacheDir, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	matches, err := filepath.Glob(filepath.Join(cacheDir, "layerfs-index", "repo_*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 snapshot index file, got %v (err=%v)", matches, err)
	}
	lockPath := matches[0] + ".lock"
	_ = os.Remove(lockPath)
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(lockPath) })

	_, _, err = syncSnapshot(t.Context(), warmInput, PROptions{
		FSBackend: "layerfs",
		LayerFS:   layerfs.Config{SyncTimeout: "5s"},
	})
	if err == nil {
		t.Fatal("expected writer_lock OS error when .lock is a directory")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("non-timeout writer_lock OS error misclassified as context error: %v", err)
	}
	var opErr *layerfs.OpError
	if errors.As(err, &opErr) && opErr.Source == layerfs.TimeoutLockWait {
		t.Fatalf("non-timeout writer_lock OS error misclassified as lock_wait: %+v", opErr)
	}
	if !strings.Contains(err.Error(), "writer_lock") {
		t.Fatalf("expected writer_lock attribution, got %q", err.Error())
	}
}
