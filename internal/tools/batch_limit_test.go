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

func TestCacheCanceledPhysicalRead(t *testing.T) {
	for _, tc := range []struct {
		limit int
		bound bool
		loads int
	}{{1, true, 2}, {2, true, 1}, {1, false, 2}} {
		limit := tc.limit
		synctest.Test(t, func(t *testing.T) {
			c := newFileReadCache()
			ctx := readlimit.WithLimit(t.Context(), limit)
			first, cancel := context.WithCancel(ctx)
			defer cancel()
			blocked := make(chan struct{})
			started := make(chan string, 5)
			results := make(chan string, 5)
			run := func(ctx context.Context, key string, slow bool) {
				release, err := readlimit.Acquire(ctx)
				if err != nil {
					results <- err.Error()
					return
				}
				if tc.bound {
					ctx, release = readlimit.Bind(ctx, release)
				}
				defer release()
				value, err := c.loadBase(ctx, key, func(context.Context) (string, error) {
					started <- key
					if slow {
						<-blocked
						return "stale", nil
					}
					return "fresh", nil
				})
				if err != nil {
					results <- err.Error()
					return
				}
				results <- value
			}
			go run(first, "a", true)
			<-started
			cancel()
			synctest.Wait()
			if tc.bound && len(results) != 1 {
				t.Error("canceled waiter blocked on I/O")
			}
			go run(ctx, "a", false)
			if limit == 1 {
				go run(ctx, "b", false)
			}
			synctest.Wait()
			if len(started) != 0 {
				t.Errorf("limit %d: new physical read started while canceled loader still blocked", limit)
			}
			close(blocked)
			synctest.Wait()
			go run(ctx, "a", false)
			synctest.Wait()
			if len(started) != tc.loads {
				t.Errorf("limit %d: fresh loads %d", limit, len(started))
			}
			canceled, fresh := 0, 0
			close(results)
			for v := range results {
				switch v {
				case context.Canceled.Error():
					canceled++
				case "fresh":
					fresh++
				default:
					t.Errorf("unexpected result %q", v)
				}
			}
			if canceled != 1 || fresh != tc.loads+1 {
				t.Fatalf("canceled=%d fresh=%d", canceled, fresh)
			}
		})
	}
}
