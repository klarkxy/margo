package tools

import (
	"context"
	"reflect"
	"sync"

	"github.com/klarkxy/margo/internal/codefs"
)

// Cache only rendered pages. A large match set can contain the entire tree,
// whereas a bounded page has no references to the backend's match slices.
const (
	maxSearchEntries = 256
	maxSearchBytes   = 4 << 20
	maxSearchPage    = 128 << 10
	maxSearchKey     = 4 << 10
)

type searchKey struct {
	grepOptions
	find    bool
	limit   int
	visible reflect.Value
}

type searchCache struct {
	mu       sync.RWMutex
	pages    map[searchKey]string
	inflight map[searchKey]*cacheFlight[string]
	size     int
}

func newSearchCache() searchCache {
	return searchCache{pages: make(map[searchKey]string), inflight: make(map[searchKey]*cacheFlight[string])}
}

// The rendered page must be stable across all ways a search can succeed.
// A LayerFS snapshot may use a live worktree during an outage, and a Git
// backend can also be constructed with a moving revision such as HEAD.
func stableSearch(fs codefs.Backend, base bool) bool {
	switch b := fs.(type) {
	case *layerfsBackend:
		return b.isStrict() || b.fallback == nil || stableSearch(b.fallback, base)
	case *gitTreeBackend:
		if base {
			return pinnedTreeRevision(b.env.Base)
		}
		return pinnedTreeRevision(b.headSHA)
	case *localBackend:
		if base {
			return pinnedTreeRevision(b.env.Base)
		}
	}
	return fs.IsFrozen()
}

func (env Env) cachedSearch(ctx context.Context, key searchKey, load func(context.Context) (string, error)) (string, error) {
	// Only the frozen backend and policy in this read scope are stable.
	// Installed dependencies may live outside the snapshot.
	if env.cache == nil || env.FS == nil || env.Worktree || !stableSearch(env.FS, key.base) ||
		(!key.base && (env.localDependencyGlob(key.glob) || env.systemCacheGlob(key.glob))) || len(key.pattern)+len(key.glob) > maxSearchKey {
		return load(ctx)
	}
	if err := env.strictErr(); err != nil {
		return "", err
	}
	key.limit = env.cap()
	if !key.find && !key.base && key.mode == "content" && len(env.VisibleHead) > 0 {
		// The immutable diff map is shared by the review's workers. Keep
		// its identity in the key so a recheck (or a different diff view)
		// never receives a page abbreviated against another prompt.
		key.visible = reflect.ValueOf(env.VisibleHead)
	}
	c := &env.cache.search
	page, err := loadFlightIf(ctx, &c.mu, c.pages, c.inflight, nil, key, load, func(page string) bool {
		size := len(key.pattern) + len(key.glob) + len(page)
		if len(c.pages) >= maxSearchEntries || len(page) > maxSearchPage || c.size+size > maxSearchBytes {
			return false
		}
		c.size += size
		return true
	})
	if err == nil {
		if strict := env.strictErr(); strict != nil {
			return "", strict
		}
	}
	return page, err
}
