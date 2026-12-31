package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/perf"
)

func TestReviewBlobReadersAndSharedCache(t *testing.T) {
	dir, rev := treeCacheFixture(t, 4)
	stats := new(perf.FSStats)
	ctx, close := WithBlobReaders(perf.WithFS(t.Context(), stats))
	defer close()
	for _, name := range []string{"pkg/file001.go", "pkg/file002.go", "pkg/file001.go"} {
		b := NewGitTreeBackend(dir, rev, rev, nil)
		if _, err := b.ReadHead(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	if stats.Hits.Load() != 1 || stats.Starts.Load() != 1 {
		t.Fatalf("%+v", stats.Snapshot())
	}
	denied := NewGitTreeBackend(dir, rev, rev, []string{"pkg/file001.go"})
	if _, err := denied.ReadHead(ctx, "pkg/file001.go"); err == nil {
		t.Fatal("reused restricted path")
	}
	pool := ctx.Value(readerKey{}).(*readerPool)
	pool.Lock()
	reader := pool.m[dir]
	pool.Unlock()
	if reader == nil || reader.batch.ctx.Err() != nil {
		t.Fatal("idle stream canceled after flight")
	}
	close()
	if reader.batch.ctx.Err() == nil || !reader.batch.closed {
		t.Fatal("reader survived review")
	}
}

func TestSharedGitBudget(t *testing.T) {
	c := newSharedGitCache(140)
	for _, key := range []string{"a", "b", "c"} {
		_, err := c.load(t.Context(), key, func(context.Context) (string, error) { return "text", nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(c.entries) != 1 || c.entries["c"] != "text" || c.used > c.budget {
		t.Fatal(c.used)
	}
}

func TestRecoverBlobOnlyWithMatchingContent(t *testing.T) {
	dir, sha := treeCacheFixture(t, 1)
	rel := "pkg/file000.go"
	oid := strings.TrimSpace(gitRun(t, dir, "rev-parse", sha+":"+rel))
	// The successful case needs original bytes even on autocrlf/input hosts.
	raw := gitRun(t, dir, "cat-file", "blob", oid)
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	b := WithCheckoutFallback(NewGitTreeBackend(dir, sha, sha, nil), func(context.Context) (string, error) { return dir, nil }).(*gitTreeBackend)
	cause := &gitError{ExitCode: 128, Output: "object read failed"}
	if data, err := b.recoverBlob(t.Context(), rel, oid, cause); err != nil || data == "" {
		t.Fatalf("verified recovery failed %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, rel), []byte("different"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.recoverBlob(t.Context(), rel, oid, cause); err != cause {
		t.Fatal("accepted a different blob")
	}
}
