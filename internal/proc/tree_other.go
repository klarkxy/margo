//go:build !windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
)

// DegradedCount always returns 0 on non-Windows platforms.
func DegradedCount() int64 {
	return 0
}

// ManagedProcess wraps an exec.Cmd with consistent cancellation and cleanup
// semantics across platforms.
type ManagedProcess struct {
	cmd *exec.Cmd
	ctx context.Context

	mu         sync.Mutex
	waited     bool
	stdoutPipe *onceReadCloser

	ctxStop     func() bool
	ctxDone     chan struct{}
	ctxCanceled atomic.Bool
	waitCalled  atomic.Bool
}

// Start launches cmd with bounded WaitDelay and context-driven termination.
func Start(ctx context.Context, cmd *exec.Cmd) (*ManagedProcess, error) {
	if cmd == nil {
		return nil, errors.New("exec: nil command")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = DefaultWaitDelay
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	mp := &ManagedProcess{cmd: cmd, ctx: ctx}
	if ctx != nil && ctx.Done() != nil {
		mp.ctxDone = make(chan struct{})
		mp.ctxStop = context.AfterFunc(ctx, func() {
			defer close(mp.ctxDone)
			if mp.terminateIfRunning() {
				mp.ctxCanceled.Store(true)
			}
		})
	}
	return mp, nil
}

// StartStdoutPipe launches cmd with a readable stdout pipe that is closed on
// context cancellation so synchronous readers unblock promptly.
func StartStdoutPipe(ctx context.Context, cmd *exec.Cmd) (*ManagedProcess, io.ReadCloser, error) {
	if cmd == nil {
		return nil, nil, errors.New("exec: nil command")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = DefaultWaitDelay
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	rc := newOnceReadCloser(stdout)
	mp := &ManagedProcess{
		cmd:        cmd,
		ctx:        ctx,
		stdoutPipe: rc,
	}
	if ctx != nil && ctx.Done() != nil {
		mp.ctxDone = make(chan struct{})
		mp.ctxStop = context.AfterFunc(ctx, func() {
			defer close(mp.ctxDone)
			if mp.terminateIfRunning() {
				mp.ctxCanceled.Store(true)
			}
			_ = rc.Close()
		})
	}
	return mp, rc, nil
}

// Contained reports whether creation-time Windows Job Object containment is
// active (always false on non-Windows platforms).
func (p *ManagedProcess) Contained() bool {
	return false
}

// Terminate kills the direct subprocess if it has not yet been reaped.
func (p *ManagedProcess) Terminate() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waited || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *ManagedProcess) terminateIfRunning() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waited || p.cmd == nil || p.cmd.Process == nil {
		return false
	}
	return p.cmd.Process.Kill() == nil
}

// Wait waits for the subprocess to finish, joins cancellation cleanup, and
// preserves the original context cancellation cause when applicable.
func (p *ManagedProcess) Wait() error {
	if p == nil {
		return errors.New("exec: not started")
	}
	if !p.waitCalled.CompareAndSwap(false, true) {
		return errors.New("exec: Wait was already called")
	}
	err := p.cmd.Wait()
	p.mu.Lock()
	p.waited = true
	stdoutPipe := p.stdoutPipe
	p.mu.Unlock()

	if p.ctxStop != nil && !p.ctxStop() {
		<-p.ctxDone
	}
	if stdoutPipe != nil {
		_ = stdoutPipe.Close()
	}

	if p.ctxCanceled.Load() && p.ctx != nil && p.ctx.Err() != nil {
		ctxErr := p.ctx.Err()
		if err != nil && !errors.Is(err, ctxErr) {
			return fmt.Errorf("%w: %w", ctxErr, err)
		}
		return ctxErr
	}
	return err
}
