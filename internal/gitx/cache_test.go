package gitx

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsNetworkSubcommandExtended(t *testing.T) {
	for _, args := range [][]string{
		{"clone", "https://github.com/a/b.git"},
		{"fetch", "origin"},
		{"fetch-pack", "origin"},
		{"submodule", "update"},
		{"-c", "foo=bar", "ls-remote", "origin"},
	} {
		if !IsNetworkSubcommand(args) {
			t.Fatalf("IsNetworkSubcommand(%v) = false, want true", args)
		}
	}
	for _, args := range [][]string{
		{"diff", "HEAD"},
		{"show", "HEAD:README.md"},
		{"cat-file", "--batch"},
		{"ls-tree", "-r", "HEAD"},
	} {
		if IsNetworkSubcommand(args) {
			t.Fatalf("IsNetworkSubcommand(%v) = true, want false", args)
		}
	}
}

func TestIsAuthFailure(t *testing.T) {
	if !IsAuthFailure("fatal: Authentication failed for 'https://github.com/a/b.git/'") {
		t.Fatal("expected auth failure for Authentication failed")
	}
	if !IsAuthFailure("remote: Invalid username or token.") {
		t.Fatal("expected auth failure for Invalid username or token")
	}
	if !IsAuthFailure("The requested URL returned error: 401") {
		t.Fatal("expected auth failure for 401")
	}
	if IsAuthFailure("The requested URL returned error: 403") {
		t.Fatal("generic 403 (e.g. SAML/permission) must not invalidate token")
	}
	if IsAuthFailure("fatal: couldn't find remote ref refs/pull/1/head") {
		t.Fatal("unexpected auth failure for missing ref")
	}
}

func TestCachedCloneTokenEmptyNotCachedAndTTLExpiry(t *testing.T) {
	origResolve := resolveCloneToken
	origTTL := cloneTokenTTL
	defer func() {
		resolveCloneToken = origResolve
		cloneTokenTTL = origTTL
		InvalidateCloneTokenCache()
	}()

	SetGitHubUser("tester")
	cloneTokenTTL = 40 * time.Millisecond

	var calls atomic.Int32
	resolveCloneToken = func(ctx context.Context) string {
		n := calls.Add(1)
		if n == 1 {
			return ""
		}
		if n == 2 {
			return "tok-1"
		}
		return "tok-2"
	}

	if got := cachedCloneToken(context.Background()); got != "" {
		t.Fatalf("first call = %q, want empty", got)
	}
	// Empty token must not be cached.
	if got := cachedCloneToken(context.Background()); got != "tok-1" {
		t.Fatalf("second call = %q, want tok-1", got)
	}
	// Cached hit within TTL.
	if got := cachedCloneToken(context.Background()); got != "tok-1" {
		t.Fatalf("third call = %q, want tok-1", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
	// After TTL expiry, resolves again.
	time.Sleep(60 * time.Millisecond)
	if got := cachedCloneToken(context.Background()); got != "tok-2" {
		t.Fatalf("post-TTL call = %q, want tok-2", got)
	}
}

func TestCachedCloneTokenGenerationGuardsABA(t *testing.T) {
	origResolve := resolveCloneToken
	origTTL := cloneTokenTTL
	defer func() {
		resolveCloneToken = origResolve
		cloneTokenTTL = origTTL
		InvalidateCloneTokenCache()
	}()

	SetGitHubUser("user-a")
	cloneTokenTTL = 5 * time.Minute

	started := make(chan struct{})
	release := make(chan struct{})
	var first atomic.Bool
	resolveCloneToken = func(ctx context.Context) string {
		if first.CompareAndSwap(false, true) {
			close(started)
			<-release
			return "stale-user-a-token"
		}
		return "fresh-user-b-token"
	}

	var wg sync.WaitGroup
	var inFlightGot string
	wg.Add(1)
	go func() {
		defer wg.Done()
		inFlightGot = cachedCloneToken(context.Background())
	}()

	<-started
	SetGitHubUser("user-b")
	close(release)
	wg.Wait()

	if inFlightGot != "fresh-user-b-token" {
		t.Fatalf("in-flight caller got %q, want fresh-user-b-token after user switch", inFlightGot)
	}
	if got := cachedCloneToken(context.Background()); got != "fresh-user-b-token" {
		t.Fatalf("after user switch got %q, want fresh-user-b-token", got)
	}
}
