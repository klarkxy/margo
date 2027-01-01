//go:build windows

package proc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsProcTreeHelper(t *testing.T) {
	role := os.Getenv("MARGO_TEST_WINPROC_ROLE")
	if role == "" {
		return
	}
	switch role {
	case "wrapper-exit-immediately":
		// Mimic Windows git.exe wrapper: spawn a pipe-holding child and exit
		// immediately with code 0 without waiting for the child.
		child := exec.Command(os.Args[0], "-test.run=^TestWindowsProcTreeHelper$")
		child.Env = append(os.Environ(), "MARGO_TEST_WINPROC_ROLE=grandchild-hold-pipes")
		child.Stdin = os.Stdin
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "spawn grandchild: %v\n", err)
			os.Exit(11)
		}
		_ = child.Process.Release()
		os.Exit(0)

	case "grandchild-hold-pipes":
		if pidFile := os.Getenv("MARGO_TEST_WINPROC_PIDFILE"); pidFile != "" {
			tmp := pidFile + ".tmp"
			_ = os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600)
			_ = os.Rename(tmp, pidFile)
		}
		fmt.Fprintln(os.Stdout, "READY")
		// Hold inherited stdin/stdout/stderr open indefinitely until killed.
		time.Sleep(60 * time.Second)
		os.Exit(0)

	case "wrapper-block-stdin":
		child := exec.Command(os.Args[0], "-test.run=^TestWindowsProcTreeHelper$")
		child.Env = append(os.Environ(), "MARGO_TEST_WINPROC_ROLE=grandchild-block-stdin")
		child.Stdin = os.Stdin
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "spawn grandchild: %v\n", err)
			os.Exit(12)
		}
		_ = child.Process.Release()
		os.Exit(0)

	case "grandchild-block-stdin":
		if pidFile := os.Getenv("MARGO_TEST_WINPROC_PIDFILE"); pidFile != "" {
			tmp := pidFile + ".tmp"
			_ = os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600)
			_ = os.Rename(tmp, pidFile)
		}
		fmt.Fprintln(os.Stdout, "READY")
		// Never read stdin; hold stdin/stdout/stderr open until killed.
		time.Sleep(60 * time.Second)
		os.Exit(0)

	case "check-handle":
		raw := os.Getenv("MARGO_TEST_WINPROC_HANDLE")
		val, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			os.Exit(21)
		}
		var dup windows.Handle
		cur := windows.CurrentProcess()
		if err := windows.DuplicateHandle(cur, windows.Handle(val), cur, &dup, 0, false, windows.DUPLICATE_SAME_ACCESS); err == nil {
			_ = windows.CloseHandle(dup)
			fmt.Fprint(os.Stdout, "INHERITED")
			os.Exit(22)
		}
		fmt.Fprint(os.Stdout, "ISOLATED")
		os.Exit(0)
	}
}

func winHelperCmd(ctx context.Context, role, pidFile string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsProcTreeHelper$")
	env := append(os.Environ(), "MARGO_TEST_WINPROC_ROLE="+role)
	if pidFile != "" {
		env = append(env, "MARGO_TEST_WINPROC_PIDFILE="+pidFile)
	}
	cmd.Env = env
	HideWindow(cmd)
	return cmd
}

func waitForPIDFile(t *testing.T, pidFile string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data))); parseErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for grandchild PID in %s", pidFile)
	return 0
}

func openProcessForCheck(pid int) (windows.Handle, error) {
	return windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
}

func assertProcessExited(t *testing.T, pid int, h windows.Handle, timeout time.Duration) {
	t.Helper()
	if h == 0 {
		var err error
		h, err = openProcessForCheck(pid)
		if err != nil {
			// Process no longer exists.
			return
		}
		defer func() { _ = windows.CloseHandle(h) }()
	}
	ev, err := windows.WaitForSingleObject(h, uint32(timeout.Milliseconds()))
	if err != nil {
		t.Fatalf("WaitForSingleObject(pid=%d): %v", pid, err)
	}
	if ev != windows.WAIT_OBJECT_0 {
		_ = windows.TerminateProcess(h, 1)
		t.Fatalf("grandchild pid %d survived cleanup (WaitForSingleObject=%d)", pid, ev)
	}
}

