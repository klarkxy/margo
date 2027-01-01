//go:build windows

package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/proc"
	"golang.org/x/sys/windows"
)

func TestImportTreeWindowsHelper(t *testing.T) {
	role := os.Getenv("MARGO_TEST_IMPORT_ROLE")
	if role == "" {
		return
	}
	switch role {
	case "wrapper-block-read":
		child := exec.Command(os.Args[0], "-test.run=^TestImportTreeWindowsHelper$")
		child.Env = append(os.Environ(), "MARGO_TEST_IMPORT_ROLE=child-block-read")
		child.Stdin = os.Stdin
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(11)
		}
		_ = child.Process.Release()
		os.Exit(0)

	case "child-block-read":
		if pidFile := os.Getenv("MARGO_TEST_IMPORT_PIDFILE"); pidFile != "" {
			tmp := pidFile + ".tmp"
			_ = os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600)
			_ = os.Rename(tmp, pidFile)
		}
		// Hold inherited stdout/stdin open without emitting blob headers.
		time.Sleep(60 * time.Second)
		os.Exit(0)

	case "wrapper-emit-one-then-block":
		child := exec.Command(os.Args[0], "-test.run=^TestImportTreeWindowsHelper$")
		child.Env = append(os.Environ(), "MARGO_TEST_IMPORT_ROLE=child-emit-one-then-block")
		child.Stdin = os.Stdin
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(12)
		}
		_ = child.Process.Release()
		os.Exit(0)

	case "child-emit-one-then-block":
		if pidFile := os.Getenv("MARGO_TEST_IMPORT_PIDFILE"); pidFile != "" {
			tmp := pidFile + ".tmp"
			_ = os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600)
			_ = os.Rename(tmp, pidFile)
		}
		// Emit the first requested blob (or a malformed/valid payload) then stay alive
		// holding stdout open so an early applyChanges error must terminate this child.
		oid := os.Getenv("MARGO_TEST_IMPORT_FIRST_OID")
		body := os.Getenv("MARGO_TEST_IMPORT_FIRST_BODY")
		fmt.Fprintf(os.Stdout, "%s blob %d\n%s\n", oid, len(body), body)
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
}

func waitForImportPID(t *testing.T, pidFile string, timeout time.Duration) (int, windows.Handle) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data))); parseErr == nil && pid > 0 {
				h, openErr := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
				if openErr == nil {
					t.Cleanup(func() {
						_ = windows.TerminateProcess(h, 1)
						_ = windows.CloseHandle(h)
					})
				}
				return pid, h
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for helper child PID in %s", pidFile)
	return 0, 0
}

func assertImportChildDead(t *testing.T, pid int, h windows.Handle) {
	t.Helper()
	if h == 0 {
		var err error
		h, err = windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		if err != nil {
			return
		}
		defer func() { _ = windows.CloseHandle(h) }()
	}
	ev, err := windows.WaitForSingleObject(h, 2000)
	if err != nil {
		t.Fatalf("WaitForSingleObject(pid=%d): %v", pid, err)
	}
	if ev != windows.WAIT_OBJECT_0 {
		_ = windows.TerminateProcess(h, 1)
		t.Fatalf("orphaned importTree child pid %d survived cleanup (event=%d)", pid, ev)
	}
}

