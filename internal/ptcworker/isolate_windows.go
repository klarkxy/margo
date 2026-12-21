package ptcworker

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type workerJob struct {
	job, port windows.Handle
}

func (j workerJob) Kill() error { return windows.TerminateJobObject(j.job, 1) }

func (j workerJob) Close() error {
	return errors.Join(windows.CloseHandle(j.job), windows.CloseHandle(j.port))
}

// Drain the private completion port after Wait. A rejected allocation can
// leave the peak below the limit, even when it caused the worker to exit.
func (j workerJob) Exhausted() bool {
	const jobObjectMsgProcessMemoryLimit = 9
	var msg uint32
	var key uintptr
	var pid uintptr // Job packets put a process ID in the OVERLAPPED slot.
	for windows.GetQueuedCompletionStatus(j.port, &msg, &key, (**windows.Overlapped)(unsafe.Pointer(&pid)), 0) == nil {
		if msg == jobObjectMsgProcessMemoryLimit {
			return true
		}
	}
	return false
}

// os/exec closes the primary thread handle, so resume via the process handle.
var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

func startLimited(cmd *exec.Cmd) (isolation, error) {
	if err := ntResumeProcess.Find(); err != nil {
		return nil, fmt.Errorf("%w: NtResumeProcess: %w", ErrIsolation, err)
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: create job: %w", ErrIsolation, err)
	}
	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("%w: create completion port: %w", ErrIsolation, err)
	}
	j := workerJob{job, port}
	started, resumed := false, false
	defer func() {
		if !resumed {
			j.Close()
			if started {
				cmd.Process.Kill()
				cmd.Wait()
			}
		}
	}()

	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_PROCESS_MEMORY | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS | windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	limits.BasicLimitInformation.ActiveProcessLimit = 1
	limits.ProcessMemoryLimit = memoryLimit
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return nil, fmt.Errorf("%w: set job limits: %w", ErrIsolation, err)
	}
	// JOBOBJECT_ASSOCIATE_COMPLETION_PORT is absent from x/sys/windows.
	association := struct {
		key  uintptr
		port windows.Handle
	}{port: port}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectAssociateCompletionPortInformation, uintptr(unsafe.Pointer(&association)), uint32(unsafe.Sizeof(association))); err != nil {
		return nil, fmt.Errorf("%w: associate completion port: %w", ErrIsolation, err)
	}

	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	started = true
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME, false, uint32(cmd.Process.Pid))
	if err != nil {
		return nil, fmt.Errorf("%w: open worker: %w", ErrIsolation, err)
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		return nil, fmt.Errorf("%w: assign worker: %w", ErrIsolation, err)
	}
	if status, _, _ := ntResumeProcess.Call(uintptr(process)); int32(status) < 0 {
		return nil, fmt.Errorf("%w: resume worker: %w", ErrIsolation, windows.NTStatus(status))
	}
	resumed = true
	return j, nil
}
