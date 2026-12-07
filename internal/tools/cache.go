package tools

import "sync"

type cachedHeadFile struct {
	content  string
	fromBase bool
}

// fileReadCache stores immutable read-only head and base file contents for the
// duration of a single review run, avoiding repeated disk reads and git show
// subprocesses when Survey and parallel Direction Reviewers read the same file.
type fileReadCache struct {
	mu   sync.RWMutex
	head map[string]cachedHeadFile
	base map[string]string
}

func newFileReadCache() *fileReadCache {
	return &fileReadCache{
		head: map[string]cachedHeadFile{},
		base: map[string]string{},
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

func (c *fileReadCache) putHead(rel string, v cachedHeadFile) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.head[rel] = v
	c.mu.Unlock()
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
