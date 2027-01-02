package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/filepeek"
	"github.com/klarkxy/margo/internal/perf"
)

type FileBlob = codefs.FileBlob
type GrepRequest = codefs.GrepRequest
type GrepMatch = codefs.GrepMatch

type sensitiveRebinder interface {
	withSensitive(paths []string) codefs.Backend
}

type baseCachePreloader interface {
	preloadBaseInto(ctx context.Context, cache *fileReadCache, rels []string) map[string]error
}

type pinnedGitProvider interface {
	pinnedGitRepo() (gitDir, headSHA, baseSHA string)
}

func (env Env) backend() codefs.Backend {
	if env.FS != nil {
		if len(env.SensitivePaths) > 0 {
			if rb, ok := env.FS.(sensitiveRebinder); ok {
				return rb.withSensitive(env.SensitivePaths)
			}
		}
		return env.FS
	}
	return &localBackend{env: env.withSensitivePaths()}
}

type headNotFoundError struct {
	msg string
}

func (e headNotFoundError) Error() string        { return e.msg }
func (e headNotFoundError) Is(target error) bool { return target == os.ErrNotExist }

type baseBlobCache struct {
	mu    sync.Mutex
	blobs map[string]FileBlob
}

func (c *baseBlobCache) getPreloadedBase(rel string) (FileBlob, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blobs == nil {
		return FileBlob{}, false
	}
	blob, ok := c.blobs[rel]
	return blob, ok
}

func (c *baseBlobCache) putPreloadedBase(rel string, blob FileBlob) {
	c.mu.Lock()
	if c.blobs == nil {
		c.blobs = map[string]FileBlob{}
	}
	c.blobs[rel] = blob
	c.mu.Unlock()
}

// localBackend reads head files from the local filesystem (live working tree
// or detached git worktree) and base/history data from Git.
type localBackend struct {
	env Env
	baseBlobCache
}

var (
	_ codefs.Backend         = (*localBackend)(nil)
	_ codefs.HistoryProvider = (*localBackend)(nil)
	_ codefs.Preloader       = (*localBackend)(nil)
	_ codefs.QuickPeeker     = (*localBackend)(nil)
	_ sensitiveRebinder      = (*localBackend)(nil)
	_ baseCachePreloader     = (*localBackend)(nil)
)

// NewLocalBackend constructs a local filesystem backend rooted at repoDir.
// When worktree is true, the backend represents a live working tree (IsFrozen == false).
func NewLocalBackend(repoDir, mainDir, base string, worktree bool, sensitive []string) codefs.Backend {
	env := Env{
		trees:          newTreeCache(),
		RepoDir:        repoDir,
		MainDir:        mainDir,
		Base:           base,
		Worktree:       worktree,
		SensitivePaths: slices.Clone(sensitive),
	}.withSensitivePaths()
	return &localBackend{env: env}
}

func (b *localBackend) Name() string { return "local" }

func (b *localBackend) Identity() codefs.Identity {
	return codefs.Identity{
		Backend: "local",
		Root:    b.env.RepoDir,
		Base:    b.env.Base,
	}
}

func (b *localBackend) IsFrozen() bool { return !b.env.Worktree }

func (b *localBackend) withSensitive(paths []string) codefs.Backend {
	if slices.Equal(b.env.SensitivePaths, paths) {
		return b
	}
	env := b.env
	env.trees = newTreeCache()
	env.SensitivePaths = slices.Clone(paths)
	env.sensitive = nil
	env = env.withSensitivePaths()
	return &localBackend{env: env}
}

func (b *localBackend) PreloadBase(ctx context.Context, rels []string) map[string]error {
	return b.preloadBaseInto(ctx, nil, rels)
}

func (b *localBackend) preloadBaseInto(ctx context.Context, cache *fileReadCache, rels []string) map[string]error {
	if b.env.Base == "" || b.env.RepoDir == "" {
		return nil
	}
	var allowed []string
	var errs map[string]error
	for _, rel := range rels {
		clean, err := b.env.cleanRel(rel)
		if err != nil {
			if errs == nil {
				errs = map[string]error{}
			}
			errs[rel] = err
			continue
		}
		allowed = append(allowed, clean)
	}
	if len(allowed) == 0 {
		return errs
	}
	preErrs := preloadGitBase(ctx, b.env.RepoDir, b.env.Base, allowed, false, cache, b.putPreloadedBase)
	if len(errs) == 0 {
		return preErrs
	}
	for k, v := range preErrs {
		errs[k] = v
	}
	return errs
}

