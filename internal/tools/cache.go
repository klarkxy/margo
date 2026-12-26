package tools

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/readlimit"
)

type cachedHeadFile struct {
	blob        FileBlob
	origin      string
	extraNotes  []string
	systemCache bool
	cacheRoot   string
	cacheSubRel string
}

type cacheFlight[T any] struct {
	done     chan struct{}
	cancel   context.CancelFunc
	retained bool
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
	goMods       map[string]*goModFile
	cargoLocks   map[string]*cargoLockFile
	pkgLocks     map[string]*parsedPackageLock
	pnpmLocks    map[string]*parsedPnpmLock
	pkgJSONs     map[string]*parsedPackageJSON
	goEnvs       map[string]map[string]string
	vendorDirs   map[string]bool
}

func newFileReadCache() *fileReadCache {
	return &fileReadCache{
		head:         map[string]cachedHeadFile{},
		base:         map[string]string{},
		headInflight: map[string]*cacheFlight[cachedHeadFile]{},
		preloading:   map[string]chan struct{}{},
		baseInflight: map[string]*cacheFlight[string]{},
		goMods:       map[string]*goModFile{},
		cargoLocks:   map[string]*cargoLockFile{},
		pkgLocks:     map[string]*parsedPackageLock{},
		pnpmLocks:    map[string]*parsedPnpmLock{},
		pkgJSONs:     map[string]*parsedPackageJSON{},
		goEnvs:       map[string]map[string]string{},
		vendorDirs:   map[string]bool{},
	}
}

func (c *fileReadCache) getGoMod(rel string) (*goModFile, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	v, ok := c.goMods[rel]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) putGoMod(rel string, v *goModFile) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.goMods[rel] = v
	c.mu.Unlock()
}

func (c *fileReadCache) getCargoLock(rel string) (*cargoLockFile, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	v, ok := c.cargoLocks[rel]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) putCargoLock(rel string, v *cargoLockFile) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.cargoLocks[rel] = v
	c.mu.Unlock()
}

func (c *fileReadCache) getPackageLock(rel string) (*parsedPackageLock, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	v, ok := c.pkgLocks[rel]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) putPackageLock(rel string, v *parsedPackageLock) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.pkgLocks[rel] = v
	c.mu.Unlock()
}

func (c *fileReadCache) getPnpmLock(rel string) (*parsedPnpmLock, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	v, ok := c.pnpmLocks[rel]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) putPnpmLock(rel string, v *parsedPnpmLock) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.pnpmLocks[rel] = v
	c.mu.Unlock()
}

func (c *fileReadCache) getPackageJSON(rel string) (*parsedPackageJSON, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	v, ok := c.pkgJSONs[rel]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) putPackageJSON(rel string, v *parsedPackageJSON) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.pkgJSONs[rel] = v
	c.mu.Unlock()
}

func (c *fileReadCache) getGoEnv(path string) (map[string]string, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	v, ok := c.goEnvs[path]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) putGoEnv(path string, v map[string]string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.goEnvs[path] = v
	c.mu.Unlock()
}

func (c *fileReadCache) getVendorDir(prefix string) (bool, bool) {
	if c == nil {
		return false, false
	}
	c.mu.RLock()
	v, ok := c.vendorDirs[prefix]
	c.mu.RUnlock()
	return v, ok
}

func (c *fileReadCache) putVendorDir(prefix string, exists bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.vendorDirs[prefix] = exists
	c.mu.Unlock()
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
	for {
		pending := preloading[key]
		// A canceled load may still be inside a non-interruptible file read.
		if old := inflight[key]; old != nil && old.canceled {
			pending = old.done
		}
		if pending == nil {
			break
		}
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
	if f != nil {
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
		drop := readlimit.Retain(ctx)
		f.retained = drop != nil
		inflight[key] = f
		mu.Unlock()
		go func(flight *cacheFlight[T], lctx context.Context) {
			if drop != nil {
				defer drop()
			}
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
		last := f.waiters == 0 && !f.canceled
		if last {
			f.canceled = true
			f.cancel()
		}
		mu.Unlock()
		// A caller with a bare permit must keep it until the physical read exits.
		if last && !f.retained {
			<-f.done
		}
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
