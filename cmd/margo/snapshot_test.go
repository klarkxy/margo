package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestSnapshotCLIUsage(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--layerfs-project", "project"}, "layerfs"},
		{[]string{"--layerfs-project", "store/"}, "layerfs"},
		{[]string{"--layerfs-project", "a/b/c"}, "layerfs"},
		{[]string{"--layerfs-branch", "main"}, "layerfs"},
		{[]string{"--layerfs-root", "dir"}, "layerfs"},
		{[]string{"--fs", "invalid"}, "expected local, git-tree, layerfs, or layerfs-strict"},
		{[]string{"--fs", "auto"}, "expected local, git-tree, layerfs, or layerfs-strict"},
		{[]string{"--fs", "worktree"}, "expected local, git-tree, layerfs, or layerfs-strict"},
		{[]string{"--snapshot-backend", "layerfs"}, "flag provided but not defined"},
		{[]string{"--layerfs-project", "store/project", "--layerfs-branch", "main", "--fs=local"}, "--fs=local"},
		{[]string{"--layerfs-project", "store/project", "--layerfs-branch", "main", "--fs=git-tree"}, "--fs=git-tree"},
		{[]string{"--layerfs-project", "store/project", "--head", "abc"}, "layerfs"},
		{[]string{"--layerfs-project", "store/project", "--layerfs-branch", "main", "--base", "a", "--head", "b"}, "layerfs"},
	} {
		var code int
		_, stderr := captureOutput(t, func() { code = runReview(tc.args) })
		if code != 2 || !strings.Contains(stderr, tc.want) {
			t.Fatalf("review %v: exit %d, %q (want %q)", tc.args, code, stderr, tc.want)
		}
	}
}

func TestSnapshotPRStrictOverride(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	svc := newPRStubService(t)
	var code int
	_, stderr := captureOutput(t, func() {
		code = runPR([]string{"o/r#7", "--fs", "layerfs-strict", "--queue"})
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
		if req.FSBackend != "layerfs-strict" || req.Owner != "o" || req.Repo != "r" || req.Number != 7 || !req.Fresh || deps.Ledger == nil {
			t.Fatalf("local request: %+v", req)
		}
		return runner.PRResult{Model: "local-model"}, nil
	}
	for _, args := range [][]string{
		{"o/r#7", "--fs=layerfs-strict", "--fresh", "--json"},
		{"o/r#7", "--fs", "layerfs-strict", "--fresh", "--json"},
	} {
		var code int
		stdout, stderr := captureOutput(t, func() {
			code = runPR(args)
		})
		if code != 0 || !json.Valid([]byte(stdout)) || !strings.Contains(stdout, "local-model") || svc.reviewCalls.Load() != 0 || svc.pullCalls.Load() != 0 {
			t.Fatalf("args %v: exit %d, stdout %q, stderr %q, service reviews %d", args, code, stdout, stderr, svc.reviewCalls.Load())
		}
	}
}

func TestSnapshotPRServiceForwardsFSBackend(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	svc := newPRStubService(t)
	var code int
	_, stderr := captureOutput(t, func() {
		code = runPR([]string{"o/r#7", "--fs", "git-tree", "--queue"})
	})
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if code != 0 || svc.reviewCalls.Load() != 1 || svc.params.FSBackend != "git-tree" {
		t.Fatalf("exit %d, reviews %d, params %+v, stderr %q", code, svc.reviewCalls.Load(), svc.params, stderr)
	}
}

func TestDoctorFS(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	cfg := store.DefaultConfig()
	cfg.FS.LayerFS.Command = filepath.Join(t.TempDir(), "missing-layerfs")
	for _, tc := range []struct {
		backend string
		want    string
	}{
		{"", "fs: git-tree (Git object tree, fallback to local)"},
		{"local", "fs: local (system filesystem)"},
		{"git-tree", "fs: git-tree (Git object tree, fallback to local)"},
		{"layerfs", "fs: layerfs unavailable (falling back to git-tree or local)"},
	} {
		cfg.FS.Backend = tc.backend
		if err := store.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if code := runDoctorIO(nil, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), tc.want) {
			t.Fatalf("%q: exit %d, stdout %q, stderr %q (want %q)", tc.backend, code, stdout.String(), stderr.String(), tc.want)
		}
	}
}

