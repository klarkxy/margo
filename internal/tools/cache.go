package tools

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/readlimit"
)

type cachedHeadFile = FileBlob

type cacheFlight[T any] struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	canceled bool
	val      T
	err      error
}

type fileReadCache struct {
	mu           sync.RWMutex
	head         map[string]cachedHeadFile
	base         map[string]string
	headInflight map[string]*cacheFlight[cachedHeadFile]
	preloading   map[string]chan struct{}
	baseInflight map[string]*cacheFlight[string]
}

func newFileReadCache() *fileReadCache {
	return &fileReadCache{
		head:         map[string]cachedHeadFile{},
		base:         map[string]string{},
		headInflight: map[string]*cacheFlight[cachedHeadFile]{},
		preloading:   map[string]chan struct{}{},
		baseInflight: map[string]*cacheFlight[string]{},
	}
}

func (c *fileReadCache) getHead(rel string) (cachedHeadFile, bool) {
	if c == nil {
		return cachedHeadFile{}, false
	}
	c.mu.RLock()
	v, ok := c.head[rel]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) getBase(rel string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.RLock()
	v, ok := c.base[rel]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) putBase(rel, content string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.base[rel] = content
	c.mu.Unlock()
}

func (c *fileReadCache) loadHead(ctx context.Context, rel string, loader func(context.Context) (cachedHeadFile, error)) (cachedHeadFile, error) {
	if c == nil {
		readlimit.Record(ctx, false)
		return loader(ctx)
	}
	return loadFlight(ctx, &c.mu, c.head, c.headInflight, nil, rel, loader)
}

func (c *fileReadCache) loadBase(ctx context.Context, rel string, loader func(context.Context) (string, error)) (string, error) {
	if c == nil {
		readlimit.Record(ctx, false)
		return loader(ctx)
	}
	return loadFlight(ctx, &c.mu, c.base, c.baseInflight, c.preloading, rel, loader)
}

func loadFlight[T any](
	ctx context.Context,
	mu *sync.RWMutex,
	entries map[string]T,
	inflight map[string]*cacheFlight[T],
	preloading map[string]chan struct{},
	key string,
	loader func(context.Context) (T, error),
) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	mu.RLock()
	if v, ok := entries[key]; ok {
		mu.RUnlock()
		readlimit.Record(ctx, true)
		return v, nil
	}
	mu.RUnlock()

	mu.Lock()
	if err := ctx.Err(); err != nil {
		mu.Unlock()
		return zero, err
	}
	if v, ok := entries[key]; ok {
		mu.Unlock()
		readlimit.Record(ctx, true)
		return v, nil
	}
	for pending := preloading[key]; pending != nil; pending = preloading[key] {
		mu.Unlock()
		select {
		case <-pending:
		case <-ctx.Done():
			return zero, ctx.Err()
		}
		mu.Lock()
		if v, ok := entries[key]; ok {
			mu.Unlock()
			readlimit.Record(ctx, true)
			return v, nil
		}
		if err := ctx.Err(); err != nil {
			mu.Unlock()
			return zero, err
		}
	}
	f := inflight[key]
	if f != nil && !f.canceled {
		f.waiters++
		mu.Unlock()
		readlimit.Record(ctx, true)
	} else {
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		f = &cacheFlight[T]{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		inflight[key] = f
		mu.Unlock()

		go func(flight *cacheFlight[T], lctx context.Context) {
			var val T
			var err error
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("cache loader panic: %v", r)
				}
				mu.Lock()
				flight.val = val
				flight.err = err
				if err == nil && !flight.canceled {
					entries[key] = val
				}
				if inflight[key] == flight {
					delete(inflight, key)
				}
				mu.Unlock()
				flight.cancel()
				close(flight.done)
			}()
			readlimit.Record(lctx, false)
			val, err = loader(lctx)
		}(f, flightCtx)
	}

	select {
	case <-f.done:
		return f.val, f.err
	case <-ctx.Done():
		mu.Lock()
		f.waiters--
		if f.waiters == 0 && !f.canceled {
			f.canceled = true
			if inflight[key] == f {
				delete(inflight, key)
			}
			f.cancel()
		}
		mu.Unlock()
		return zero, ctx.Err()
	}
}

// Reserve only misses not already being loaded. The caller holds a leaf permit
// through completion, so waiting readers never block the preload from starting.
func (c *fileReadCache) reserveBase(paths []string) ([]string, func()) {
	if c == nil {
		return paths, func() {}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	done := make(chan struct{})
	var owned []string
	for _, path := range paths {
		if _, ok := c.base[path]; ok || c.baseInflight[path] != nil || c.preloading[path] != nil {
			continue
		}
		owned = append(owned, path)
		c.preloading[path] = done
	}
	return owned, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, path := range owned {
			delete(c.preloading, path)
		}
		close(done)
	}
}