func (b *localBackend) ReadBase(ctx context.Context, rel string) (FileBlob, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Reads.Add(1)
	}
	if b.env.Base == "" {
		return FileBlob{}, fmt.Errorf("no base version is available")
	}
	clean, err := b.env.cleanRel(rel)
	if err != nil {
		return FileBlob{}, err
	}
	if blob, ok := b.getPreloadedBase(clean); ok {
		return blob, nil
	}
	out, err := b.env.git(ctx, b.env.RepoDir, "show", b.env.Base+":"+clean)
	var ge *gitError
	if errors.As(err, &ge) {
		return FileBlob{}, fmt.Errorf("read base %s: %s", clean, ge.Output)
	}
	return FileBlob{Content: out, Size: int64(len(out))}, err
}

func (b *localBackend) ReadHead(ctx context.Context, rel string) (FileBlob, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Reads.Add(1)
	}
	root, err := fileRoot(b.env.RepoDir)
	if err != nil {
		return FileBlob{}, err
	}
	path, err := b.env.secureJoin(root, rel)
	if err != nil {
		return FileBlob{}, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) && b.env.canFallbackDependency(rel) {
		blobs, treeErr := b.env.baseDependencyBlobs(ctx, rel, false)
		if treeErr != nil {
			return FileBlob{}, treeErr
		}
		if len(blobs) == 1 && blobs[0].path == rel {
			content, err := b.env.git(ctx, b.env.RepoDir, "cat-file", "blob", blobs[0].oid)
			if err != nil {
				return FileBlob{}, err
			}
			if strings.IndexByte(content, 0) >= 0 {
				return FileBlob{Size: int64(len(content)), Binary: true, FromBase: true}, nil
			}
			return FileBlob{Content: content, Size: int64(len(content)), FromBase: true}, nil
		}
	}
	if err != nil {
		msg := fmt.Sprintf("read %s: %s", rel, b.env.sanitize(err.Error()))
		if os.IsNotExist(err) {
			return FileBlob{}, headNotFoundError{msg: msg}
		}
		return FileBlob{}, errors.New(msg)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return FileBlob{Size: int64(len(data)), Binary: true}, nil
	}
	return FileBlob{Content: string(data), Size: int64(len(data))}, nil
}

func (b *localBackend) GitLog(ctx context.Context, rel string, n int) (string, error) {
	return gitHistory(ctx, b.env, "", rel, "log", "--oneline", "--no-color", "-n", strconv.Itoa(n))
}

func (b *localBackend) Blame(ctx context.Context, rel string, start, end int) (string, error) {
	return gitHistory(ctx, b.env, "", rel, "blame", "-L", fmt.Sprintf("%d,%d", start, end))
}

func (b *localBackend) FindFiles(ctx context.Context, glob string) ([]string, error) {
	out, err := b.env.git(ctx, b.env.RepoDir, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ":(glob)"+glob)
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), err
}

func (b *localBackend) Grep(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Searches.Add(1)
	}
	args := []string{"-c", "core.quotePath=false", "-c", "color.ui=false", "-c", "color.grep=false", "grep", "--no-color", "-n", "-E"}
	if o.IgnoreCase {
		args = append(args, "-i")
	}
	if o.Context > 0 {
		args = append(args, "-C", strconv.Itoa(o.Context))
	}
	switch o.Mode {
	case "files":
		args = append(args, "-l")
	case "count":
		args = append(args, "-c")
	default:
		args = append(args, "--column")
	}
	if b.env.Worktree {
		args = append(args, "--untracked")
	}
	args = append(args, "-e", o.Pattern, "--")
	if o.Glob != "" {
		args = append(args, ":(glob)"+o.Glob)
	}
	for _, path := range b.env.SensitivePaths {
		args = append(args, ":(exclude,literal,icase)"+path)
	}
	out, err := b.env.git(ctx, b.env.RepoDir, args...)
	if err != nil {
		var ge *gitError
		if !errors.As(err, &ge) || ge.ExitCode != 1 {
			return nil, formatGrepError(err, o.Pattern)
		}
		out = ""
	}
	var matches []GrepMatch
	switch o.Mode {
	case "files":
		for _, p := range splitLines(out) {
			matches = append(matches, GrepMatch{Path: p, IsHit: true})
		}
	case "count":
		for _, c := range parseGrepCounts(out) {
			matches = append(matches, GrepMatch{Path: c.path, IsHit: true, Count: c.count})
		}
	default:
		entries, ambiguous := parseGrepContent(out, nil)
		if ambiguous {
			paths, err := b.knownPaths(ctx, o.Glob)
			if err != nil {
				return nil, fmt.Errorf("resolve grep paths: %w", err)
			}
			entries, _ = parseGrepContent(out, paths)
		}
		for _, e := range entries {
			matches = append(matches, GrepMatch{Path: e.path, Line: e.line, Column: e.column, Text: e.text, Binary: e.binary, IsHit: e.match})
		}
	}
	return matches, nil
}

