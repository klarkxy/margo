package runner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/store"
)

func useCloneTimings(t *testing.T, timeout time.Duration, lowSpeedLimit, lowSpeedTime int) {
	t.Helper()
	oldTimeout, oldLimit, oldTime := cloneTimeout, cloneLowSpeedLimit, cloneLowSpeedTime
	cloneTimeout, cloneLowSpeedLimit, cloneLowSpeedTime = timeout, lowSpeedLimit, lowSpeedTime
	t.Cleanup(func() {
		cloneTimeout, cloneLowSpeedLimit, cloneLowSpeedTime = oldTimeout, oldLimit, oldTime
	})
}

func stubCloneURL(t *testing.T, url string) {
	t.Helper()
	old := repoCloneURL
	repoCloneURL = func(owner, repo string) string { return url }
	t.Cleanup(func() { repoCloneURL = old })
}

// cloneRemote answers the handshake the way the test asks and then holds the
// connection, standing in for the stalled network that used to keep a review
// slot for the whole job timeout.
func cloneRemote(t *testing.T, answer func(w http.ResponseWriter)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if answer != nil {
			answer(w)
		}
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

func assertNoCloneLeftovers(t *testing.T) {
	t.Helper()
	dir, err := cachedRepoDir("o", "r")
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Fatalf("a failed clone left the cached repo dir: stat=%v", statErr)
	}
	entries, readErr := os.ReadDir(filepath.Dir(dir))
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".clone-") {
			t.Fatalf("a failed clone left temp entry %s", entry.Name())
		}
	}
}

func TestEnsureCachedRepoCloneTimeoutIsTransientAndNotRetried(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	srv, hits := cloneRemote(t, nil)
	stubCloneURL(t, srv.URL+"/repo.git")
	useCloneTimings(t, 500*time.Millisecond, 1000, 60)

	started := time.Now()
	_, err := ensureCachedRepoClone(context.Background(), "o", "r")
	if err == nil {
		t.Fatal("a clone against a remote that never answers must fail")
	}
	if !gitx.IsTransient(err) {
		t.Fatalf("a stalled clone must stay transient for the policy retry, got %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a transient clone failure must not carry the context.DeadlineExceeded sentinel: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("a timed out clone must not be attempted again, got %d requests", got)
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("the clone was not bounded by its own timeout: %s", elapsed)
	}
	assertNoCloneLeftovers(t)
}

func TestEnsureCachedRepoCloneAbortsAStalledTransfer(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	srv, _ := cloneRemote(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("001e# service=git-upload-pack\n"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	})
	stubCloneURL(t, srv.URL+"/repo.git")
	useCloneTimings(t, 30*time.Second, 1000, 1)

	started := time.Now()
	_, err := ensureCachedRepoClone(context.Background(), "o", "r")
	if err == nil {
		t.Fatal("a clone that stalls below the low-speed limit must be aborted")
	}
	if elapsed := time.Since(started); elapsed >= 30*time.Second {
		t.Fatalf("the low-speed abort did not stop the clone before its timeout: %s", elapsed)
	}
	if !gitx.IsTransient(err) {
		t.Fatalf("a low-speed abort must be transient so the policy layer retries it, got %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a transient clone failure must not carry the context.DeadlineExceeded sentinel: %v", err)
	}
	assertNoCloneLeftovers(t)
}

func TestEnsureCachedRepoCloneStillRetriesAuthFailure(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "Authentication failed", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	stubCloneURL(t, srv.URL+"/repo.git")

	_, err := ensureCachedRepoClone(context.Background(), "o", "r")
	if err == nil {
		t.Fatal("a clone against an unauthenticated remote must fail")
	}
	if gitx.IsTransient(err) {
		t.Fatalf("an authentication failure must stay permanent, got %v", err)
	}
	if got := hits.Load(); got < 2 {
		t.Fatalf("an authentication failure must refresh the token and clone again, got %d requests", got)
	}
	assertNoCloneLeftovers(t)
}

func TestStalledTransferMatchesOnlyTheLowSpeedAbort(t *testing.T) {
	if !stalledTransfer("fatal: unable to access 'http://127.0.0.1/repo.git/': Operation too slow. Less than 1000 bytes/sec transferred the last 60 seconds") {
		t.Fatal("the libcurl low-speed message must be recognized")
	}
	for _, message := range []string{
		"fatal: repository 'https://github.com/o/r.git/' not found",
		"remote: Invalid username or password.",
		"",
	} {
		if stalledTransfer(message) {
			t.Fatalf("%q must not be read as a stalled transfer", message)
		}
	}
}
