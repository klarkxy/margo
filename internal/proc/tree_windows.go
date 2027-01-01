//go:build windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// PROC_THREAD_ATTRIBUTE_JOB_LIST (WinBase.h: ProcThreadAttributeValue(13, FALSE, TRUE, FALSE)).
const procThreadAttributeJobList = 0x0002000D

var degradedLaunches atomic.Int64

// DegradedCount returns the number of launches that fell back to non-Job-Object
// containment because the host environment blocked Job Object creation or
// nested job assignment.
func DegradedCount() int64 {
	return degradedLaunches.Load()
}

// Test hooks for deterministically exercising fallback paths in unit tests.
var (
	createJobObjectHook         = createKillOnCloseJob
	updateJobListHook           = defaultUpdateJobList
	createProcessHook           = defaultCreateProcess
	assignProcessToJobHook      = windows.AssignProcessToJobObject
	forceSkipJobListInTestsHook = func() bool { return false }
)

func defaultUpdateJobList(al *windows.ProcThreadAttributeListContainer, jobList []windows.Handle) error {
	if forceSkipJobListInTestsHook() {
		return windows.ERROR_NOT_SUPPORTED
	}
	return al.Update(procThreadAttributeJobList, unsafe.Pointer(&jobList[0]), unsafe.Sizeof(jobList[0]))
}

func defaultCreateProcess(
	appName *uint16,
	cmdLine *uint16,
	procSec *windows.SecurityAttributes,
	threadSec *windows.SecurityAttributes,
	inheritHandles bool,
	creationFlags uint32,
	env *uint16,
	curDir *uint16,
	si *windows.StartupInfo,
	pi *windows.ProcessInformation,
) error {
	return windows.CreateProcess(appName, cmdLine, procSec, threadSec, inheritHandles, creationFlags, env, curDir, si, pi)
}

func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// ManagedProcess represents a subprocess started with creation-time Windows
// Job Object process-tree containment (or bounded degraded fallback when the
// host blocks nested jobs).
type ManagedProcess struct {
	cmd       *exec.Cmd
	ctx       context.Context
	osProc    *os.Process
	contained bool
	waitDelay time.Duration

	mu            sync.Mutex
	procHandle    windows.Handle
	jobHandle     windows.Handle
	terminated    bool
	completed     bool
	cleaned       bool
	parentIOPipes []*os.File
	stdoutPipe    *onceReadCloser

	ioDone      chan error
	ctxStop     func() bool
	ctxDone     chan struct{}
	ctxCanceled atomic.Bool
	waitCalled  atomic.Bool
}

// Start launches cmd under creation-time Windows Job Object containment.
func Start(ctx context.Context, cmd *exec.Cmd) (*ManagedProcess, error) {
	mp, _, err := startManaged(ctx, cmd, false)
	return mp, err
}

// StartStdoutPipe launches cmd under creation-time Windows Job Object
// containment and returns a readable stdout pipe that is also closed on
// context cancellation so synchronous readers unblock even in degraded mode.
func StartStdoutPipe(ctx context.Context, cmd *exec.Cmd) (*ManagedProcess, io.ReadCloser, error) {
	if cmd == nil {
		return nil, nil, errors.New("exec: nil command")
	}
	if cmd.Stdout != nil {
		return nil, nil, errors.New("exec: Stdout already set")
	}
	return startManaged(ctx, cmd, true)
}

