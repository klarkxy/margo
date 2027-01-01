package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

func TestPoolLeaseAndIsolation(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	commit := func(body string) string {
		writeFile(t, dir, "tracked", body)
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "test")
		return gitOutput(t, dir, "rev-parse", "HEAD")
	}
	a, b := commit("first"), commit("second")
	writeFile(t, dir, "tracked", "user edit")
	acquire := func(sha string) (string, func(), bool) {
		path, release, hit, err := leaseWorktree(t.Context(), dir, sha, 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return path, release, hit
	}
	first, release, hit := acquire(a)
	if hit {
		t.Fatal("cold hit")
	}
	release()
	release()
	// The asynchronous trimmer briefly leases the same slot. Check reuse
	// only after it is idle, since a busy slot must be skipped.
	WaitWorktreeTrims()
	next, release2, hit := acquire(b)
	if !hit || first != next {
		t.Fatal("failed to reuse clean checkout")
	}
	other, release3, _ := acquire(a)
	if next == other {
		t.Fatal("concurrent leases alias")
	}
	check := func(path, want string) {
		got, err := os.ReadFile(filepath.Join(path, "tracked"))
		if err != nil || string(got) != want {
			t.Fatalf("got %q, %v (want %q)", got, err, want)
		}
	}
	check(other, "first")
	check(next, "second")
	check(dir, "user edit")
	release3()
	check(next, "second")
	writeFile(t, next, "leftover", "old data")
	writeFile(t, next, "tracked", "dirty")
	release2()
	final, done, _ := acquire(b)
	check(final, "second")
	check(dir, "user edit")
	if _, err := os.Stat(filepath.Join(final, "leftover")); !os.IsNotExist(err) {
		t.Fatal("untracked data leaked")
	}
	done()
	waitWorktreeTrims()
	root := filepath.Dir(final)
	s, ok := poolInfo(root, final)
	if !ok {
		t.Fatal("missing idle metadata")
	}
	s.Used = time.Now().Add(-2 * poolTTL)
	if err := s.save(final); err != nil {
		t.Fatal(err)
	}
	trimWorktrees(root)
	if _, err := os.Stat(final); !os.IsNotExist(err) {
		t.Fatal("expired checkout retained")
	}
}

func TestAssetFallbackAndCooldown(t *testing.T) {
	fakeSnapshots(t)
	opts := snapshotRange(t)
	opts.FSBackend = "layerfs"
	for i := range 130 {
		writeFile(t, opts.RepoDir, fmt.Sprintf("assets/%d.png", i), "\xff\x00")
	}
	runGit(t, opts.RepoDir, "add", ".")
	runGit(t, opts.RepoDir, "commit", "-m", "assets")
	for _, want := range []string{"asset_batch", "cooldown"} {
		in, close, err := Prepare(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		close()
		if in.FS.Name() != "git-tree" || in.FSStats.Setup.Fallback != want {
			t.Fatalf("%+v", in.FSStats.Setup)
		}
	}
	opts.FSBackend = "layerfs-strict"
	in, close, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	if in.FS.Name() != "layerfs" {
		t.Fatal("strict skipped import")
	}
}

func TestCooldownDoesNotCacheCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retry")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	timeout := &layerfs.OpError{Source: layerfs.TimeoutSync, Err: context.DeadlineExceeded}
	recordSyncResult(ctx, path, timeout)
	recordSyncResult(t.Context(), path, errors.New("unrelated"))
	if cooling(path) {
		t.Fatal("unexpected cooldown")
	}
	recordSyncResult(t.Context(), path, timeout)
	if !cooling(path) {
		t.Fatal("timeout did not cool down")
	}
	recordSyncResult(t.Context(), path, nil)
	if cooling(path) {
		t.Fatal("success did not reset")
	}
}

func TestSerialPoolReuse(t *testing.T) {
	if os.Getenv("MARGO_TEST_POOL_STRESS") != "1" {
		t.Skip("opt-in real repository checkout stress test")
	}
	store.IsolateUserDirsForTest(t)
	repo := cloneRepo(t, "../..")
	a := gitOutput(t, repo, "rev-parse", "HEAD")
	b := gitOutput(t, repo, "rev-parse", "HEAD^")
	calls := recordGitRuns(t)
	start := time.Now()
	for i := range 100 {
		sha := a
		if i%2 == 1 {
			sha = b
		}
		path, release, reused, err := leaseWorktree(t.Context(), repo, sha, 0)
		if err != nil {
			t.Fatal(err)
		}
		if reused != (i > 0) || gitOutput(t, path, "rev-parse", "HEAD") != sha {
			release()
			t.Fatalf("checkout %d failed", i)
		}
		release()
	}
	adds := 0
	for _, args := range calls() {
		if hasWorktreeSubcommandWithLongpaths([][]string{args}, "add") {
			adds++
		}
	}
	if adds != 1 {
		t.Fatalf("got %d adds", adds)
	}
	t.Logf("100 leases, %d adds in %s", adds, time.Since(start))
}

