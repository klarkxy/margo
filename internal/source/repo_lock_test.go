package source

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
)

func TestRepoLockWaitersShareOneEntryUntilLastRelease(t *testing.T) {
	dir := t.TempDir()
	key := canonicalLockKey(dir)
	synctest.Test(t, func(t *testing.T) {
		refs := func(want int) {
			t.Helper()
			repoLocksMu.Lock()
			defer repoLocksMu.Unlock()
			if lock := repoLocks[key]; lock == nil {
				if want != 0 {
					t.Errorf("lost active entry, want %d users", want)
				}
			} else if lock.refs != want || want == 0 {
				t.Errorf("retained entry with %d users, want %d", lock.refs, want)
			}
		}
		first, err := lockRepo(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() {
			unlock, err := lockRepo(ctx, dir)
			if unlock != nil {
				unlock()
			}
			canceled <- err
		}()
		acquired := make(chan func(), 1)
		go func() {
			unlock, err := lockRepo(t.Context(), dir)
			if err != nil {
				t.Error(err)
			}
			acquired <- unlock
		}()
		synctest.Wait()
		refs(3)
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Errorf("waiter error = %v", err)
		}
		refs(2)
		if len(acquired) != 0 {
			t.Error("cancellation let another waiter bypass the holder")
		}
		first()
		second := <-acquired
		refs(1)
		first()
		refs(1)
		second()
		refs(0)
	})
}

func TestTemporaryRepoLocksAreReclaimed(t *testing.T) {
	root := t.TempDir()
	for i := range 32 {
		path := filepath.Join(root, strconv.Itoa(i))
		release, err := lockRepo(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		release()
		key := canonicalLockKey(path)
		repoLocksMu.Lock()
		_, retained := repoLocks[key]
		repoLocksMu.Unlock()
		if retained {
			t.Fatalf("lock for %q retained after release", path)
		}
	}
}
