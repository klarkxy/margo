package watch

import "sync"

// MemoryPullsCache is an in-memory PullsCache for runtimes that do not need
// GitHub ETag persistence.
type MemoryPullsCache struct {
	mu    sync.Mutex
	cache map[string]string
}

func NewMemoryPullsCache() *MemoryPullsCache {
	return &MemoryPullsCache{cache: map[string]string{}}
}

func (m *MemoryPullsCache) GetPullsCache(repo string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cache[repo], nil
}

func (m *MemoryPullsCache) SavePullsCache(repo, cache string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cache[repo] = cache
	return nil
}

// Prune removes cached entries for repos not present in keep.
func (m *MemoryPullsCache) Prune(keep map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for repo := range m.cache {
		if !keep[repo] {
			delete(m.cache, repo)
		}
	}
}