func startManaged(ctx context.Context, cmd *exec.Cmd, withStdoutPipe bool) (*ManagedProcess, io.ReadCloser, error) {
	if cmd == nil {
		return nil, nil, errors.New("exec: nil command")
	}
	if cmd.Err != nil {
		return nil, nil, cmd.Err
	}
	if cmd.Path == "" {
		return nil, nil, errors.New("exec: no command")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}

	lp, err := resolveExecutablePath(cmd.Path, cmd.Dir)
	if err != nil {
		return nil, nil, err
	}
	argv0p, err := windows.UTF16PtrFromString(lp)
	if err != nil {
		return nil, nil, err
	}

	var cmdLineStr string
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.CmdLine != "" {
		cmdLineStr = cmd.SysProcAttr.CmdLine
	} else {
		args := cmd.Args
		if len(args) == 0 {
			args = []string{cmd.Path}
		}
		cmdLineStr = windows.ComposeCommandLine(args)
	}
	var argvp *uint16
	if cmdLineStr != "" {
		argvp, err = windows.UTF16PtrFromString(cmdLineStr)
		if err != nil {
			return nil, nil, err
		}
	}

	var dirp *uint16
	if cmd.Dir != "" {
		dirp, err = windows.UTF16PtrFromString(cmd.Dir)
		if err != nil {
			return nil, nil, err
		}
	}

	envBlock, err := buildEnvBlock(cmd.Environ())
	if err != nil {
		return nil, nil, err
	}

	var (
		childOwnedFiles []*os.File
		parentIOPipes   []*os.File
		ioTasks         []func() error
		stdoutRC        *onceReadCloser
	)
	started := false
	defer func() {
		closeFiles(childOwnedFiles)
		if !started {
			closeFiles(parentIOPipes)
			if stdoutRC != nil {
				_ = stdoutRC.Close()
			}
		}
	}()

	// Stdin
	var childStdin *os.File
	switch in := cmd.Stdin.(type) {
	case nil:
		f, err := os.Open(os.DevNull)
		if err != nil {
			return nil, nil, err
		}
		childOwnedFiles = append(childOwnedFiles, f)
		childStdin = f
	case *os.File:
		childStdin = in
	default:
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, nil, err
		}
		childOwnedFiles = append(childOwnedFiles, pr)
		parentIOPipes = append(parentIOPipes, pw)
		childStdin = pr
		reader := in
		ioTasks = append(ioTasks, func() error {
			_, copyErr := io.Copy(pw, reader)
			if skipStdinCopyError(copyErr) {
				copyErr = nil
			}
			closeErr := pw.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		})
	}

	// Stdout
	var childStdout *os.File
	if withStdoutPipe {
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, nil, err
		}
		childOwnedFiles = append(childOwnedFiles, pw)
		childStdout = pw
		stdoutRC = newOnceReadCloser(pr)
	} else {
		switch out := cmd.Stdout.(type) {
		case nil:
			f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
			if err != nil {
				return nil, nil, err
			}
			childOwnedFiles = append(childOwnedFiles, f)
			childStdout = f
		case *os.File:
			childStdout = out
		default:
			pr, pw, err := os.Pipe()
			if err != nil {
				return nil, nil, err
			}
			childOwnedFiles = append(childOwnedFiles, pw)
			parentIOPipes = append(parentIOPipes, pr)
			childStdout = pw
			writer := out
			ioTasks = append(ioTasks, func() error {
				_, copyErr := io.Copy(writer, pr)
				_ = pr.Close()
				return copyErr
			})
		}
	}

	// Stderr
	var childStderr *os.File
	if !withStdoutPipe && sameWriter(cmd.Stderr, cmd.Stdout) {
		childStderr = childStdout
	} else {
		switch errOut := cmd.Stderr.(type) {
		case nil:
			f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
			if err != nil {
				return nil, nil, err
			}
			childOwnedFiles = append(childOwnedFiles, f)
			childStderr = f
		case *os.File:
			childStderr = errOut
		default:
			pr, pw, err := os.Pipe()
			if err != nil {
				return nil, nil, err
			}
			childOwnedFiles = append(childOwnedFiles, pw)
			parentIOPipes = append(parentIOPipes, pr)
			childStderr = pw
			writer := errOut
			ioTasks = append(ioTasks, func() error {
				_, copyErr := io.Copy(writer, pr)
				_ = pr.Close()
				return copyErr
			})
		}
	}

	// Duplicate standard handles as inheritable and restrict inheritance via
	// PROC_THREAD_ATTRIBUTE_HANDLE_LIST so locks and job handles are never leaked.
	curProc := windows.CurrentProcess()
	var dupIn, dupOut, dupErr windows.Handle
	dupHandles := make([]windows.Handle, 0, 3)
	defer func() {
		for _, h := range dupHandles {
			_ = windows.CloseHandle(h)
		}
	}()

	dupOne := func(f *os.File) (windows.Handle, error) {
		if f == nil {
			return 0, nil
		}
		fd := windows.Handle(f.Fd())
		if fd == 0 || fd == windows.InvalidHandle {
			return 0, nil
		}
		var h windows.Handle
		if err := windows.DuplicateHandle(curProc, fd, curProc, &h, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return 0, err
		}
		dupHandles = append(dupHandles, h)
		return h, nil
	}

	dupIn, err = dupOne(childStdin)
	if err != nil {
		return nil, nil, err
	}
	dupOut, err = dupOne(childStdout)
	if err != nil {
		return nil, nil, err
	}
	if childStderr == childStdout {
		dupErr = dupOut
	} else {
		dupErr, err = dupOne(childStderr)
		if err != nil {
			return nil, nil, err
		}
	}

	handleList := make([]windows.Handle, 0, 4)
	addHandle := func(h windows.Handle) {
		if h == 0 {
			return
		}
		for _, existing := range handleList {
			if existing == h {
				return
			}
		}
		handleList = append(handleList, h)
	}
	addHandle(dupIn)
	addHandle(dupOut)
	addHandle(dupErr)
	noInherit := false
	if cmd.SysProcAttr != nil {
		noInherit = cmd.SysProcAttr.NoInheritHandles
		for _, h := range cmd.SysProcAttr.AdditionalInheritedHandles {
			addHandle(windows.Handle(h))
		}
	}
	inheritHandles := len(handleList) > 0 && !noInherit

	var baseFlags uint32 = windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT
	hideWindow := false
	if cmd.SysProcAttr != nil {
		baseFlags |= cmd.SysProcAttr.CreationFlags
		hideWindow = cmd.SysProcAttr.HideWindow
	}

	procHandle, pid, jobHandle, contained, err := launchContained(launchSpec{
		path:           cmd.Path,
		argv0p:         argv0p,
		argvp:          argvp,
		dirp:           dirp,
		envPtr:         &envBlock[0],
		baseFlags:      baseFlags,
		hideWindow:     hideWindow,
		inheritHandles: inheritHandles,
		handleList:     handleList,
		stdIn:          dupIn,
		stdOut:         dupOut,
		stdErr:         dupErr,
	})
	runtime.KeepAlive(childStdin)
	runtime.KeepAlive(childStdout)
	runtime.KeepAlive(childStderr)
	runtime.KeepAlive(envBlock)
	runtime.KeepAlive(handleList)
	if err != nil {
		return nil, nil, err
	}

	// Open a genuine *os.Process while procHandle is still held (preventing PID
	// reuse) so Wait populates a real *os.ProcessState with exit code and CPU times.
	osProc, findErr := os.FindProcess(int(pid))
	if findErr != nil {
		osProc = nil
	}
	cmd.Process = osProc
	started = true

	mp := &ManagedProcess{
		cmd:           cmd,
		ctx:           ctx,
		osProc:        osProc,
		contained:     contained,
		waitDelay:     effectiveWaitDelay(cmd),
		procHandle:    procHandle,
		jobHandle:     jobHandle,
		parentIOPipes: parentIOPipes,
		stdoutPipe:    stdoutRC,
	}

	if len(ioTasks) > 0 {
		ioDone := make(chan error, 1)
		mp.ioDone = ioDone
		var (
			wg       sync.WaitGroup
			errMu    sync.Mutex
			firstErr error
		)
		wg.Add(len(ioTasks))
		for _, task := range ioTasks {
			go func(fn func() error) {
				defer wg.Done()
				if err := fn(); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
			}(task)
		}
		go func() {
			wg.Wait()
			ioDone <- firstErr
		}()
	}

	if ctx != nil && ctx.Done() != nil {
		mp.ctxDone = make(chan struct{})
		mp.ctxStop = context.AfterFunc(ctx, func() {
			defer close(mp.ctxDone)
			mp.mu.Lock()
			done := mp.completed
			mp.mu.Unlock()
			if done {
				return
			}
			mp.ctxCanceled.Store(true)
			_ = mp.Terminate()
			if mp.stdoutPipe != nil {
				_ = mp.stdoutPipe.Close()
			}
		})
	}

	if withStdoutPipe {
		return mp, stdoutRC, nil
	}
	return mp, nil, nil
}

