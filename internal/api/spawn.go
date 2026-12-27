package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

// ServeLogName is the service log file inside the state directory.
const ServeLogName = "serve.log"

// ServeLogPath returns the path of the service log file.
func ServeLogPath() (string, error) {
	dir, err := store.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ServeLogName), nil
}

func StartService(exe string) error {
	cmd, err := startServiceProcess(exe)
	if err != nil {
		return err
	}
	return cmd.Process.Release()
}

type ServiceProcess struct {
	pid  int
	done chan struct{}
}

func StartTrayService(exe string) (*ServiceProcess, error) {
	cmd, err := startServiceProcess(exe)
	if err != nil {
		return nil, err
	}
	child := &ServiceProcess{pid: cmd.Process.Pid, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(child.done)
	}()
	return child, nil
}

func (child *ServiceProcess) Running() bool {
	if child == nil {
		return false
	}
	select {
	case <-child.done:
		return false
	default:
		return true
	}
}

func (child *ServiceProcess) Owns(client *Client) bool {
	return client != nil && child.Running() && child.pid == client.pid
}

func (child *ServiceProcess) Wait(ctx context.Context) error {
	select {
	case <-child.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for service process to exit: %w", ctx.Err())
	}
}

func startServiceProcess(exe string, args ...string) (*exec.Cmd, error) {
	if isTestBinary(exe) {
		return nil, fmt.Errorf("refusing to start the service from test binary %q", exe)
	}
	dir, err := store.StateDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(filepath.Join(dir, ServeLogName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	makeCmd := func() *exec.Cmd {
		cmd := exec.Command(exe, append([]string{"serve"}, args...)...)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		return cmd
	}
	if len(args) > 0 {
		// An upgrade must not retire a healthy daemon in favor of a child
		// which might be killed with a Windows job when the CLI exits.
		cmd := makeCmd()
		configureServiceProcess(cmd)
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start independent replacement: %w", err)
		}
		return cmd, nil
	}
	cmd, fellBack, err := startDetachedService(makeCmd)
	if err != nil {
		return nil, err
	}
	if fellBack {
		_, _ = fmt.Fprintln(logFile, "warning: could not break away from Windows job object; margo serve may exit when its parent exits")
	}
	return cmd, nil
}

// isTestBinary reports whether exe is a `go test` binary: it ignores the
// "serve" argument and reruns its tests, so starting it as the service would
// spawn detached copies of itself without bound.
func isTestBinary(exe string) bool {
	name := strings.ToLower(filepath.Base(filepath.Clean(exe)))
	return strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe")
}

func EnsureService(ctx context.Context, exe string, wait time.Duration) (*Client, error) {
	client, err := DiscoverContext(ctx)
	if err == nil || !errors.Is(err, ErrNotRunning) {
		return client, err
	}
	cmd, err := startServiceProcess(exe)
	if err != nil {
		return nil, err
	}
	exitCh := make(chan error, 1)
	go func() { exitCh <- cmd.Wait() }()
	deadline := time.Now().Add(wait)
	for {
		client, err := DiscoverContext(ctx)
		if err == nil {
			return client, nil
		}
		if !errors.Is(err, ErrNotRunning) {
			return nil, err
		}
		select {
		case exitErr := <-exitCh:
			if client, derr := DiscoverContext(ctx); derr == nil {
				return client, nil
			}
			if exitErr != nil {
				return nil, fmt.Errorf("margo serve exited before becoming ready: %w", exitErr)
			}
			return nil, errors.New("margo serve exited before becoming ready")
		default:
		}
		if time.Now().After(deadline) {
			return nil, ErrNotRunning
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case exitErr := <-exitCh:
			timer.Stop()
			if client, derr := DiscoverContext(ctx); derr == nil {
				return client, nil
			}
			if exitErr != nil {
				return nil, fmt.Errorf("margo serve exited before becoming ready: %w", exitErr)
			}
			return nil, errors.New("margo serve exited before becoming ready")
		case <-timer.C:
		}
	}
}
