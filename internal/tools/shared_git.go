package tools

import (
	"bufio"
	"context"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
)

// Share only raw, revision-pinned results. Path policy, result filtering,
// per-review truncation and dependency provenance remain caller-local.
type sharedGitCache struct {
	mu           sync.RWMutex
	entries      map[string]string
	flights      map[string]*cacheFlight[string]
	budget, used int
	order        []string
}

func newSharedGitCache(limit int) *sharedGitCache {
	return &sharedGitCache{budget: limit, entries: map[string]string{}, flights: map[string]*cacheFlight[string]{}}
}

var sharedBlobs = newSharedGitCache(256 << 20)
var sharedTrees = newSharedGitCache(64 << 20)
var sharedSearch = newSharedGitCache(64 << 20)

func (c *sharedGitCache) load(ctx context.Context, key string, loader func(context.Context) (string, error)) (string, error) {
	if len(key) > 16384 {
		return loader(ctx)
	}
	return loadFlightIf(ctx, &c.mu, c.entries, c.flights, nil, key, loader, func(v string) bool {
		size := len(key) + len(v) + 128
		if size > 8<<20 || size > c.budget {
			return false
		}
		for c.used+size > c.budget || len(c.order) >= 16384 {
			k := c.order[0]
			c.order[0] = ""
			c.order = c.order[1:]
			c.used -= len(k) + len(c.entries[k]) + 128
			delete(c.entries, k)
		}
		c.used += size
		c.order = append(c.order, key)
		return true
	})
}

func (env Env) cachedGit(ctx context.Context, cache *sharedGitCache, rev string, args ...string) (string, error) {
	if !pinnedTreeRevision(rev) || env.Worktree || env.trees == nil {
		return env.git(ctx, env.RepoDir, args...)
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return env.git(ctx, env.RepoDir, args...)
		}
	}
	key := env.RepoDir + "\x00" + strings.Join(args, "\x00")
	return cache.load(ctx, key, func(ctx context.Context) (string, error) { return env.git(ctx, env.RepoDir, args...) })
}

// Reuse at most one idle cat-file per repository. Concurrent reads can
// borrow independent processes. No goroutine shares a protocol stream.
type blobReader struct {
	batch  *gitBlobBatch
	input  io.WriteCloser
	timer  *time.Timer
	cancel context.CancelFunc
}

type readerKey struct{}
type readerPool struct {
	sync.Mutex
	m      map[string]*blobReader
	closed bool
}

// WithBlobReaders binds subprocess lifetime to a review. In particular, an
// idle Git process must not pin a directory after Windows cleanup begins.
func WithBlobReaders(ctx context.Context) (context.Context, func()) {
	p := &readerPool{m: map[string]*blobReader{}}
	return context.WithValue(ctx, readerKey{}, p), func() {
		p.Lock()
		p.closed = true
		idle := p.m
		p.m = nil
		p.Unlock()
		for _, r := range idle {
			r.timer.Stop()
			r.stop()
		}
	}
}

func (r *blobReader) stop() {
	r.cancel()
	_ = r.input.Close()
	r.batch.abort()
}

func (env Env) takeReader(caller context.Context, idleReaders *readerPool) (*blobReader, error) {
	dir := env.RepoDir
	idleReaders.Lock()
	r := idleReaders.m[dir]
	delete(idleReaders.m, dir)
	idleReaders.Unlock()
	if r != nil {
		r.timer.Stop()
		return r, nil
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(caller))
	cmd, err := gitx.Command(ctx, dir, "cat-file", "--batch")
	if err != nil {
		cancel()
		return nil, err
	}
	cmd.WaitDelay = gitBlobBatchWaitDelay
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	b := &gitBlobBatch{ctx: ctx, env: Env{RepoDir: dir}, cmd: cmd, stderr: limitedBuffer{limit: maxGitBatchStderrBytes}}
	cmd.Stderr = &b.stderr
	mp, stdout, done, err := perf.StartStdoutPipe(ctx, cmd)
	if err != nil {
		cancel()
		_ = input.Close()
		return nil, err
	}
	if stats := perf.FSFrom(caller); stats != nil {
		stats.Starts.Add(1)
	}
	b.mp = mp
	b.stdout = stdout
	b.done = done
	b.br = bufio.NewReader(stdout)
	return &blobReader{batch: b, input: input, cancel: cancel}, nil
}

func (r *blobReader) park(dir string, idleReaders *readerPool) {
	idleReaders.Lock()
	if idleReaders.closed || len(idleReaders.m) >= 16 || idleReaders.m[dir] != nil {
		idleReaders.Unlock()
		r.stop()
		return
	}
	idleReaders.m[dir] = r
	var timer *time.Timer
	timer = time.AfterFunc(15*time.Second, func() {
		idleReaders.Lock()
		own := idleReaders.m[dir] == r && r.timer == timer
		if own {
			delete(idleReaders.m, dir)
		}
		idleReaders.Unlock()
		if own {
			r.stop()
		}
	})
	r.timer = timer
	idleReaders.Unlock()
}

func (env Env) readObject(ctx context.Context, oid string) (string, error) {
	if !pinnedTreeRevision(oid) {
		return env.git(ctx, env.RepoDir, "cat-file", "blob", oid)
	}
	key := env.RepoDir + "\x00" + oid
	if stats := perf.FSFrom(ctx); stats != nil {
		sharedBlobs.mu.RLock()
		_, ok := sharedBlobs.entries[key]
		sharedBlobs.mu.RUnlock()
		if ok {
			stats.Hits.Add(1)
		} else {
			stats.Misses.Add(1)
		}
	}
	return sharedBlobs.load(ctx, key, func(ctx context.Context) (string, error) {
		pool, _ := ctx.Value(readerKey{}).(*readerPool)
		if pool == nil {
			return env.git(ctx, env.RepoDir, "cat-file", "blob", oid)
		}
		r, err := env.takeReader(ctx, pool)
		if err == nil {
			// Unregister before parking. The flight cancels ctx on normal completion.
			stop := context.AfterFunc(ctx, r.cancel)
			var data []byte
			if _, err = io.WriteString(r.input, oid+"\n"); err == nil {
				var stream *io.LimitedReader
				if stream, err = r.batch.next(oid); err == nil {
					data, err = io.ReadAll(stream)
					if err == nil {
						err = r.batch.finishBlob()
					}
				}
			}
			if stop() && err == nil && ctx.Err() == nil {
				r.park(env.RepoDir, pool)
				return string(data), nil
			}
			r.stop()
		}
		return env.git(ctx, env.RepoDir, "cat-file", "blob", oid)
	})
}
