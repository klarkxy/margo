package tools

import (
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
)

// Keep full ls-tree results only after a caller actually needs the whole
// tree. A narrow read must never first walk an arbitrarily large repository.
// Head and base share one budget and only full object IDs are eligible.
const maxTreeBytes = 8 << 20

type treeListing struct {
	files []dependencyFile
	bytes int // paths and OIDs retain the entire ls-tree output string
}

type treeCache struct {
	mu       sync.RWMutex
	entries  map[string]treeListing
	inflight map[string]*cacheFlight[treeListing]
	size     int
}

// TreeBlob describes one regular file entry from a full recursive git ls-tree
// listing that can be used to pre-seed a backend's treeCache.
type TreeBlob struct {
	Path string
	OID  string
}

func newTreeCache() *treeCache {
	return &treeCache{entries: make(map[string]treeListing), inflight: make(map[string]*cacheFlight[treeListing])}
}

func (c *treeCache) seed(rev string, files []dependencyFile, rawBytes int) bool {
	if c == nil || !pinnedTreeRevision(rev) {
		return false
	}
	if !slices.IsSortedFunc(files, compareTreeFiles) {
		slices.SortFunc(files, compareTreeFiles)
	}
	list := treeListing{files: files, bytes: rawBytes}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[rev]; exists {
		return true
	}
	if !c.admit(list) {
		return false
	}
	c.entries[rev] = list
	return true
}

func (c *treeCache) admit(list treeListing) bool {
	// Include storage for both strings and the flag in each dependencyFile.
	size := list.bytes + 40*cap(list.files)
	if len(c.entries) >= 2 || c.size+size > maxTreeBytes || !slices.IsSortedFunc(list.files, compareTreeFiles) {
		return false
	}
	c.size += size
	return true
}

func compareTreeFiles(a, b dependencyFile) int {
	return strings.Compare(a.path, b.path)
}

func pinnedTreeRevision(rev string) bool {
	if len(rev) != 40 && len(rev) != 64 {
		return false
	}
	_, err := hex.DecodeString(rev)
	return err == nil
}

func (c *treeCache) lookup(rev string, paths []string) ([]dependencyFile, bool) {
	c.mu.RLock()
	list, ok := c.entries[rev]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	var result []dependencyFile
	for _, path := range paths {
		if i, found := slices.BinarySearchFunc(list.files, dependencyFile{path: path}, compareTreeFiles); found {
			result = append(result, list.files[i])
		}
	}
	slices.SortFunc(result, compareTreeFiles)
	return slices.Compact(result), true
}

// All callers treat the returned files as immutable. Use the filtered,
// ordered list for exact paths as well as globs, preserving Git's order and
// omission of duplicate paths, symlinks, submodules and restricted files.
func (env Env) treeBlobs(ctx context.Context, rev string, recursive bool, paths ...string) ([]dependencyFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := env.trees
	if c != nil && recursive && len(paths) == 0 && pinnedTreeRevision(rev) {
		list, err := loadFlightIf(ctx, &c.mu, c.entries, c.inflight, nil, rev, func(ctx context.Context) (treeListing, error) {
			return env.listTreeBlobs(ctx, rev, true)
		}, c.admit)
		return list.files, err
	}
	if c != nil && !recursive && len(paths) > 0 {
		if files, ok := c.lookup(rev, paths); ok {
			return files, nil
		}
	}
	list, err := env.listTreeBlobs(ctx, rev, recursive, paths...)
	return list.files, err
}