func (b *localBackend) knownPaths(ctx context.Context, glob string) (map[string]bool, error) {
	args := []string{"ls-files", "--cached", "--others", "--exclude-standard"}
	if glob != "" {
		args = append(args, "--", ":(glob)"+glob)
	}
	out, err := b.env.git(ctx, b.env.RepoDir, append([]string{"-c", "core.quotePath=false"}, args...)...)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, p := range splitLines(out) {
		known[p] = true
	}
	return known, nil

}

func (b *localBackend) PeekFirstNonBlankLine(ctx context.Context, rel string, base bool) (string, bool) {
	clean, err := b.env.cleanRel(rel)
	if err != nil {
		return "", false
	}
	if base {
		gitDir := b.env.MainDir
		if gitDir == "" {
			gitDir = b.env.RepoDir
		}
		return filepeek.FromGit(ctx, gitDir, b.env.Base, clean)
	}
	return filepeek.FromRoot(b.env.RepoDir, clean, b.env.deniedPath)
}

// gitTreeBackend reads committed head and base trees directly from Git object
// storage without a checked-out worktree on disk.
type gitTreeBackend struct {
	checkout CheckoutProvider
	env      Env
	headSHA  string
	baseBlobCache
}

var (
	_ codefs.Backend         = (*gitTreeBackend)(nil)
	_ codefs.HistoryProvider = (*gitTreeBackend)(nil)
	_ codefs.Preloader       = (*gitTreeBackend)(nil)
	_ codefs.QuickPeeker     = (*gitTreeBackend)(nil)
	_ sensitiveRebinder      = (*gitTreeBackend)(nil)
	_ baseCachePreloader     = (*gitTreeBackend)(nil)
	_ pinnedGitProvider      = (*gitTreeBackend)(nil)
)

// NewGitTreeBackend constructs a zero-disk Git object tree backend for
// committed reviews at baseSHA..headSHA inside gitDir.
func NewGitTreeBackend(gitDir, baseSHA, headSHA string, sensitive []string) codefs.Backend {
	env := Env{
		trees:          newTreeCache(),
		RepoDir:        gitDir,
		MainDir:        gitDir,
		Base:           baseSHA,
		Worktree:       false,
		SensitivePaths: slices.Clone(sensitive),
	}.withSensitivePaths()
	return &gitTreeBackend{env: env, headSHA: headSHA}
}

func (b *gitTreeBackend) Name() string { return "git-tree" }

func (b *gitTreeBackend) Identity() codefs.Identity {
	return codefs.Identity{
		Backend: "git-tree",
		Root:    b.env.RepoDir,
		Base:    b.env.Base,
		Head:    b.headSHA,
	}
}

func (b *gitTreeBackend) IsFrozen() bool { return true }

func (b *gitTreeBackend) pinnedGitRepo() (string, string, string) {
	return b.env.RepoDir, b.headSHA, b.env.Base
}

func (b *gitTreeBackend) withSensitive(paths []string) codefs.Backend {
	if slices.Equal(b.env.SensitivePaths, paths) {
		return b
	}
	return WithCheckoutFallback(NewGitTreeBackend(b.env.RepoDir, b.env.Base, b.headSHA, paths), b.checkout)
}

func (b *gitTreeBackend) PreloadBase(ctx context.Context, rels []string) map[string]error {
	return b.preloadBaseInto(ctx, nil, rels)
}

func (b *gitTreeBackend) preloadBaseInto(ctx context.Context, cache *fileReadCache, rels []string) map[string]error {
	if b.env.Base == "" || b.env.RepoDir == "" {
		return nil
	}
	blobs, err := b.env.treeBlobs(ctx, b.env.Base, false, rels...)
	if err != nil || len(blobs) != len(rels) {
		return nil
	}
	return preloadGitBase(ctx, b.env.RepoDir, b.env.Base, rels, true, cache, b.putPreloadedBase)
}

func (b *gitTreeBackend) gitBlob(ctx context.Context, rev, rel string, isBase bool) (FileBlob, error) {
	if rev == "" {
		if isBase {
			return FileBlob{}, fmt.Errorf("no base version is available")
		}
		return FileBlob{}, headNotFoundError{msg: fmt.Sprintf("read %s: no revision available", rel)}
	}
	files, err := b.env.treeBlobs(ctx, rev, false, rel)
	if err != nil {
		return FileBlob{}, err
	}
	if len(files) != 1 || files[0].path != rel {
		if isBase {
			return FileBlob{}, fmt.Errorf("read base %s: %w", rel, os.ErrNotExist)
		}
		return FileBlob{}, headNotFoundError{msg: fmt.Sprintf("read %s: %s", rel, os.ErrNotExist)}
	}
	data, err := b.env.readObject(ctx, files[0].oid)
	if err != nil && !isBase {
		data, err = b.recoverBlob(ctx, rel, files[0].oid, err)
	}
	if err != nil {
		return FileBlob{}, err
	}
	blob := FileBlob{Size: int64(len(data)), Binary: strings.IndexByte(data, 0) >= 0 || !utf8.ValidString(data)}
	if !blob.Binary {
		blob.Content = data
	}
	return blob, nil
}

