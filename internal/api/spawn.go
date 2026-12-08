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

// StartService launches `exe serve` detached, logging into the state dir.
func StartService(exe string) error {
	if isTestBinary(exe) {
		return fmt.Errorf("refusing to start the service from test binary %q", exe)
	}
	state, err := store.StateDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(state, "serve.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.Command(exe, "serve")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	configureServiceProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// isTestBinary reports whether exe is a `go test` binary: it ignores the
// "serve" argument and reruns its tests, so starting it as the service would
// spawn detached copies of itself without bound.
func isTestBinary(exe string) bool {
	name := strings.ToLower(filepath.Base(filepath.Clean(exe)))
	return strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe")
}

// EnsureService discovers the running service; when it is not running it
// starts exe and polls discovery until the service answers or wait elapses.
func EnsureService(ctx context.Context, exe string, wait time.Duration) (*Client, error) {
	client, err := DiscoverContext(ctx)
	if err == nil || !errors.Is(err, ErrNotRunning) {
		return client, err
	}
	if err := StartService(exe); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		client, err := DiscoverContext(ctx)
		if err == nil {
			return client, nil
		}
		if !errors.Is(err, ErrNotRunning) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, ErrNotRunning
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}
