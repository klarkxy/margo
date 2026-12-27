package api

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestStartServiceRefusesTestBinary(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"margo.test", "margo.test.exe", "MARGO.TEST.EXE", "api.Test"} {
		exe := filepath.Join(dir, "missing", name)
		err := StartService(exe)
		if err == nil || !strings.Contains(err.Error(), "test binary") {
			t.Fatalf("StartService(%q) = %v, want test binary refusal", exe, err)
		}
	}
}

func TestIsTestBinary(t *testing.T) {
	for exe, want := range map[string]bool{
		`C:\bin\margo.exe`:               false,
		"/usr/local/bin/margo":           false,
		"margo-test.exe":                 false,
		`C:\tmp\go-build\margo.test.exe`: true,
		"/tmp/go-build/margo.test":       true,
		"./margo.test/":                  true,
	} {
		if got := isTestBinary(exe); got != want {
			t.Errorf("isTestBinary(%q) = %v, want %v", exe, got, want)
		}
	}
}

func TestTrayOwnershipRequiresLiveMatchingChild(t *testing.T) {
	child := &ServiceProcess{pid: 10, done: make(chan struct{})}
	if !child.Owns(&Client{pid: 10}) || child.Owns(&Client{pid: 11}) || child.Owns(nil) {
		t.Fatal("wrong ownership when a competing startup wins")
	}
	close(child.done)
	if child.Owns(&Client{pid: 10}) {
		t.Fatal("a reused PID inherited tray ownership")
	}
}

func TestEnsureServiceFailsFastWhenChildExits(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	store.IsolateUserDirsForTest(t)
	const wait = 30 * time.Second
	start := time.Now()
	_, err = EnsureService(context.Background(), gitPath, wait)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "exited before becoming ready") {
		t.Fatalf("EnsureService err = %v, want early-exit error", err)
	}
	if elapsed >= wait/2 {
		t.Fatalf("EnsureService waited %v instead of failing fast on child exit (wait=%v)", elapsed, wait)
	}
}