func TestWindowsWrapperExitImmediatelyCancelKillsGrandchild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := winHelperCmd(ctx, "wrapper-exit-immediately", pidFile)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.WaitDelay = 5 * time.Second

	mp, err := Start(ctx, cmd)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !mp.Contained() {
		_ = mp.Terminate()
		_ = mp.Wait()
		t.Skip("host environment blocked Windows Job Object containment")
	}

	grandchildPID := waitForPIDFile(t, pidFile, 10*time.Second)
	gh, openErr := openProcessForCheck(grandchildPID)
	if openErr == nil {
		t.Cleanup(func() {
			_ = windows.TerminateProcess(gh, 1)
			_ = windows.CloseHandle(gh)
		})
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- mp.Wait()
	}()

	// Give wrapper time to exit while grandchild stays alive holding stdout open.
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case err := <-waitDone:
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("Wait took %v after cancel, expected prompt termination", elapsed)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait hung after context cancellation with wrapper-exited pipe-holding grandchild")
	}

	assertProcessExited(t, grandchildPID, gh, 2*time.Second)
}

func TestWindowsWrapperExitImmediatelyWaitDelayKillsGrandchild(t *testing.T) {
	ctx := t.Context()
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := winHelperCmd(ctx, "wrapper-exit-immediately", pidFile)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.WaitDelay = 300 * time.Millisecond

	mp, err := Start(ctx, cmd)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !mp.Contained() {
		_ = mp.Terminate()
		_ = mp.Wait()
		t.Skip("host environment blocked Windows Job Object containment")
	}

	grandchildPID := waitForPIDFile(t, pidFile, 10*time.Second)
	gh, openErr := openProcessForCheck(grandchildPID)
	if openErr == nil {
		t.Cleanup(func() {
			_ = windows.TerminateProcess(gh, 1)
			_ = windows.CloseHandle(gh)
		})
	}

	start := time.Now()
	err = mp.Wait()
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("Wait took %v with WaitDelay=300ms", elapsed)
	}
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("Wait err = %v, want exec.ErrWaitDelay", err)
	}

	assertProcessExited(t, grandchildPID, gh, 2*time.Second)
}

func TestWindowsStartStdoutPipeWrapperExitCancelUnblocksReadAndKillsGrandchild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := winHelperCmd(ctx, "wrapper-exit-immediately", pidFile)

	mp, stdout, err := StartStdoutPipe(ctx, cmd)
	if err != nil {
		t.Fatalf("StartStdoutPipe: %v", err)
	}
	if !mp.Contained() {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		t.Skip("host environment blocked Windows Job Object containment")
	}

	br := bufio.NewReader(stdout)
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "READY" {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		t.Fatalf("ReadString(READY) = %q, err=%v", line, err)
	}

	grandchildPID := waitForPIDFile(t, pidFile, 5*time.Second)
	gh, openErr := openProcessForCheck(grandchildPID)
	if openErr == nil {
		t.Cleanup(func() {
			_ = windows.TerminateProcess(gh, 1)
			_ = windows.CloseHandle(gh)
		})
	}

	readErrCh := make(chan error, 1)
	go func() {
		_, rerr := br.ReadString('\n')
		readErrCh <- rerr
	}()

	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case rerr := <-readErrCh:
		if rerr == nil {
			t.Fatal("expected read error after cancellation")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("synchronous ReadString blocked after cancellation")
	}

	if err := mp.Wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("cancel+Wait took %v", elapsed)
	}
	assertProcessExited(t, grandchildPID, gh, 2*time.Second)
}

