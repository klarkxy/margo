package source

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/klarkxy/margo/internal/pathx"
)

func canonicalLockKey(dir string) string {
	key := filepath.Clean(dir)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	if evaluated, err := pathx.EvalLinks(key); err == nil {
		key = filepath.Clean(evaluated)
	}
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return key
}

type repoLock struct {
	held chan struct{}
	refs int // holder and all waiters, protected by repoLocksMu
}

var (
	repoLocksMu sync.Mutex
	repoLocks   = make(map[string]*repoLock)
)

// Keep one semaphore per active repository. Offline evaluations use private
// repositories with unique paths, so idle entries would otherwise never be reused.
func lockRepo(ctx context.Context, dir string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := canonicalLockKey(dir)
	repoLocksMu.Lock()
	lock := repoLocks[key]
	if lock == nil {
		lock = &repoLock{held: make(chan struct{}, 1)}
		repoLocks[key] = lock
	}
	lock.refs++
	repoLocksMu.Unlock()

	drop := func() {
		repoLocksMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(repoLocks, key)
		}
		repoLocksMu.Unlock()
	}
	select {
	case lock.held <- struct{}{}:
		release := sync.OnceFunc(func() {
			<-lock.held
			drop()
		})
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}
