package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/store"
)

func TestCommandSetsWaitDelay(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	cmd, err := Command(context.Background(), t.TempDir(), "status")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if cmd.WaitDelay != proc.DefaultWaitDelay {
		t.Fatalf("WaitDelay = %v, want %v", cmd.WaitDelay, proc.DefaultWaitDelay)
	}
}

func TestCredentialEnvOnlyInsideCachedClones(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	cache, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if env := credentialEnv(context.Background(), cache, cache, true); env != nil {
		t.Errorf("outside repos dir: got %v", env)
	}
	env := credentialEnv(context.Background(), cache, cache+"/../etc", true)
	if env != nil {
		t.Errorf("traversal outside repos dir: got %v", env)
	}
	dir := cache + "/repos/owner/repo"
	found := false
	for _, e := range credentialEnv(context.Background(), cache, dir, false) {
		if e == "GIT_TERMINAL_PROMPT=0" {
			found = true
		}
	}
	if !found {
		t.Error("cached clone must disable terminal prompts")
	}
	if env := credentialEnv(context.Background(), cache, "/home/user/project", true); env != nil {
		t.Errorf("regular working copy must stay untouched: %v", env)
	}
}

func TestIsNetworkGitSubcommand(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"fetch", "origin"}, true},
		{[]string{"-c", "http.sslVerify=true", "clone", "https://example.com/a.git"}, true},
		{[]string{"--no-pager", "ls-remote", "origin"}, true},
		{[]string{"pull"}, true},
		{[]string{"push", "origin", "HEAD"}, true},
		{[]string{"show", "HEAD:README.md"}, false},
		{[]string{"merge-base", "origin/master", "HEAD"}, false},
		{[]string{"ls-tree", "-r", "HEAD"}, false},
		{[]string{"grep", "-n", "foo"}, false},
		{[]string{"diff", "HEAD~1..HEAD"}, false},
		{[]string{"--", "fetch"}, false},
	}
	for _, tc := range cases {
		if got := isNetworkGitSubcommand(tc.args); got != tc.want {
			t.Errorf("isNetworkGitSubcommand(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestLocalGitCommandsSkipTokenResolutionAndNetworkCommandsCacheToken(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	cache, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := cache + "/repos/owner/repo"

	origResolve := resolveCloneToken
	origTTL := cloneTokenTTL
	var calls atomic.Int32
	resolveCloneToken = func(ctx context.Context) string {
		calls.Add(1)
		return "ghp_test_token"
	}
	cloneTokenTTL = 5 * time.Minute
	InvalidateCloneTokenCache()
	t.Cleanup(func() {
		resolveCloneToken = origResolve
		cloneTokenTTL = origTTL
		InvalidateCloneTokenCache()
	})

	for _, args := range [][]string{
		{"show", "HEAD:main.go"},
		{"merge-base", "a", "b"},
		{"diff", "a..b"},
		{"ls-tree", "-r", "HEAD"},
	} {
		cmd, err := Command(context.Background(), dir, args...)
		if err != nil {
			t.Fatalf("Command(%v): %v", args, err)
		}
		hasPrompt0 := false
		for _, kv := range cmd.Env {
			if kv == "GIT_TERMINAL_PROMPT=0" {
				hasPrompt0 = true
			}
			if strings.HasPrefix(kv, "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader") {
				t.Fatalf("local command %v must not inject github extraheader", args)
			}
		}
		if !hasPrompt0 {
			t.Fatalf("local command %v in cached clone must set GIT_TERMINAL_PROMPT=0", args)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("expected 0 token resolutions for local commands, got %d", got)
	}

	for i := 0; i < 3; i++ {
		cmd, err := Command(context.Background(), dir, "fetch", "--no-tags", "origin")
		if err != nil {
			t.Fatalf("Command(fetch): %v", err)
		}
		hasHeader := false
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader") {
				hasHeader = true
			}
		}
		if !hasHeader {
			t.Fatalf("network fetch must inject github extraheader")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 cached token resolution across 3 fetches, got %d", got)
	}

	InvalidateCloneTokenCache()
	if _, err := Command(context.Background(), dir, "ls-remote", "origin"); err != nil {
		t.Fatalf("Command(ls-remote): %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 token resolutions after invalidation, got %d", got)
	}
}

func TestHasCoreLongpathsArg(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"status"}, false},
		{[]string{"-c", "core.longpaths=true", "worktree", "add"}, true},
		{[]string{"-c", "CORE.LONGPATHS=false", "status"}, true},
		{[]string{"-ccore.longpaths=true", "status"}, true},
		{[]string{"-c", "http.sslVerify=true", "-c", "core.longpaths=true", "fetch"}, true},
		{[]string{"-c", "core.autocrlf=false", "status"}, false},
		{[]string{"status", "-c", "core.longpaths=true"}, false},
		{[]string{"--", "-c", "core.longpaths=true"}, false},
	}
	for _, tc := range cases {
		if got := hasCoreLongpathsArg(tc.args); got != tc.want {
			t.Errorf("hasCoreLongpathsArg(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func makeDirLinkForTest(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J %s -> %s: %v: %s", link, target, err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink(%q, %q): %v", target, link, err)
	}
}

func TestIsCachedCloneDirResolvesLinksAndNonexistentPaths(t *testing.T) {
	cache := t.TempDir()
	repos := filepath.Join(cache, "repos")
	if err := os.MkdirAll(repos, 0o755); err != nil {
		t.Fatal(err)
	}
	linkedCache := filepath.Join(t.TempDir(), "cache-link")
	makeDirLinkForTest(t, cache, linkedCache)

	// Existing and nonexistent clone paths accessed via linked cache dir.
	cloneViaLink := filepath.Join(linkedCache, "repos", "acme", "app")
	if !isCachedCloneDir(cache, cloneViaLink) {
		t.Fatalf("isCachedCloneDir(%q, %q) = false, want true", cache, cloneViaLink)
	}
	if !isCachedCloneDir(linkedCache, filepath.Join(cache, "repos", "acme", "app")) {
		t.Fatalf("isCachedCloneDir(linkedCache, real clone) = false, want true")
	}
	if env := credentialEnv(context.Background(), cache, cloneViaLink, false); len(env) == 0 {
		t.Fatal("credentialEnv returned nil for linked cached clone dir")
	}

	// Link inside repos pointing outside must be rejected.
	outside := t.TempDir()
	escape := filepath.Join(repos, "escape")
	makeDirLinkForTest(t, outside, escape)
	if isCachedCloneDir(cache, escape) {
		t.Fatalf("isCachedCloneDir allowed escaping link %q", escape)
	}
	if isCachedCloneDir(cache, filepath.Join(escape, "sub")) {
		t.Fatalf("isCachedCloneDir allowed descendant of escaping link %q", escape)
	}
}