func TestWindowsBlockedStdinWriteCancelKillsGrandchild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := winHelperCmd(ctx, "wrapper-block-stdin", pidFile)
	// Exceed Windows pipe buffer so the stdin copy goroutine blocks in Write.
	cmd.Stdin = bytes.NewReader(bytes.Repeat([]byte("a"), 2<<20))
	cmd.WaitDelay = 5 * time.Second

	mp, stdout, err := StartStdoutPipe(ctx, cmd)
	if err != nil {
		t.Fatalf("StartStdoutPipe: %v", err)
	}
	if !mp.Contained() {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		t.Skip("host environment blocked Windows Job Object containment")
	}

	br := bufio.NewReader(stdout)
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "READY" {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		t.Fatalf("ReadString(READY) = %q, err=%v", line, err)
	}

	grandchildPID := waitForPIDFile(t, pidFile, 5*time.Second)
	gh, openErr := openProcessForCheck(grandchildPID)
	if openErr == nil {
		t.Cleanup(func() {
			_ = windows.TerminateProcess(gh, 1)
			_ = windows.CloseHandle(gh)
		})
	}

	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	cancel()

	if err := mp.Wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("blocked stdin cancel+Wait took %v", elapsed)
	}
	assertProcessExited(t, grandchildPID, gh, 2*time.Second)
}

func TestWindowsSuspendedFallbackContainsGrandchild(t *testing.T) {
	orig := forceSkipJobListInTestsHook
	forceSkipJobListInTestsHook = func() bool { return true }
	t.Cleanup(func() { forceSkipJobListInTestsHook = orig })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := winHelperCmd(ctx, "wrapper-exit-immediately", pidFile)

	mp, stdout, err := StartStdoutPipe(ctx, cmd)
	if err != nil {
		t.Fatalf("StartStdoutPipe: %v", err)
	}
	if !mp.Contained() {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		t.Skip("host environment blocked AssignProcessToJobObject")
	}

	br := bufio.NewReader(stdout)
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "READY" {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		t.Fatalf("ReadString(READY) = %q, err=%v", line, err)
	}
	grandchildPID := waitForPIDFile(t, pidFile, 5*time.Second)
	gh, openErr := openProcessForCheck(grandchildPID)
	if openErr == nil {
		t.Cleanup(func() {
			_ = windows.TerminateProcess(gh, 1)
			_ = windows.CloseHandle(gh)
		})
	}

	cancel()
	if err := mp.Wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait err = %v, want context.Canceled", err)
	}
	assertProcessExited(t, grandchildPID, gh, 2*time.Second)
}

func TestWindowsDegradedFallbackObservableAndBounded(t *testing.T) {
	t.Run("CreateJobObjectFailure", func(t *testing.T) {
		before := DegradedCount()
		orig := createJobObjectHook
		createJobObjectHook = func() (windows.Handle, error) { return 0, windows.ERROR_ACCESS_DENIED }
		t.Cleanup(func() { createJobObjectHook = orig })

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		mp, stdout, err := StartStdoutPipe(ctx, commonHelperCmd(ctx, "stream-block"))
		if err != nil {
			t.Fatalf("StartStdoutPipe degraded: %v", err)
		}
		if mp.Contained() {
			t.Fatal("Contained() = true in degraded mode, want false")
		}
		if got := DegradedCount() - before; got != 1 {
			t.Fatalf("DegradedCount delta = %d, want 1", got)
		}

		br := bufio.NewReader(stdout)
		if line, err := br.ReadString('\n'); err != nil || strings.TrimSpace(line) != "READY" {
			_ = mp.Terminate()
			_ = stdout.Close()
			_ = mp.Wait()
			t.Fatalf("ReadString(READY) = %q, err=%v", line, err)
		}

		readErrCh := make(chan error, 1)
		go func() {
			_, rerr := br.ReadString('\n')
			readErrCh <- rerr
		}()

		time.Sleep(50 * time.Millisecond)
		cancel()

		select {
		case rerr := <-readErrCh:
			if rerr == nil {
				t.Fatal("expected read error after cancellation in degraded mode")
			}
		case <-time.After(4 * time.Second):
			t.Fatal("synchronous ReadString blocked in degraded mode")
		}
		if err := mp.Wait(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait err = %v, want context.Canceled", err)
		}
	})

	t.Run("JobListAccessDeniedRetriesWithoutJob", func(t *testing.T) {
		before := DegradedCount()
		orig := createProcessHook
		var calls atomic.Int32
		createProcessHook = func(
			appName, cmdLine *uint16,
			procSec, threadSec *windows.SecurityAttributes,
			inheritHandles bool,
			creationFlags uint32,
			env, curDir *uint16,
			si *windows.StartupInfo,
			pi *windows.ProcessInformation,
		) error {
			if calls.Add(1) == 1 {
				return windows.ERROR_ACCESS_DENIED
			}
			return orig(appName, cmdLine, procSec, threadSec, inheritHandles, creationFlags, env, curDir, si, pi)
		}
		t.Cleanup(func() { createProcessHook = orig })

		out, err := Output(t.Context(), commonHelperCmd(t.Context(), "echo"))
		if err != nil {
			t.Fatalf("Output degraded retry: %v", err)
		}
		if string(out) != "hello-stdout" {
			t.Fatalf("Output = %q, want hello-stdout", string(out))
		}
		if calls.Load() != 2 {
			t.Fatalf("CreateProcess attempts = %d, want 2", calls.Load())
		}
		if got := DegradedCount() - before; got != 1 {
			t.Fatalf("DegradedCount delta = %d, want 1", got)
		}
	})

	t.Run("MissingBinaryDoesNotIncrementDegradedCount", func(t *testing.T) {
		before := DegradedCount()
		cmd := &exec.Cmd{
			Path: filepath.Join(t.TempDir(), "does-not-exist.exe"),
			Args: []string{"does-not-exist.exe"},
		}
		err := Run(t.Context(), cmd)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Run missing binary err = %v, want os.ErrNotExist", err)
		}
		if got := DegradedCount() - before; got != 0 {
			t.Fatalf("DegradedCount delta = %d, want 0", got)
		}
	})
}

