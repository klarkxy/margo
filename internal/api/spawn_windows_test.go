//go:build windows

package api

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestConfigureServiceProcessDetachesOnWindows(t *testing.T) {
	cmd := exec.Command("margo.exe", "serve")
	configureServiceProcess(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
	wantFlags := uint32(createNoWindow | createNewProcessGroup | createBreakawayFromJob)
	if cmd.SysProcAttr.CreationFlags&wantFlags != wantFlags {
		t.Errorf("CreationFlags = 0x%x, want bits 0x%x set", cmd.SysProcAttr.CreationFlags, wantFlags)
	}
}

func TestStartDetachedServiceRetriesWithoutBreakawayOnAccessDenied(t *testing.T) {
	var seenFlags []uint32
	cmd, fellBack, err := startDetachedServiceWith(
		func() *exec.Cmd { return exec.Command("margo.exe", "serve") },
		func(cmd *exec.Cmd) error {
			seenFlags = append(seenFlags, cmd.SysProcAttr.CreationFlags)
			if len(seenFlags) == 1 {
				return &os.PathError{Op: "fork/exec", Path: cmd.Path, Err: syscall.ERROR_ACCESS_DENIED}
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("startDetachedServiceWith err = %v, want nil", err)
	}
	if !fellBack {
		t.Error("fellBack = false, want true")
	}
	if cmd == nil {
		t.Fatal("returned cmd is nil")
	}
	if len(seenFlags) != 2 {
		t.Fatalf("attempts = %d, want 2 (flags=%x)", len(seenFlags), seenFlags)
	}
	if seenFlags[0]&createBreakawayFromJob == 0 {
		t.Errorf("first attempt flags = 0x%x, want CREATE_BREAKAWAY_FROM_JOB set", seenFlags[0])
	}
	if seenFlags[1]&createBreakawayFromJob != 0 {
		t.Errorf("fallback attempt flags = 0x%x, want CREATE_BREAKAWAY_FROM_JOB cleared", seenFlags[1])
	}
	wantBase := uint32(createNoWindow | createNewProcessGroup)
	if seenFlags[1]&wantBase != wantBase {
		t.Errorf("fallback attempt flags = 0x%x, want base flags 0x%x", seenFlags[1], wantBase)
	}
}

func TestStartDetachedServiceDoesNotRetryNonAccessDenied(t *testing.T) {
	attempts := 0
	_, fellBack, err := startDetachedServiceWith(
		func() *exec.Cmd { return exec.Command("margo.exe", "serve") },
		func(*exec.Cmd) error {
			attempts++
			return &os.PathError{Op: "fork/exec", Path: "margo.exe", Err: os.ErrNotExist}
		},
	)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want os.ErrNotExist", err)
	}
	if fellBack {
		t.Error("fellBack = true, want false")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestStartDetachedServiceReturnsFallbackError(t *testing.T) {
	attempts := 0
	want := &os.PathError{Op: "fork/exec", Path: "margo.exe", Err: syscall.ERROR_ACCESS_DENIED}
	_, fellBack, err := startDetachedServiceWith(
		func() *exec.Cmd { return exec.Command("margo.exe", "serve") },
		func(*exec.Cmd) error {
			attempts++
			return want
		},
	)
	if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		t.Fatalf("err = %v, want ERROR_ACCESS_DENIED", err)
	}
	if !fellBack {
		t.Error("fellBack = false, want true")
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestStartDetachedServiceBreaksAwayHelper(t *testing.T) {
	switch os.Getenv("MARGO_TEST_BREAKAWAY_ROLE") {
	case "parent":
		pidFile := os.Getenv("MARGO_TEST_BREAKAWAY_PIDFILE")
		cmd, fellBack, err := startDetachedService(func() *exec.Cmd {
			c := exec.Command(os.Args[0], "-test.run=^TestStartDetachedServiceBreaksAwayHelper$")
			c.Env = append(os.Environ(), "MARGO_TEST_BREAKAWAY_ROLE=grandchild")
			return c
		})
		if err != nil {
			t.Fatalf("startDetachedService: %v", err)
		}
		record := strconv.Itoa(cmd.Process.Pid)
		if fellBack {
			record = "fallback:" + record
		}
		if err := os.WriteFile(pidFile, []byte(record), 0o600); err != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("write pidFile: %v", err)
		}
		_ = cmd.Process.Release()
		// Keep parent alive until the outer test closes the job object.
		time.Sleep(15 * time.Second)
	case "grandchild":
		time.Sleep(15 * time.Second)
	default:
		return
	}
}

func TestStartDetachedServiceBreaksAwayFromJobObject(t *testing.T) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatalf("CreateJobObject: %v", err)
	}
	jobClosed := false
	defer func() {
		if !jobClosed {
			_ = windows.CloseHandle(job)
		}
	}()

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		t.Skipf("SetInformationJobObject unsupported in this environment: %v", err)
	}

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmdLine, err := syscall.UTF16PtrFromString(syscall.EscapeArg(os.Args[0]) + " -test.run=^TestStartDetachedServiceBreaksAwayHelper$")
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	envBlock, err := buildWindowsEnvBlock(append(
		os.Environ(),
		"MARGO_TEST_BREAKAWAY_ROLE=parent",
		"MARGO_TEST_BREAKAWAY_PIDFILE="+pidFile,
	))
	if err != nil {
		t.Fatalf("buildWindowsEnvBlock: %v", err)
	}

	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT | createNoWindow)
	if err := windows.CreateProcess(nil, cmdLine, nil, nil, false, flags, &envBlock[0], nil, &si, &pi); err != nil {
		t.Fatalf("CreateProcess parent: %v", err)
	}
	defer func() { _ = windows.CloseHandle(pi.Thread) }()
	defer func() { _ = windows.CloseHandle(pi.Process) }()

	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		t.Skipf("AssignProcessToJobObject unsupported in this environment: %v", err)
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		t.Fatalf("ResumeThread: %v", err)
	}

	var grandchildPID int
	var fellBack bool
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			raw := strings.TrimSpace(string(data))
			if trimmed, ok := strings.CutPrefix(raw, "fallback:"); ok {
				fellBack = true
				raw = trimmed
			}
			if pid, parseErr := strconv.Atoi(raw); parseErr == nil && pid > 0 {
				grandchildPID = pid
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if grandchildPID == 0 {
		t.Fatal("timed out waiting for detached grandchild PID")
	}

	grandchild, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(grandchildPID))
	if err != nil {
		t.Fatalf("OpenProcess grandchild %d: %v", grandchildPID, err)
	}
	defer func() {
		_ = windows.TerminateProcess(grandchild, 0)
		_ = windows.CloseHandle(grandchild)
	}()

	if fellBack {
		t.Skip("outer host job object forbade CREATE_BREAKAWAY_FROM_JOB")
	}

	inJob, err := isProcessInJob(grandchild, job)
	if err != nil {
		t.Fatalf("IsProcessInJob: %v", err)
	}
	if inJob {
		t.Fatalf("grandchild pid %d is still in parent job object", grandchildPID)
	}

	// Closing the job object kills the parent immediately; the detached grandchild must survive.
	if err := windows.CloseHandle(job); err != nil {
		t.Fatalf("CloseHandle(job): %v", err)
	}
	jobClosed = true

	if event, err := windows.WaitForSingleObject(pi.Process, 5000); err != nil || event != windows.WAIT_OBJECT_0 {
		t.Fatalf("parent did not exit on job close: event=%d err=%v", event, err)
	}
	if event, err := windows.WaitForSingleObject(grandchild, 200); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("detached grandchild exited when parent job closed: event=%d err=%v", event, err)
	}
}

func isProcessInJob(proc, job windows.Handle) (bool, error) {
	var res int32
	r1, _, e1 := windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob").Call(
		uintptr(proc),
		uintptr(job),
		uintptr(unsafe.Pointer(&res)),
	)
	if r1 == 0 {
		return false, e1
	}
	return res != 0, nil
}

func buildWindowsEnvBlock(env []string) ([]uint16, error) {
	var block []uint16
	for _, kv := range env {
		u, err := syscall.UTF16FromString(kv)
		if err != nil {
			return nil, err
		}
		block = append(block, u...)
	}
	block = append(block, 0)
	return block, nil
}