func TestLayerFSDoctorMode(t *testing.T) {
	for _, tc := range []struct {
		cfg  layerfs.Config
		goos string
		want string
	}{
		{layerfs.Config{Command: "docker", Args: []string{"exec", "-i", "lfs", "layerfs"}}, "windows", "docker"},
		{layerfs.Config{Command: `C:\Program Files\Docker\docker.exe`, Args: []string{"exec", "-i", "lfs", "layerfs"}}, "windows", "docker"},
		{layerfs.Config{Command: `C:\Program Files\Docker\docker.exe`, Args: []string{"exec", "-i", "lfs", "layerfs"}}, "linux", "docker"},
		{layerfs.Config{Command: `C:\Program Files\Docker\DOCKER.EXE`, Args: []string{"exec", "-i", "lfs", "layerfs"}}, "darwin", "docker"},
		{layerfs.Config{Command: "/usr/local/bin/docker", Args: []string{"exec", "-i", "lfs", "layerfs"}}, "linux", "docker"},
		{layerfs.Config{Command: "/usr/local/bin/docker", Args: []string{"exec", "-i", "lfs", "layerfs"}}, "darwin", "docker"},
		{layerfs.Config{Command: `C:\Windows\System32\OpenSSH\ssh.exe`, Args: []string{"buildbox", "layerfs"}}, "windows", "exec"},
		{layerfs.Config{Command: "/usr/bin/podman", Args: []string{"exec", "-i", "lfs", "layerfs"}}, "linux", "exec"},
		{layerfs.Config{Command: "ssh", Args: []string{"buildbox", "layerfs"}}, "linux", "exec"},
		{layerfs.Config{}, "windows", "wsl2"},
		{layerfs.Config{}, "linux", "native"},
		{layerfs.Config{Command: "layerfs"}, "windows", "native"},
	} {
		if got := layerFSDoctorMode(tc.cfg, tc.goos); got != tc.want {
			t.Errorf("layerFSDoctorMode(%+v, %q) = %q, want %q", tc.cfg, tc.goos, got, tc.want)
		}
	}
}

type stubFrozenFS struct {
	frozen bool
}

func (s stubFrozenFS) Name() string              { return "stub" }
func (s stubFrozenFS) Identity() codefs.Identity { return codefs.Identity{Backend: "stub"} }
func (s stubFrozenFS) IsFrozen() bool            { return s.frozen }
func (s stubFrozenFS) ReadHead(context.Context, string) (codefs.FileBlob, error) {
	return codefs.FileBlob{}, nil
}
func (s stubFrozenFS) ReadBase(context.Context, string) (codefs.FileBlob, error) {
	return codefs.FileBlob{}, nil
}
func (s stubFrozenFS) FindFiles(context.Context, string) ([]string, error)     { return nil, nil }
func (s stubFrozenFS) FindBaseFiles(context.Context, string) ([]string, error) { return nil, nil }
func (s stubFrozenFS) Grep(context.Context, codefs.GrepRequest) ([]codefs.GrepMatch, error) {
	return nil, nil
}
func (s stubFrozenFS) GrepBase(context.Context, codefs.GrepRequest) ([]codefs.GrepMatch, error) {
	return nil, nil
}

func TestPrintLocalResultFrozenWorktreeOmitsLiveNotice(t *testing.T) {
	liveInput := &source.ReviewInput{Mode: source.ModeWorktree, FS: stubFrozenFS{frozen: false}}
	frozenInput := &source.ReviewInput{Mode: source.ModeWorktree, FS: stubFrozenFS{frozen: true}}

	liveOut, _ := captureOutput(t, func() {
		printLocalResult(review.Result{}, "m", liveInput.Mode == source.ModeWorktree && !liveInput.IsFrozen(), false, false, false, "")
	})
	if !strings.Contains(liveOut, source.LiveInputNotice) {
		t.Fatalf("live worktree missing LiveInputNotice: %q", liveOut)
	}

	frozenOut, _ := captureOutput(t, func() {
		printLocalResult(review.Result{}, "m", frozenInput.Mode == source.ModeWorktree && !frozenInput.IsFrozen(), false, false, false, "")
	})
	if strings.Contains(frozenOut, source.LiveInputNotice) {
		t.Fatalf("frozen worktree printed LiveInputNotice: %q", frozenOut)
	}
}
