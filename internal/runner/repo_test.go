package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func makeBareCloneSource(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	bare := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run(seed, "init")
	run(seed, "config", "user.email", "test@example.com")
	run(seed, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(seed, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "x.go")
	run(seed, "commit", "-m", "base")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	run(bare, "init", "--bare")
	run(seed, "remote", "add", "origin", bare)
	run(seed, "push", "origin", "HEAD:refs/heads/main")
	return bare
}

func stubRepoCloneURL(t *testing.T, url string, calls *atomic.Int32) {
	t.Helper()
	old := repoCloneURL
	repoCloneURL = func(owner, repo string) string {
		calls.Add(1)
		return url
	}
	t.Cleanup(func() { repoCloneURL = old })
}

func TestResolveRepoAndRemoteUsesCachedCloneAndConcurrency(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	origin := makeBareCloneSource(t)
	var calls atomic.Int32
	stubRepoCloneURL(t, origin, &calls)
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/r", WatchMode: store.RepoWatchInclude}}}
	cwd := filepath.Join(t.TempDir(), "checkout")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init"}, {"remote", "add", "upstream", "https://github.com/o/r.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	t.Chdir(cwd)
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dir, remote, err := resolveRepoAndRemote(context.Background(), cfg, "o", "r")
			if err != nil {
				errs <- err
				return
			}
			if remote != "origin" {
				errs <- errors.New("remote is not origin")
				return
			}
			if filepath.Clean(dir) == filepath.Clean(cwd) {
				errs <- errors.New("resolved to cwd instead of cached clone")
				return
			}
			if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("clone calls=%d", calls.Load())
	}
	dir, err := cachedRepoDir("o", "r")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.ToLower(filepath.ToSlash(dir)), "/repos/o/r") {
		t.Fatalf("cache dir %s", dir)
	}
}

func TestResolveRepoAndRemoteFailedCloneLeavesNoDir(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	var calls atomic.Int32
	stubRepoCloneURL(t, filepath.Join(t.TempDir(), "missing.git"), &calls)
	cfg := store.Config{}
	cfg.Watch.Owners = []string{"o"}
	_, _, err := resolveRepoAndRemote(context.Background(), cfg, "o", "r")
	if err == nil {
		t.Fatal("expected clone failure")
	}
	dir, dirErr := cachedRepoDir("o", "r")
	if dirErr != nil {
		t.Fatal(dirErr)
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Fatalf("failed clone left dir: stat=%v", statErr)
	}
	entries, readErr := os.ReadDir(filepath.Dir(dir))
	if readErr == nil {
		for _, entry := range entries {
			if strings.Contains(entry.Name(), ".clone-") {
				t.Fatalf("failed clone left temp entry %s", entry.Name())
			}
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("clone calls=%d", calls.Load())
	}
}

func TestCachedRepoDirSanitizesReservedNames(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	for _, name := range []string{"con", "nul", "aux", "com1", "lpt9", "CON"} {
		dir, err := CachedRepoDir("owner", name)
		if err != nil {
			t.Fatal(err)
		}
		base := filepath.Base(dir)
		if !strings.HasPrefix(base, "_") {
			t.Errorf("%s: base %q not prefixed", name, base)
		}
	}
	dir, err := CachedRepoDir("owner", "repo.")
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(filepath.Base(dir), ".") {
		t.Errorf("trailing dot survived: %q", filepath.Base(dir))
	}
}

func TestValidGitHubNameRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", "a\b", "a b", "../x"} {
		if validGitHubName(bad) {
			t.Errorf("%q should be rejected", bad)
		}
	}
	for _, good := range []string{"margo", "klarkxy", "a.b-c_d"} {
		if !validGitHubName(good) {
			t.Errorf("%q should be accepted", good)
		}
	}
}