func TestPoolReclaimsOrphanAndInterruptedSlots(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "tracked", "test")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "first")
	root, err := poolRoot()
	if err != nil {
		t.Fatal(err)
	}
	sha := gitOutput(t, dir, "rev-parse", "HEAD")
	interrupted := poolSlot{Repo: canonicalLockKey(dir), Slot: 0, SHA: sha, Used: time.Now()}
	path := interrupted.path(root)
	if err := interrupted.save(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	got, release, _, err := leaseWorktree(t.Context(), dir, sha, 0)
	if err != nil {
		t.Fatal(err)
	}
	release()
	waitWorktreeTrims()
	if got != path {
		t.Fatalf("did not reclaim interrupted checkout %s", got)
	}
	old, ok := poolInfo(root, path)
	if !ok || old.Admin == "" {
		t.Fatal("no registration")
	}
	old.Used = time.Now().Add(-2 * poolTTL)
	if err := old.save(path); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	trimWorktrees(root)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("orphan still present")
	}
}

func TestPoolDoesNotTouchUnownedDirectories(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	root, err := poolRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := initRepo(t)
	s := poolSlot{Repo: canonicalLockKey(dir), Used: time.Now().Add(-2 * poolTTL)}
	path := s.path(root)
	writeFile(t, path, "foreign", "keep")
	if err := s.save(path); err != nil {
		t.Fatal(err)
	}
	trimWorktrees(root)
	if got, err := os.ReadFile(filepath.Join(path, "foreign")); err != nil || string(got) != "keep" {
		t.Fatal("foreign directory changed")
	}
}

func TestQuarantinedPoolFallsBackWithoutDeletingUnknownFiles(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "tracked", "test")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "first")
	root, err := poolRoot()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for i := range poolSlots {
		s := poolSlot{Repo: canonicalLockKey(dir), Slot: i}
		path := s.path(root)
		paths = append(paths, path)
		writeFile(t, path, "foreign", "preserve")
	}
	path, release, reused, err := leaseWorktree(t.Context(), dir, gitOutput(t, dir, "rev-parse", "HEAD"), 0)
	if err != nil {
		t.Fatal(err)
	}
	original := gitRun
	defer func() {
		waitWorktreeTrims()
		gitRun = original
	}()
	attempts := 0
	gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) > 3 && args[2] == "worktree" && args[3] == "remove" {
			attempts++
			if attempts == 1 {
				return "", os.ErrPermission
			}
		}
		return original(ctx, dir, args...)
	}
	release()
	if attempts != 2 {
		t.Fatalf("remove attempts = %d", attempts)
	}
	if _, err := os.Stat(path); reused || !os.IsNotExist(err) {
		t.Fatal("temporary worktree leaked")
	}
	for _, p := range paths {
		if b, e := os.ReadFile(filepath.Join(p, "foreign")); e != nil || string(b) != "preserve" {
			t.Fatal("unverified files modified")
		}
	}
}

func TestPoolPrepareReleasesRepoLockBeforeVerification(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "tracked", "first")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "first")
	shaA := gitOutput(t, dir, "rev-parse", "HEAD")

	writeFile(t, dir, "tracked", "second")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "second")
	shaB := gitOutput(t, dir, "rev-parse", "HEAD")

	for _, tc := range []struct {
		name      string
		sha       string
		wantReuse bool
	}{
		{name: "cold", sha: shaA, wantReuse: false},
		{name: "warm", sha: shaB, wantReuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inClean := make(chan struct{})
			resumeClean := make(chan struct{})
			var paused atomic.Bool
			var sawClean atomic.Bool

			orig := gitRun
			t.Cleanup(func() {
				waitWorktreeTrims()
				gitRun = orig
			})
			gitRun = func(ctx context.Context, d string, args ...string) (string, error) {
				if slices.Contains(args, "status") && slices.Contains(args, "--porcelain=v2") {
					// On warm prepare, cleanSlot runs once before checkout and once after checkout.
					// Block on the post-checkout cleanSlot (the one after checkout/worktree add).
					if sawClean.Load() || !tc.wantReuse {
						if paused.CompareAndSwap(false, true) {
							close(inClean)
							select {
							case <-resumeClean:
							case <-time.After(5 * time.Second):
								return "", errors.New("timed out waiting to resume cleanSlot")
							}
						}
					} else {
						sawClean.Store(true)
					}
				}
				return orig(ctx, d, args...)
			}

			type leaseRes struct {
				release func()
				reused  bool
				err     error
			}
			done := make(chan leaseRes, 1)
			go func() {
				_, rel, reused, err := leaseWorktree(t.Context(), dir, tc.sha, 1)
				done <- leaseRes{release: rel, reused: reused, err: err}
			}()

			select {
			case <-inClean:
			case res := <-done:
				t.Fatalf("leaseWorktree returned before cleanSlot paused: reused=%v err=%v", res.reused, res.err)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for post-checkout cleanSlot")
			}

			lockCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			unlock, err := lockRepo(lockCtx, dir)
			cancel()
			close(resumeClean)
			if err != nil {
				t.Fatalf("lockRepo blocked while poolSlot.prepare was in cleanSlot: %v", err)
			}
			unlock()

			res := <-done
			if res.err != nil {
				t.Fatalf("leaseWorktree failed: %v", res.err)
			}
			if res.reused != tc.wantReuse {
				res.release()
				t.Fatalf("reused = %v, want %v", res.reused, tc.wantReuse)
			}
			res.release()
			waitWorktreeTrims()
		})
	}
}