type launchSpec struct {
	path           string
	argv0p         *uint16
	argvp          *uint16
	dirp           *uint16
	envPtr         *uint16
	baseFlags      uint32
	hideWindow     bool
	inheritHandles bool
	handleList     []windows.Handle
	stdIn          windows.Handle
	stdOut         windows.Handle
	stdErr         windows.Handle
}

func initStartupInfo(spec launchSpec, attrList *windows.ProcThreadAttributeListContainer) *windows.StartupInfoEx {
	si := &windows.StartupInfoEx{}
	si.Cb = uint32(unsafe.Sizeof(*si))
	si.Flags = windows.STARTF_USESTDHANDLES
	if spec.hideWindow {
		si.Flags |= windows.STARTF_USESHOWWINDOW
		si.ShowWindow = windows.SW_HIDE
	}
	si.StdInput = spec.stdIn
	si.StdOutput = spec.stdOut
	si.StdErr = spec.stdErr
	si.ProcThreadAttributeList = attrList.List()
	return si
}

func newBaseAttrList(spec launchSpec, maxAttrs uint32) (*windows.ProcThreadAttributeListContainer, error) {
	al, err := windows.NewProcThreadAttributeList(maxAttrs)
	if err != nil {
		return nil, err
	}
	if spec.inheritHandles {
		if err := al.Update(
			windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
			unsafe.Pointer(&spec.handleList[0]),
			uintptr(len(spec.handleList))*unsafe.Sizeof(spec.handleList[0]),
		); err != nil {
			al.Delete()
			return nil, err
		}
	}
	return al, nil
}