type neverEndingReader struct {
	unblock chan struct{}
}

func (r *neverEndingReader) Read([]byte) (int, error) {
	<-r.unblock
	return 0, os.ErrClosed
}

func TestWindowsWaitDelayBoundsBlockingStdinReader(t *testing.T) {
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	cmd := commonHelperCmd(t.Context(), "echo")
	cmd.Stdin = &neverEndingReader{unblock: unblock}
	cmd.WaitDelay = 150 * time.Millisecond

	start := time.Now()
	err := Run(t.Context(), cmd)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Run with blocking Stdin reader took %v, expected bounded WaitDelay", elapsed)
	}
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("Run err = %v, want exec.ErrWaitDelay", err)
	}
}

func TestWindowsInvalidStdioHandlesDoNotFailLaunch(t *testing.T) {
	// Detached/GUI Windows processes can have 0 or INVALID_HANDLE_VALUE for stdio.
	zeroFile := os.NewFile(0, "zero-stdin")
	invalidFile := os.NewFile(uintptr(windows.InvalidHandle), "invalid-stderr")

	cmd := commonHelperCmd(t.Context(), "echo")
	cmd.Stdin = zeroFile
	cmd.Stderr = invalidFile
	out, err := Output(t.Context(), cmd)
	if err != nil {
		t.Fatalf("Output with zero/invalid stdio handles: %v", err)
	}
	if string(out) != "hello-stdout" {
		t.Fatalf("Output = %q, want hello-stdout", string(out))
	}
}

func TestWindowsNonStdioHandlesNotInherited(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "secret-lock.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// Explicitly mark the parent file handle as inheritable; PROC_THREAD_ATTRIBUTE_HANDLE_LIST
	// must still prevent the child from inheriting it.
	if err := windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		t.Fatalf("SetHandleInformation: %v", err)
	}

	cmd := winHelperCmd(t.Context(), "check-handle", "")
	cmd.Env = append(cmd.Env, fmt.Sprintf("MARGO_TEST_WINPROC_HANDLE=%d", f.Fd()))
	out, err := Output(t.Context(), cmd)
	if err != nil {
		t.Fatalf("Output(check-handle): %v (out=%q)", err, string(out))
	}
	if string(out) != "ISOLATED" {
		t.Fatalf("check-handle output = %q, want ISOLATED", string(out))
	}
}
