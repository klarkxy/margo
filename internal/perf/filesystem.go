package perf

import (
	"context"
	"sync/atomic"
)

type Filesystem struct {
	LocalFallbacks int64  `json:"local_reads,omitempty"`
	GitFallbacks   int64  `json:"git_fallbacks,omitempty"`
	Requested      string `json:"requested"`
	Effective      string `json:"effective"`
	Fallback       string `json:"fallback_reason,omitempty"`
	PrepareMS      int64  `json:"prepare_ms"`
	Reused         bool   `json:"worktree_reused,omitempty"`
	Reads          int64  `json:"read_calls"`
	Searches       int64  `json:"grep_calls"`
	Hits           int64  `json:"blob_cache_hits"`
	Misses         int64  `json:"blob_cache_misses"`
	Starts         int64  `json:"batch_starts"`
}

type FSStats struct {
	LocalFallbacks, GitFallbacks          atomic.Int64
	Setup                                 Filesystem
	Reads, Searches, Hits, Misses, Starts atomic.Int64
}

func (f *FSStats) Snapshot() *Filesystem {
	if f == nil {
		return nil
	}
	s := f.Setup
	s.LocalFallbacks = f.LocalFallbacks.Load()
	s.GitFallbacks = f.GitFallbacks.Load()
	s.Reads = f.Reads.Load()
	s.Searches = f.Searches.Load()
	s.Hits = f.Hits.Load()
	s.Misses = f.Misses.Load()
	s.Starts = f.Starts.Load()
	return &s
}

type fsKey struct{}

func WithFS(ctx context.Context, s *FSStats) context.Context {
	return context.WithValue(ctx, fsKey{}, s)
}

func FSFrom(ctx context.Context) *FSStats { f, _ := ctx.Value(fsKey{}).(*FSStats); return f }
