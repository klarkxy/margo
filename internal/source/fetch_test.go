package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/store"
)

func useFetchTimings(t *testing.T, timeout time.Duration, lowSpeedLimit, lowSpeedTime int) {
	t.Helper()
	oldTimeout, oldLimit, oldTime := fetchTimeout, fetchLowSpeedLimit, fetchLowSpeedTime
	fetchTimeout, fetchLowSpeedLimit, fetchLowSpeedTime = timeout, lowSpeedLimit, lowSpeedTime
	t.Cleanup(func() {
		fetchTimeout, fetchLowSpeedLimit, fetchLowSpeedTime = oldTimeout, oldLimit, oldTime
	})
}

func captureLogs(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	old := logf
	logf = func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	t.Cleanup(func() {
		waitWorktreeTrims()
		logf = old
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

// A remote that accepts the connection and never answers stands in for the
// network stalls behind the reported half-hour waits.
func stalledRemote(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	// The killed git leaves its transport child connected for a moment; drop
	// those connections so the server does not wait for them on close.
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv, &hits
}

func TestPreparePRInterruptedFetch(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	clone, base, head := prFixture(t)
	for _, scenario := range []string{"recovered", "head changed", "interrupted twice", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts := PROptions{RepoDir: clone, PR: &PRRef{Number: 1}, HeadSHA: head, BaseSHA: base}
			if scenario == "head changed" {
				// The stale local ref agrees with the request, but the remote does not.
				runGit(t, clone, "update-ref", "refs/margo/pull/1/head", base)
				opts.HeadSHA = base
			}
			if scenario == "interrupted twice" {
				opts.BaseSHA = strings.Repeat("a", 40) // Exercise the combined refspec.
			}
			orig := gitRun
			t.Cleanup(func() {
				waitWorktreeTrims()
				gitRun = orig
			})
			var firstArgs []string
			var firstDeadline time.Time
			calls := 0
			gitRun = func(c context.Context, dir string, args ...string) (string, error) {
				if !gitx.IsNetworkSubcommand(args) {
					return orig(c, dir, args...)
				}
				calls++
				deadline, ok := c.Deadline()
				if calls == 1 {
					firstArgs, firstDeadline = slices.Clone(args), deadline
					if scenario == "canceled" {
						cancel()
					}
				} else if !ok || !deadline.Equal(firstDeadline) || !slices.Equal(args, firstArgs) {
					t.Fatalf("retry changed deadline or arguments: %v %v", deadline, args)
				} else if scenario != "interrupted twice" {
					return orig(c, dir, args...)
				}
				return "", gitx.WrapNetworkError(errors.New("dropped"), "error: RPC failed; curl 56")
			}

			input, cleanup, err := PreparePR(ctx, opts)
			if cleanup != nil {
				cleanup()
			}
			switch scenario {
			case "recovered":
				if err != nil || input == nil || input.Head != head {
					t.Fatalf("expected recovered remote head, got %v", err)
				}
			case "head changed":
				if err == nil || !strings.Contains(err.Error(), "PR head changed") {
					t.Fatalf("expected remote head mismatch, got %v", err)
				}
			case "interrupted twice":
				if !gitx.IsTransient(err) {
					t.Fatalf("expected transient failure for policy, got %v", err)
				}
			case "canceled":
				if !errors.Is(err, context.Canceled) || gitx.IsTransient(err) {
					t.Fatalf("expected parent cancellation, got %v", err)
				}
			}
			want := 2
			if scenario == "canceled" {
				want = 1
			}
			if calls != want {
				t.Fatalf("got %d fetches, want %d", calls, want)
			}
			lockCtx, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			unlock, err := lockRepo(lockCtx, clone)
			if err != nil {
				t.Fatalf("repository lock not released: %v", err)
			}
			unlock()
		})
	}
}

func TestPreparePRFetchTimeoutIsTransientAndNotRetried(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	srv, hits := stalledRemote(t)
	clone, _, head := prFixture(t)
	runGit(t, clone, "remote", "set-url", "origin", srv.URL+"/repo.git")
	// Allow Git and its HTTP helper to start on busy Windows runners so the
	// timeout exercises a stalled request, not process startup.
	useFetchTimings(t, 3*time.Second, 1000, 60)

	started := time.Now()
	_, cleanup, err := PreparePR(context.Background(), PROptions{
		RepoDir: clone,
		Remote:  "origin",
		PR:      &PRRef{Owner: "o", Repo: "r", Number: 1},
		HeadSHA: head,
		BaseSHA: strings.Repeat("a", 40),
	})
	if cleanup != nil {
		cleanup()
	}
	if err == nil {
		t.Fatal("a fetch against a remote that never answers must fail")
	}
	if !gitx.IsTransient(err) {
		t.Fatalf("a stalled fetch must stay transient for the policy retry, got %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("a transient failure must not trigger the fallback fetch, got %d requests", got)
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("the fetch was not bounded by its own timeout: %s", elapsed)
	}
}

func TestPreparePRPermanentFetchFailureStillFallsBack(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "no such repository", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	clone, _, head := prFixture(t)
	runGit(t, clone, "remote", "set-url", "origin", srv.URL+"/repo.git")
	useFetchTimings(t, time.Minute, 1000, 60)

	_, cleanup, err := PreparePR(context.Background(), PROptions{
		RepoDir: clone,
		Remote:  "origin",
		PR:      &PRRef{Owner: "o", Repo: "r", Number: 1},
		HeadSHA: head,
		BaseSHA: strings.Repeat("a", 40),
	})
	if cleanup != nil {
		cleanup()
	}
	if err == nil {
		t.Fatal("a missing remote must fail")
	}
	if gitx.IsTransient(err) {
		t.Fatalf("a missing remote must stay a permanent failure, got %v", err)
	}
	if got := hits.Load(); got < 2 {
		t.Fatalf("a permanent failure must still retry head and base separately, got %d requests", got)
	}
}

func TestGitFetchAbortsAStalledTransfer(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("001e# service=git-upload-pack\n"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)

	dir := initRepo(t)
	runGit(t, dir, "remote", "add", "origin", srv.URL+"/repo.git")
	useFetchTimings(t, 30*time.Second, 1000, 1)

	started := time.Now()
	_, err := gitFetch(context.Background(), dir, "fetch", "--no-tags", "origin")
	if got := hits.Load(); got != 1 {
		t.Fatalf("low-speed abort made %d requests, want 1", got)
	}
	if err == nil {
		t.Fatal("a transfer that stalls below the low-speed limit must be aborted")
	}
	if elapsed := time.Since(started); elapsed >= 30*time.Second {
		t.Fatalf("the low-speed abort did not stop the transfer before the fetch timeout: %s", elapsed)
	}
	if !gitx.IsTransient(err) {
		t.Fatalf("a low-speed abort must be transient so the policy layer retries it, got %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a transient fetch failure must not carry the context.DeadlineExceeded sentinel: %v", err)
	}
}

func TestPoolReleaseDoesNotWaitForBusyRepository(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	base := gitOutput(t, dir, "rev-parse", "HEAD")
	writeFile(t, dir, "a.txt", "one\ntwo\n")
	runGit(t, dir, "commit", "-am", "head")

	worktree, cleanup, _, err := leaseWorktree(context.Background(), dir, base, 0)
	if err != nil {
		t.Fatal(err)
	}

	unlock, err := lockRepo(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	old := cleanupLockTimeout
	cleanupLockTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		waitWorktreeTrims()
		cleanupLockTimeout = old
	})
	logs := captureLogs(t)

	started := time.Now()
	cleanup()
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("cleanup blocked on the repository lock for %s", elapsed)
	}
	waitWorktreeTrims()
	if lines := logs(); len(lines) != 0 {
		t.Fatalf("unexpected cleanup warning: %v", lines)
	}
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("release must retain the idle worktree: %v", err)
	}
}