func isJobListFallbackError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_INVALID_PARAMETER) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED)
}

func launchContained(spec launchSpec) (procHandle windows.Handle, pid uint32, jobHandle windows.Handle, contained bool, err error) {
	job, jobErr := createJobObjectHook()
	if jobErr == nil {
		// Preferred path: atomic creation-time assignment via PROC_THREAD_ATTRIBUTE_JOB_LIST.
		maxAttrs := uint32(1)
		if spec.inheritHandles {
			maxAttrs = 2
		}
		al, alErr := newBaseAttrList(spec, maxAttrs)
		if alErr == nil {
			jobList := []windows.Handle{job}
			updErr := updateJobListHook(al, jobList)
			if updErr == nil {
				si := initStartupInfo(spec, al)
				var pi windows.ProcessInformation
				cpErr := createProcessHook(spec.argv0p, spec.argvp, nil, nil, spec.inheritHandles, spec.baseFlags, spec.envPtr, spec.dirp, &si.StartupInfo, &pi)
				runtime.KeepAlive(jobList)
				runtime.KeepAlive(al)
				al.Delete()
				if cpErr == nil {
					_ = windows.CloseHandle(pi.Thread)
					return pi.Process, pi.ProcessId, job, true, nil
				}
				if !isJobListFallbackError(cpErr) {
					_ = windows.CloseHandle(job)
					return 0, 0, 0, false, &os.PathError{Op: "fork/exec", Path: spec.path, Err: cpErr}
				}
				if errors.Is(cpErr, windows.ERROR_ACCESS_DENIED) {
					// Nested job assignment rejected by host job (or executable itself denied).
					// Retry without a job object: if launch succeeds, record degraded mode;
					// if launch still fails, return the genuine launch error.
					_ = windows.CloseHandle(job)
					return launchDegraded(spec)
				}
				// ERROR_INVALID_PARAMETER / ERROR_NOT_SUPPORTED: try CREATE_SUSPENDED + AssignProcessToJobObject.
			} else {
				al.Delete()
			}
			// Fallback for pre-Windows 10 hosts lacking PROC_THREAD_ATTRIBUTE_JOB_LIST:
			// create suspended, assign to job before user-mode execution, then resume.
			return launchSuspendedWithJob(spec, job)
		}
		_ = windows.CloseHandle(job)
		return 0, 0, 0, false, alErr
	}

	// Job creation failed; fall back to degraded launch without job containment.
	return launchDegraded(spec)
}

