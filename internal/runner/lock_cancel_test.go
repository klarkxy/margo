package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

func TestEnsureCachedRepoCloneRespectsCanceledContext(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := cachedRepoDir("acme", "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	holder := flock.New(dir + ".lock")
	if err := holder.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Unlock() }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ensureCachedRepoClone(ctx, "acme", "app")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ensureCachedRepoClone blocked on flock despite canceled context")
	}
}
