package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/readlimit"
	"github.com/klarkxy/margo/internal/structured"
)

// PreloadReads is called under a read permit for parallel calls of one tool.
// Validate each sibling before touching its path, even though it will also
// be checked independently when the scheduler starts that call.
func (t simpleTool) PreloadReads(ctx context.Context, group []json.RawMessage) {
	if t.name != "read_file" && t.name != "read_base_file" || t.env.Worktree || t.env.cache == nil {
		return
	}
	b, ok := t.env.backend().(*gitTreeBackend)
	if !ok {
		return
	}
	var paths []string
	for _, raw := range group {
		if ctx.Err() != nil || len(paths) == maxBatchReadFiles {
			break
		}
		args, err := structured.NormalizeToolArgs(raw, t.schema)
		if err != nil {
			continue
		}
		a, err := decodeRange(args)
		if err != nil {
			continue
		}
		if rel, _, err := t.env.cleanPath(a.Path); err == nil {
			paths = append(paths, rel)
		}
	}
	b.preloadReads(ctx, t.env.cache, t.name == "read_base_file", paths)
}

// Only publish complete regular blobs from the pinned tree. Missing paths,
// oversized blobs and interrupted batches fall back to the normal single
// reader, including its dependency fallback and per-call error handling.
func (b *gitTreeBackend) preloadReads(ctx context.Context, cache *fileReadCache, base bool, paths []string) {
	rev := b.headSHA
	if base {
		rev = b.env.Base
	}
	if len(paths) < 2 || ctx.Err() != nil || !pinnedTreeRevision(rev) {
		return
	}
	// Speculative work must not occupy every reader for an entire review.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var finish func()
	if base {
		paths, finish = cache.reserveBase(paths)
	} else {
		paths, finish = reserveMisses(&cache.mu, cache.head, cache.headInflight, cache.headPreloading, paths)
	}
	defer finish()
	if len(paths) < 2 || useFullBaseTree(paths) {
		return
	}
	files, err := b.env.treeBlobs(ctx, rev, false, paths...)
	if err != nil || len(files) == 0 {
		return
	}
	oids := make([]string, len(files))
	for i, f := range files {
		if !slices.Contains(paths, f.path) {
			return
		}
		oids[i] = f.oid
	}
	batch, err := b.env.openGitBlobBatch(ctx, b.env.RepoDir, oids)
	if err != nil {
		return
	}
	defer batch.abort()
	for _, f := range files {
		r, err := batch.next(f.oid)
		if err != nil || r.N > maxBatchBlobBytes {
			return
		}
		readlimit.Record(ctx, false)
		data := make([]byte, r.N)
		if _, err := io.ReadFull(r, data); err != nil || batch.finishBlob() != nil {
			return
		}
		blob := FileBlob{Size: int64(len(data)), Binary: bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data)}
		if !blob.Binary {
			blob.Content = string(data)
		}
		if base {
			if !blob.Binary {
				cache.putBase(f.path, blob.Content)
			}
		} else {
			cache.mu.Lock()
			cache.head[f.path] = cachedHeadFile{blob: blob}
			cache.mu.Unlock()
		}
	}
	_ = batch.close()
}