func launchSuspendedWithJob(spec launchSpec, job windows.Handle) (windows.Handle, uint32, windows.Handle, bool, error) {
	al, err := newBaseAttrList(spec, 1)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, 0, 0, false, err
	}
	si := initStartupInfo(spec, al)
	var pi windows.ProcessInformation
	cpErr := createProcessHook(spec.argv0p, spec.argvp, nil, nil, spec.inheritHandles, spec.baseFlags|windows.CREATE_SUSPENDED, spec.envPtr, spec.dirp, &si.StartupInfo, &pi)
	runtime.KeepAlive(al)
	al.Delete()
	if cpErr != nil {
		_ = windows.CloseHandle(job)
		return 0, 0, 0, false, &os.PathError{Op: "fork/exec", Path: spec.path, Err: cpErr}
	}

	contained := true
	if assignErr := assignProcessToJobHook(job, pi.Process); assignErr != nil {
		_ = windows.CloseHandle(job)
		job = 0
		contained = false
		degradedLaunches.Add(1)
	}

	if _, resumeErr := windows.ResumeThread(pi.Thread); resumeErr != nil {
		_ = windows.CloseHandle(pi.Thread)
		if job != 0 {
			_ = windows.TerminateJobObject(job, 1)
			_ = windows.CloseHandle(job)
		}
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Process)
		return 0, 0, 0, false, fmt.Errorf("resume process: %w", resumeErr)
	}
	_ = windows.CloseHandle(pi.Thread)
	return pi.Process, pi.ProcessId, job, contained, nil
}

func launchDegraded(spec launchSpec) (windows.Handle, uint32, windows.Handle, bool, error) {
	al, err := newBaseAttrList(spec, 1)
	if err != nil {
		return 0, 0, 0, false, err
	}
	si := initStartupInfo(spec, al)
	var pi windows.ProcessInformation
	cpErr := createProcessHook(spec.argv0p, spec.argvp, nil, nil, spec.inheritHandles, spec.baseFlags, spec.envPtr, spec.dirp, &si.StartupInfo, &pi)
	runtime.KeepAlive(al)
	al.Delete()
	if cpErr != nil {
		return 0, 0, 0, false, &os.PathError{Op: "fork/exec", Path: spec.path, Err: cpErr}
	}
	_ = windows.CloseHandle(pi.Thread)
	degradedLaunches.Add(1)
	return pi.Process, pi.ProcessId, 0, false, nil
}

// Contained reports whether creation-time Windows Job Object containment is
// active for this process tree.
func (p *ManagedProcess) Contained() bool {
	if p == nil {
		return false
	}
	return p.contained
}

// Terminate kills the entire process tree when Job Object containment is active,
// or the direct process plus managed I/O pipes when running in degraded mode.
// Safe to call concurrently and multiple times.
func (p *ManagedProcess) Terminate() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	p.terminated = true
	var firstErr error
	if p.jobHandle != 0 {
		if err := windows.TerminateJobObject(p.jobHandle, 1); err != nil && !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
			firstErr = err
		}
	}
	if p.procHandle != 0 {
		if err := windows.TerminateProcess(p.procHandle, 1); err != nil && !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	var pipesToClose []*os.File
	if !p.contained && len(p.parentIOPipes) > 0 {
		pipesToClose = p.parentIOPipes
		p.parentIOPipes = nil
	}
	p.mu.Unlock()

	// Close parent-side pipes outside the lock so degraded-mode I/O goroutines
	// unblock immediately via CancelIoEx even if an orphaned child survived.
	closeFiles(pipesToClose)
	return firstErr
}

// Wait waits for the direct process and managed I/O goroutines (bounded by
// WaitDelay), closes the Job Object handle (terminating any lingering
// descendants), and populates cmd.ProcessState.
func (p *ManagedProcess) Wait() error {
	if p == nil {
		return errors.New("exec: not started")
	}
	if !p.waitCalled.CompareAndSwap(false, true) {
		return errors.New("exec: Wait was already called")
	}
	defer p.cleanup()

	var waitErr error
	if p.osProc != nil {
		state, err := p.osProc.Wait()
		if state != nil {
			p.cmd.ProcessState = state
		}
		if err == nil && state != nil && !state.Success() {
			waitErr = &exec.ExitError{ProcessState: state}
		} else {
			waitErr = err
		}
	} else {
		waitErr = p.waitRawHandle()
	}

	var ioErr error
	ioTimedOut := false
	if p.ioDone != nil {
		timer := time.NewTimer(p.waitDelay)
		select {
		case ioErr = <-p.ioDone:
			timer.Stop()
		case <-timer.C:
			ioTimedOut = true
			_ = p.Terminate()
			p.closeParentIOPipes()
			// Give unblocked pipe copy goroutines a short grace period to drain,
			// without hanging forever on a caller-supplied blocking io.Reader/Writer.
			drain := time.NewTimer(min(p.waitDelay, 250*time.Millisecond))
			select {
			case ioErr = <-p.ioDone:
				drain.Stop()
			case <-drain.C:
			}
		}
	}

	if p.ctx == nil || p.ctx.Err() == nil {
		p.mu.Lock()
		p.completed = true
		p.mu.Unlock()
	}

	if p.ctxStop != nil && !p.ctxStop() {
		<-p.ctxDone
	}

	p.cleanup()

	if p.ctxCanceled.Load() && p.ctx != nil && p.ctx.Err() != nil {
		ctxErr := p.ctx.Err()
		if waitErr != nil && !errors.Is(waitErr, ctxErr) {
			return fmt.Errorf("%w: %w", ctxErr, waitErr)
		}
		return ctxErr
	}
	if waitErr != nil {
		return waitErr
	}
	if ioTimedOut {
		return exec.ErrWaitDelay
	}
	return ioErr
}