func TestSyncSnapshotImportTreeCancelKillsOrphanAndReleasesLock(t *testing.T) {
	f := fakeSnapshots(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package a\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD"))
	writeFile(t, dir, "b.go", "package b\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "head")
	head := strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD"))

	pidFile := filepath.Join(t.TempDir(), "orphan.pid")
	origCmd := catFileBatchCommand
	catFileBatchCommand = func(ctx context.Context, _ string) (*exec.Cmd, error) {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestImportTreeWindowsHelper$")
		cmd.Env = append(os.Environ(),
			"MARGO_TEST_IMPORT_ROLE=wrapper-block-read",
			"MARGO_TEST_IMPORT_PIDFILE="+pidFile,
		)
		proc.HideWindow(cmd)
		cmd.WaitDelay = proc.DefaultWaitDelay
		return cmd, nil
	}
	t.Cleanup(func() { catFileBatchCommand = origCmd })

	input := &ReviewInput{MainDir: dir, Base: base, Head: head}
	opts := PROptions{LayerFS: layerfs.Config{SyncTimeout: "30s"}}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	type syncResult struct {
		err error
	}
	resCh := make(chan syncResult, 1)
	go func() {
		_, rel, err := syncSnapshot(ctx, input, opts)
		if rel != nil {
			rel()
		}
		resCh <- syncResult{err: err}
	}()

	pid, h := waitForImportPID(t, pidFile, 10*time.Second)
	start := time.Now()
	cancel()

	select {
	case res := <-resCh:
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("syncSnapshot took %v to unblock after cancel", elapsed)
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("syncSnapshot err = %v, want context.Canceled", res.err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("syncSnapshot hung after cancel with orphaned cat-file child")
	}

	assertImportChildDead(t, pid, h)

	// Interrupted import must not have published any commit branch or leaked its staging branch.
	for name := range f.trees {
		if strings.HasPrefix(name, "c_") || strings.HasPrefix(name, "tmp_") {
			t.Fatalf("interrupted import left snapshot branch %q behind", name)
		}
	}

	// Restore real git cat-file --batch and verify the writer lock was released cleanly
	// so a second review acquires the lock immediately and completes.
	catFileBatchCommand = origCmd
	snap, release, err := syncSnapshot(t.Context(), input, opts)
	if err != nil {
		t.Fatalf("second syncSnapshot failed (lock poisoned?): %v", err)
	}
	defer release()
	if snap == nil || snap.Base == "" || snap.Head == "" {
		t.Fatalf("unexpected snapshot after retry: %+v", snap)
	}
}

func TestSyncSnapshotImportTreeEarlyApplyErrorKillsOrphanAndReleasesLock(t *testing.T) {
	fakeSnapshots(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "hello\n")
	writeFile(t, dir, "b.txt", "world\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD"))

	pidFile := filepath.Join(t.TempDir(), "orphan-early.pid")
	origCmd := catFileBatchCommand
	// Emit a mismatched blob header so applyChanges fails immediately while the
	// orphaned child keeps stdout open for 60s.
	catFileBatchCommand = func(ctx context.Context, _ string) (*exec.Cmd, error) {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestImportTreeWindowsHelper$")
		cmd.Env = append(os.Environ(),
			"MARGO_TEST_IMPORT_ROLE=wrapper-emit-one-then-block",
			"MARGO_TEST_IMPORT_PIDFILE="+pidFile,
			"MARGO_TEST_IMPORT_FIRST_OID=0000000000000000000000000000000000000000",
			"MARGO_TEST_IMPORT_FIRST_BODY=bad",
		)
		proc.HideWindow(cmd)
		cmd.WaitDelay = proc.DefaultWaitDelay
		return cmd, nil
	}
	t.Cleanup(func() { catFileBatchCommand = origCmd })

	input := &ReviewInput{MainDir: dir, Base: base, Head: base}
	opts := PROptions{LayerFS: layerfs.Config{SyncTimeout: "30s"}}
	start := time.Now()
	_, rel, err := syncSnapshot(t.Context(), input, opts)
	if rel != nil {
		rel()
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("syncSnapshot took %v on early applyChanges error", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "invalid cat-file blob header") {
		t.Fatalf("syncSnapshot err = %v, want invalid cat-file blob header", err)
	}

	// Verify the pipe-holding child was terminated promptly.
	if data, rerr := os.ReadFile(pidFile); rerr == nil {
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && pid > 0 {
			assertImportChildDead(t, pid, 0)
		}
	}

	// Verify writer lock is free and real sync succeeds immediately.
	catFileBatchCommand = origCmd
	snap, release, err := syncSnapshot(t.Context(), input, opts)
	if err != nil {
		t.Fatalf("subsequent syncSnapshot failed: %v", err)
	}
	defer release()
	if snap == nil || snap.Base == "" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func runGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}