func TestPoolReleaseDoesNotBlockOnDiscardSlot(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "tracked", "one")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "one")
	sha := gitOutput(t, dir, "rev-parse", "HEAD")

	p1, rel1, _, err := leaseWorktree(t.Context(), dir, sha, 1)
	if err != nil {
		t.Fatal(err)
	}
	p2, rel2, _, err := leaseWorktree(t.Context(), dir, sha, 2)
	if err != nil {
		rel1()
		t.Fatal(err)
	}
	if p1 == p2 {
		rel1()
		rel2()
		t.Fatal("expected distinct concurrent slots")
	}

	// Release first lease so one idle slot is already retained.
	rel1()
	waitWorktreeTrims()

	inRemove := make(chan struct{})
	allowRemove := make(chan struct{})
	var blocked atomic.Bool

	orig := gitRun
	t.Cleanup(func() {
		waitWorktreeTrims()
		gitRun = orig
	})
	gitRun = func(ctx context.Context, d string, args ...string) (string, error) {
		if len(args) >= 4 && args[2] == "worktree" && args[3] == "remove" {
			if blocked.CompareAndSwap(false, true) {
				close(inRemove)
				select {
				case <-allowRemove:
				case <-time.After(5 * time.Second):
					return "", errors.New("timed out waiting for allowRemove")
				}
			}
		}
		return orig(ctx, d, args...)
	}

	start := time.Now()
	rel2()
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		close(allowRemove)
		t.Fatalf("release blocked for %s instead of returning immediately", elapsed)
	}

	select {
	case <-inRemove:
	case <-time.After(5 * time.Second):
		close(allowRemove)
		t.Fatal("background trim did not invoke worktree remove for excess slot")
	}

	close(allowRemove)
	waitWorktreeTrims()

	_, err1 := os.Stat(p1)
	_, err2 := os.Stat(p2)
	keptCount := 0
	if err1 == nil {
		keptCount++
	}
	if err2 == nil {
		keptCount++
	}
	if keptCount != 1 {
		t.Fatalf("expected exactly 1 retained idle slot after trim, got %d (err1=%v err2=%v)", keptCount, err1, err2)
	}
}

func TestPoolTrimCoalescesConcurrentReleases(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "tracked", "one")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "one")
	sha := gitOutput(t, dir, "rev-parse", "HEAD")

	const n = 4
	paths := make([]string, n)
	releases := make([]func(), n)
	for i := range n {
		p, rel, _, err := leaseWorktree(t.Context(), dir, sha, i+1)
		if err != nil {
			for j := range i {
				releases[j]()
			}
			t.Fatal(err)
		}
		paths[i] = p
		releases[i] = rel
	}

	inFirstPass := make(chan struct{})
	allowFirstPass := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	var passes atomic.Int32

	origTrim := trimWorktreesFn
	t.Cleanup(func() {
		waitWorktreeTrims()
		trimWorktreesFn = origTrim
	})
	trimWorktreesFn = func(root string) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		pass := passes.Add(1)
		if pass == 1 {
			close(inFirstPass)
			select {
			case <-allowFirstPass:
			case <-time.After(5 * time.Second):
				return
			}
		}
		origTrim(root)
	}

	// Release slot 0 to start pass 1 and wait until pass 1 is active.
	releases[0]()
	select {
	case <-inFirstPass:
	case <-time.After(5 * time.Second):
		close(allowFirstPass)
		t.Fatal("timed out waiting for first background trim pass")
	}

	// Release remaining 3 slots while pass 1 is running; they must coalesce into one follow-up pass.
	for i := 1; i < n; i++ {
		releases[i]()
	}

	close(allowFirstPass)
	waitWorktreeTrims()

	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent trims per root = %d, want 1", got)
	}
	if got := passes.Load(); got != 2 {
		t.Fatalf("total coalesced trim passes = %d, want 2", got)
	}

	kept := 0
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			kept++
		}
	}
	if kept != 1 {
		t.Fatalf("expected 1 retained idle slot after coalesced trim, got %d", kept)
	}
}