func (p *ManagedProcess) waitRawHandle() error {
	p.mu.Lock()
	h := p.procHandle
	p.mu.Unlock()
	if h == 0 {
		return errors.New("exec: invalid process handle")
	}
	ev, err := windows.WaitForSingleObject(h, windows.INFINITE)
	if err != nil {
		return err
	}
	if ev != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("unexpected WaitForSingleObject event %d", ev)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit status %d", code)
	}
	return nil
}

func (p *ManagedProcess) closeParentIOPipes() {
	p.mu.Lock()
	pipes := p.parentIOPipes
	p.parentIOPipes = nil
	p.mu.Unlock()
	closeFiles(pipes)
}

func (p *ManagedProcess) cleanup() {
	p.mu.Lock()
	if p.cleaned {
		p.mu.Unlock()
		return
	}
	p.cleaned = true
	job := p.jobHandle
	p.jobHandle = 0
	proc := p.procHandle
	p.procHandle = 0
	pipes := p.parentIOPipes
	p.parentIOPipes = nil
	stdoutPipe := p.stdoutPipe
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
	if proc != 0 {
		_ = windows.CloseHandle(proc)
	}
	p.mu.Unlock()

	closeFiles(pipes)
	if stdoutPipe != nil {
		_ = stdoutPipe.Close()
	}
}

func closeFiles(files []*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func skipStdinCopyError(err error) bool {
	const errorNoData = syscall.Errno(0xe8)
	var pe *fs.PathError
	if !errors.As(err, &pe) {
		return false
	}
	return pe.Op == "write" && pe.Path == "|1" && (pe.Err == syscall.ERROR_BROKEN_PIPE || pe.Err == errorNoData)
}

func resolveExecutablePath(path, dir string) (string, error) {
	lp := path
	if dir != "" && !filepath.IsAbs(lp) {
		lp = filepath.Join(dir, lp)
	}
	if filepath.Ext(lp) != "" {
		return lp, nil
	}
	if info, err := os.Stat(lp); err == nil && !info.IsDir() {
		return lp, nil
	}
	exts := []string{".exe", ".com", ".bat", ".cmd"}
	if pathext := os.Getenv("PATHEXT"); pathext != "" {
		var parsed []string
		for _, e := range strings.Split(pathext, ";") {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			if e[0] != '.' {
				e = "." + e
			}
			parsed = append(parsed, strings.ToLower(e))
		}
		if len(parsed) > 0 {
			exts = parsed
		}
	}
	for _, ext := range exts {
		candidate := lp + ext
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return lp, nil
}

func buildEnvBlock(env []string) ([]uint16, error) {
	if len(env) == 0 {
		return []uint16{0, 0}, nil
	}
	var block []uint16
	for _, kv := range env {
		if strings.IndexByte(kv, 0) >= 0 {
			return nil, syscall.EINVAL
		}
		u, err := windows.UTF16FromString(kv)
		if err != nil {
			return nil, err
		}
		block = append(block, u...)
	}
	block = append(block, 0)
	return block, nil
}

func effectiveWaitDelay(cmd *exec.Cmd) time.Duration {
	if cmd != nil && cmd.WaitDelay > 0 {
		return cmd.WaitDelay
	}
	return DefaultWaitDelay
}