func (b *gitTreeBackend) ReadHead(ctx context.Context, rel string) (FileBlob, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Reads.Add(1)
	}
	if _, err := b.env.cleanRel(rel); err != nil {
		return FileBlob{}, err
	}
	blob, err := b.gitBlob(ctx, b.headSHA, rel, false)
	if errors.Is(err, os.ErrNotExist) && b.env.canFallbackDependency(rel) {
		baseBlob, baseErr := b.gitBlob(ctx, b.env.Base, rel, true)
		if baseErr == nil {
			baseBlob.FromBase = true
			return baseBlob, nil
		}
	}
	return blob, err
}

func (b *gitTreeBackend) ReadBase(ctx context.Context, rel string) (FileBlob, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Reads.Add(1)
	}
	if b.env.Base == "" {
		return FileBlob{}, fmt.Errorf("no base version is available")
	}
	if _, err := b.env.cleanRel(rel); err != nil {
		return FileBlob{}, err
	}
	if blob, ok := b.getPreloadedBase(rel); ok {
		return blob, nil
	}
	return b.gitBlob(ctx, b.env.Base, rel, true)
}

func (b *gitTreeBackend) FindFiles(ctx context.Context, glob string) ([]string, error) {
	if b.headSHA == "" {
		return nil, fmt.Errorf("no head revision is available")
	}
	return findGitTreeFiles(ctx, b.env, b.headSHA, glob)
}

func (b *gitTreeBackend) FindBaseFiles(ctx context.Context, glob string) ([]string, error) {
	return findGitTreeFiles(ctx, b.env, b.env.Base, glob)
}

func (b *gitTreeBackend) Grep(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Searches.Add(1)
	}
	if b.headSHA == "" {
		return nil, fmt.Errorf("no head revision is available")
	}
	return grepGitTree(ctx, b.env, b.headSHA, o)
}

func (b *gitTreeBackend) GrepBase(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Searches.Add(1)
	}
	if b.env.Base == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	return grepGitTree(ctx, b.env, b.env.Base, o)
}

func (b *gitTreeBackend) GitLog(ctx context.Context, rel string, n int) (string, error) {
	return gitHistory(ctx, b.env, b.headSHA, rel, "log", "--oneline", "--no-color", "-n", strconv.Itoa(n))
}

func (b *gitTreeBackend) Blame(ctx context.Context, rel string, start, end int) (string, error) {
	return gitHistory(ctx, b.env, b.headSHA, rel, "blame", "-L", fmt.Sprintf("%d,%d", start, end))
}

func (b *gitTreeBackend) PeekFirstNonBlankLine(ctx context.Context, rel string, base bool) (string, bool) {
	clean, err := b.env.cleanRel(rel)
	if err != nil {
		return "", false
	}
	rev := b.headSHA
	if base {
		rev = b.env.Base
	}
	return filepeek.FromGit(ctx, b.env.RepoDir, rev, clean)
}

// SeedGitTreeCache pre-seeds a backend's treeCache for a pinned commit SHA
// using regular-file entries already obtained from git ls-tree -r -z. Entries
// are filtered through the backend's cleanRel/sensitive-path policy before
// admission. Returns true if the cache entry was admitted or already present.
func SeedGitTreeCache(backend codefs.Backend, rev string, blobs []TreeBlob, rawBytes int) bool {
	if backend == nil || !pinnedTreeRevision(rev) {
		return false
	}
	var env Env
	switch b := backend.(type) {
	case *gitTreeBackend:
		env = b.env
	case *localBackend:
		env = b.env
	default:
		return false
	}
	if env.trees == nil {
		return false
	}
	files := make([]dependencyFile, 0, len(blobs))
	for _, blob := range blobs {
		if rel, err := env.cleanRel(blob.Path); err == nil && rel == blob.Path {
			files = append(files, dependencyFile{path: blob.Path, oid: blob.OID})
		}
	}
	if rawBytes <= 0 {
		for _, f := range files {
			rawBytes += len(f.path) + len(f.oid) + 16
		}
	}
	return env.trees.seed(rev, files, rawBytes)
}

func gitHistory(ctx context.Context, env Env, rev, rel string, args ...string) (string, error) {
	if rev != "" {
		args = append(args, rev)
	}
	args = append([]string{"--literal-pathspecs"}, args...)
	return env.git(ctx, env.RepoDir, append(args, "--", rel)...)
}
