package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func TestSnapshotCLIUsage(t *testing.T) {
	for _, args := range [][]string{
		{"--layerfs-project", "project"}, {"--layerfs-project", "store/"},
		{"--layerfs-project", "a/b/c"}, {"--layerfs-branch", "main"},
		{"--layerfs-root", "dir"}, {"--snapshot-backend", "invalid"},
		{"--layerfs-project", "store/project", "--layerfs-branch", "main", "--snapshot-backend=worktree"},
		{"--layerfs-project", "store/project", "--head", "abc"},
		{"--layerfs-project", "store/project", "--layerfs-branch", "main", "--base", "a", "--head", "b"},
	} {
		var code int
		_, stderr := captureOutput(t, func() { code = runReview(args) })
		if code != 2 || !strings.Contains(stderr, "layerfs") {
			t.Fatalf("review %v: exit %d, %q", args, code, stderr)
		}
	}
}

func TestSnapshotPRStrictOverride(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	svc := newPRStubService(t)
	var code int
	_, stderr := captureOutput(t, func() {
		code = runPR([]string{"o/r#7", "--snapshot-backend", "layerfs-strict", "--queue"})
	})
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if code != 2 || svc.reviewCalls.Load() != 0 || !strings.Contains(stderr, "--queue") {
		t.Fatalf("exit %d, params %+v, %q", code, svc.params, stderr)
	}
}

func TestSnapshotPRStrictForeground(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	svc := newPRStubService(t)
	old := prepareLocalPR
	t.Cleanup(func() { prepareLocalPR = old })
	prepareLocalPR = func(ctx context.Context, deps runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		if req.SnapshotBackend != "layerfs-strict" || req.Owner != "o" || req.Repo != "r" || req.Number != 7 || !req.Fresh || deps.Ledger == nil {
			t.Fatalf("local request: %+v", req)
		}
		return runner.PRResult{Model: "local-model"}, nil
	}
	var code int
	stdout, stderr := captureOutput(t, func() {
		code = runPR([]string{"o/r#7", "--snapshot-backend=layerfs-strict", "--fresh", "--json"})
	})
	if code != 0 || !json.Valid([]byte(stdout)) || !strings.Contains(stdout, "local-model") || svc.reviewCalls.Load() != 0 || svc.pullCalls.Load() != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q, service reviews %d", code, stdout, stderr, svc.reviewCalls.Load())
	}
}

func TestSnapshotDoctorOptional(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	cfg := store.DefaultConfig()
	cfg.LayerFS.Command = filepath.Join(t.TempDir(), "missing-layerfs")
	for backend, want := range map[string]string{"worktree": "disabled", "auto": "falling back to git worktree"} {
		cfg.SnapshotBackend = backend
		if err := store.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if code := runDoctorIO(nil, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), want) {
			t.Fatalf("%s: exit %d, stdout %q, stderr %q", backend, code, stdout.String(), stderr.String())
		}
	}
}
