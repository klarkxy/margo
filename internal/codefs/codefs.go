// Package codefs defines the read-only code filesystem abstraction shared by
// review backends (local working tree, git object tree, LayerFS, and future
// pluggable filesystems).
package codefs

import "context"

// FileBlob holds the result of reading a single file from a backend.
// Backends may leave Content empty when Binary is true to avoid buffering raw
// binary payloads; see FallbackGrep for binary search semantics.
type FileBlob struct {
	Content                 string
	Size                    int64
	Binary, FromBase, Local bool
}

// GrepRequest describes a regex search over head or base files.
type GrepRequest struct {
	Pattern, Glob string
	IgnoreCase    bool
	Context       int
	Mode          string
	ExcludePath   func(string) bool
}

// GrepMatch represents one search result row (content line, context line,
// file hit, count summary, or binary hit).
type GrepMatch struct {
	Path          string
	Line, Column  int
	Text          string
	IsHit, Binary bool
	Count         int
}

// Identity uniquely describes a backend's target snapshot for checkpoint
// fingerprints and prompt/mode distinctions.
type Identity struct {
	Backend  string
	Root     string
	Project  string
	Base     string
	Head     string
	External bool
}

// Backend is the minimal required read-only code filesystem interface.
type Backend interface {
	Name() string
	Identity() Identity
	IsFrozen() bool
	ReadHead(ctx context.Context, rel string) (FileBlob, error)
	ReadBase(ctx context.Context, rel string) (FileBlob, error)
	FindFiles(ctx context.Context, glob string) ([]string, error)
	FindBaseFiles(ctx context.Context, glob string) ([]string, error)
}

// Searcher is an optional capability for backends with native search.
// Backends that do not implement Searcher can use FallbackGrep.
type Searcher interface {
	Grep(ctx context.Context, req GrepRequest) ([]GrepMatch, error)
	GrepBase(ctx context.Context, req GrepRequest) ([]GrepMatch, error)
}

// HistoryProvider is an optional capability for file history and blame.
type HistoryProvider interface {
	GitLog(ctx context.Context, rel string, n int) (string, error)
	Blame(ctx context.Context, rel string, start, end int) (string, error)
}

// Preloader is an optional capability for bulk preloading base files.
type Preloader interface {
	PreloadBase(ctx context.Context, rels []string) map[string]error
}

// StrictController is an optional capability for strict backends that cancel
// a review on backend failure and require isolated clones for sub-tasks.
type StrictController interface {
	Bind(cancel context.CancelCauseFunc) func()
	Err() error
	CloneIsolated() Backend
}

// QuickPeeker is an optional capability for fast language/header sniffing
// without reading an entire file.
type QuickPeeker interface {
	PeekFirstNonBlankLine(ctx context.Context, rel string, base bool) (string, bool)
}
