package tools

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/margo/internal/readlimit"
)

func TestBatchLeafCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(readlimit.WithLimit(t.Context(), 1))
		defer cancel()
		release, err := readlimit.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		done := make(chan error, 1)
		go func() {
			_, err := (Env{RepoDir: ".", Worktree: true}).readFiles(ctx, []byte(`{"files":[{"path":"one"},{"path":"two"}]}`))
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; err != context.Canceled {
			t.Fatalf("queued batch returned %v", err)
		}
	})
}

func TestBatchPreloadSharesInflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newFileReadCache()
		first, finish := c.reserveBase([]string{"a", "b"})
		second, release := c.reserveBase([]string{"b", "c"})
		defer release()
		if len(first) != 2 || len(second) != 1 || second[0] != "c" {
			t.Fatal(first, second)
		}
		load := func(context.Context) (string, error) { t.Error("duplicate base load"); return "", nil }
		result := make(chan string, 1)
		go func() { v, _ := c.loadBase(t.Context(), "b", load); result <- v }()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := c.loadBase(ctx, "b", load); done <- err }()
		synctest.Wait()
		cancel()
		if err := <-done; err != context.Canceled {
			t.Fatal(err)
		}
		c.putBase("b", "shared")
		finish()
		if v := <-result; v != "shared" {
			t.Fatal(v)
		}
	})
}

func TestBatchReserveWithoutCache(t *testing.T) {
	var c *fileReadCache
	paths, finish := c.reserveBase([]string{"file"})
	defer finish()
	if len(paths) != 1 || paths[0] != "file" {
		t.Fatal(paths)
	}
}
